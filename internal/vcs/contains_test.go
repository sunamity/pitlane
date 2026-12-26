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
// commits can go on to the next; a failure to read the repository or the ref stays an error.
func TestContainsUnknownCommit(t *testing.T) {
	cases := []struct {
		name         string
		compare, ref int // statuses of the compare and of the read of the ref
		want         bool
		wantErr      string
	}{
		{name: "contained", compare: http.StatusOK, ref: http.StatusOK, want: true},
		{name: "unknown commit, 404", compare: http.StatusNotFound, ref: http.StatusOK},
		{name: "unknown commit, 422", compare: http.StatusUnprocessableEntity, ref: http.StatusOK},
		{name: "repository or ref gone, misnamed or out of reach", compare: http.StatusNotFound, ref: http.StatusNotFound, wantErr: "HTTP 404"},
		{name: "ref gone, compare 422", compare: http.StatusUnprocessableEntity, ref: http.StatusNotFound, wantErr: "HTTP 404"},
		{name: "bad token", compare: http.StatusUnauthorized, ref: http.StatusOK, wantErr: "HTTP 401"},
		{name: "no access", compare: http.StatusForbidden, ref: http.StatusOK, wantErr: "HTTP 403"},
		{name: "host error", compare: http.StatusBadGateway, ref: http.StatusOK, wantErr: "HTTP 502"},
		{name: "host error on the read of the ref", compare: http.StatusNotFound, ref: http.StatusServiceUnavailable, wantErr: "HTTP 503"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var refReads int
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
				case r.URL.Path == "/repos/"+repo+"/commits/main":
					refReads++
					w.WriteHeader(c.ref)
					if c.ref == http.StatusOK {
						_, _ = w.Write([]byte(`{"sha":"` + sha(1) + `"}`))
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
			// Only a compare's 404 or 422 reads the ref.
			if wantRead := c.compare == http.StatusNotFound || c.compare == http.StatusUnprocessableEntity; (refReads > 0) != wantRead {
				t.Errorf("reads of the ref %d, want any: %v", refReads, wantRead)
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

// A ref with a slash (release/x) is one path segment in both of Contains's requests, and the
// query of the branch's commits: it is never read as two.
func TestRefWithSlash(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-RateLimit-Remaining", "4000")
		paths = append(paths, r.URL.EscapedPath()+"?"+r.URL.RawQuery)
		switch {
		case strings.HasPrefix(r.URL.EscapedPath(), "/repos/"+repo+"/compare/release%2Fx..."):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
		case r.URL.EscapedPath() == "/repos/"+repo+"/commits/release%2Fx":
			_, _ = w.Write([]byte(`{"sha":"` + sha(1) + `"}`))
		case r.URL.Path == "/repos/"+repo+"/commits" && r.URL.Query().Get("sha") == "release/x":
			_, _ = w.Write([]byte(`[{"sha":"` + sha(1) + `","commit":{"message":"m"}}]`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
		}
	}))
	defer srv.Close()
	g := NewGitHub(srv.URL, repo, token, srv.Client(), &Limiter{}, time.Now)
	if on, err := g.Contains(context.Background(), "release/x", sha(7)); err != nil || on {
		t.Fatalf("Contains(release/x, unknown) = %v, %v; want false, no error (requests %q)", on, err, paths)
	}
	if cs, err := g.Commits(context.Background(), "release/x"); err != nil || len(cs) != 1 || cs[0].SHA != sha(1) {
		t.Fatalf("Commits(release/x) = %v, %v (requests %q)", cs, err, paths)
	}
}
