// Package accesstest stands in for a Cloudflare Access team in tests: a locally generated RSA
// key, a JWKS endpoint on an httptest server, and signed assertions.
package accesstest

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// Issuer signs assertions for a team and serves its keys.
type Issuer struct {
	Team string
	Kid  string // the kid put in signed headers; set it to forge an assertion under another kid

	t       testing.TB
	srv     *httptest.Server
	mu      sync.Mutex
	key     *rsa.PrivateKey
	served  []*rsa.PrivateKey // the keys the endpoint serves
	kids    []string
	fetches int
	fail    bool
	hold    chan struct{} // when set, the endpoint answers only once it is closed
}

// New starts an issuer with one key.
func New(t testing.TB, team string) *Issuer {
	t.Helper()
	i := &Issuer{Team: team, t: t}
	i.addKey()
	i.srv = httptest.NewServer(http.HandlerFunc(i.serve))
	t.Cleanup(i.srv.Close)
	return i
}

func (i *Issuer) addKey() {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		i.t.Fatal(err)
	}
	i.key = k
	i.Kid = big.NewInt(int64(len(i.kids)+1)).Text(16) + "-test-kid"
	i.served = append(i.served, k)
	i.kids = append(i.kids, i.Kid)
}

// Rotate signs with a new key from now on; the endpoint serves both.
func (i *Issuer) Rotate() {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.addKey()
}

// Fail makes the endpoint answer 500.
func (i *Issuer) Fail(fail bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.fail = fail
}

// Hold makes the endpoint wait before it answers, until the returned function is called: a
// slow key server.
func (i *Issuer) Hold() (release func()) {
	i.mu.Lock()
	defer i.mu.Unlock()
	ch := make(chan struct{})
	i.hold = ch
	var once sync.Once
	return func() {
		once.Do(func() {
			i.mu.Lock()
			if i.hold == ch {
				i.hold = nil
			}
			i.mu.Unlock()
			close(ch)
		})
	}
}

// CertsURL is the JWKS endpoint (certs_url).
func (i *Issuer) CertsURL() string { return i.srv.URL + "/cdn-cgi/access/certs" }

// Fetches counts the key set requests so far.
func (i *Issuer) Fetches() int {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.fetches
}

func (i *Issuer) serve(w http.ResponseWriter, r *http.Request) {
	i.mu.Lock()
	i.fetches++
	hold := i.hold
	i.mu.Unlock()
	if hold != nil {
		<-hold
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.fail {
		http.Error(w, "down", http.StatusInternalServerError)
		return
	}
	type jwk struct {
		Kid string `json:"kid"`
		Kty string `json:"kty"`
		Alg string `json:"alg"`
		Use string `json:"use"`
		N   string `json:"n"`
		E   string `json:"e"`
	}
	var set struct {
		Keys []jwk `json:"keys"`
	}
	for n, k := range i.served {
		set.Keys = append(set.Keys, jwk{Kid: i.kids[n], Kty: "RSA", Alg: "RS256", Use: "sig",
			N: b64(k.N.Bytes()), E: b64(big.NewInt(int64(k.E)).Bytes())})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(set)
}

// Claims describe an assertion. Issuer defaults to https://<team>; nbf is IssuedAt and exp an
// hour later. Groups go in the custom claim, where Access puts them when the identity provider's
// groups are configured as a custom OIDC claim or SAML attribute. Extra sets (or overrides)
// payload claims as they are, e.g. a malformed groups claim.
type Claims struct {
	Email    string
	Groups   []string
	Aud      string
	Issuer   string
	IssuedAt time.Time
	Extra    map[string]any
}

func (c Claims) payload(team string) map[string]any {
	iss := c.Issuer
	if iss == "" {
		iss = "https://" + team
	}
	p := map[string]any{"aud": []string{c.Aud}, "iss": iss, "iat": c.IssuedAt.Unix(), "nbf": c.IssuedAt.Unix(),
		"exp": c.IssuedAt.Add(time.Hour).Unix(), "type": "app", "sub": "00000000-test"}
	if c.Email != "" {
		p["email"] = c.Email
	}
	if c.Groups != nil {
		p["custom"] = map[string]any{"groups": c.Groups}
	}
	for k, v := range c.Extra {
		p[k] = v
	}
	return p
}

// Sign returns an RS256 assertion signed with the current key under i.Kid.
func (i *Issuer) Sign(c Claims) string {
	i.mu.Lock()
	key, kid := i.key, i.Kid
	i.mu.Unlock()
	head := enc(map[string]any{"alg": "RS256", "kid": kid, "typ": "JWT"}) + "." + enc(c.payload(i.Team))
	sum := sha256.Sum256([]byte(head))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		i.t.Fatal(err)
	}
	return head + "." + b64(sig)
}

// Unsigned returns an alg=none assertion.
func Unsigned(c Claims) string {
	return enc(map[string]any{"alg": "none", "typ": "JWT"}) + "." + enc(c.payload("example.cloudflareaccess.com")) + "."
}

func enc(v any) string {
	b, _ := json.Marshal(v)
	return b64(b)
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }
