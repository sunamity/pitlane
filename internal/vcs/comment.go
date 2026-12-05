package vcs

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Comment posts body as a comment on pull request number of repo (owner/name), through the
// GitHub API at apiURL (default DefaultGitHubAPI) with a token that may write issues (serve.yaml
// github_write_token_file, never the sync's read token). It is the one write Pitlane makes to
// the repository host: a decision on an approval (architecture, "Approvals").
func Comment(ctx context.Context, hc *http.Client, apiURL, repo, token string, number int, body string) error {
	apiURL = cmp.Or(apiURL, DefaultGitHubAPI)
	if err := ValidAPIURL(apiURL); err != nil {
		return fmt.Errorf("github_api_url: %w", err) // never send the token there
	}
	g := NewGitHub(apiURL, repo, token, hc, &Limiter{}, time.Now)
	b, _ := json.Marshal(map[string]string{"body": body})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/repos/%s/issues/%d/comments", g.api, repo, number), bytes.NewReader(b))
	if err != nil {
		return err
	}
	g.header(req)
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return g.refused(resp, msg)
	}
	return nil
}
