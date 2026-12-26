package vcs

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A commit the host does not know is not on the branch (false, no error), so a search over
// commits can go on to the next; a failure to read the repository at all stays an error.
func TestContainsUnknownCommit(t *testing.T) {
	cases := []struct {
		name          string
		compare, repo int // statuses of the compare and of the repository read
		want          bool
		wantErr       string
	}{
		{name: "contained", compare: http.StatusOK, repo: http.StatusOK, want: true},
		{name: "unknown commit, 404", compare: http.StatusNotFound, repo: http.StatusOK},
		{name: "unknown commit, 422", compare: http.StatusUnprocessableEntity, repo: http.StatusOK},
		{name: "repository gone or out of reach", compare: http.StatusNotFound, repo: http.StatusNotFound, wantErr: "HTTP 404"},
		{name: "bad token", compare: http.StatusUnauthorized, repo: http.StatusOK, wantErr: "HTTP 401"},
		{name: "no access", compare: http.StatusForbidden, repo: http.StatusOK, wantErr: "HTTP 403"},
		{name: "host error", compare: http.StatusBadGateway, repo: http.StatusOK, wantErr: "HTTP 502"},
		{name: "host error on the repository read", compare: http.StatusNotFound, repo: http.StatusServiceUnavailable, wantErr: "HTTP 503"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var repoReads int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-RateLimit-Remaining", "4000")
				switch {
				case strings.HasPrefix(r.URL.Path, "/repos/"+repo+"/compare/"):
					w.WriteHeader(c.compare)
					if c.compare == http.StatusOK {
						_, _ = w.Write([]byte(`{"status":"behind"}`))
						return
					}
				case r.URL.Path == "/repos/"+repo:
					repoReads++
					w.WriteHeader(c.repo)
					if c.repo == http.StatusOK {
						_, _ = w.Write([]byte(`{"full_name":"` + repo + `"}`))
						return
					}
				default:
					w.WriteHeader(http.StatusTeapot)
				}
				_, _ = w.Write([]byte(`{"message":"refused"}`))
			}))
			defer srv.Close()
			g := NewGitHub(srv.URL, repo, token, srv.Client(), &Limiter{}, time.Now)
			on, err := g.Contains(context.Background(), "main", sha(7))
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("Contains = %v, %v; want an error with %q", on, err, c.wantErr)
				}
			} else if err != nil || on != c.want {
				t.Fatalf("Contains = %v, %v; want %v, no error", on, err, c.want)
			}
			if on && err != nil {
				t.Errorf("contained with an error")
			}
			// Only a compare's 404 or 422 reads the repository.
			if wantRead := c.compare == http.StatusNotFound || c.compare == http.StatusUnprocessableEntity; (repoReads > 0) != wantRead {
				t.Errorf("repository reads %d, want any: %v", repoReads, wantRead)
			}
		})
	}
}

// A used-up rate limit is an error, never a commit the host does not know.
func TestContainsRateLimited(t *testing.T) {
	l := &Limiter{}
	l.until = time.Now().Add(time.Hour)
	g := NewGitHub("http://127.0.0.1:1", repo, token, http.DefaultClient, l, time.Now)
	_, err := g.Contains(context.Background(), "main", sha(7))
	var rl *RateLimitError
	if !errors.As(err, &rl) {
		t.Fatalf("Contains under a rate limit: %v, want a RateLimitError", err)
	}
}
