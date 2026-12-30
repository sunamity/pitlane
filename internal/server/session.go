package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/store"
)

// Web UI sessions: a random id in an HttpOnly cookie, stored as a hash, bound to the hash of the
// token it was opened with. The principal is resolved from the token on every request, so revoking
// the token (which also deletes its sessions) or changing its scopes applies at once. The cookie
// authenticates /v1 like a bearer token; state-changing requests also need the session's CSRF
// token in X-Pitlane-CSRF and must pass Go's cross-origin protection.
const (
	SessionTTL = 30 * 24 * time.Hour
	// sessionRefresh: a session is extended (sliding expiry) at most this often, so page views
	// do not write to the database every time.
	sessionRefresh = time.Hour
)

// Session is a logged-in browser: the principal behind the token it logged in with.
type Session struct {
	ID        string // the cookie value; never logged
	CSRF      string // required in X-Pitlane-CSRF on every state-changing request
	Principal store.Principal
	Origin    string // store.SessionFromToken or SessionFromAccess
	ExpiresAt time.Time
	Extended  bool // the expiry moved; the cookie is re-sent
}

func (sess Session) info() api.SessionInfo {
	return api.SessionInfo{User: sess.Principal.Name, Scopes: sess.Principal.Scopes, CSRF: sess.CSRF, ExpiresAt: sess.ExpiresAt.UTC()}
}

// Login opens a session for a token secret. Machine tokens cannot log in.
func (s *Server) Login(ctx context.Context, secret string) (Session, error) {
	tokenHash := hashSecret(secret)
	p, err := s.store.Authenticate(ctx, api.DefaultOrg, tokenHash)
	if err != nil {
		return Session{}, err
	}
	if p.Machine != "" || api.IsDeviceToken(p.Name) || !api.ScopeAllows(p.Scopes, api.ScopeRead) {
		return Session{}, api.E(api.CodeForbidden, "log in with a read, submit, operate or admin token", "token %s cannot open the web UI", p.Name)
	}
	now := s.now()
	if err := s.store.DeleteExpiredSessions(ctx, api.DefaultOrg, now); err != nil {
		return Session{}, err
	}
	id := newSecret("pls_")
	expires := now.Add(SessionTTL)
	if err := s.store.CreateSession(ctx, api.DefaultOrg, store.Session{IDHash: hashSecret(id), TokenHash: tokenHash, Origin: store.SessionFromToken,
		CreatedAt: now, ExpiresAt: expires}); err != nil {
		return Session{}, err
	}
	return Session{ID: id, CSRF: csrfToken(id), Principal: p, Origin: store.SessionFromToken, ExpiresAt: expires, Extended: true}, nil
}

// Session resolves a session id from the cookie (code unauthorized when it is unknown, expired
// or its token was revoked) and slides its expiry.
func (s *Server) Session(ctx context.Context, id string) (Session, error) {
	idHash := hashSecret(id)
	row, err := s.store.Session(ctx, api.DefaultOrg, idHash)
	if err != nil {
		return Session{}, err
	}
	now := s.now()
	if !now.Before(row.ExpiresAt) {
		_ = s.store.DeleteSession(ctx, api.DefaultOrg, idHash)
		return Session{}, api.E(api.CodeUnauthorized, "log in again", "the session expired")
	}
	p, err := s.store.Authenticate(ctx, api.DefaultOrg, row.TokenHash)
	if err != nil {
		return Session{}, err
	}
	sess := Session{ID: id, CSRF: csrfToken(id), Principal: p, Origin: row.Origin, ExpiresAt: row.ExpiresAt}
	if row.ExpiresAt.Sub(now) < SessionTTL-sessionRefresh {
		sess.ExpiresAt = now.Add(SessionTTL)
		if err := s.store.ExtendSession(ctx, api.DefaultOrg, idHash, sess.ExpiresAt); err != nil {
			return Session{}, err
		}
		sess.Extended = true
	}
	return sess, nil
}

// Logout deletes a session.
func (s *Server) Logout(ctx context.Context, id string) error {
	return s.store.DeleteSession(ctx, api.DefaultOrg, hashSecret(id))
}

// proxyCSRF is the CSRF token of a person the proxy logged in: keyed by the server's CSRF key
// (csrf.key in the data dir), so it survives the proxy reissuing its assertion and restarts.
func (s *Server) proxyCSRF(email string) string {
	m := hmac.New(sha256.New, s.csrfKey)
	m.Write([]byte("pitlane-proxy-csrf\x00" + strings.ToLower(email)))
	return hex.EncodeToString(m.Sum(nil))
}

// csrfToken derives the session's CSRF token from its id. Only the holder of the (HttpOnly)
// session cookie can learn it, through session.get.
func csrfToken(id string) string {
	sum := sha256.Sum256([]byte("pitlane-csrf\x00" + id))
	return hex.EncodeToString(sum[:])
}

// secureCookie reports whether the session cookie is Secure (and named SecureSessionCookie):
// over TLS, and always on ui_listen, because the tunnel in front of it terminates TLS. The
// tunnel's own hints (Cf-Visitor {"scheme":"https"}, X-Forwarded-Proto: https) are trusted only
// on ui_listen, where they can only confirm what is already assumed; on the main listener anyone
// on the tailnet could send them, so they are ignored there.
func secureCookie(r *http.Request) bool {
	return r.TLS != nil || onUI(r)
}

// sessionCookie reads the session id: the __Host- cookie first, else the older plain one
// (legacy: cookies set before the rename; they are reissued under the new name over https).
func sessionCookie(r *http.Request) (id string, legacy bool) {
	if c, err := r.Cookie(api.SecureSessionCookie); err == nil && c.Value != "" {
		return c.Value, false
	}
	if c, err := r.Cookie(api.SessionCookie); err == nil && c.Value != "" {
		return c.Value, true
	}
	return "", false
}

func (s *Server) setSessionCookie(w http.ResponseWriter, r *http.Request, sess Session) {
	c := &http.Cookie{Name: api.SessionCookie, Value: sess.ID, Path: "/", Expires: sess.ExpiresAt,
		MaxAge: int(sess.ExpiresAt.Sub(s.now()).Seconds()), HttpOnly: true, SameSite: http.SameSiteStrictMode}
	if secureCookie(r) {
		c.Name, c.Secure = api.SecureSessionCookie, true
		if _, err := r.Cookie(api.SessionCookie); err == nil {
			http.SetCookie(w, expiredCookie(api.SessionCookie, false))
		}
	}
	http.SetCookie(w, c)
}

// clearSessionCookie ends the session cookie under both names.
func clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, expiredCookie(api.SessionCookie, secureCookie(r)))
	http.SetCookie(w, expiredCookie(api.SecureSessionCookie, true)) // a __Host- cookie must be Secure, even to clear it
}

func expiredCookie(name string, secure bool) *http.Cookie {
	return &http.Cookie{Name: name, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: secure, SameSite: http.SameSiteStrictMode}
}

// cookieSession returns the request's web session (nil without a session cookie), re-sending
// the cookie when its expiry slid or it still has its old name over https, and clearing it when
// it is no longer valid.
func (s *Server) cookieSession(w http.ResponseWriter, r *http.Request) (*Session, error) {
	id, legacy := sessionCookie(r)
	if id == "" {
		return nil, nil
	}
	sess, err := s.Session(r.Context(), id)
	if err != nil {
		if api.IsCode(err, api.CodeUnauthorized) {
			clearSessionCookie(w, r)
			return nil, api.E(api.CodeUnauthorized, "log in again (POST /v1/session)", "the session is unknown, expired or its token was revoked")
		}
		return nil, err
	}
	if sess.Extended || legacy && secureCookie(r) {
		s.setSessionCookie(w, r, sess)
	}
	return &sess, nil
}

// safeMethod reports whether a request method never changes state.
func safeMethod(m string) bool {
	return m == http.MethodGet || m == http.MethodHead || m == http.MethodOptions
}

// checkCookieWrite guards a state-changing request authenticated by what the browser sends on
// its own: it must come from this origin (Sec-Fetch-Site / Origin) and carry the CSRF token.
func (s *Server) checkCookieWrite(r *http.Request, csrf string) error {
	if err := s.sameOrigin(r); err != nil {
		return err
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get(api.HeaderCSRF)), []byte(csrf)) != 1 {
		return api.E(api.CodeForbidden, "send the csrf value of GET /v1/session as "+api.HeaderCSRF, "missing or invalid %s header", api.HeaderCSRF)
	}
	return nil
}

// sameOrigin refuses a cross-origin state-changing request (Sec-Fetch-Site / Origin).
func (s *Server) sameOrigin(r *http.Request) error {
	if s.cop.Check(r) != nil {
		return api.E(api.CodeForbidden, "send the request from the web UI's own origin", "cross-origin request refused")
	}
	return nil
}

// ---- session operations ----

func (s *Server) sessionMe(c *call) (any, error) {
	me := api.Me{Name: c.p.Name, Scopes: c.p.Scopes, Kind: "token", Auth: c.auth, Via: c.via}
	if c.auth == "proxy" {
		me.Kind = "person"
	}
	if c.p.Machine != "" {
		me.Kind, me.Machine = "machine", c.p.Machine
	}
	if me.Scopes == nil {
		me.Scopes = []string{}
	}
	return me, nil
}

func (s *Server) sessionGet(c *call) (any, error) {
	c.w.Header().Set("Cache-Control", "no-store")
	wh, err := s.browserCaller(c.w, c.r)
	if err != nil {
		if api.IsCode(err, api.CodeUnauthorized) {
			return nil, api.E(api.CodeUnauthorized, "log in: POST /v1/session with a token", "not logged in")
		}
		return nil, err
	}
	var info api.SessionInfo
	if wh.sess != nil {
		info = wh.sess.info()
	} else {
		info = api.SessionInfo{User: wh.p.Name, Scopes: wh.p.Scopes, CSRF: wh.csrf, Via: wh.via, LogoutURL: s.opts.Login.LogoutURL()}
	}
	// Whether this login may decide approvals, and else where to go.
	if err := s.personCaller(c.r, wh); err != nil {
		info.DecideHint = api.AsError(err).Next
	} else {
		info.People = true
	}
	return info, nil
}

func (s *Server) sessionCreate(c *call) (any, error) {
	c.w.Header().Set("Cache-Control", "no-store")
	if err := s.sameOrigin(c.r); err != nil {
		return nil, err
	}
	var req api.LoginRequest
	if err := decode(c, &req, maxJSON); err != nil {
		return nil, err
	}
	token := strings.TrimSpace(req.Token)
	if token == "" {
		return nil, api.E(api.CodeBadRequest, "paste a token (pitlane tokens create, or the admin token)", "token is required")
	}
	sess, err := s.Login(c.r.Context(), token)
	if err != nil {
		if api.IsCode(err, api.CodeUnauthorized) {
			return nil, api.E(api.CodeUnauthorized, "check the token; revoked tokens cannot log in", "that token is unknown or was revoked")
		}
		return nil, err
	}
	s.setSessionCookie(c.w, c.r, sess)
	return sess.info(), nil
}

func (s *Server) sessionDelete(c *call) (any, error) {
	c.w.Header().Set("Cache-Control", "no-store")
	// Where the proxy's login names the caller (on ui_listen it wins over a token session), that
	// login ends at the proxy (logout_url). A token session this browser also holds belongs to
	// someone else and is left alone.
	if wh, err := s.browserCaller(c.w, c.r); err == nil && wh.auth == "proxy" {
		return nil, nil
	}
	sess, err := s.cookieSession(c.w, c.r)
	if err != nil || sess == nil {
		clearSessionCookie(c.w, c.r)
		return nil, nil // nothing to end
	}
	if err := s.checkCookieWrite(c.r, sess.CSRF); err != nil {
		return nil, err
	}
	if err := s.Logout(c.r.Context(), sess.ID); err != nil {
		return nil, err
	}
	clearSessionCookie(c.w, c.r)
	return nil, nil
}
