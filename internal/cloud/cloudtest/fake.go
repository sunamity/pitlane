// Package cloudtest is an in-memory cloud.Provider (and Baker) for tests, registered as kind
// "fake".
package cloudtest

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/sunamity/pitlane/internal/cloud"
)

// Kind is the fake's kind.
const Kind = "fake"

// Sizes are the fake's sizes.
func Sizes() []cloud.Size {
	return []cloud.Size{
		{Name: "small", CPUs: 2, Mem: 4 << 30, CostPerHour: 0.06},
		{Name: "medium", CPUs: 4, Mem: 12 << 30, CostPerHour: 0.12},
		{Name: "large", CPUs: 8, Mem: 28 << 30, CostPerHour: 0.25},
	}
}

// Fake is a provider account in memory. The tests reach the fakes the server made by credential
// (Get).
type Fake struct {
	Prefix string

	mu         sync.Mutex
	workers    map[string]*cloud.Worker // by id
	scripts    map[string]string        // by id
	images     map[string]string        // by id
	n          int
	FailNext   error           // Provision fails once with it
	Baked      map[string]bool // releases with a ready image
	Bakes      int
	BakeErr    error
	BakeHang   bool  // Bake keeps a bake VM until ctx ends, then deletes it, like a slow real bake
	Tidies     int   // calls of Tidy
	destroyErr error // every Destroy fails with it while set (FailDestroy)
	listErr    error // every List fails with it while set (FailList)
	unclear    bool  // the next Provision makes the VM but answers with an error (Unclear)
	// Hook, when set, runs before each call (op provision, status, list, destroy; arg the name
	// or id asked for) and once more after Provision made the VM (provisioned, its name),
	// outside the fake's lock: a test does something there, as if the provider were slow.
	Hook func(op, arg string)
}

// FailDestroy makes every Destroy fail with err from now on; nil ends that.
func (f *Fake) FailDestroy(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.destroyErr = err
}

var (
	mu    sync.Mutex
	fakes = map[string]*Fake{}
)

func init() {
	cloud.Register(Kind, func(c cloud.Config) (cloud.Provider, error) {
		if c.Credential == "" {
			return nil, fmt.Errorf("fake: no credential")
		}
		mu.Lock()
		defer mu.Unlock()
		f := fakes[c.Credential]
		if f == nil {
			f = &Fake{workers: map[string]*cloud.Worker{}, scripts: map[string]string{}, images: map[string]string{}, Baked: map[string]bool{}}
			fakes[c.Credential] = f
		}
		f.Prefix = c.Prefix
		return f, nil
	}, Sizes)
}

// Get returns the fake account of credential, the same one the server's connector uses.
func Get(credential string) *Fake {
	mu.Lock()
	defer mu.Unlock()
	return fakes[credential]
}

func (f *Fake) hook(op, arg string) {
	f.mu.Lock()
	h := f.Hook
	f.mu.Unlock()
	if h != nil {
		h(op, arg)
	}
}

// SetHook sets Hook.
func (f *Fake) SetHook(h func(op, arg string)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Hook = h
}

// FailList makes every List fail with err while it is not nil.
func (f *Fake) FailList(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listErr = err
}

// Unclear makes the next Provision make its VM and still answer with an error that is no
// refusal, as a timeout after the provider accepted it.
func (f *Fake) Unclear() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unclear = true
}

// FailProvision makes the next Provision fail with err without making a VM.
func (f *Fake) FailProvision(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.FailNext = err
}

func (f *Fake) Provision(ctx context.Context, s cloud.WorkerSpec) (cloud.Worker, error) {
	f.hook("provision", s.Name)
	w, err := f.provision(s)
	if err == nil {
		f.hook("provisioned", s.Name)
		f.mu.Lock()
		unclear := f.unclear
		f.unclear = false
		f.mu.Unlock()
		if unclear {
			return cloud.Worker{}, fmt.Errorf("provision %s: %w", s.Name, context.DeadlineExceeded)
		}
	}
	return w, err
}

func (f *Fake) provision(s cloud.WorkerSpec) (cloud.Worker, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.FailNext; err != nil {
		f.FailNext = nil
		return cloud.Worker{}, err
	}
	if !strings.HasPrefix(s.Name, f.Prefix) {
		return cloud.Worker{}, fmt.Errorf("name %q lacks prefix %q", s.Name, f.Prefix)
	}
	if len(s.Script) > 2000 {
		return cloud.Worker{}, fmt.Errorf("script too long")
	}
	f.n++
	w := &cloud.Worker{ID: fmt.Sprintf("vm%d", f.n), Name: s.Name, Size: s.Size, State: cloud.StateStarting}
	f.workers[w.ID], f.scripts[w.ID], f.images[w.ID] = w, s.Script, s.Image
	return *w, nil
}

func (f *Fake) Status(ctx context.Context, id string) (cloud.Worker, error) {
	f.hook("status", id)
	f.mu.Lock()
	defer f.mu.Unlock()
	if w, ok := f.workers[id]; ok {
		return *w, nil
	}
	for _, w := range f.workers { // by name, as the providers allow
		if w.Name == id {
			return *w, nil
		}
	}
	return cloud.Worker{ID: id, State: cloud.StateGone}, nil
}

func (f *Fake) List(ctx context.Context) ([]cloud.Worker, error) {
	f.hook("list", "")
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []cloud.Worker
	for _, w := range f.workers {
		if strings.HasPrefix(w.Name, f.Prefix) {
			out = append(out, *w)
		}
	}
	return out, nil
}

func (f *Fake) Destroy(ctx context.Context, id string) error {
	f.hook("destroy", id)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.destroyErr != nil {
		return f.destroyErr
	}
	delete(f.workers, id)
	return nil
}

func (f *Fake) Image(ctx context.Context, release string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Baked[release] {
		return "img@" + release, nil
	}
	return "", nil
}

func (f *Fake) Bake(ctx context.Context, release, script string) (string, error) {
	f.mu.Lock()
	hang := f.BakeHang
	f.mu.Unlock()
	if hang {
		vm, err := f.Provision(ctx, cloud.WorkerSpec{Name: f.Prefix + cloud.BakeTag + release, Size: "bake", Script: script})
		if err != nil {
			return "", err
		}
		<-ctx.Done()
		f.Destroy(context.Background(), vm.ID)
		return "", ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Bakes++
	if f.BakeErr != nil {
		return "", f.BakeErr
	}
	if !strings.Contains(script, cloud.BakeDone) {
		return "", fmt.Errorf("not a bake script")
	}
	f.Baked[release] = true
	return "img@" + release, nil
}

// Live returns the workers that exist, by name.
func (f *Fake) Live() map[string]cloud.Worker {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]cloud.Worker{}
	for _, w := range f.workers {
		out[w.Name] = *w
	}
	return out
}

// Script returns the boot script and image a worker was started with.
func (f *Fake) Script(name string) (script, image string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, w := range f.workers {
		if w.Name == name {
			return f.scripts[id], f.images[id]
		}
	}
	return "", ""
}

// Set changes a worker's state and end time.
func (f *Fake) Set(name, state string, endsAt *time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, w := range f.workers {
		if w.Name == name {
			w.State, w.EndsAt = state, endsAt
		}
	}
}

// Add puts a worker there that the server did not start (an orphan).
func (f *Fake) Add(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	id := fmt.Sprintf("vm%d", f.n)
	f.workers[id] = &cloud.Worker{ID: id, Name: name, State: cloud.StateRunning}
}

func (f *Fake) Tidy(ctx context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Tidies++
	return []string{"network " + f.Prefix + "net"}, nil
}
