package proxyauth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/proxyauth/accesstest"
)

const (
	team = "example.cloudflareaccess.com"
	aud  = "aud-tag-of-the-app"
)

func setup(t *testing.T) (*accesstest.Issuer, *CloudflareAccess, *time.Time) {
	t.Helper()
	iss := accesstest.New(t, team)
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	a := NewCloudflareAccess(CloudflareAccessConfig{TeamDomain: team, Audience: aud, CertsURL: iss.CertsURL()}, nil, func() time.Time { return now })
	return iss, a, &now
}

func identify(a *CloudflareAccess, header, cookie string) (Identity, bool, error) {
	r := httptest.NewRequest("GET", "/v1/me", nil)
	if header != "" {
		r.Header.Set(CloudflareHeader, header)
	}
	if cookie != "" {
		r.AddCookie(&http.Cookie{Name: CloudflareCookie, Value: cookie})
	}
	return a.Identify(r)
}

func TestCloudflareAccessVerify(t *testing.T) {
	iss, a, now := setup(t)
	valid := accesstest.Claims{Email: "alice@example.com", Aud: aud, IssuedAt: *now}

	if _, ok, err := identify(a, "", ""); ok || err != nil {
		t.Fatalf("no assertion: %v %v", ok, err)
	}
	id, ok, err := identify(a, iss.Sign(valid), "")
	if !ok || err != nil || id.Email != "alice@example.com" {
		t.Fatalf("valid: %+v %v %v", id, ok, err)
	}
	if id, _, err := identify(a, "", iss.Sign(valid)); err != nil || id.Email != "alice@example.com" {
		t.Fatalf("valid cookie: %+v %v", id, err)
	}
	withGroups := valid
	withGroups.Groups = []string{"testers"}
	if id, _, err := identify(a, iss.Sign(withGroups), ""); err != nil || len(id.Groups) != 1 {
		t.Fatalf("groups: %+v %v", id, err)
	}

	bad := func(name, tok, want string) {
		t.Helper()
		_, ok, err := identify(a, tok, "")
		if !ok || err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: ok=%v err=%v, want %q", name, ok, err, want)
		}
	}
	wrongAud := valid
	wrongAud.Aud = "another-app"
	bad("wrong aud", iss.Sign(wrongAud), "aud")
	wrongIss := valid
	wrongIss.Issuer = "https://other.cloudflareaccess.com"
	bad("wrong iss", iss.Sign(wrongIss), "issued by")
	expired := valid
	expired.IssuedAt = now.Add(-2 * time.Hour)
	bad("expired", iss.Sign(expired), "expired")
	future := valid
	future.IssuedAt = now.Add(time.Hour)
	bad("nbf", iss.Sign(future), "nbf")
	noEmail := valid
	noEmail.Email = ""
	bad("no email", iss.Sign(noEmail), "no email")
	// Signed by a key the team does not have, under a known kid: the signature does not verify.
	forged := accesstest.New(t, team)
	forged.Kid = iss.Kid
	bad("bad signature", forged.Sign(valid), "bad signature")
	tok := iss.Sign(valid)
	bad("tampered claims", tampered(tok), "bad signature")
	bad("alg none", accesstest.Unsigned(valid), "RS256")
	bad("garbage", "not.a.jwt.at.all", "not a JWT")
}

// tampered swaps the claims of a signed token for other ones.
func tampered(tok string) string {
	p := strings.Split(tok, ".")
	other := strings.Split(accesstest.Unsigned(accesstest.Claims{Email: "mallory@example.com", Aud: aud, IssuedAt: time.Now()}), ".")
	return p[0] + "." + other[1] + "." + p[2]
}

func TestCloudflareAccessKeyRotation(t *testing.T) {
	iss, a, now := setup(t)
	claims := accesstest.Claims{Email: "alice@example.com", Aud: aud, IssuedAt: *now}
	if _, _, err := identify(a, iss.Sign(claims), ""); err != nil {
		t.Fatal(err)
	}
	if iss.Fetches() != 1 {
		t.Fatalf("fetches %d", iss.Fetches())
	}
	// The team rotates to a new key: an unknown kid refreshes the keys once (at most once per
	// keysMinRefresh).
	iss.Rotate()
	*now = now.Add(keysMinRefresh)
	claims.IssuedAt = *now
	if _, _, err := identify(a, iss.Sign(claims), ""); err != nil {
		t.Fatalf("after rotation: %v", err)
	}
	if iss.Fetches() != 2 {
		t.Fatalf("fetches after rotation %d", iss.Fetches())
	}
	// Made-up kids do not refetch more than once per keysMinRefresh.
	*now = now.Add(keysMinRefresh)
	claims.IssuedAt = *now
	for range 5 {
		other := accesstest.New(t, team)
		other.Kid = "made-up"
		if _, _, err := identify(a, other.Sign(claims), ""); err == nil || !strings.Contains(err.Error(), "unknown signing key") {
			t.Fatalf("made-up kid: %v", err)
		}
	}
	if iss.Fetches() != 3 {
		t.Fatalf("made-up kids fetched %d times, want one more", iss.Fetches())
	}
	// The keys age out after keysMaxAge; a failed refresh keeps the old ones.
	*now = now.Add(keysMaxAge + time.Minute)
	claims.IssuedAt = *now
	iss.Fail(true)
	if _, _, err := identify(a, iss.Sign(claims), ""); err != nil {
		t.Fatalf("refresh failed, old keys kept: %v", err)
	}
}

func TestScopeMap(t *testing.T) {
	m := ScopeMap{DefaultScope: "read", Scopes: map[string][]string{
		"operate": {"alice@example.com", "testers"},
		"admin":   {"Owner@Example.com"},
	}}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		id   Identity
		want string
	}{
		{Identity{Email: "bob@example.com"}, "read"},
		{Identity{Email: "alice@example.com"}, "operate"},
		{Identity{Email: "owner@example.com"}, "admin"},
		{Identity{Email: "carol@example.com", Groups: []string{"Testers"}}, "operate"},
		{Identity{Email: "owner@example.com", Groups: []string{"testers"}}, "admin"},
	} {
		if got := m.Scope(c.id); got != c.want {
			t.Errorf("%+v: %q, want %q", c.id, got, c.want)
		}
	}
	if got := (ScopeMap{Scopes: map[string][]string{"submit": {"alice@example.com"}}}).Scope(Identity{Email: "bob@example.com"}); got != "" {
		t.Errorf("no default: %q", got)
	}
	for _, bad := range []ScopeMap{{DefaultScope: "machine"}, {Scopes: map[string][]string{"root": nil}}} {
		if bad.Validate() == nil {
			t.Errorf("%+v validated", bad)
		}
	}
	cfg := CloudflareAccessConfig{TeamDomain: team, Audience: aud}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []CloudflareAccessConfig{{Audience: aud}, {TeamDomain: "https://" + team, Audience: aud}, {TeamDomain: team}, {TeamDomain: team, Audience: aud, CertsURL: "file:///etc/passwd"}} {
		if bad.Validate() == nil {
			t.Errorf("%+v validated", bad)
		}
	}
}
