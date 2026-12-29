package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/proxyauth"
	"github.com/sunamity/pitlane/internal/store"
)

// Pairing codes: 10 characters of Crockford's base32 (50 bits), shown as two groups of five. A
// person reads one off a QR code or types it, so it has no letters that look alike; the public
// listener's limit on anonymous calls keeps guessing out of reach in its 10 minutes.
const (
	pairAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	pairLen      = 10
)

func newPairCode() string {
	b := make([]byte, pairLen)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	var sb strings.Builder
	for i, v := range b {
		if i == pairLen/2 {
			sb.WriteByte('-')
		}
		sb.WriteByte(pairAlphabet[v&31])
	}
	return sb.String()
}

// normPairCode is a typed code as it was issued: upper case, no dashes or spaces, and the
// letters people mistake for digits read as those digits ("" when it cannot be a code).
func normPairCode(code string) string {
	var sb strings.Builder
	for _, r := range strings.ToUpper(code) {
		switch r {
		case '-', ' ':
			continue
		case 'O':
			r = '0'
		case 'I', 'L':
			r = '1'
		}
		if !strings.ContainsRune(pairAlphabet, r) {
			return ""
		}
		sb.WriteRune(r)
	}
	if sb.Len() != pairLen {
		return ""
	}
	return sb.String()
}

func pairCodeHash(norm string) string { return hashSecret("pitlane-pair\x00" + norm) }

// deviceScopes is what a device paired by p may hold: p's own highest person scope, at most
// operate (a phone never holds admin).
func deviceScopes(p store.Principal) []string {
	best := -1
	for _, sc := range p.Scopes {
		best = max(best, api.ScopeRank(sc))
	}
	best = min(best, api.ScopeRank(api.ScopeOperate))
	if best < 0 {
		return nil
	}
	return []string{api.PersonScopes[best]}
}

// devicePrincipal is a device token's caller with the scope it may use now: its own, at most
// what its person holds today (their token's scopes; for a person the proxy signs in, what
// serve.yaml auth gives their email). A device whose person has no access any more is refused,
// so revoking a person, lowering their scope or taking them out of serve.yaml reaches their
// phones too.
func (s *Server) devicePrincipal(ctx context.Context, p store.Principal) (store.Principal, error) {
	gone := api.E(api.CodeUnauthorized, "pair the device again", "device token %s: its person has no access any more", p.Name)
	d, err := s.store.DeviceByToken(ctx, p.Org, p.Name)
	if api.IsCode(err, api.CodeNotFound) {
		return p, gone
	}
	if err != nil {
		return p, err
	}
	person, err := s.personScopes(ctx, p.Org, d.Person)
	if err != nil {
		return p, err
	}
	allowed := deviceScopes(store.Principal{Scopes: person})
	if allowed == nil {
		return p, gone
	}
	p.Scopes = lowerScopes(deviceScopes(p), allowed)
	return p, nil
}

// personScopes is what a person holds now: their token's scopes, or for an email (a person the
// proxy signs in) what serve.yaml auth gives the email itself (a group mapping needs the
// proxy's assertion, which a device's call does not carry); nil for none.
func (s *Server) personScopes(ctx context.Context, org, person string) ([]string, error) {
	if strings.Contains(person, "@") {
		if login := s.opts.Login; login != nil {
			if sc := login.Scope(proxyauth.Identity{Email: person}); sc != "" {
				return []string{sc}, nil
			}
		}
		return nil, nil
	}
	toks, err := s.store.ListTokens(ctx, org)
	if err != nil {
		return nil, err
	}
	for _, t := range toks {
		if t.Name == person {
			return t.Scopes, nil
		}
	}
	return nil, nil
}

// lowerScopes is the lower of two one-scope lists (nil when either is).
func lowerScopes(a, b []string) []string {
	if a == nil || b == nil {
		return nil
	}
	if api.ScopeRank(a[0]) < api.ScopeRank(b[0]) {
		return a
	}
	return b
}

// deviceServer is the address a paired phone talks to: the public TLS address invites carry
// when there is one (the web UI may sit behind a proxy login a phone app cannot pass), else
// the one this request came in on.
func (s *Server) deviceServer(c *call) (string, error) {
	if u := s.opts.PublicURL; s.direct(u) {
		return strings.TrimSuffix(u, "/"), nil
	}
	if onUI(c.r) { // the tunnel serves no devices.pair, and its proxy login is no place for an app
		return "", api.E(api.CodeConflict, "set up the public TLS listener (serve.yaml tls and public_url)",
			"phones pair over the public TLS listener, which this server does not have")
	}
	return strings.TrimSuffix(s.publicURL(c.r), "/"), nil
}

func (s *Server) devicesPairStart(c *call) (any, error) {
	server, err := s.deviceServer(c)
	if err != nil {
		return nil, err
	}
	// What the device will be held to on every call (devicePrincipal): for a person the proxy
	// signs in, the scope serve.yaml gives the email itself, not one a group gives.
	held, err := s.personScopes(c.r.Context(), c.org(), c.p.Name)
	if err != nil {
		return nil, err
	}
	scopes := lowerScopes(deviceScopes(c.p), deviceScopes(store.Principal{Scopes: held}))
	if scopes == nil {
		return nil, api.E(api.CodeForbidden, "ask an admin to map your email itself (not only a group) in serve.yaml auth",
			"%s holds no scope a device could keep: a paired device holds what the email itself is given", c.p.Name)
	}
	code, now := newPairCode(), s.now()
	p := store.DevicePairing{CodeHash: pairCodeHash(normPairCode(code)), Person: c.p.Name, Scopes: scopes,
		CreatedAt: now, ExpiresAt: now.Add(api.DevicePairTTL)}
	if err := s.store.StartDevicePairing(c.r.Context(), c.org(), p); err != nil {
		return nil, err
	}
	q := url.Values{"server": {server}, "code": {code}}
	pin := s.pinFor(server)
	if pin != "" {
		q.Set("pin", pin)
	}
	return api.DevicePairing{Code: code, Server: server, Pin: pin, Link: "pitlane://pair?" + q.Encode(), Scopes: scopes,
		ExpiresAt: p.ExpiresAt.UTC()}, nil
}

func (s *Server) devicesPair(c *call) (any, error) {
	var req api.DevicePairRequest
	if err := decode(c, &req, 4<<10); err != nil {
		return nil, err
	}
	norm := normPairCode(req.Code)
	if norm == "" {
		return nil, api.E(api.CodeBadRequest, "type the code as the web UI shows it, e.g. 7KQ2M-X9RTA", "malformed pairing code")
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || utf8.RuneCountInString(name) > 64 || strings.ContainsFunc(name, func(r rune) bool { return r < ' ' }) {
		return nil, api.E(api.CodeBadRequest, "", "a device name of 1 to 64 printable characters is required")
	}
	platform := strings.ToLower(strings.TrimSpace(req.Platform))
	if !store.ValidName(platform) {
		return nil, api.E(api.CodeBadRequest, "", "platform %q: want e.g. ios", req.Platform)
	}
	secret := newSecret("plt_")
	d := api.Device{ID: newDeviceID(), Name: name, Platform: platform, Notify: api.DefaultDeviceNotify}
	d, err := s.store.PairDevice(c.r.Context(), c.org(), pairCodeHash(norm), d, hashSecret(secret))
	if err != nil {
		return nil, err
	}
	return api.DevicePaired{Token: secret, Device: d}, nil
}

func newDeviceID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return "d" + hex.EncodeToString(b)
}

// devicesList shows a device itself, an admin every device, anyone else the devices they paired.
func (s *Server) devicesList(c *call) (any, error) {
	all, err := s.store.Devices(c.r.Context(), c.org())
	if err != nil {
		return nil, err
	}
	out := []api.Device{}
	for _, d := range all {
		if s.mayManageDevice(c, d) {
			out = append(out, d)
		}
	}
	return out, nil
}

// mayManageDevice: the device itself, its person, or an admin.
func (s *Server) mayManageDevice(c *call, d api.Device) bool {
	if api.IsDeviceToken(c.p.Name) {
		return c.p.Name == d.TokenName
	}
	return strings.EqualFold(c.p.Name, d.Person) || s.adminHere(c)
}

// adminHere: an admin caller where admin operations are served to them (not on the public
// listener from outside tls.admin_from).
func (s *Server) adminHere(c *call) bool {
	return api.ScopeAllows(c.p.Scopes, api.ScopeAdmin) && (!onPublic(c.r) || s.publicAdmin(c.r, api.Op{Scope: api.ScopeAdmin}) == nil)
}

func (s *Server) devicesUpdate(c *call) (any, error) {
	if !api.IsDeviceToken(c.p.Name) || c.auth != "bearer" {
		return nil, api.E(api.CodeForbidden, "devices.pair", "only a paired device updates itself, with its own token")
	}
	var req api.DeviceUpdate
	if err := decode(c, &req, 16<<10); err != nil {
		return nil, err
	}
	d, err := s.store.DeviceByToken(c.r.Context(), c.org(), c.p.Name)
	if err != nil {
		return nil, err
	}
	ch := store.DeviceChange{Seen: s.now(), Notify: req.Notify}
	if req.PushToken != nil {
		tok := strings.ToLower(strings.TrimSpace(*req.PushToken))
		if tok != "" {
			if _, err := hex.DecodeString(tok); err != nil || len(tok) < 16 || len(tok) > 400 {
				return nil, api.E(api.CodeBadRequest, "", "push_token: want the APNs device token in hex")
			}
		}
		ch.PushToken, ch.PushEnv = &tok, api.PushProduction
		if req.PushEnv != nil && *req.PushEnv != "" {
			if *req.PushEnv != api.PushSandbox && *req.PushEnv != api.PushProduction {
				return nil, api.E(api.CodeBadRequest, "", "push_env %q: want %s or %s", *req.PushEnv, api.PushSandbox, api.PushProduction)
			}
			ch.PushEnv = *req.PushEnv
		}
	}
	return s.store.UpdateDevice(c.r.Context(), c.org(), d.ID, ch)
}

func (s *Server) devicesRevoke(c *call) (any, error) {
	id := c.r.PathValue("id")
	all, err := s.store.Devices(c.r.Context(), c.org())
	if err != nil {
		return nil, err
	}
	for _, d := range all {
		if d.ID == id && s.mayManageDevice(c, d) {
			return nil, s.store.RevokeDevice(c.r.Context(), c.org(), id, c.p.Name)
		}
	}
	return nil, api.E(api.CodeNotFound, "devices.list", "no device %s of yours", id)
}
