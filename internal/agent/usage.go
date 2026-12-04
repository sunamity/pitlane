package agent

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/docker"
	"github.com/sunamity/pitlane/internal/sched"
)

// statsEvery is how often a running job's containers are sampled.
const statsEvery = 2 * time.Second

// statser reads container stats (the docker client; a fake in unit tests).
type statser interface {
	ContainerStats(ctx context.Context, id string) (docker.Stats, error)
}

// series is one container's (or the job's total) samples.
type series struct {
	peak int64
	cpus []float64 // cores, one per interval
	mems int       // memory samples
}

func (s *series) add(mem int64, cpu float64, hasCPU bool) {
	s.peak = max(s.peak, mem)
	s.mems++
	if hasCPU {
		s.cpus = append(s.cpus, cpu)
	}
}

func (s *series) usage(d time.Duration) api.JobUsage {
	u := api.JobUsage{PeakMemory: s.peak, DurationMs: d.Milliseconds(), Samples: s.mems}
	if len(s.cpus) > 0 {
		var sum float64
		for _, c := range s.cpus {
			sum += c
		}
		u.AvgCPUs = sum / float64(len(s.cpus))
		u.P95CPUs = sched.Percentile(s.cpus, 95)
	}
	return u
}

type cpuMark struct {
	total uint64
	at    time.Time
}

// sampler measures a job while it runs: every interval it reads the stats of the job container
// and its service containers, and keeps the peak memory (cgroup v2 has no max_usage, so the max
// of the samples) and the CPU cores used per interval, per container and summed.
type sampler struct {
	dk         statser
	containers map[string]string // service name ("" = the job container) -> container id

	mu      sync.Mutex
	last    map[string]cpuMark
	total   series
	each    map[string]*series
	current int64 // total memory at the last sample
}

func newSampler(dk statser, containers map[string]string) *sampler {
	s := &sampler{dk: dk, containers: containers, last: map[string]cpuMark{}, each: map[string]*series{}}
	for name := range containers {
		s.each[name] = &series{}
	}
	return s
}

// run samples now and then every interval until ctx ends.
func (s *sampler) run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		s.sample(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// sample takes one reading of every container. A container that cannot be read (it ended) is
// left out of this sample.
func (s *sampler) sample(ctx context.Context) {
	var mem int64
	var cpu float64
	read, hasCPU := 0, false
	for _, name := range slices.Sorted(maps.Keys(s.containers)) {
		st, err := s.dk.ContainerStats(ctx, s.containers[name])
		if err != nil || st.Read.IsZero() || st.MemoryStats.Usage == 0 {
			continue
		}
		m := st.Memory()
		var c float64
		s.mu.Lock()
		prev, ok := s.last[name]
		now := cpuMark{st.CPUStats.CPUUsage.TotalUsage, st.Read}
		s.last[name] = now
		cOK := ok && now.at.After(prev.at) && now.total >= prev.total
		if cOK {
			c = float64(now.total-prev.total) / float64(now.at.Sub(prev.at))
		}
		s.each[name].add(m, c, cOK)
		s.mu.Unlock()
		mem += m
		cpu += c
		hasCPU = hasCPU || cOK
		read++
	}
	if read == 0 {
		return
	}
	s.mu.Lock()
	s.total.add(mem, cpu, hasCPU)
	s.current = mem
	s.mu.Unlock()
}

// inUse is the memory the job's containers used at the last sample.
func (s *sampler) inUse() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current
}

// result is the job's usage over d (the command's wall time); nil if nothing was sampled.
func (s *sampler) result(d time.Duration) *api.JobUsage {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.total.mems == 0 {
		return nil
	}
	u := s.total.usage(d)
	for name, se := range s.each {
		if name == "" || se.mems == 0 {
			continue
		}
		if u.Services == nil {
			u.Services = map[string]api.JobUsage{}
		}
		u.Services[name] = se.usage(d)
	}
	return &u
}
