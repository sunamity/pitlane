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
	"math/big"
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
		if u, err := url.Parse(c.CertsURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return fmt.Errorf("auth.cloudflare_access.certs_url %q: want an http(s) URL", c.CertsURL)
		}
	}
	if err := c.ScopeMap.Validate(); err != nil {
		return fmt.Errorf("auth.cloudflare_access: %w", err)
	}
	return nil
}

// How the signing keys are cached: refreshed when older than keysMaxAge, and when an assertion
// names an unknown key id, at most once per keysMinRefresh (so made-up key ids cannot make the
// server hammer the certs endpoint). A failed refresh keeps the keys it has.
const (
	keysMaxAge     = time.Hour
	keysMinRefresh = 10 * time.Second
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

	mu        sync.Mutex
	keys      map[string]*rsa.PublicKey // by kid
	fetchedAt time.Time
	triedAt   time.Time // last fetch attempt, successful or not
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
	Aud    audience `json:"aud"`
	Iss    string   `json:"iss"`
	Exp    *float64 `json:"exp"`
	Nbf    *float64 `json:"nbf"`
	Email  string   `json:"email"`
	Groups []string `json:"groups"`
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
	return Identity{Email: c.Email, Groups: c.Groups}, nil
}

func unix(s float64) time.Time { return time.Unix(0, int64(s*1e9)) }

func decodePart(s string, v any) error {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return errors.New("not base64url")
	}
	return json.Unmarshal(b, v)
}

// key returns the signing key kid. Without keys, or for an unknown kid, it fetches them first;
// stale keys are used while a refresh runs in the background. Fetches are rate-limited
// (keysMinRefresh), and a failed one keeps the keys there are.
func (a *CloudflareAccess) key(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	k, ok := a.keys[kid]
	may := a.keys == nil || now.Sub(a.triedAt) >= keysMinRefresh
	switch {
	case ok && now.Sub(a.fetchedAt) > keysMaxAge && may:
		a.triedAt = now
		go a.refresh(context.WithoutCancel(ctx), now)
	case !ok && may:
		a.triedAt = now
		keys, err := a.fetch(ctx)
		if err != nil && a.keys == nil {
			return nil, fmt.Errorf("fetching the signing keys from %s: %w", a.certsURL, err)
		}
		if err == nil {
			a.keys, a.fetchedAt = keys, now
		}
		k, ok = a.keys[kid]
	}
	if !ok {
		return nil, fmt.Errorf("unknown signing key %q", kid)
	}
	return k, nil
}

// refresh fetches the keys and replaces them if that works; at is when it was started.
func (a *CloudflareAccess) refresh(ctx context.Context, at time.Time) {
	keys, err := a.fetch(ctx)
	if err != nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.keys, a.fetchedAt = keys, at
}

func (a *CloudflareAccess) fetch(ctx context.Context) (map[string]*rsa.PublicKey, error) {
	req, err := http.NewRequestWithContext(context.WithoutCancel(ctx), http.MethodGet, a.certsURL, nil)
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
