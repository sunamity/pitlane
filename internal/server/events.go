package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

// sseHeartbeat keeps idle event streams (and the proxies in between) alive.
var sseHeartbeat = 15 * time.Second

const ssePage = 500

// eventsWatch streams events as server-sent events from `since` (or Last-Event-ID).
func (s *Server) eventsWatch(c *call) (any, error) {
	since, err := queryInt(c, "since", 0)
	if err != nil {
		return nil, err
	}
	if id := c.r.Header.Get("Last-Event-ID"); id != "" {
		if since, err = strconv.ParseInt(id, 10, 64); err != nil {
			return nil, api.E(api.CodeBadRequest, "", "Last-Event-ID %q is not an event sequence", id)
		}
	}
	types := list(c, "types")
	flusher, ok := c.w.(http.Flusher)
	if !ok {
		return nil, api.E(api.CodeInternal, "", "streaming is not supported by this connection")
	}
	ctx := c.r.Context()

	h := c.w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	c.w.WriteHeader(http.StatusOK)
	flusher.Flush()

	heartbeat := time.NewTicker(sseHeartbeat)
	defer heartbeat.Stop()
	for {
		changed := s.store.Changes()
		evs, err := s.store.Events(ctx, c.org(), store.EventQuery{Since: since, Types: types, Job: c.r.URL.Query().Get("job"), Limit: ssePage})
		if err != nil {
			return written, nil // the stream is open; the client reconnects with Last-Event-ID
		}
		for _, ev := range evs {
			data, _ := json.Marshal(api.RedactEvent(ev, c.p.Scopes))
			if _, err := fmt.Fprintf(c.w, "id: %d\nevent: %s\ndata: %s\n\n", ev.Seq, ev.Type, data); err != nil {
				return written, nil
			}
			since = ev.Seq
		}
		if len(evs) > 0 {
			flusher.Flush()
		}
		if len(evs) == ssePage {
			continue
		}
		select {
		case <-changed:
		case <-heartbeat.C:
			if _, err := fmt.Fprint(c.w, ": ping\n\n"); err != nil {
				return written, nil
			}
			flusher.Flush()
		case <-ctx.Done():
			return written, nil
		}
	}
}
