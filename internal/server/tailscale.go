package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// TailscaleConfig is serve.yaml tailscale: an OAuth client of the server's tailnet with the
// auth_keys scope, which the server uses to give each joining machine a one-time auth key
// (join.tailnet_key), so the machine joins the tailnet with no sign-in.
type TailscaleConfig struct {
	OAuthClientID         string   `yaml:"oauth_client_id"`
	OAuthClientSecretFile string   `yaml:"oauth_client_secret_file"`
	Tags                  []string `yaml:"tags"`    // the keys' tags, the OAuth client's (or tags they own); e.g. tag:pitlane-machine
	Tailnet               string   `yaml:"tailnet"` // default "-": the OAuth client's tailnet
	APIURL                string   `yaml:"api_url"` // default https://api.tailscale.com; tests replace it
}

func (c *TailscaleConfig) validate() error {
	if c.OAuthClientID == "" || c.OAuthClientSecretFile == "" {
		return fmt.Errorf("tailscale: oauth_client_id and oauth_client_secret_file are required")
	}
	if len(c.Tags) == 0 {
		return fmt.Errorf("tailscale: tags is required (keys of an OAuth client must be tagged), e.g. [tag:pitlane-machine]")
	}
	for _, t := range c.Tags {
		if !strings.HasPrefix(t, "tag:") || len(t) < 5 || strings.ContainsAny(t, " \t\n") {
			return fmt.Errorf("tailscale: tag %q must look like tag:pitlane-machine", t)
		}
	}
	return nil
}

// tailnetKeyTTL is how long a key the server gets for a joining machine stays valid: the
// installer asks for it right before `tailscale up`.
const tailnetKeyTTL = 10 * time.Minute

// tailscaleAPI gets auth keys with an OAuth client (client credentials), keeping its access
// token until shortly before it expires (an hour).
type tailscaleAPI struct {
	cfg  TailscaleConfig
	http *http.Client

	mu      sync.Mutex
	token   string
	expires time.Time
}

func newTailscaleAPI(cfg TailscaleConfig) *tailscaleAPI {
	if cfg.Tailnet == "" {
		cfg.Tailnet = "-"
	}
	if cfg.APIURL == "" {
		cfg.APIURL = "https://api.tailscale.com"
	}
	cfg.APIURL = strings.TrimRight(cfg.APIURL, "/")
	return &tailscaleAPI{cfg: cfg, http: &http.Client{Timeout: 30 * time.Second}}
}

func (t *tailscaleAPI) accessToken(ctx context.Context, now time.Time) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.token != "" && now.Before(t.expires) {
		return t.token, nil
	}
	// The secret is read at each exchange, so a rotated secret needs no restart.
	b, err := os.ReadFile(t.cfg.OAuthClientSecretFile)
	if err != nil {
		return "", fmt.Errorf("tailscale OAuth client secret: %w", err)
	}
	form := url.Values{"client_id": {t.cfg.OAuthClientID}, "client_secret": {strings.TrimSpace(string(b))}, "grant_type": {"client_credentials"}}
	req, err := http.NewRequestWithContext(ctx, "POST", t.cfg.APIURL+"/api/v2/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := t.do(req, &out); err != nil {
		return "", fmt.Errorf("tailscale OAuth token: %w", err)
	}
	if out.AccessToken == "" {
		return "", fmt.Errorf("tailscale OAuth token: no access_token in the answer")
	}
	t.token = out.AccessToken
	t.expires = now.Add(time.Duration(max(out.ExpiresIn, 120))*time.Second - time.Minute)
	return t.token, nil
}

// authKey gets a one-time, pre-authorized, non-ephemeral, tagged auth key. Non-ephemeral: an
// ephemeral node is removed whenever it goes offline (a laptop that sleeps).
func (t *tailscaleAPI) authKey(ctx context.Context, now time.Time) (string, error) {
	tok, err := t.accessToken(ctx, now)
	if err != nil {
		return "", err
	}
	body := map[string]any{
		"keyType":     "auth",
		"description": "pitlane machine join",
		"capabilities": map[string]any{"devices": map[string]any{"create": map[string]any{
			"reusable": false, "ephemeral": false, "preauthorized": true, "tags": t.cfg.Tags,
		}}},
		"expirySeconds": int(tailnetKeyTTL / time.Second),
	}
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, "POST", t.cfg.APIURL+"/api/v2/tailnet/"+url.PathEscape(t.cfg.Tailnet)+"/keys", strings.NewReader(string(b)))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	var out struct {
		Key string `json:"key"`
	}
	if err := t.do(req, &out); err != nil {
		if se, ok := err.(*statusError); ok && se.code == http.StatusUnauthorized {
			t.mu.Lock()
			t.token = "" // a revoked token: exchange again next time
			t.mu.Unlock()
		}
		return "", fmt.Errorf("tailscale auth key: %w", err)
	}
	if out.Key == "" {
		return "", fmt.Errorf("tailscale auth key: no key in the answer")
	}
	return out.Key, nil
}

func (t *tailscaleAPI) do(req *http.Request, out any) error {
	resp, err := t.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		var e struct {
			Message string `json:"message"`
		}
		json.Unmarshal(b, &e)
		return &statusError{code: resp.StatusCode, msg: resp.Status + ": " + strings.TrimSpace(e.Message)}
	}
	return json.Unmarshal(b, out)
}

type statusError struct {
	code int
	msg  string
}

func (e *statusError) Error() string { return e.msg }
