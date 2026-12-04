package server

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

type sseEvent struct {
	id, typ string
	ev      api.Event
}

// openStream starts an SSE request and returns a channel of events and comments.
func openStream(t *testing.T, h *harness, query, lastID string) (<-chan sseEvent, <-chan string) {
	t.Helper()
	return openStreamAs(t, h, h.admin, query, lastID)
}

// openStreamAs is openStream with the given token.
func openStreamAs(t *testing.T, h *harness, token, query, lastID string) (<-chan sseEvent, <-chan string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, "GET", h.ts.URL+"/v1/events"+query, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	if lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("events.watch: %d %v", resp.StatusCode, resp.Header)
	}
	events, comments := make(chan sseEvent, 100), make(chan string, 100)
	go func() {
		defer resp.Body.Close()
		sc := bufio.NewScanner(resp.Body)
		var cur sseEvent
		for sc.Scan() {
			line := sc.Text()
			switch {
			case strings.HasPrefix(line, ":"):
				comments <- line
			case strings.HasPrefix(line, "id: "):
				cur.id = strings.TrimPrefix(line, "id: ")
			case strings.HasPrefix(line, "event: "):
				cur.typ = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &cur.ev)
			case line == "":
				if cur.id != "" {
					events <- cur
				}
				cur = sseEvent{}
			}
		}
	}()
	return events, comments
}

func next(t *testing.T, ch <-chan sseEvent) sseEvent {
	t.Helper()
	select {
	case e := <-ch:
		return e
	case <-time.After(5 * time.Second):
		t.Fatal("no event")
		return sseEvent{}
	}
}

func TestEventStream(t *testing.T) {
	old := sseHeartbeat
	sseHeartbeat = 50 * time.Millisecond
	t.Cleanup(func() { sseHeartbeat = old })
	h := newHarness(t)

	h.applyDemo() // event 1 (event 0 does not exist; the admin token was created first)
	events, comments := openStream(t, h, "?since=0", "")
	first := next(t, events)
	second := next(t, events)
	if first.typ != api.EvTokenCreated || second.typ != api.EvProjectApplied || second.id != "2" ||
		second.ev.Seq != 2 || second.ev.Project != "demo" || second.ev.Actor != "admin" {
		t.Fatalf("backlog: %+v %+v", first, second)
	}

	h.token("live", "submit")
	if e := next(t, events); e.typ != api.EvTokenCreated || e.id != "3" || e.ev.Data["name"] != "live" {
		t.Fatalf("live event: %+v", e)
	}
	select {
	case c := <-comments:
		if c != ": ping" {
			t.Fatalf("comment %q", c)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no heartbeat")
	}

	resumed, _ := openStream(t, h, "?types=token.created", "1")
	if e := next(t, resumed); e.id != "3" {
		t.Fatalf("Last-Event-ID resume with type filter: %+v", e)
	}
}
