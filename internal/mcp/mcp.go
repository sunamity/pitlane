// Package mcp serves Pitlane's operations as MCP tools over stdio (JSON-RPC 2.0, one message per
// line). The tool list is generated from api.Ops, plus composite tools agents need (jobs_run, logs_tail).
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/client"
)

// ProtocolVersion is the MCP revision this server implements.
const ProtocolVersion = "2025-06-18"

var supportedVersions = []string{ProtocolVersion, "2025-03-26", "2024-11-05"}

const instructions = `Pitlane runs test jobs (a commit + a scope or command) in fresh containers on remote machines.
Typical flow: jobs_run (snapshots a local git work tree, uploads it, submits and waits) or jobs_submit with a commit
already uploaded, then jobs_wait / logs_tail. Errors carry a stable code and a next step. Job results are not
tool errors: read job.state and job.exit_code.`

// Server is an MCP server. Client is called per tool call, so a missing config only fails the calls.
type Server struct {
	Version string
	Client  func() (*client.Client, error)
	Log     io.Writer // diagnostics (stderr); stdout carries the protocol only

	mu       sync.Mutex // guards writes and inflight
	out      io.Writer
	inflight map[string]context.CancelFunc
}

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

func (s *Server) logf(format string, a ...any) {
	if s.Log != nil {
		fmt.Fprintf(s.Log, "pitlane mcp: "+format+"\n", a...)
	}
}

func (s *Server) send(r response) {
	r.JSONRPC = "2.0"
	b, err := json.Marshal(r)
	if err != nil {
		b, _ = json.Marshal(response{JSONRPC: "2.0", ID: r.ID, Error: &rpcError{-32603, err.Error()}})
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.out.Write(append(b, '\n'))
}

// Serve reads requests from in until EOF or ctx ends, answering on out. Tool calls run concurrently.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	s.out = out
	s.inflight = map[string]context.CancelFunc{}
	var wg sync.WaitGroup
	defer wg.Wait()
	lines := make(chan []byte)
	errc := make(chan error, 1)
	go func() {
		br := bufio.NewReaderSize(in, 1<<16)
		for {
			line, err := br.ReadBytes('\n')
			if len(bytes.TrimSpace(line)) > 0 {
				select {
				case lines <- line:
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				if err == io.EOF {
					err = nil
				}
				errc <- err
				return
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-errc:
			s.mu.Lock() // the client is gone: stop in-flight calls (jobs keep running on the server)
			for _, c := range s.inflight {
				c()
			}
			s.mu.Unlock()
			return err
		case line := <-lines:
			var req request
			if err := json.Unmarshal(line, &req); err != nil {
				s.send(response{ID: json.RawMessage("null"), Error: &rpcError{-32700, "parse error: " + err.Error()}})
				continue
			}
			if len(req.ID) == 0 || string(req.ID) == "null" { // notification: never answered
				s.notification(req)
				continue
			}
			if req.Method == "tools/call" {
				cctx, cancel := context.WithCancel(ctx)
				s.mu.Lock()
				s.inflight[string(req.ID)] = cancel
				s.mu.Unlock()
				wg.Add(1)
				go func() {
					defer wg.Done()
					defer func() {
						s.mu.Lock()
						delete(s.inflight, string(req.ID))
						s.mu.Unlock()
						cancel()
					}()
					s.handle(cctx, req)
				}()
				continue
			}
			s.handle(ctx, req)
		}
	}
}

func (s *Server) notification(req request) {
	if req.Method == "notifications/cancelled" {
		var p struct {
			RequestID json.RawMessage `json:"requestId"`
		}
		if json.Unmarshal(req.Params, &p) == nil {
			s.mu.Lock()
			if c := s.inflight[string(p.RequestID)]; c != nil {
				c()
			}
			s.mu.Unlock()
		}
	}
	// notifications/initialized and others need no action
}

func (s *Server) handle(ctx context.Context, req request) {
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		v := ProtocolVersion
		for _, sv := range supportedVersions {
			if p.ProtocolVersion == sv {
				v = sv
			}
		}
		s.send(response{ID: req.ID, Result: map[string]any{
			"protocolVersion": v,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": "pitlane", "version": s.Version},
			"instructions":    instructions,
		}})
	case "ping":
		s.send(response{ID: req.ID, Result: map[string]any{}})
	case "tools/list":
		s.send(response{ID: req.ID, Result: map[string]any{"tools": Tools()}})
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil || p.Name == "" {
			s.send(response{ID: req.ID, Error: &rpcError{-32602, "invalid params: want name and arguments"}})
			return
		}
		if _, ok := toolByName(p.Name); !ok {
			s.send(response{ID: req.ID, Error: &rpcError{-32602, "unknown tool " + p.Name}})
			return
		}
		s.send(response{ID: req.ID, Result: s.call(ctx, p.Name, p.Arguments)})
	default:
		s.send(response{ID: req.ID, Error: &rpcError{-32601, "method not found: " + req.Method}})
	}
}

// toolResult is a tools/call result: JSON text, or an api.Error JSON with isError.
func toolResult(v any, err error) map[string]any {
	if err != nil {
		e := api.AsError(err)
		b, _ := json.Marshal(e)
		return map[string]any{"content": []map[string]any{{"type": "text", "text": string(b)}}, "isError": true}
	}
	b, merr := json.Marshal(v)
	if merr != nil {
		return toolResult(nil, merr)
	}
	return map[string]any{"content": []map[string]any{{"type": "text", "text": string(b)}}, "isError": false}
}

func (s *Server) call(ctx context.Context, name string, raw json.RawMessage) map[string]any {
	args := map[string]any{}
	if len(bytes.TrimSpace(raw)) > 0 && string(bytes.TrimSpace(raw)) != "null" {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&args); err != nil {
			return toolResult(nil, api.E(api.CodeBadRequest, "tools/list", "arguments must be a JSON object: %v", err))
		}
	}
	c, err := s.Client()
	if err != nil {
		if strings.Contains(err.Error(), "no server configured") {
			return toolResult(nil, &api.Error{Code: "no_server", Message: err.Error(), Next: "pitlane login --server URL --token T"})
		}
		return toolResult(nil, err)
	}
	t, _ := toolByName(name)
	v, err := t.call(ctx, c, args)
	return toolResult(v, err)
}
