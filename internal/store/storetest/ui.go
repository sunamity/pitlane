package storetest

import (
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

func testSessions(t *testing.T, e *env) {
	_, err := e.s.CreateToken(e.ctx, org, "dev", []string{"submit"}, "hash-dev", "admin")
	e.must(err)
	now := e.clock.Now()
	ch := e.s.Changes()
	e.must(e.s.CreateSession(e.ctx, org, store.Session{IDHash: "s1", TokenHash: "hash-dev", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}))
	e.must(e.s.CreateSession(e.ctx, org, store.Session{IDHash: "s2", TokenHash: "hash-dev", CreatedAt: now, ExpiresAt: now.Add(time.Minute)}))
	sess, err := e.s.Session(e.ctx, org, "s1")
	e.must(err)
	if sess.TokenHash != "hash-dev" || sess.Origin != store.SessionFromToken || !sess.ExpiresAt.Equal(now.Add(time.Hour)) || !sess.CreatedAt.Equal(now) {
		t.Fatalf("session %+v", sess)
	}
	_, err = e.s.Session(e.ctx, org, "nope")
	e.wantCode(err, api.CodeUnauthorized)
	_, err = e.s.Session(e.ctx, "other", "s1")
	e.wantCode(err, api.CodeUnauthorized)

	e.must(e.s.ExtendSession(e.ctx, org, "s1", now.Add(2*time.Hour)))
	if sess, _ = e.s.Session(e.ctx, org, "s1"); !sess.ExpiresAt.Equal(now.Add(2 * time.Hour)) {
		t.Fatalf("extended %+v", sess)
	}
	e.must(e.s.DeleteExpiredSessions(e.ctx, org, now.Add(30*time.Minute)))
	_, err = e.s.Session(e.ctx, org, "s2")
	e.wantCode(err, api.CodeUnauthorized)
	e.must(e.s.DeleteSession(e.ctx, org, "s1"))
	_, err = e.s.Session(e.ctx, org, "s1")
	e.wantCode(err, api.CodeUnauthorized)
	select {
	case <-ch:
		t.Fatal("session writes must not count as state changes")
	default:
	}

	// Revoking the token ends its sessions.
	e.must(e.s.CreateSession(e.ctx, org, store.Session{IDHash: "s3", TokenHash: "hash-dev", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}))
	e.must(e.s.RevokeToken(e.ctx, org, "dev", "admin"))
	_, err = e.s.Session(e.ctx, org, "s3")
	e.wantCode(err, api.CodeUnauthorized)
}

func testJobStats(t *testing.T, e *env) {
	e.project()
	e.submit("unit", label("branch", "a"))
	e.submit("unit", label("branch", "b"))
	j := e.submit("unit", label("branch", "a"))
	since := e.clock.Now().Add(-3 * time.Hour)
	e.clock.Advance(90 * time.Minute)
	_, err := e.s.Cancel(e.ctx, org, j.ID, "", "admin", false)
	e.must(err)
	all, err := e.s.JobStats(e.ctx, org, api.JobFilter{}, since)
	e.must(err)
	if len(all.Counts) != len(api.AllStates) || all.Counts[api.StateQueued] != 2 || all.Counts[api.StateCancelled] != 1 || all.Counts[api.StatePassed] != 0 {
		t.Fatalf("counts %+v", all)
	}
	if all.Finished[api.StateCancelled] != 1 || len(all.Hourly) < 4 || !all.Hourly[0].Hour.Equal(since.Truncate(time.Hour)) {
		t.Fatalf("window %+v", all)
	}
	other := 0
	for _, h := range all.Hourly {
		other += h.Other
	}
	if other != 1 {
		t.Fatalf("hourly %+v", all.Hourly)
	}
	a, err := e.s.JobStats(e.ctx, org, api.JobFilter{Project: "demo", Labels: map[string]string{"branch": "a"}}, since)
	e.must(err)
	if a.Counts[api.StateQueued] != 1 || a.Counts[api.StateCancelled] != 1 || a.Finished[api.StateCancelled] != 1 {
		t.Fatalf("label counts %+v", a)
	}
	none, err := e.s.JobStats(e.ctx, org, api.JobFilter{Project: "nope"}, since)
	e.must(err)
	if none.Counts[api.StateQueued] != 0 || len(none.Counts) != len(api.AllStates) || len(none.Finished) != 0 {
		t.Fatalf("other project %+v", none)
	}
	later, err := e.s.JobStats(e.ctx, org, api.JobFilter{}, e.clock.Now().Add(time.Minute))
	e.must(err)
	if len(later.Finished) != 0 || later.Counts[api.StateCancelled] != 1 {
		t.Fatalf("empty window %+v", later)
	}

	evs, err := e.s.LatestEvents(e.ctx, org, store.EventQuery{Types: []string{api.EvJobQueued}, Limit: 2})
	e.must(err)
	if len(evs) != 2 || evs[0].Seq <= evs[1].Seq || evs[0].Type != api.EvJobQueued {
		t.Fatalf("latest events %+v", evs)
	}
	older, err := e.s.LatestEvents(e.ctx, org, store.EventQuery{Before: evs[1].Seq, Limit: 1})
	e.must(err)
	if len(older) != 1 || older[0].Seq >= evs[1].Seq {
		t.Fatalf("events before %d: %+v", evs[1].Seq, older)
	}
	after, err := e.s.LatestEvents(e.ctx, org, store.EventQuery{Since: evs[1].Seq, Limit: 100})
	e.must(err)
	if len(after) == 0 || after[len(after)-1].Seq <= evs[1].Seq {
		t.Fatalf("latest after %+v", after)
	}
}

func testJobContext(t *testing.T, e *env) {
	e.project()
	withContext := func(title, desc string) sub {
		return func(s *store.Submission) { s.Request.Title, s.Request.Description = title, desc }
	}
	desc := "Adds **VAT** export.\r\n\r\n- PR: https://git.example.com/pull/7\n\n"
	j := e.submit("unit", withContext("  Add VAT export to invoices  ", desc))
	if j.Title != "Add VAT export to invoices" || j.Description != "Adds **VAT** export.\n\n- PR: https://git.example.com/pull/7" {
		t.Fatalf("submitted %q %q", j.Title, j.Description)
	}
	got, err := e.s.Job(e.ctx, org, j.ID)
	e.must(err)
	if got.Title != j.Title || got.Description != j.Description {
		t.Fatalf("stored %q %q", got.Title, got.Description)
	}
	list, err := e.s.Jobs(e.ctx, org, api.JobFilter{})
	e.must(err)
	if len(list) != 1 || list[0].Title != j.Title || list[0].Description != j.Description {
		t.Fatalf("listed %+v", list)
	}
	// The title is in the job's events; the job filter selects them.
	other := e.submit("unit")
	evs, err := e.s.Events(e.ctx, org, store.EventQuery{Job: j.ID})
	e.must(err)
	if len(evs) != 1 || evs[0].JobID != j.ID || evs[0].Data["title"] != j.Title {
		t.Fatalf("events of %s: %+v", j.ID, evs)
	}
	if evs, _ := e.s.Events(e.ctx, org, store.EventQuery{Job: other.ID}); len(evs) != 1 || evs[0].Data["title"] != nil {
		t.Fatalf("untitled job events %+v", evs)
	}
	// Neither field is part of the dedupe key: same commit and scope, another title joins.
	again, err := e.submitErr("unit", onCommit(j.Commit), withContext("something else", ""))
	e.must(err)
	if !again.Joined || again.Job.ID != j.ID || again.Job.Title != j.Title {
		t.Fatalf("resubmit with another title: %+v", again)
	}

	for _, bad := range []sub{
		withContext("two\nlines", ""),
		withContext(strings.Repeat("é", api.TitleMax+1), ""),
		withContext("", strings.Repeat("x", api.DescriptionMax+1)),
	} {
		_, err := e.submitErr("unit", bad)
		e.wantCode(err, api.CodeBadRequest)
	}
	if _, err := e.submitErr("unit", withContext(strings.Repeat("é", api.TitleMax), strings.Repeat("x", api.DescriptionMax))); err != nil {
		t.Fatalf("limits are inclusive: %v", err)
	}
}
