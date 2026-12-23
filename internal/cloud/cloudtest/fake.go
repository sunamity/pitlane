// Package cloudtest is an in-memory cloud.Provider (and Baker) for tests, registered as kind
// "fake".
package cloudtest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sunamity/pitlane/internal/cloud"
)

// Kind is the fake's kind. KindPlain is the same fake as a connector that is only a Provider: no
// image bakes, no prepared disks.
const (
	Kind      = "fake"
	KindPlain = "fake-plain"
)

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

	mu       sync.Mutex
	workers  map[string]*cloud.Worker // by id
	scripts  map[string]string        // by id
	images   map[string]string        // by id
	n        int
	FailNext error           // Provision fails once with it
	Baked    map[string]bool // releases with a ready image
	// Warm holds the prepared disks' versions by cloud.WarmKey, oldest first; tests may seed it
	// (SeedWarm). WarmLists counts the calls of WarmImages.
	Warm       map[string][]cloud.WarmImage
	WarmLists  int
	warmErr    error           // WarmImages fails with it while set (FailWarm)
	warmHang   bool            // WarmImages waits for its ctx to end (HangWarm)
	delWarmErr error           // DeleteWarm fails with it while set (FailDeleteWarm)
	refuse     map[string]bool // images Provision refuses (RefuseImage)
	Bakes      int
	BakeErr    error
	BakeHang   bool // Bake keeps its VM until ctx ends, ReleaseBake or FinishBake, like a slow real bake
	release    chan struct{}
	finish     chan struct{}
	Tidies     int   // calls of Tidy
	destroyErr error // every Destroy fails with it while set (FailDestroy)
	listErr    error // every List fails with it while set (FailList)
	unclear    bool  // the next Provision makes the VM but answers with an error (Unclear)
	late       int   // the next Provision answers unclearly and makes its VM only after this many lists (Late)
	pending    []pendingVM
	slowDelete int            // a Destroy leaves the VM deleting for this many looks (SlowDelete)
	deleting   map[string]int // id -> looks left before a deleting VM is gone
	// Hook, when set, runs before each call (op provision, status, list, destroy, tidy; arg the
	// name or id asked for), once more after Provision made the VM (provisioned, its name), and
	// in Bake before the capture (bake-capture, its name), outside the fake's lock: a test does
	// something there, as if the provider were slow.
	Hook func(op, arg string)
}

type pendingVM struct {
	spec  cloud.WorkerSpec
	lists int
}

// Late makes the next Provision answer with a timeout without a VM; the VM appears after the
// provider was listed lists times, as a create the provider finishes late.
func (f *Fake) Late(lists int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.late = lists
}

// SlowDelete makes every Destroy leave its VM deleting (still there) for looks further Status
// or List calls; 0 deletes at once again.
func (f *Fake) SlowDelete(looks int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.slowDelete = looks
}

// look ages deleting VMs and late creates by one look; with f.mu held.
func (f *Fake) look(list bool) {
	for id, n := range f.deleting {
		if n <= 1 {
			delete(f.deleting, id)
			delete(f.workers, id)
		} else {
			f.deleting[id] = n - 1
		}
	}
	if !list {
		return
	}
	var keep []pendingVM
	for _, p := range f.pending {
		if p.lists--; p.lists > 0 {
			keep = append(keep, p)
			continue
		}
		f.n++
		w := &cloud.Worker{ID: fmt.Sprintf("vm%d", f.n), Name: p.spec.Name, Size: p.spec.Size, State: cloud.StateStarting}
		f.workers[w.ID], f.scripts[w.ID], f.images[w.ID] = w, p.spec.Script, p.spec.Image
	}
	f.pending = keep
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
	cloud.Register(Kind, newFake, Sizes)
	cloud.Register(KindPlain, func(c cloud.Config) (cloud.Provider, error) {
		f, err := newFake(c)
		return plain{f}, err
	}, Sizes)
}

func newFake(c cloud.Config) (cloud.Provider, error) {
	if c.Credential == "" {
		return nil, fmt.Errorf("fake: no credential")
	}
	mu.Lock()
	defer mu.Unlock()
	f := fakes[c.Credential]
	if f == nil {
		f = &Fake{workers: map[string]*cloud.Worker{}, scripts: map[string]string{}, images: map[string]string{}, Baked: map[string]bool{},
			Warm: map[string][]cloud.WarmImage{}, refuse: map[string]bool{}}
		fakes[c.Credential] = f
	}
	f.Prefix = c.Prefix
	return f, nil
}

// plain is a Fake that shows only Provider.
type plain struct{ cloud.Provider }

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
	if f.late > 0 {
		f.pending = append(f.pending, pendingVM{s, f.late})
		f.late = 0
		return cloud.Worker{}, fmt.Errorf("provision %s: %w", s.Name, context.DeadlineExceeded)
	}
	if !strings.HasPrefix(s.Name, f.Prefix) {
		return cloud.Worker{}, fmt.Errorf("name %q lacks prefix %q", s.Name, f.Prefix)
	}
	if f.refuse[s.Image] {
		return cloud.Worker{}, fmt.Errorf("image %q: %w", s.Image, cloud.ErrRefused)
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
	f.look(false)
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
	f.look(true)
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
	if w, ok := f.workers[id]; ok && f.slowDelete > 0 {
		if _, already := f.deleting[id]; !already {
			if f.deleting == nil {
				f.deleting = map[string]int{}
			}
			f.deleting[id] = f.slowDelete
		}
		w.State = cloud.StateDeleting
		return nil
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

// BakeSize is the size of a bake VM.
func (f *Fake) BakeSize() string { return "small" }

// Bake makes its VM through Provision (so FailProvision, Unclear and Late apply), reports its id,
// and ends: with BakeErr after deleting the VM itself (a failed delete wraps cloud.ErrCleanup);
// with BakeHang only once ctx ends or ReleaseBake is called; else with the image, the VM
// deleted by the capture. Between the script and the capture it calls Hook("bake-capture",
// name): the VM is stopped then and still there.
func (f *Fake) Bake(ctx context.Context, name, release, script string, started func(id string)) (string, error) {
	err := f.bake(ctx, name, "", script, started, func() error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.Baked[release] = true
		return nil
	})
	if err != nil {
		return "", err
	}
	return "img@" + release, nil
}

// bake runs a bake VM booted from image from; capture makes its image once the VM stopped (an
// error keeps it out, and the VM is deleted).
func (f *Fake) bake(ctx context.Context, name, from, script string, started func(id string), capture func() error) (err error) {
	f.mu.Lock()
	f.Bakes++
	hang, bakeErr := f.BakeHang, f.BakeErr
	if f.release == nil {
		f.release, f.finish = make(chan struct{}), make(chan struct{})
	}
	released, finished := f.release, f.finish
	f.mu.Unlock()
	if !strings.Contains(script, cloud.BakeDone) {
		return fmt.Errorf("not a bake script: %w", cloud.ErrRefused)
	}
	vm, err := f.Provision(ctx, cloud.WorkerSpec{Name: name, Size: f.BakeSize(), Image: from, Script: script})
	if err != nil {
		return fmt.Errorf("bake VM: %w", err)
	}
	started(vm.ID)
	switch {
	case hang:
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-released:
			err = errors.New("the bake was released")
		case <-finished: // its script ended: on to the capture
		}
	case bakeErr != nil:
		err = bakeErr
	}
	if err == nil {
		f.Set(name, cloud.StateStopped, nil)
		f.hook("bake-capture", name)
		err = capture()
	}
	if err != nil {
		if derr := f.Destroy(context.Background(), vm.ID); derr != nil {
			err = errors.Join(err, fmt.Errorf("%w: deleting %s: %w", cloud.ErrCleanup, name, derr))
		}
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.workers, vm.ID) // the capture deletes its source
	return nil
}

// SetBakeHang sets BakeHang while bakes may run.
func (f *Fake) SetBakeHang(on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.BakeHang = on
}

// ReleaseBake ends every bake that hangs (BakeHang) now, with an error.
func (f *Fake) ReleaseBake() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.release != nil {
		close(f.release)
	}
	f.release, f.finish = nil, nil
}

// FinishBake ends every bake that hangs (BakeHang) now as if its script had ended: its VM stops
// and is captured if the capture check says yes.
func (f *Fake) FinishBake() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.finish != nil {
		close(f.finish)
	}
	f.release, f.finish = nil, nil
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
	f.hook("tidy", "")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Tidies++
	return []string{"network " + f.Prefix + "net"}, nil
}

// FailWarm makes every WarmImages fail with err while it is not nil.
func (f *Fake) FailWarm(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.warmErr = err
}

// HangWarm makes every WarmImages wait until its ctx ends, as a provider that does not answer.
func (f *Fake) HangWarm(on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.warmHang = on
}

// FailDeleteWarm makes every DeleteWarm fail with err while it is not nil.
func (f *Fake) FailDeleteWarm(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.delWarmErr = err
}

// RefuseImage makes Provision refuse every worker that boots from image (cloud.ErrRefused).
func (f *Fake) RefuseImage(image string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refuse[image] = true
}

// WarmImages lists a prepared disk's versions (Warm).
func (f *Fake) WarmImages(ctx context.Context, key string) ([]cloud.WarmImage, error) {
	f.hook("warm-images", key)
	f.mu.Lock()
	f.WarmLists++
	hang, err := f.warmHang, f.warmErr
	f.mu.Unlock()
	if hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.Warm[key]), nil
}

// BakeWarm builds a prepared disk like Bake builds an image (FailProvision, Unclear, Late,
// BakeErr and BakeHang apply, and Hook("bake-capture", name) runs with the VM stopped), but
// boots from b.From and adds version b.Version to Warm only if b.Capture says yes.
func (f *Fake) BakeWarm(ctx context.Context, b cloud.WarmBake) (string, error) {
	if b.Capture == nil || b.From == "" {
		return "", fmt.Errorf("a prepared disk needs its release image and a capture check: %w", cloud.ErrRefused)
	}
	ref := "warm-" + b.Key + "@" + b.Version
	return ref, f.bake(ctx, b.Name, b.From, b.Script, b.Started, func() error {
		if err := b.Capture(ctx); err != nil {
			return fmt.Errorf("not captured: %w", err)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.Warm[b.Key] = append(f.Warm[b.Key], cloud.WarmImage{Ref: ref, Version: b.Version, Ready: true, MiB: 6000})
		return nil
	})
}

// DeleteWarm deletes a version of a prepared disk.
func (f *Fake) DeleteWarm(ctx context.Context, key, version string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.delWarmErr != nil {
		return f.delWarmErr
	}
	f.Warm[key] = slices.DeleteFunc(f.Warm[key], func(w cloud.WarmImage) bool { return w.Version == version })
	return nil
}

var _ cloud.WarmBaker = (*Fake)(nil)

// SetBaked marks the image of release ready, as a bake would.
func (f *Fake) SetBaked(release string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Baked[release] = true
}

// SeedWarm adds versions to the prepared disk key, as builds before would have.
func (f *Fake) SeedWarm(key string, vs ...cloud.WarmImage) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Warm[key] = append(f.Warm[key], vs...)
}

// WarmOf returns the versions of the prepared disk key.
func (f *Fake) WarmOf(key string) []cloud.WarmImage {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.Warm[key])
}
