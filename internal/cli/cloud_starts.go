package cli

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/sched"
)

// startEvents is how many of the latest job.phase events cloud starts reads.
const startEvents = 1000

// workerStart is how a cloud worker came to run its first job's command, in seconds: boot
// (created to joined), lease (joined to its first lease), setup (that lease to the job's
// services phase, or to running without services), services (to running); total is creation
// to running, 0 while that job's command has not run (or its events are older than read).
type workerStart struct {
	Worker    string  `json:"worker"`
	Image     string  `json:"image"` // api.CloudWorker.BootImage
	Job       string  `json:"job,omitempty"`
	BootS     float64 `json:"boot_s"`
	LeaseS    float64 `json:"lease_s"`
	SetupS    float64 `json:"setup_s,omitempty"`
	ServicesS float64 `json:"services_s,omitempty"`
	TotalS    float64 `json:"total_s,omitempty"`
	group     string  // what it booted from: prepared, release or stock
}

// startTimes is the start of each of the latest limit workers that took a job (ws newest first,
// as cloud.status lists them), from their records and the jobs' job.phase events. full says evs
// are only the newest of more: a worker whose first lease is older than all of them has its
// phases left out, as its first job's events may be gone.
func startTimes(ws []api.CloudWorker, evs []api.Event, limit int, full bool) []workerStart {
	evs = slices.Clone(evs)
	slices.SortFunc(evs, func(a, b api.Event) int { return cmp.Compare(a.Seq, b.Seq) })
	out := []workerStart{}
	for _, w := range ws {
		if len(out) == limit {
			break
		}
		if w.Bake || w.JoinedAt == nil || w.FirstLeaseAt == nil {
			continue
		}
		s := workerStart{Worker: w.Name, Image: w.BootImage(), BootS: w.BootS, LeaseS: w.FirstLeaseS - w.BootS, group: "stock"}
		switch {
		case w.Warm != "":
			s.group = "prepared"
		case w.Image != "":
			s.group = "release"
		}
		if full && len(evs) > 0 && evs[0].At.After(*w.FirstLeaseAt) {
			out = append(out, s)
			continue
		}
		// Its first job: the one of its first phase event since its first lease.
		phase := map[string]float64{} // phase -> seconds from creation, the first time
		for _, ev := range evs {
			if ev.Type != api.EvJobPhase || ev.Machine != w.Name || ev.At.Before(*w.FirstLeaseAt) || s.Job != "" && ev.JobID != s.Job {
				continue
			}
			s.Job = ev.JobID
			if p, _ := ev.Data["phase"].(string); p != "" {
				if _, seen := phase[p]; !seen {
					phase[p] = ev.At.Sub(w.CreatedAt).Seconds()
				}
			}
		}
		lease := w.FirstLeaseS
		if run, ok := phase[api.PhaseRunning]; ok {
			s.TotalS, s.SetupS = run, run-lease
			if svc, ok := phase[api.PhaseServices]; ok {
				s.SetupS, s.ServicesS = svc-lease, run-svc
			}
		}
		out = append(out, s)
	}
	return out
}

// cloudStarts prints startTimes for the latest workers, and the medians by what they booted
// from: a prepared disk, the release image or the stock one.
func (a *App) cloudStarts(ctx context.Context, args []string) int {
	cf := a.newFlags("cloud starts", "[--limit N]   (per worker: creation to its first job's command; --json prints the rows)")
	limit := cf.Int("limit", 20, "the latest N workers that took a job")
	if _, code, ok := a.parseExact(cf, args, 0); !ok {
		return code
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	var st api.CloudStatus
	if err := c.Do(ctx, "cloud.status", nil, nil, nil, &st); err != nil {
		return a.fail(cf.c, err)
	}
	var evs []api.Event
	q := url.Values{"types": {api.EvJobPhase}, "newest": {"true"}, "limit": {strconv.Itoa(startEvents)}}
	if err := c.Do(ctx, "events.list", nil, q, nil, &evs); err != nil {
		return a.fail(cf.c, err)
	}
	rows := startTimes(st.Workers, evs, max(*limit, 1), len(evs) >= startEvents)
	if cf.c.json {
		a.printJSON(rows)
		return 0
	}
	if len(rows) == 0 {
		fmt.Fprintln(a.Stdout, "no cloud worker has taken a job yet")
		return 0
	}
	w := tabwriter.NewWriter(a.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprint(w, "WORKER\tIMAGE")
	for _, col := range startCols {
		fmt.Fprint(w, "\t"+strings.ToUpper(col.name))
	}
	fmt.Fprintln(w, "\tJOB")
	for _, r := range rows {
		fmt.Fprintf(w, "%s\t%s", r.Worker, r.Image)
		for _, col := range startCols {
			fmt.Fprint(w, "\t"+optSecs(col.of(r)))
		}
		fmt.Fprintf(w, "\t%s\n", dash(r.Job))
	}
	w.Flush()
	for _, g := range []string{"prepared", "release", "stock"} {
		var rs []workerStart
		for _, r := range rows {
			if r.group == g {
				rs = append(rs, r)
			}
		}
		if len(rs) == 0 {
			continue
		}
		var parts []string
		for _, col := range startCols {
			var xs []float64
			for _, r := range rs {
				if v := col.of(r); r.TotalS > 0 || v > 0 { // a start not complete counts only where it got
					xs = append(xs, v)
				}
			}
			med := "-"
			if len(xs) > 0 {
				med = optSecs(sched.Percentile(xs, 50))
			}
			parts = append(parts, col.name+" "+med)
		}
		fmt.Fprintf(a.Stdout, "median %s (%d): %s\n", g, len(rs), strings.Join(parts, ", "))
	}
	return 0
}

// startCols are cloud starts' timings, in the order printed.
var startCols = []struct {
	name string
	of   func(workerStart) float64
}{
	{"boot", func(r workerStart) float64 { return r.BootS }},
	{"lease", func(r workerStart) float64 { return r.LeaseS }},
	{"setup", func(r workerStart) float64 { return r.SetupS }},
	{"services", func(r workerStart) float64 { return r.ServicesS }},
	{"total", func(r workerStart) float64 { return r.TotalS }},
}
