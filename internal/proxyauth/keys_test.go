package proxyauth

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/proxyauth/accesstest"
)

// clock is a fake clock safe for concurrent use.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *clock) Add(d time.Duration) { c.mu.Lock(); c.now = c.now.Add(d); c.mu.Unlock() }

// lockedBuffer is a log sink safe for concurrent use.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}
func (b *lockedBuffer) String() string { b.mu.Lock(); defer b.mu.Unlock(); return b.buf.String() }

func keysSetup(t *testing.T) (*accesstest.Issuer, *CloudflareAccess, *clock, *lockedBuffer) {
	t.Helper()
	iss := accesstest.New(t, team)
	c := &clock{now: time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)}
	a := NewCloudflareAccess(CloudflareAccessConfig{TeamDomain: team, Audience: aud, CertsURL: iss.CertsURL()}, c.Now)
	logs := &lockedBuffer{}
	a.log = slog.New(slog.NewTextHandler(logs, nil))
	return iss, a, c, logs
}

// forger signs assertions under key ids the team never had.
type forger struct{ *accesstest.Issuer }

// madeUp is an assertion under an unknown key id (n varies it).
func (f forger) madeUp(c *clock, n int) string {
	f.Kid = fmt.Sprintf("made-up-%d", n)
	return f.Sign(accesstest.Claims{Email: "mallory@example.com", Aud: aud, IssuedAt: c.Now()})
}

// A slow key server and a flood of unknown kids: at most one fetch per keysMinRefresh, every miss
// shares it, and assertions whose key is cached keep verifying meanwhile, without waiting.
func TestKeysSlowServerFlood(t *testing.T) {
	iss, a, c, _ := keysSetup(t)
	f := forger{accesstest.New(t, team)}
	valid := func() string {
		return iss.Sign(accesstest.Claims{Email: "alice@example.com", Aud: aud, IssuedAt: c.Now()})
	}
	if _, _, err := identify(a, valid(), ""); err != nil {
		t.Fatal(err)
	}
	c.Add(keysMinRefresh + time.Second)
	release := iss.Hold()
	defer release()

	// 40 unknown kids at once: one fetch starts, and hangs.
	var wg sync.WaitGroup
	errs := make(chan error, 40)
	for n := range 40 {
		tok := f.madeUp(c, n)
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, err := identify(a, tok, "")
			errs <- err
		}()
	}
	deadline := time.Now().Add(5 * time.Second)
	for iss.Fetches() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	// Meanwhile a cached key verifies at once.
	for range 20 {
		start := time.Now()
		if _, _, err := identify(a, valid(), ""); err != nil {
			t.Fatalf("a cached key during a hung fetch: %v", err)
		}
		if d := time.Since(start); d > time.Second {
			t.Fatalf("a cached key waited %s for the fetch", d)
		}
	}
	release()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err == nil || !strings.Contains(err.Error(), "unknown signing key") {
			t.Fatalf("made-up kid: %v", err)
		}
	}
	if n := iss.Fetches(); n != 2 {
		t.Fatalf("fetches %d, want 2 (one for the flood)", n)
	}

	// Within the cool-down more unknown kids are refused at once, with no fetch.
	c.Add(keysMinRefresh - time.Second)
	release = iss.Hold() // a fetch now would hang: the test would time out
	for n := range 100 {
		start := time.Now()
		if _, _, err := identify(a, f.madeUp(c, n), ""); err == nil || time.Since(start) > time.Second {
			t.Fatalf("made-up kid in the cool-down: %v after %s", err, time.Since(start))
		}
	}
	release()
	if n := iss.Fetches(); n != 2 {
		t.Fatalf("fetches in the cool-down %d", n)
	}
	// After it, one more.
	c.Add(time.Second)
	identify(a, f.madeUp(c, 0), "")
	if n := iss.Fetches(); n != 3 {
		t.Fatalf("fetches after the cool-down %d", n)
	}
}

// The cool-down holds before the first successful load too: a server whose first fetch failed
// does not fetch again for every request.
func TestKeysColdStartFailure(t *testing.T) {
	iss, a, c, _ := keysSetup(t)
	iss.Fail(true)
	valid := func() string {
		return iss.Sign(accesstest.Claims{Email: "alice@example.com", Aud: aud, IssuedAt: c.Now()})
	}
	if _, _, err := identify(a, valid(), ""); err == nil || !strings.Contains(err.Error(), "fetching the signing keys") {
		t.Fatalf("first fetch failed: %v", err)
	}
	for range 50 {
		if _, _, err := identify(a, valid(), ""); err == nil {
			t.Fatal("verified without keys")
		}
	}
	if n := iss.Fetches(); n != 1 {
		t.Fatalf("fetches %d before the cool-down ended", n)
	}
	iss.Fail(false)
	c.Add(keysMinRefresh)
	if _, _, err := identify(a, valid(), ""); err != nil {
		t.Fatalf("after the cool-down: %v", err)
	}
	if n := iss.Fetches(); n != 2 {
		t.Fatalf("fetches %d", n)
	}
}

// Keys that could not be refreshed for 24h are no longer trusted: every assertion is refused
// (logged once) until a refresh succeeds.
func TestKeysTrustCeiling(t *testing.T) {
	iss, a, c, logs := keysSetup(t)
	valid := func() string {
		return iss.Sign(accesstest.Claims{Email: "alice@example.com", Aud: aud, IssuedAt: c.Now()})
	}
	if _, _, err := identify(a, valid(), ""); err != nil {
		t.Fatal(err)
	}
	iss.Fail(true)
	// Up to 24h, failed refreshes keep the cached keys.
	for range 23 {
		c.Add(time.Hour)
		if _, _, err := identify(a, valid(), ""); err != nil {
			t.Fatalf("cached keys under 24h: %v", err)
		}
	}
	c.Add(time.Hour + time.Minute)
	for range 3 {
		if _, _, err := identify(a, valid(), ""); err == nil || !strings.Contains(err.Error(), "refusing them") {
			t.Fatalf("keys past 24h: %v", err)
		}
	}
	if n := strings.Count(logs.String(), "refusing every assertion"); n != 1 {
		t.Fatalf("logged %d times:\n%s", n, logs)
	}
	iss.Fail(false)
	c.Add(keysMinRefresh)
	if _, _, err := identify(a, valid(), ""); err != nil {
		t.Fatalf("after a successful refresh: %v", err)
	}
	if !strings.Contains(logs.String(), "accepted again") {
		t.Fatalf("recovery not logged:\n%s", logs)
	}
}

// A server nobody used for a day refreshes its keys on the next request, without an alarm.
func TestKeysIdleDay(t *testing.T) {
	iss, a, c, logs := keysSetup(t)
	valid := func() string {
		return iss.Sign(accesstest.Claims{Email: "alice@example.com", Aud: aud, IssuedAt: c.Now()})
	}
	if _, _, err := identify(a, valid(), ""); err != nil {
		t.Fatal(err)
	}
	c.Add(25 * time.Hour)
	if _, _, err := identify(a, valid(), ""); err != nil {
		t.Fatalf("after an idle day: %v", err)
	}
	if strings.Contains(logs.String(), "refusing") || iss.Fetches() != 2 {
		t.Fatalf("fetches %d, logs:\n%s", iss.Fetches(), logs)
	}
}

func TestCertsURL(t *testing.T) {
	for u, ok := range map[string]bool{
		"https://example.cloudflareaccess.com/cdn-cgi/access/certs": true,
		"http://127.0.0.1:8080/cdn-cgi/access/certs":                true,
		"http://[::1]:8080/certs":                                   true,
		"http://localhost:8080/certs":                               true,
		"http://example.cloudflareaccess.com/cdn-cgi/access/certs":  false,
		"http://10.0.0.1/certs":                                     false,
		"file:///etc/passwd":                                        false,
		"https:///certs":                                            false,
	} {
		err := CloudflareAccessConfig{TeamDomain: team, Audience: aud, CertsURL: u}.Validate()
		if (err == nil) != ok {
			t.Errorf("%s: %v", u, err)
		}
	}
}
