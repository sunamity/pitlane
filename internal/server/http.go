package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
	"github.com/sunamity/pitlane/web"
)

// securityHeaders applies to every response, API and web UI alike. The CSP allows only this
// origin's scripts; inline styles are allowed because Radix (the UI's dialog and menu library)
// sets them.
func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("X-Frame-Options", "DENY")
		hd.Set("Referrer-Policy", "same-origin")
		h.ServeHTTP(w, r)
	})
}

// call is one authenticated request to an operation.
type call struct {
	w    http.ResponseWriter
	r    *http.Request
	p    store.Principal
	op   api.Op
	auth string // "bearer", "session" or "proxy": how p was authenticated
	via  string // the proxy's name, for auth "proxy"
}

func (c *call) org() string { return c.p.Org }

// handler returns the JSON result (nil = 204) or written when it wrote the response itself.
type handler func(c *call) (any, error)

type writtenT struct{}

var written = writtenT{}

// Body size limits.
const (
	maxJSON   = 8 << 20
	maxReport = 256 << 20
	maxLog    = 32 << 20
	maxBundle = 4 << 30
)

// Handler returns the HTTP handler for every operation in api.Ops and the web UI.
func (s *Server) Handler() http.Handler {
	return s.handler(func(api.Op) bool { return true })
}

// UIHandler serves ui_listen, the address a tunnel points at: the web UI and the /v1 operations
// people use. Nothing a request without a login can reach is served except logging in: no
// installer, downloads, schema or join, and no machine operations.
func (s *Server) UIHandler() http.Handler {
	return s.handler(func(op api.Op) bool {
		return op.Scope != api.ScopeMachine && (op.Scope != api.ScopeNone || strings.HasPrefix(op.Name, "session."))
	})
}

func (s *Server) handler(serve func(api.Op) bool) http.Handler {
	handlers := s.handlerMap
	mux := http.NewServeMux()
	for _, op := range api.Ops {
		h, ok := handlers[op.Name]
		if !ok {
			panic("server: no handler for operation " + op.Name)
		}
		if serve(op) {
			mux.Handle(op.Method+" "+op.Path, s.endpoint(op, h))
		}
	}
	mux.HandleFunc("/v1/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, api.E(api.CodeNotFound, "GET /v1/schema", "no operation %s %s", r.Method, r.URL.Path))
	})
	// The installer's paths that are not served are not UI routes either.
	for _, p := range []string{"/dl/", "/install.sh", "/healthz"} {
		mux.Handle(p, http.NotFoundHandler())
	}
	mux.Handle("/", web.Handler())
	return securityHeaders(mux)
}

func (s *Server) endpoint(op api.Op, h handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v)
				}
				s.log.Error("panic", "op", op.Name, "panic", v)
				writeError(w, api.E(api.CodeInternal, "", "internal error"))
			}
		}()
		c := &call{w: w, r: r, op: op, p: store.Principal{Org: api.DefaultOrg}}
		if op.Scope != api.ScopeNone {
			wh, err := s.authenticate(w, r, op)
			if err != nil {
				writeError(w, err)
				return
			}
			c.p, c.auth, c.via = wh.p, wh.auth, wh.via
		}
		out, err := h(c)
		switch {
		case err != nil:
			if e := api.AsError(err); e.Code == api.CodeInternal && r.Context().Err() == nil {
				s.log.Error("request failed", "op", op.Name, "err", err)
			}
			writeError(w, err)
		case out == written:
		case out == nil:
			w.WriteHeader(http.StatusNoContent)
		default:
			writeJSON(w, http.StatusOK, out)
		}
	})
}

// authenticate finds the caller: a bearer token, else the web session cookie, else a signed
// assertion of the authenticating proxy (serve.yaml auth). A bearer token always wins and needs
// nothing more. A request authenticated by what the browser sends on its own (the session
// cookie, the proxy's assertion) that changes state must also come from this origin and carry
// the CSRF token of GET /v1/session (X-Pitlane-CSRF).
func (s *Server) authenticate(w http.ResponseWriter, r *http.Request, op api.Op) (who, error) {
	if auth := r.Header.Get("Authorization"); auth != "" {
		secret, ok := strings.CutPrefix(auth, "Bearer ")
		if !ok || strings.TrimSpace(secret) == "" {
			return who{}, api.E(api.CodeUnauthorized, "send Authorization: Bearer <token>", "malformed Authorization header")
		}
		p, err := s.store.Authenticate(r.Context(), api.DefaultOrg, hashSecret(strings.TrimSpace(secret)))
		if err != nil {
			return who{}, err
		}
		return who{p: p, auth: "bearer"}, authorize(p, op)
	}
	wh, err := s.browserCaller(w, r)
	if err != nil {
		return who{}, err
	}
	if !safeMethod(r.Method) {
		if err := s.checkCookieWrite(r, wh.csrf, true); err != nil {
			return who{}, err
		}
	}
	return wh, authorize(wh.p, op)
}

// who is an authenticated caller.
type who struct {
	p    store.Principal
	auth string // "bearer", "session" or "proxy"
	csrf string // for session and proxy callers
	sess *Session
	via  string // the proxy's name, for auth "proxy"
}

// browserCaller authenticates a request without a bearer token: by the session cookie, else by
// the proxy's assertion. A session that is no longer valid gives way to the proxy's assertion.
func (s *Server) browserCaller(w http.ResponseWriter, r *http.Request) (who, error) {
	sess, hasCookie, sessErr := s.cookieSession(w, r)
	if hasCookie && sessErr == nil {
		return who{p: sess.Principal, auth: "session", csrf: sess.CSRF, sess: &sess}, nil
	}
	if sessErr != nil && !api.IsCode(sessErr, api.CodeUnauthorized) {
		return who{}, sessErr
	}
	if s.opts.Login != nil {
		id, ok, err := s.opts.Login.Identify(r)
		if err != nil {
			return who{}, api.E(api.CodeUnauthorized, "sign in through "+s.opts.Login.Name()+" again", "%s assertion rejected: %v", s.opts.Login.Name(), err)
		}
		if ok {
			scope := s.opts.Login.Scope(id)
			if scope == "" {
				return who{}, api.E(api.CodeForbidden, "ask an admin to add you to auth in serve.yaml", "%s has no access to this server", id.Email)
			}
			p := store.Principal{Org: api.DefaultOrg, Name: id.Email, Scopes: []string{scope}}
			return who{p: p, auth: "proxy", csrf: s.proxyCSRF(id.Email), via: s.opts.Login.Name()}, nil
		}
	}
	if sessErr != nil {
		return who{}, sessErr
	}
	return who{}, api.E(api.CodeUnauthorized, "send Authorization: Bearer <token>", "missing bearer token")
}

// authorize is the scope check of every operation.
func authorize(p store.Principal, op api.Op) error {
	if !api.ScopeAllows(p.Scopes, op.Scope) {
		return api.E(api.CodeForbidden, "use a token with "+op.Scope+" scope (tokens.create)",
			"%s needs scope %s; token %s has %s", op.Name, op.Scope, p.Name, strings.Join(p.Scopes, ","))
	}
	if op.Scope == api.ScopeMachine && p.Machine == "" {
		return api.E(api.CodeForbidden, "pitlane machine join", "%s is for machine tokens", op.Name)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
}

func writeError(w http.ResponseWriter, err error) {
	e := api.AsError(err)
	writeJSON(w, e.Status, e)
}

// decode reads a JSON body into v; an empty body leaves v at its zero value.
func decode(c *call, v any, limit int64) error {
	dec := json.NewDecoder(http.MaxBytesReader(c.w, c.r.Body, limit))
	if err := dec.Decode(v); err != nil && !errors.Is(err, io.EOF) {
		return api.E(api.CodeBadRequest, "see GET /v1/schema", "invalid JSON body: %v", err)
	}
	return nil
}

func queryInt(c *call, name string, def int64) (int64, error) {
	v := c.r.URL.Query().Get(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, api.E(api.CodeBadRequest, "", "query %s=%q is not an integer", name, v)
	}
	return n, nil
}

// waitParam reads wait_ms, capped at 60s.
func waitParam(c *call) (time.Duration, error) {
	ms, err := queryInt(c, "wait_ms", 0)
	return time.Duration(min(max(ms, 0), 60000)) * time.Millisecond, err
}

// list splits comma-separated (and repeated) query values.
func list(c *call, name string) []string {
	var out []string
	for _, v := range c.r.URL.Query()[name] {
		for _, part := range strings.Split(v, ",") {
			if part = strings.TrimSpace(part); part != "" {
				out = append(out, part)
			}
		}
	}
	return out
}

func labelsParam(c *call) (map[string]string, error) {
	out := map[string]string{}
	for _, kv := range list(c, "label") {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			return nil, api.E(api.CodeBadRequest, "", "label filter %q must be key=value", kv)
		}
		out[k] = v
	}
	return out, nil
}

func validCommit(commit string) error {
	if !store.ValidCommit(commit) {
		return api.E(api.CodeBadRequest, "pass the full commit hash (git rev-parse HEAD)", "commit %q is not a full object name", commit)
	}
	return nil
}

func emptyIfNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
