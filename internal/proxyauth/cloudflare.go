package proxyauth

import (
	"cmp"
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

// Where Cloudflare Access puts its assertion: a header on every request it forwards, and a cookie
// in the browser.
const (
	CloudflareHeader = "Cf-Access-Jwt-Assertion"
	CloudflareCookie = "CF_Authorization"
)

// CloudflareAccessConfig is serve.yaml auth.cloudflare_access.
type CloudflareAccessConfig struct {
	TeamDomain string `yaml:"team_domain"` // <team>.cloudflareaccess.com
	Audience   string `yaml:"audience"`    // the Access application's AUD tag
	// CertsURL is where the signing keys are; default https://<team_domain>/cdn-cgi/access/certs.
	// Only for tests and unusual setups: the issuer is always https://<team_domain>.
	CertsURL string `yaml:"certs_url"`
	// ApplyOnMain honours Access assertions on the main listener too, for a proxy in front of
	// it; by default only ui_listen (where the tunnel points) logs people in through Access.
	ApplyOnMain bool `yaml:"apply_on_main"`
	ScopeMap    `yaml:",inline"`
}

// Validate checks the configuration.
func (c CloudflareAccessConfig) Validate() error {
	if c.TeamDomain == "" || strings.ContainsAny(c.TeamDomain, "/:@ ") {
		return fmt.Errorf("auth.cloudflare_access.team_domain %q: want a host name such as example.cloudflareaccess.com", c.TeamDomain)
	}
	if c.Audience == "" {
		return errors.New("auth.cloudflare_access.audience is required: the Access application's AUD tag")
	}
	if c.CertsURL != "" {
		if u, err := url.Parse(c.CertsURL); err != nil || u.Host == "" || !(u.Scheme == "https" || u.Scheme == "http" && loopbackHost(u.Hostname())) {
			return fmt.Errorf("auth.cloudflare_access.certs_url %q: want an https URL (http only on a loopback address, for tests)", c.CertsURL)
		}
	}
	if err := c.ScopeMap.Validate(); err != nil {
		return fmt.Errorf("auth.cloudflare_access: %w", err)
	}
	return nil
}

// loopbackHost reports whether host is localhost or a loopback IP.
func loopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// How the signing keys are cached. They are refreshed in the background when older than
// keysMaxAge, and fetched when an assertion names an unknown key id. Fetches run outside the lock,
// one at a time (every request that needs one waits on the same fetch), and start at most once per
// keysMinRefresh, the first one included, so made-up key ids cannot make the server hammer the
// certs endpoint. A request whose key is cached never waits for a fetch; one with an unknown kid
// while no fetch may start is refused at once. A failed refresh keeps the keys there are, but keys
// without a successful refresh for keysMaxTrust are no longer trusted: every assertion is refused
// until a fetch succeeds.
const (
	keysMaxAge     = time.Hour
	keysMinRefresh = 10 * time.Second
	keysMaxTrust   = 24 * time.Hour
	// clockLeeway allows for clock skew between Cloudflare and this server in exp and nbf.
	clockLeeway = 30 * time.Second
)

// CloudflareAccess verifies Cloudflare Access assertions: RS256 JWTs signed by the team's keys,
// for this application's audience, issued by the team domain, and within their validity.
type CloudflareAccess struct {
	issuer   string
	audience string
	certsURL string
	client   *http.Client
	now      func() time.Time
	log      *slog.Logger

	mu        sync.Mutex
	keys      map[string]*rsa.PublicKey // by kid
	fetchedAt time.Time                 // when the keys were fetched (the last successful fetch began)
	triedAt   time.Time                 // when the last fetch began, successful or not
	fetching  chan struct{}             // closed when the running fetch ends; nil when none runs
	fetchErr  error                     // the last fetch's error
	untrusted bool                      // a fetch past keysMaxTrust failed (logged once until one succeeds)
}

// NewCloudflareAccess returns a verifier. The keys are fetched on first use. now is the clock
// (nil: time.Now).
func NewCloudflareAccess(c CloudflareAccessConfig, now func() time.Time) *CloudflareAccess {
	if now == nil {
		now = time.Now
	}
	return &CloudflareAccess{
		issuer:   "https://" + c.TeamDomain,
		audience: c.Audience,
		certsURL: cmp.Or(c.CertsURL, "https://"+c.TeamDomain+"/cdn-cgi/access/certs"),
		client:   &http.Client{Timeout: 10 * time.Second},
		now:      now,
		log:      slog.Default(),
	}
}

// Login is the configured login: the verifier with the scope map.
func (c CloudflareAccessConfig) Login(now func() time.Time) *Login {
	return &Login{Provider: NewCloudflareAccess(c, now), ScopeMap: c.ScopeMap, ApplyOnMain: c.ApplyOnMain}
}

func (*CloudflareAccess) Name() string { return "Cloudflare Access" }

// LogoutURL is Access's own logout path on the application's host.
func (*CloudflareAccess) LogoutURL() string { return "/cdn-cgi/access/logout" }

// Identify verifies the request's assertion (the header, else the cookie).
func (a *CloudflareAccess) Identify(r *http.Request) (Identity, bool, error) {
	tok := r.Header.Get(CloudflareHeader)
	if tok == "" {
		if c, err := r.Cookie(CloudflareCookie); err == nil {
			tok = c.Value
		}
	}
	if tok == "" {
		return Identity{}, false, nil
	}
	id, err := a.verify(r.Context(), tok)
	return id, true, err
}

type jwtHeader struct {
	Alg string `json:"alg"`
	Kid string `json:"kid"`
}

type accessClaims struct {
	Aud   audience `json:"aud"`
	Iss   string   `json:"iss"`
	Exp   *float64 `json:"exp"`
	Nbf   *float64 `json:"nbf"`
	Email string   `json:"email"`
	// Access puts no groups in its assertion by default. When the identity provider's groups are
	// configured as a custom OIDC claim or SAML attribute, they come in the custom claim, best
	// effort: Access trims custom claims past about 1 KB, so a person in many groups may get none.
	// Both are decoded tolerantly: anything but a string or a list of strings is ignored.
	Groups looseStrings `json:"groups"`
	Custom customClaim  `json:"custom"`
}

// customClaim is Access's custom claim; only its groups are read, and nothing in it can fail
// the decoding.
type customClaim struct{ Groups looseStrings }

func (c *customClaim) UnmarshalJSON(b []byte) error {
	var m map[string]json.RawMessage
	if json.Unmarshal(b, &m) == nil && m["groups"] != nil {
		return c.Groups.UnmarshalJSON(m["groups"])
	}
	return nil
}

// looseStrings is a string or a list of strings; any other JSON value (or element) is dropped.
type looseStrings []string

func (l *looseStrings) UnmarshalJSON(b []byte) error {
	var one string
	if json.Unmarshal(b, &one) == nil {
		if one != "" {
			*l = looseStrings{one}
		}
		return nil
	}
	var many []any
	if json.Unmarshal(b, &many) == nil {
		for _, v := range many {
			if s, ok := v.(string); ok && s != "" {
				*l = append(*l, s)
			}
		}
	}
	return nil
}

// audience is the aud claim: one string or a list.
type audience []string

func (a *audience) UnmarshalJSON(b []byte) error {
	var one string
	if json.Unmarshal(b, &one) == nil {
		*a = audience{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return errors.New("aud is neither a string nor a list of strings")
	}
	*a = many
	return nil
}

func (a *CloudflareAccess) verify(ctx context.Context, tok string) (Identity, error) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return Identity{}, errors.New("not a JWT")
	}
	var h jwtHeader
	if err := decodePart(parts[0], &h); err != nil {
		return Identity{}, fmt.Errorf("header: %w", err)
	}
	if h.Alg != "RS256" {
		return Identity{}, fmt.Errorf("alg %q: only RS256 is accepted", h.Alg)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return Identity{}, errors.New("signature is not base64url")
	}
	key, err := a.key(ctx, h.Kid)
	if err != nil {
		return Identity{}, err
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, sum[:], sig); err != nil {
		return Identity{}, errors.New("bad signature")
	}
	var c accessClaims
	if err := decodePart(parts[1], &c); err != nil {
		return Identity{}, fmt.Errorf("claims: %w", err)
	}
	now := a.now()
	switch {
	case !slices.Contains(c.Aud, a.audience):
		return Identity{}, errors.New("issued for another application (aud)")
	case c.Iss != a.issuer:
		return Identity{}, fmt.Errorf("issued by %q, not %s", c.Iss, a.issuer)
	case c.Exp == nil:
		return Identity{}, errors.New("no exp")
	case now.After(unix(*c.Exp).Add(clockLeeway)):
		return Identity{}, errors.New("expired")
	case c.Nbf != nil && now.Add(clockLeeway).Before(unix(*c.Nbf)):
		return Identity{}, errors.New("not valid yet (nbf)")
	case c.Email == "":
		return Identity{}, errors.New("no email: Pitlane needs a person, not a service token")
	}
	return Identity{Email: c.Email, Groups: slices.Concat(c.Groups, c.Custom.Groups)}, nil
}

func unix(s float64) time.Time { return time.Unix(0, int64(s*1e9)) }

func decodePart(s string, v any) error {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return errors.New("not base64url")
	}
	return json.Unmarshal(b, v)
}

// key returns the signing key kid (see keysMaxAge and the constants with it).
func (a *CloudflareAccess) key(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	a.mu.Lock()
	k, err := a.cached(kid)
	if err == nil {
		a.mu.Unlock()
		return k, nil
	}
	done := a.startFetch()
	a.mu.Unlock()
	if done == nil {
		return nil, err // no fetch may start yet: refused at once
	}
	select {
	case <-done:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if k, err = a.cached(kid); err != nil && a.fetchErr != nil {
		err = fmt.Errorf("%w (fetching the signing keys from %s: %v)", err, a.certsURL, a.fetchErr)
	}
	return k, err
}

// cached returns a trusted cached key, starting a background refresh of keys older than
// keysMaxAge. a.mu is held.
func (a *CloudflareAccess) cached(kid string) (*rsa.PublicKey, error) {
	if a.keys == nil {
		return nil, errors.New("no signing keys yet")
	}
	age := a.now().Sub(a.fetchedAt)
	if age > keysMaxTrust {
		// A fetch (started by key) may still bring them back: refused only if it fails.
		return nil, fmt.Errorf("the signing keys were last fetched %s ago; refusing them until a refresh succeeds", age.Truncate(time.Minute))
	}
	k, ok := a.keys[kid]
	if !ok {
		return nil, fmt.Errorf("unknown signing key %q", kid)
	}
	if age > keysMaxAge {
		a.startFetch()
	}
	return k, nil
}

// startFetch starts a fetch of the keys unless one runs (whose channel it returns) or the last
// began less than keysMinRefresh ago (nil). The channel is closed when the fetch ends. a.mu is
// held.
func (a *CloudflareAccess) startFetch() chan struct{} {
	if a.fetching != nil {
		return a.fetching
	}
	now := a.now()
	if !a.triedAt.IsZero() && now.Sub(a.triedAt) < keysMinRefresh {
		return nil
	}
	a.triedAt = now
	done := make(chan struct{})
	a.fetching = done
	go func() {
		// Not tied to the request that started it: the others wait on it too.
		keys, err := a.fetch(context.Background())
		a.mu.Lock()
		defer a.mu.Unlock()
		a.fetchErr = err
		if err == nil {
			a.keys, a.fetchedAt = keys, now
			if a.untrusted {
				a.log.Info("Cloudflare Access: the signing keys were refreshed; assertions are accepted again", "certs_url", a.certsURL)
			}
			a.untrusted = false
		} else {
			a.log.Warn("Cloudflare Access: fetching the signing keys failed", "certs_url", a.certsURL, "err", err)
			if a.keys != nil && now.Sub(a.fetchedAt) > keysMaxTrust && !a.untrusted {
				a.untrusted = true
				a.log.Error("Cloudflare Access: refusing every assertion: the signing keys could not be refreshed for over 24h",
					"certs_url", a.certsURL, "fetched_at", a.fetchedAt, "err", err)
			}
		}
		a.fetching = nil
		close(done)
	}()
	return done
}

func (a *CloudflareAccess) fetch(ctx context.Context) (map[string]*rsa.PublicKey, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.certsURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %s", resp.Status)
	}
	var set struct {
		Keys []struct {
			Kid string `json:"kid"`
			Kty string `json:"kty"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&set); err != nil {
		return nil, err
	}
	keys := map[string]*rsa.PublicKey{}
	for _, k := range set.Keys {
		if k.Kty != "RSA" {
			continue
		}
		n, err1 := base64.RawURLEncoding.DecodeString(k.N)
		e, err2 := base64.RawURLEncoding.DecodeString(k.E)
		if err1 != nil || err2 != nil || len(e) == 0 || len(e) > 4 {
			continue
		}
		keys[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
	}
	if len(keys) == 0 {
		return nil, errors.New("no RSA keys in the key set")
	}
	return keys, nil
}
