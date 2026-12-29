package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/proxyauth"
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
	who // the caller (zero for public operations)
	w   http.ResponseWriter
	r   *http.Request
	op  api.Op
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
// people use. Nothing a request without a login can reach is served except logging in and the
// join page (join.*: the page, its installers and a Tailscale key for an unused join code, all
// not_found without join_url): no /install.sh, downloads, schema or machine join, and no machine
// operations.
func (s *Server) UIHandler() http.Handler {
	h := s.handler(func(op api.Op) bool {
		return op.Scope != api.ScopeMachine && (op.Scope != api.ScopeNone || op.Login || op.Join)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), uiListenerKey{}, true)))
	})
}

type uiListenerKey struct{}

// onUI reports whether the request came in on ui_listen (UIHandler), the listener a tunnel
// points at. Only the handler sets it; no header or host name can.
func onUI(r *http.Request) bool {
	ui, _ := r.Context().Value(uiListenerKey{}).(bool)
	return ui
}

func (s *Server) handler(serve func(api.Op) bool) http.Handler {
	handlers := s.handlerMap
	mux := http.NewServeMux()
	for _, op := range api.Ops {
		h, ok := handlers[op.Name]
		if !ok {
			panic("server: no handler for operation " + op.Name)
		}
		switch {
		case serve(op):
			mux.Handle(op.Method+" "+op.Path, s.endpoint(op, h))
		case !strings.HasPrefix(op.Path, "/v1/"):
			mux.Handle(op.Method+" "+op.Path, http.NotFoundHandler()) // not served here, and not a UI route
		}
	}
	mux.HandleFunc("/v1/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, api.E(api.CodeNotFound, "GET /v1/schema", "no operation %s %s", r.Method, r.URL.Path))
	})
	mux.Handle("/dl/", http.NotFoundHandler()) // a downloads path that names no file is not a UI route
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
		c := &call{w: w, r: r, op: op, who: who{p: store.Principal{Org: api.DefaultOrg}}}
		public := onPublic(r)
		if public {
			if err := s.publicGuard(r, op); err != nil {
				writeError(w, err)
				return
			}
		}
		if op.Scope != api.ScopeNone {
			wh, err := s.authenticate(w, r, op)
			if err != nil {
				// A token that authenticates is always served: many machines may share one
				// address (NAT). Refused tokens spend the address's tries; without tries left
				// the answer is busy, which slows guessing.
				if public && api.IsCode(err, api.CodeUnauthorized) && r.Header.Get("Authorization") != "" && !s.publicAuthFailed(r) {
					err = api.E(api.CodeBusy, "check the token, then retry in a minute", "too many refused tokens from %s", sourceAddr(r))
				}
				writeError(w, err)
				return
			}
			if public {
				if err := s.publicAdmin(r, op); err != nil {
					writeError(w, err)
					return
				}
			}
			c.who = wh
		}
		if op.People {
			if err := s.personCaller(r, c.who); err != nil {
				writeError(w, err)
				return
			}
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
		hash := hashSecret(strings.TrimSpace(secret))
		p, err := s.store.Authenticate(r.Context(), api.DefaultOrg, hash)
		if err != nil {
			return who{}, err
		}
		if api.IsDeviceToken(p.Name) {
			if p, err = s.devicePrincipal(r.Context(), p); err != nil {
				return who{}, err
			}
		}
		return who{p: p, auth: "bearer", hash: hash}, authorize(p, op)
	}
	wh, err := s.browserCaller(w, r)
	if err != nil {
		return who{}, err
	}
	if !safeMethod(r.Method) {
		if err := s.checkCookieWrite(r, wh.csrf); err != nil {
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
	hash string // the bearer token's hash, for auth "bearer"
}

// personCaller allows a people operation (api.Op.People): never a bearer token, which an agent
// may hold; where a proxy login is configured, only a person's verified identity (the proxy's
// assertion, or a session opened from one), never a session opened with a token; without one,
// any web session. Its error's next says where to go instead, which session.get passes on.
func (s *Server) personCaller(r *http.Request, c who) error {
	if api.IsDeviceToken(c.p.Name) { // a phone's token stands for its person, but is not one
		return api.E(api.CodePersonRequired, "do this in the web UI: "+strings.TrimSuffix(s.publicURL(r), "/"),
			"a paired device may not do this, only a person in the web UI")
	}
	fromAccess := c.sess != nil && c.sess.Origin == store.SessionFromAccess
	switch {
	case c.auth == "proxy", c.auth == "session" && (s.opts.Login == nil || fromAccess):
		return nil
	case c.auth == "session":
		return api.E(api.CodePersonRequired, "decide from the web UI behind "+s.opts.Login.Name()+", signed in as yourself",
			"a session opened with a token may not do this where %s logs people in: only a person's own identity may", s.opts.Login.Name())
	}
	return api.E(api.CodePersonRequired, "do this in the web UI: "+strings.TrimSuffix(s.publicURL(r), "/"),
		"only a person in the web UI may do this, never with a bearer token")
}

// browserCaller authenticates a request without a bearer token: by the session cookie or by the
// proxy's assertion. The proxy's assertion counts only on ui_listen (the tunnel's listener), or
// on the main listener too with apply_on_main. On ui_listen a valid assertion wins over a token
// session: a shared browser may still hold someone's token session, but the person the proxy
// signed in is the one at the keyboard. Elsewhere the session wins, and a session that is no
// longer valid gives way to the assertion.
func (s *Server) browserCaller(w http.ResponseWriter, r *http.Request) (who, error) {
	login := s.opts.Login
	if login != nil && !onUI(r) && !login.ApplyOnMain {
		login = nil
	}
	var (
		id       proxyauth.Identity
		asserted bool
		idErr    error
	)
	if login != nil && onUI(r) {
		if id, asserted, idErr = login.Identify(r); asserted && idErr == nil {
			return s.proxyCaller(login, id)
		}
	}
	sess, sessErr := s.cookieSession(w, r)
	if sess != nil {
		return who{p: sess.Principal, auth: "session", csrf: sess.CSRF, sess: sess}, nil
	}
	if sessErr != nil && !api.IsCode(sessErr, api.CodeUnauthorized) {
		return who{}, sessErr
	}
	if login != nil && !asserted {
		id, asserted, idErr = login.Identify(r)
	}
	if asserted {
		if idErr != nil {
			return who{}, api.E(api.CodeUnauthorized, "sign in through "+login.Name()+" again", "%s assertion rejected: %v", login.Name(), idErr)
		}
		return s.proxyCaller(login, id)
	}
	if sessErr != nil {
		return who{}, sessErr
	}
	return who{}, api.E(api.CodeUnauthorized, "send Authorization: Bearer <token>", "missing bearer token")
}

// proxyCaller is the person a proxy's verified assertion names, with the scope serve.yaml maps
// them to (403 without one).
func (s *Server) proxyCaller(login *proxyauth.Login, id proxyauth.Identity) (who, error) {
	scope := login.Scope(id)
	if scope == "" {
		return who{}, api.E(api.CodeForbidden, "ask an admin to add you to auth in serve.yaml", "%s has no access to this server", id.Email)
	}
	p := store.Principal{Org: api.DefaultOrg, Name: id.Email, Scopes: []string{scope}}
	return who{p: p, auth: "proxy", csrf: s.proxyCSRF(id.Email), via: login.Name()}, nil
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
