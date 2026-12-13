// Package savings prices finished runs as if they had run on hosted CI runners, and subtracts what
// the org's own machines cost (savings.report).
package savings

import (
	"cmp"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

// Run totals the runs of one day, machine and declared size.
type Run struct {
	Day     string // YYYY-MM-DD, UTC, of the run's end
	Machine string
	CPUs    float64 // declared cost of the job
	Mem     int64   // bytes
	Jobs    int
	Minutes int64 // run time, each run rounded up to a whole minute
}

// PricesChecked is the date the built-in prices were taken from the providers' price lists.
const PricesChecked = "2026-12-13"

// DaysPerMonth turns a monthly cost into a daily one.
const DaysPerMonth = 365.25 / 12

// Defaults are the built-in providers: Linux x64 runners, list prices in USD per minute.
func Defaults() []api.HostedProvider {
	sizes := func(prefix string, per2 float64, cpus ...float64) []api.RunnerPrice {
		var out []api.RunnerPrice
		for _, c := range cpus {
			out = append(out, api.RunnerPrice{Name: fmt.Sprintf("%s-%g", prefix, c), CPUs: c, Memory: fmt.Sprintf("%gGiB", c*4), PerMinute: round(per2 * c / 2)})
		}
		return out
	}
	return []api.HostedProvider{
		{Name: "GitHub Actions", Runners: []api.RunnerPrice{
			{Name: "linux-2-core", CPUs: 2, Memory: "7GiB", PerMinute: 0.006},
			{Name: "linux-4-core", CPUs: 4, Memory: "16GiB", PerMinute: 0.012},
			{Name: "linux-8-core", CPUs: 8, Memory: "32GiB", PerMinute: 0.022},
			{Name: "linux-16-core", CPUs: 16, Memory: "64GiB", PerMinute: 0.042},
			{Name: "linux-32-core", CPUs: 32, Memory: "128GiB", PerMinute: 0.082},
			{Name: "linux-64-core", CPUs: 64, Memory: "256GiB", PerMinute: 0.162},
		}},
		{Name: "Blacksmith", Runners: sizes("ubuntu-vcpu", 0.004, 2, 4, 8, 16, 32)},
		{Name: "Ubicloud premium", Runners: sizes("premium", 0.002, 2, 4, 8, 16)},
		{Name: "Ubicloud standard", Runners: sizes("standard", 0.00125, 2, 4, 8, 16)},
	}
}

func round(f float64) float64 { return math.Round(f*1e6) / 1e6 }

var currencyRe = regexp.MustCompile(`^[A-Z]{3}$`)

// Normalize fills defaults and checks a config (code bad_request on a bad field).
func Normalize(c api.SavingsConfig) (api.SavingsConfig, error) {
	c.Currency = strings.ToUpper(strings.TrimSpace(c.Currency))
	if c.Currency == "" {
		c.Currency = "USD"
	}
	if !currencyRe.MatchString(c.Currency) {
		return c, api.E(api.CodeBadRequest, "", "currency %q: want a 3-letter code such as USD", c.Currency)
	}
	c.BuiltinProviders = c.Providers == nil
	if c.Providers == nil {
		c.Providers = Defaults()
		if c.PricesChecked == "" {
			c.PricesChecked = PricesChecked
		}
	}
	if c.PricesChecked != "" {
		if _, err := time.Parse(time.DateOnly, c.PricesChecked); err != nil {
			return c, api.E(api.CodeBadRequest, "", "prices_checked %q: want YYYY-MM-DD", c.PricesChecked)
		}
	}
	seen := map[string]bool{}
	for _, p := range c.Providers {
		if strings.TrimSpace(p.Name) == "" || seen[p.Name] {
			return c, api.E(api.CodeBadRequest, "", "provider %q: want a unique, non-empty name", p.Name)
		}
		seen[p.Name] = true
		if len(p.Runners) == 0 {
			return c, api.E(api.CodeBadRequest, "", "provider %q: no runners", p.Name)
		}
		for _, r := range p.Runners {
			if _, err := api.ParseSize(r.Memory); err != nil || r.CPUs <= 0 || r.PerMinute < 0 || r.Name == "" {
				return c, api.E(api.CodeBadRequest, "", "provider %q runner %q: want a name, cpus > 0, memory such as 16GiB and per_minute >= 0", p.Name, r.Name)
			}
		}
	}
	for cur, r := range c.Rates {
		if !currencyRe.MatchString(cur) || r <= 0 || math.IsInf(r, 0) || math.IsNaN(r) {
			return c, api.E(api.CodeBadRequest, "", "rate %s=%g: want a 3-letter code and a rate > 0", cur, r)
		}
	}
	for name, m := range c.Machines {
		m.Currency = strings.ToUpper(strings.TrimSpace(m.Currency))
		if m.Currency == "" {
			m.Currency = c.Currency
		}
		if name == "" || m.Monthly < 0 || !currencyRe.MatchString(m.Currency) || math.IsNaN(m.Monthly) || math.IsInf(m.Monthly, 0) {
			return c, api.E(api.CodeBadRequest, "", "machine %q: want monthly >= 0 and a 3-letter currency", name)
		}
		c.Machines[name] = m
	}
	return c, nil
}

// rate is what one unit of cur is worth in the config's currency (false: no rate).
func rate(c api.SavingsConfig, cur string) (float64, bool) {
	if cur == "" || cur == c.Currency {
		return 1, true
	}
	r, ok := c.Rates[cur]
	if !ok || r <= 0 {
		return 0, false
	}
	return 1 / r, true
}

type runner struct {
	api.RunnerPrice
	mem int64
}

// pick is the cheapest runner with room for the run; the largest one when none has (fits false).
func pick(rs []runner, cpus float64, mem int64) (runner, bool) {
	best, fits := -1, false
	for i, r := range rs {
		if r.CPUs+1e-9 >= cpus && r.mem >= mem {
			if !fits || r.PerMinute < rs[best].PerMinute || (r.PerMinute == rs[best].PerMinute && r.CPUs < rs[best].CPUs) {
				best, fits = i, true
			}
		} else if !fits && (best < 0 || r.CPUs > rs[best].CPUs || (r.CPUs == rs[best].CPUs && r.mem > rs[best].mem)) {
			best = i
		}
	}
	return rs[best], fits
}

// Compute prices runs over [since, until). c must be normalized. lifetime marks the whole history.
// Machines cost nothing before costFrom, the start of the recorded history (zero: since).
func Compute(c api.SavingsConfig, runs []Run, since, until, costFrom time.Time, lifetime bool) api.Savings {
	since, until = since.UTC(), until.UTC()
	out := api.Savings{Since: since, Until: until, Lifetime: lifetime, Currency: c.Currency, PricesChecked: c.PricesChecked,
		OwnCosts: []api.SavingsOwnCost{}, Providers: []api.SavingsProvider{}, Days: []api.SavingsDay{}}
	dayIdx := map[string]int{}
	for d := since.Truncate(24 * time.Hour); d.Before(until); d = d.Add(24 * time.Hour) {
		dayIdx[d.Format(time.DateOnly)] = len(out.Days)
		out.Days = append(out.Days, api.SavingsDay{Day: d.Format(time.DateOnly), Costs: map[string]float64{}})
	}

	// What the machines cost: their daily rate times the part of each day inside the window.
	names := make([]string, 0, len(c.Machines))
	for n := range c.Machines {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, n := range names {
		m := c.Machines[n]
		r, ok := rate(c, m.Currency)
		if !ok {
			out.Warnings = append(out.Warnings, fmt.Sprintf("machine %s costs %s, which has no rate: set rates.%s (units of %s per %s 1)", n, m.Currency, m.Currency, m.Currency, c.Currency))
			continue
		}
		perDay := m.Monthly * r / DaysPerMonth
		oc := api.SavingsOwnCost{Machine: n, Monthly: m.Monthly, Currency: m.Currency}
		for i := range out.Days {
			start, _ := time.Parse(time.DateOnly, out.Days[i].Day)
			lo, hi := maxTime(maxTime(start, since), costFrom), minTime(start.Add(24*time.Hour), until)
			if hi.After(lo) {
				v := perDay * hi.Sub(lo).Hours() / 24
				out.Days[i].OwnCost += v
				oc.Cost += v
			}
		}
		out.OwnCost += oc.Cost
		out.OwnCosts = append(out.OwnCosts, oc)
	}

	for _, rn := range runs {
		out.Jobs += rn.Jobs
		out.Minutes += rn.Minutes
		if i, ok := dayIdx[rn.Day]; ok {
			out.Days[i].Jobs += rn.Jobs
			out.Days[i].Minutes += rn.Minutes
		}
	}

	for _, p := range c.Providers {
		rs := make([]runner, len(p.Runners))
		for i, r := range p.Runners {
			mem, _ := api.ParseSize(r.Memory)
			rs[i] = runner{r, mem}
		}
		sp := api.SavingsProvider{Name: p.Name}
		byRunner, byMachine := map[string]*api.SavingsRunner{}, map[string]*api.SavingsMachine{}
		tooBig := 0
		for _, rn := range runs {
			r, fits := pick(rs, rn.CPUs, rn.Mem)
			if !fits {
				tooBig += rn.Jobs
			}
			cost := float64(rn.Minutes) * r.PerMinute
			sp.Cost += cost
			if byRunner[r.Name] == nil {
				byRunner[r.Name] = &api.SavingsRunner{RunnerPrice: r.RunnerPrice}
			}
			br := byRunner[r.Name]
			br.Jobs, br.Minutes, br.Cost = br.Jobs+rn.Jobs, br.Minutes+rn.Minutes, br.Cost+cost
			if byMachine[rn.Machine] == nil {
				byMachine[rn.Machine] = &api.SavingsMachine{Machine: rn.Machine}
			}
			bm := byMachine[rn.Machine]
			bm.Jobs, bm.Minutes, bm.Cost = bm.Jobs+rn.Jobs, bm.Minutes+rn.Minutes, bm.Cost+cost
			if i, ok := dayIdx[rn.Day]; ok {
				out.Days[i].Costs[p.Name] += cost
			}
		}
		if tooBig > 0 {
			out.Warnings = append(out.Warnings, fmt.Sprintf("%d runs need more than %s's largest runner; they are priced at it", tooBig, p.Name))
		}
		for _, r := range byRunner {
			sp.Runners = append(sp.Runners, *r)
		}
		slices.SortFunc(sp.Runners, func(a, b api.SavingsRunner) int {
			return cmp.Or(cmp.Compare(b.Cost, a.Cost), cmp.Compare(a.Name, b.Name))
		})
		sp.Machines = []api.SavingsMachine{}
		for _, m := range byMachine {
			sp.Machines = append(sp.Machines, *m)
		}
		slices.SortFunc(sp.Machines, func(a, b api.SavingsMachine) int {
			return cmp.Or(cmp.Compare(b.Cost, a.Cost), cmp.Compare(a.Machine, b.Machine))
		})
		if sp.Runners == nil {
			sp.Runners = []api.SavingsRunner{}
		}
		sp.Saved = sp.Cost - out.OwnCost
		sp.PerMonth = perMonth(out.Days, p.Name, until)
		out.Providers = append(out.Providers, sp)
	}
	return out
}

// perMonth extrapolates the net of the last (up to) 7 days to a month.
func perMonth(days []api.SavingsDay, provider string, until time.Time) float64 {
	if len(days) == 0 {
		return 0
	}
	recent := days[max(0, len(days)-7):]
	start, _ := time.Parse(time.DateOnly, recent[0].Day)
	span := until.Sub(start).Hours() / 24
	if span <= 0 {
		return 0
	}
	net := 0.0
	for _, d := range recent {
		net += d.Costs[provider] - d.OwnCost
	}
	return net / span * DaysPerMonth
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
