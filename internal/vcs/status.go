package vcs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

// Status is a project's sync status: whether it has vcs, whether a token is readable and the
// last sync worked, and when it last synced.
func (s *Syncer) Status(p api.Project) api.VCSStatus {
	v := p.Spec.VCS
	if v == nil {
		return api.VCSStatus{}
	}
	var out api.VCSStatus
	s.mu.Lock()
	if st := s.projects[p.Name]; st != nil && st.repo == v.Repo {
		out = st.status
	} else {
		out.Detail = "first sync pending"
	}
	s.mu.Unlock()
	out.Configured, out.Provider, out.Repo = true, v.Provider, v.Repo
	if _, err := s.token(); err != nil {
		out.Connected, out.Detail, out.Next = false, err.Error(), tokenNext
	}
	return out
}

// truncated reports whether the project's last sync left pull requests unread.
func (s *Syncer) truncated(project string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.projects[project]
	return st != nil && st.status.Truncated
}

// ExpiryWarning is how close to its expiry doctor warns about the token.
const ExpiryWarning = 14 * 24 * time.Hour

// probeTimeout bounds doctor's requests to the host.
const probeTimeout = 10 * time.Second

const tokenNext = "put a read-only fine-grained token in the file serve.yaml's github_token_file names (operations.md, \"GitHub for the Work view\")"

// Doctor checks the token (present, private to the server's user, its expiry) and, for each
// project with vcs, that its repository and check runs are readable and that the sync reads all
// of its pull requests. It returns nothing when no project has vcs and no token file is
// configured. Only with full (operate and above) does it name the token file.
func (s *Syncer) Doctor(ctx context.Context, projects []api.Project, full bool) []api.Check {
	var withVCS []api.Project
	for _, p := range projects {
		if p.Spec.VCS != nil {
			withVCS = append(withVCS, p)
		}
	}
	if len(withVCS) == 0 && s.o.TokenFile == "" {
		return nil
	}
	file := ""
	if full && s.o.TokenFile != "" {
		file = " (" + s.o.TokenFile + ")"
	}
	token, err := s.token()
	if err != nil {
		return []api.Check{{Name: "github", OK: false, Detail: err.Error() + file + "; the Work view shows Pitlane's own jobs only", Next: tokenNext}}
	}
	tokenCheck := api.Check{Name: "github token", OK: true, Detail: "present" + file}
	if len(withVCS) == 0 {
		tokenCheck.Detail += "; no project has vcs"
		return []api.Check{tokenCheck}
	}
	var checks []api.Check
	var expires *time.Time
	for _, p := range withVCS {
		v := *p.Spec.VCS
		pctx, cancel := context.WithTimeout(ctx, probeTimeout)
		pr := s.providerFor(s.state(p), v, token).Probe(pctx, v.Branch())
		cancel()
		if expires == nil {
			expires = pr.Expires
		}
		name := "github " + p.Name
		var rl *RateLimitError
		switch {
		case errors.As(pr.Repo, &rl):
			checks = append(checks, api.Check{Name: name, OK: true, Warn: true, Detail: v.Repo + ": " + rl.Error(), Next: "wait for the reset; the sync resumes by itself"})
		case pr.Repo != nil:
			checks = append(checks, api.Check{Name: name, OK: false, Detail: fmt.Sprintf("cannot read %s: %v", v.Repo, pr.Repo),
				Next: "give the token read access to " + v.Repo + " (Metadata, Contents, Pull requests, Checks, Commit statuses)"})
		case isStatus(pr.Checks, http.StatusForbidden):
			checks = append(checks, api.Check{Name: name, OK: true, Warn: true, Detail: v.Repo + " readable; check runs are not (the token lacks Checks: read), so only commit statuses count",
				Next: "grant the token Checks: read"})
		case pr.Checks != nil:
			checks = append(checks, api.Check{Name: name, OK: true, Warn: true, Detail: fmt.Sprintf("%s readable; reading check runs: %v", v.Repo, pr.Checks)})
		case s.truncated(p.Name):
			checks = append(checks, api.Check{Name: name, OK: true, Warn: true,
				Detail: fmt.Sprintf("%s has more open or recently closed pull requests than the sync reads (%d); the Work view shows the most recently updated", v.Repo, MaxListed())})
		default:
			checks = append(checks, api.Check{Name: name, OK: true, Detail: v.Repo + " readable, check runs readable"})
		}
	}
	if expires != nil {
		left := expires.Sub(s.o.Now())
		tokenCheck.Detail += "; expires " + expires.Format("2006-01-02")
		if left < ExpiryWarning {
			tokenCheck.Warn = true
			tokenCheck.Detail += fmt.Sprintf(" (in %d days)", max(0, int(left.Hours()/24)))
			tokenCheck.Next = "create a new token and replace the file's content before it expires"
		}
	} else {
		tokenCheck.Detail += "; no expiry"
	}
	return append([]api.Check{tokenCheck}, checks...)
}
