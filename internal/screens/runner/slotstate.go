package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/screens"
)

// A slot's state file (slot-N.state beside its worktree) says what an agent that stopped
// without cleaning up left in it: files a patch added, and its servers' process groups. The next
// runner kills those servers and resets the worktree before the slot serves a run.
type slotState struct {
	Patched []string    `json:"patched,omitempty"`
	Servers []procStamp `json:"servers,omitempty"`
}

// procStamp names a process by its pid and start time, so a pid used again since is left alone.
type procStamp struct {
	PID   int    `json:"pid"`
	Start string `json:"start"`
}

func (s *slot) statePath() string {
	return filepath.Join(filepath.Dir(s.dir), "slot-"+strconv.Itoa(s.index)+".state")
}

// saveState writes the slot's state; with nothing to remember it removes the file.
func (s *slot) saveState() {
	st := slotState{Patched: s.patched}
	for _, sv := range []*server{s.dev, s.story} {
		if sv.alive() && sv.stamp.PID > 0 {
			st.Servers = append(st.Servers, sv.stamp)
		}
	}
	if len(st.Patched) == 0 && len(st.Servers) == 0 {
		os.Remove(s.statePath())
		return
	}
	b, _ := json.Marshal(st)
	tmp := s.statePath() + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		os.Rename(tmp, s.statePath())
	}
}

// recoverSlots kills the servers slots of an earlier runner left running and notes their patched
// files, so each slot's first run starts from a hard reset.
func (r *Runner) recoverSlots() {
	files, _ := filepath.Glob(filepath.Join(r.cfg.Dir, "projects", "*", "slot-*.state"))
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var st slotState
		if json.Unmarshal(b, &st) != nil {
			os.Remove(f)
			continue
		}
		for _, p := range st.Servers {
			if p.PID > 1 && processStart(p.PID) == p.Start {
				r.cfg.Logf("screens: stopping a server an earlier run left (pid %d)", p.PID)
				screens.KillGroup(p.PID)
			}
		}
		if len(st.Patched) > 0 {
			b, _ := json.Marshal(slotState{Patched: st.Patched})
			os.WriteFile(f, b, 0o600)
		} else {
			os.Remove(f)
		}
	}
}

// loadPatched reads the files an earlier runner's patch left in s (recoverSlots kept them).
func (s *slot) loadPatched() {
	b, err := os.ReadFile(s.statePath())
	if err != nil {
		return
	}
	var st slotState
	if json.Unmarshal(b, &st) == nil {
		s.patched = st.Patched
	}
}

// processStart is a process's start time as ps reports it ("" when it is not running).
func processStart(pid int) string {
	out, err := exec.Command("ps", "-o", "lstart=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// finish runs after every run, holding the slot: a hard reset to the base commit (reset --hard,
// clean -fd, the patch's ignored files removed), a check that the worktree is clean, and a
// health check of the dev server. A slot that fails any of it is recycled: its servers stopped,
// its worktree made again, its dev server started again, so the next run gets a slot as good as
// new (or the slot says it is not ready, and gets no captures until it is).
func (r *Runner) finish(s *slot, srv Server, spec api.ScreensSpec, w api.ScreensWork) {
	ctx, cancel := context.WithTimeout(context.Background(), r.cfg.Health+time.Minute)
	defer cancel()
	problem := ""
	rctx, rcancel := context.WithTimeout(ctx, time.Minute)
	if err := r.hardReset(rctx, s, w.BaseCommit); err != nil {
		problem = "reset: " + err.Error()
	}
	rcancel()
	if problem == "" && s.dev != nil {
		if err := r.healthy(ctx, s.dev, spec.HealthPath); err != nil {
			problem = "health check: " + err.Error()
		}
	}
	if problem == "" {
		return
	}
	r.cfg.Logf("screens: %s slot %d: %s; recycling the slot", s.project.name, s.index, problem)
	r.recycle(ctx, s)
	if _, err := r.prepare(ctx, srv, s, spec, w, w.BaseCommit, "", w.Mode); err != nil {
		r.cfg.Logf("screens: %s slot %d: after recycling: %v", s.project.name, s.index, err)
	}
}

// hardReset puts s at commit with no change of its own, whatever the slot thinks it has, and
// checks git sees nothing changed.
func (r *Runner) hardReset(ctx context.Context, s *slot, commit string) error {
	if _, err := os.Stat(filepath.Join(s.dir, ".git")); err != nil {
		return nil // no worktree yet: the next checkout makes it
	}
	s.commit = "" // force it
	if err := r.reset(ctx, s, commit); err != nil {
		return err
	}
	out, err := git(ctx, s.dir, nil, "status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return err
	}
	if out != "" {
		return fmt.Errorf("the worktree still has changes after the reset:\n%s", tailOf([]byte(out), 10))
	}
	return nil
}

// healthy asks the dev server's health path once more (what start waited for).
func (r *Runner) healthy(ctx context.Context, sv *server, path string) error {
	if !sv.alive() {
		return errors.New("the dev server is not running")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for {
		req, _ := http.NewRequestWithContext(ctx, "GET", "http://127.0.0.1:"+strconv.Itoa(sv.port)+path, nil)
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode < 500 {
				return nil
			}
			err = fmt.Errorf("%s answered %d", path, resp.StatusCode)
		}
		select {
		case <-ctx.Done():
			return err
		case <-sv.exited:
			return errors.New("the dev server exited")
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// recycle stops s's servers and removes its worktree (dependencies included): the next prepare
// makes the slot from nothing.
func (r *Runner) recycle(ctx context.Context, s *slot) {
	s.dev.stop()
	s.story.stop()
	s.dev, s.story = nil, nil
	os.RemoveAll(s.dir)
	git(ctx, s.project.mirror, nil, "worktree", "prune")
	s.commit, s.patched, s.installed, s.mode, s.version = "", nil, "", "", 0
	s.saveState()
}
