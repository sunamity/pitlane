package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/client"
	"github.com/sunamity/pitlane/internal/server"
)

const linearTestKey = "lin_api_test_0123456789abcdef"

// realServer starts a Pitlane server on a temp data dir and returns its URL and admin token.
func realServer(t *testing.T) (string, string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	srv, err := server.New(ctx, server.Options{DataDir: t.TempDir(), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.EnsureAdminToken(ctx); err != nil {
		t.Fatal(err)
	}
	token, err := os.ReadFile(srv.AdminTokenPath())
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		ts.Close()
		<-done
		srv.Close()
	})
	return ts.URL, strings.TrimSpace(string(token))
}

// fakeLinear is Linear's GraphQL API and upload host, as far as the importer uses them. Pages are
// two items long whatever first asks, so every connection paginates.
type fakeLinear struct {
	t        *testing.T
	srv      *httptest.Server
	mu       sync.Mutex
	issues   []map[string]any // as Linear answers them, comments under "allComments"
	requests int
	auth     []string // Authorization of every request that carried one
	uploads  []string // paths fetched from the upload host
	// limited answers the next requests of its kind (api or upload) with a rate limit, in order.
	limited []fakeLimit
}

type fakeLimit struct {
	kind   string
	status int
	header map[string]string
	body   string
}

func (fl *fakeLinear) uploadsURL() string { return fl.srv.URL + "/uploads/" }

func (fl *fakeLinear) serve(w http.ResponseWriter, r *http.Request) {
	fl.mu.Lock()
	defer fl.mu.Unlock()
	fl.requests++
	if a := r.Header.Get("Authorization"); a != "" {
		fl.auth = append(fl.auth, a)
	}
	if r.Header.Get("Authorization") != linearTestKey {
		http.Error(w, `{"errors":[{"message":"authentication required"}]}`, http.StatusUnauthorized)
		return
	}
	kind := "api"
	if strings.HasPrefix(r.URL.Path, "/uploads/") {
		kind = "upload"
	}
	if len(fl.limited) > 0 && fl.limited[0].kind == kind {
		l := fl.limited[0]
		fl.limited = fl.limited[1:]
		for k, v := range l.header {
			w.Header().Set(k, v)
		}
		w.WriteHeader(l.status)
		w.Write([]byte(l.body))
		return
	}
	if kind == "upload" {
		fl.uploads = append(fl.uploads, r.URL.Path)
		switch {
		case strings.HasSuffix(r.URL.Path, ".png"):
			w.Write(pngBytes(fl.t, len(fl.uploads)))
		case strings.HasSuffix(r.URL.Path, "/moved"):
			http.Redirect(w, r, r.URL.Query().Get("to"), http.StatusFound)
		default:
			w.Write([]byte("just some text"))
		}
		return
	}
	var req struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	after, _ := strconv.Atoi(strOf(req.Variables["after"]))
	page := func(nodes []any) map[string]any {
		end := min(after+2, len(nodes))
		return map[string]any{"nodes": nodes[min(after, len(nodes)):end], "pageInfo": map[string]any{"hasNextPage": end < len(nodes), "endCursor": strconv.Itoa(end)}}
	}
	var data any
	switch {
	case strings.Contains(req.Query, "PitlaneTeams"):
		data = map[string]any{"teams": map[string]any{"nodes": []any{map[string]any{"id": "team-ops", "key": "OPS"}, map[string]any{"id": "team-web", "key": "WEB"}}}}
	case strings.Contains(req.Query, "PitlaneIssues"):
		if req.Variables["team"] != "team-web" {
			fl.t.Errorf("issues of team %v", req.Variables["team"])
		}
		var types []string
		for _, ty := range req.Variables["types"].([]any) {
			types = append(types, ty.(string))
		}
		var nodes []any
		for _, is := range fl.issues {
			if !slices.Contains(types, is["state"].(map[string]any)["type"].(string)) {
				continue
			}
			n := map[string]any{}
			for k, v := range is {
				if k != "allComments" {
					n[k] = v
				}
			}
			cs, _ := is["allComments"].([]any)
			end := min(2, len(cs))
			n["comments"] = map[string]any{"nodes": cs[:end], "pageInfo": map[string]any{"hasNextPage": end < len(cs), "endCursor": strconv.Itoa(end)}}
			nodes = append(nodes, n)
		}
		data = map[string]any{"team": map[string]any{"issues": page(nodes)}}
	case strings.Contains(req.Query, "PitlaneComments"):
		for _, is := range fl.issues {
			if is["id"] == req.Variables["issue"] {
				cs, _ := is["allComments"].([]any)
				data = map[string]any{"issue": map[string]any{"comments": page(cs)}}
			}
		}
	default:
		fl.t.Errorf("unexpected query %s", req.Query)
	}
	json.NewEncoder(w).Encode(map[string]any{"data": data})
}

func strOf(v any) string {
	s, _ := v.(string)
	return s
}

func pngBytes(t *testing.T, shade int) []byte {
	img := image.NewGray(image.Rect(0, 0, 2, 2))
	img.Pix[0] = uint8(shade)
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func linUser(name, email string) map[string]any {
	return map[string]any{"name": name, "displayName": name, "email": email}
}

func linComment(id, body string, at time.Time, user map[string]any) map[string]any {
	c := map[string]any{"id": id, "body": body, "createdAt": at.Format(time.RFC3339Nano), "user": nil}
	if user != nil {
		c["user"] = user
	} else {
		c["botActor"] = map[string]any{"name": "Build bot"}
	}
	return c
}

func linIssue(n int, title, stateType, stateName string, priority int, at time.Time) map[string]any {
	id := "WEB-" + strconv.Itoa(n)
	return map[string]any{"id": "lin-" + id, "identifier": id, "number": n, "title": title, "description": "", "priority": priority,
		"url": "https://linear.app/example-org/issue/" + id, "createdAt": at.Format(time.RFC3339Nano), "updatedAt": at.Add(time.Hour).Format(time.RFC3339Nano),
		"completedAt": nil, "canceledAt": nil, "state": map[string]any{"name": stateName, "type": stateType},
		"labels": map[string]any{"nodes": []any{}}, "assignee": nil, "creator": linUser("Dev A", "dev-a@example.com"), "allComments": []any{}}
}

// TestIssueImportLinear runs the importer against a fake Linear and a real Pitlane server:
// a project whose issue key is not the team's is refused before anything is read from Linear;
// a dry run writes nothing; the import maps states, priorities, labels, people, dates and
// comments (paginated), copies Linear-hosted images into attachments of the body and of their
// comment, sends the API key to the upload host only, and never prints it; a re-run changes
// nothing; a later run adds only what is new.
func TestIssueImportLinear(t *testing.T) {
	url, admin := realServer(t)
	fl := &fakeLinear{t: t}
	fl.srv = httptest.NewServer(http.HandlerFunc(fl.serve))
	defer fl.srv.Close()
	var decoyAuth []string
	var decoyMu sync.Mutex
	decoy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		decoyMu.Lock()
		decoyAuth = append(decoyAuth, r.Header.Get("Authorization"))
		decoyMu.Unlock()
		w.Write(pngBytes(t, 200))
	}))
	defer decoy.Close()

	up := fl.uploadsURL()
	t0 := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
	one := linIssue(1, "Dark mode toggle\nignores the system setting", "started", "In Review", 2, t0)
	one["description"] = "Toggle is off.\n\n![shot](" + up + "org/a/shot.png?signature=x) and ![elsewhere](" + decoy.URL + "/x.png)\n\n" +
		"![moved](" + up + "org/m/moved?to=" + decoy.URL + "/moved.png) [a file](" + up + "org/f/spec.pdf)"
	one["labels"] = map[string]any{"nodes": []any{map[string]any{"name": "ui"}, map[string]any{"name": "Bug"}, map[string]any{"name": "UI"}}}
	one["assignee"] = linUser("Dev B", "dev-b@example.com")
	one["creator"] = linUser("Dev C", "")
	one["allComments"] = []any{
		linComment("c3", "Third, with ![c]("+up+"org/c/c.png)", t0.Add(3*time.Minute), linUser("Dev A", "dev-a@example.com")),
		linComment("c1", "First", t0.Add(time.Minute), linUser("Dev B", "dev-b@example.com")),
		linComment("c2", "Second, from a bot", t0.Add(2*time.Minute), nil),
		linComment("c4", "   ", t0.Add(4*time.Minute), linUser("Dev A", "dev-a@example.com")),
	}
	two := linIssue(2, "Login form", "unstarted", "Todo", 0, t0.Add(time.Hour))
	three := linIssue(3, "Flaky export", "triage", "Triage", 4, t0.Add(2*time.Hour))
	three["description"] = "![notes](" + up + "org/n/notes.txt)"
	five := linIssue(5, "Crash on save", "started", "In Progress", 1, t0.Add(3*time.Hour))
	done := linIssue(4, "Old bug", "completed", "Done", 3, t0.Add(-time.Hour))
	closedAt := t0.Add(30 * time.Minute)
	done["completedAt"] = closedAt.Format(time.RFC3339Nano)
	fl.issues = []map[string]any{five, one, two, three, done}

	newApp := func() *testApp {
		ta := newTestApp(t, nil)
		ta.env["PITLANE_SERVER"], ta.env["PITLANE_TOKEN"] = url, admin
		ta.env["LINEAR_API_KEY"] = linearTestKey
		ta.env["PITLANE_LINEAR_URL"], ta.env["PITLANE_LINEAR_UPLOADS_URL"] = fl.srv.URL+"/graphql", up
		return ta
	}
	run := func(args ...string) (*testApp, int) {
		ta := newApp()
		code := ta.run(append([]string{"issue", "import", "linear", "--team", "web", "--project", "web-app"}, args...)...)
		for _, s := range []string{ta.out.String(), ta.errb.String()} {
			if strings.Contains(s, linearTestKey) {
				t.Fatalf("the API key was printed: %s", s)
			}
		}
		return ta, code
	}
	c := client.New(client.Config{Server: url, Token: admin})
	ctx := context.Background()
	apply := func(spec api.ProjectSpec) {
		spec.Image = "registry.example.com/web:1"
		spec.Scopes = map[string]api.ScopeSpec{"unit": {Command: "make unit", Cost: api.Cost{CPUs: 1, Memory: "1GiB"}}}
		if err := c.Do(ctx, "projects.apply", map[string]string{"project": "web-app"}, nil, api.ApplyRequest{Spec: spec}, &api.ApplyResult{}); err != nil {
			t.Fatal(err)
		}
	}
	get := func(key string) api.Issue {
		var is api.Issue
		if err := c.Do(ctx, "issues.get", issuePath(key), nil, nil, &is); err != nil {
			t.Fatalf("%s: %v", key, err)
		}
		return is
	}

	// The project's key is WEBAPP (from its name), not WEB: refused, Linear never asked.
	apply(api.ProjectSpec{})
	ta, code := run()
	if code != ExitUsage || !strings.Contains(ta.errb.String(), "issue key is WEBAPP") || !strings.Contains(ta.errb.String(), "issues: {key: WEB}") || fl.requests != 0 {
		t.Fatalf("key mismatch: %d %s (linear requests %d)", code, ta.errb.String(), fl.requests)
	}
	// No API key: a usage error.
	ta = newApp()
	delete(ta.env, "LINEAR_API_KEY")
	if code := ta.run("issue", "import", "linear", "--team", "WEB", "--project", "web-app"); code != ExitUsage || !strings.Contains(ta.errb.String(), "LINEAR_API_KEY") {
		t.Fatalf("no key: %d %s", code, ta.errb.String())
	}
	apply(api.ProjectSpec{Issues: &api.IssuesSpec{Key: "WEB"}})

	// Dry run: a table and counts, nothing written, no image downloaded.
	ta, code = run("--dry-run")
	if code != 0 {
		t.Fatalf("dry run: %d %s", code, ta.errb.String())
	}
	for _, want := range []string{"WEB-1", "in_review", "WEB-2", "WEB-3", "WEB-5", "would import 4 issues", "with 3 comments and 4 images", "comment c4: it has no text"} {
		if !strings.Contains(ta.out.String(), want) {
			t.Errorf("dry run lacks %q:\n%s", want, ta.out.String())
		}
	}
	for _, k := range []string{"WEB-1", "WEB-5"} {
		if err := c.Do(ctx, "issues.get", issuePath(k), nil, nil, &api.Issue{}); !api.IsCode(err, api.CodeNotFound) {
			t.Fatalf("a dry run wrote %s: %v", k, err)
		}
	}
	if len(fl.uploads) != 0 || strings.Contains(ta.out.String(), "WEB-4") {
		t.Fatalf("a dry run fetched %v, or listed a completed issue", fl.uploads)
	}

	// The import.
	ta, code = run()
	if code != 0 {
		t.Fatalf("import: %d %s %s", code, ta.out.String(), ta.errb.String())
	}
	out := ta.out.String()
	for _, want := range []string{"WEB-1 created: 3 comments; 3 images", "WEB-2 created", "4 created, 0 updated, 0 unchanged; 3 comments and 3 images added",
		"WEB-3 image " + up + "org/n/notes.txt: not a PNG, JPEG, GIF or WebP image", "WEB-1 comment c4: it has no text"} {
		if !strings.Contains(out, want) {
			t.Errorf("import output lacks %q:\n%s", want, out)
		}
	}
	is := get("WEB-1")
	if is.Number != 1 || is.Title != "Dark mode toggle ignores the system setting" || is.Status != api.IssueInReview || is.Priority != api.PriorityHigh ||
		strings.Join(is.Labels, ",") != "Bug,ui" || is.Assignee == nil || is.Assignee.Name != "dev-b@example.com" || is.CreatedBy != "Dev C" ||
		!is.CreatedAt.Equal(t0) || !is.UpdatedAt.After(t0) || is.External == nil || is.External.System != "linear" || is.External.ID != "lin-WEB-1" ||
		is.External.URL != "https://linear.app/example-org/issue/WEB-1" || is.Body != one["description"] {
		t.Fatalf("WEB-1: %+v", is)
	}
	var comments []api.IssueActivity
	for _, e := range is.Activity {
		if e.Kind == api.ActComment {
			comments = append(comments, e)
		}
	}
	if len(comments) != 3 || comments[0].ExternalID != "c1" || comments[0].By != "dev-b@example.com" || comments[1].By != "Build bot" ||
		comments[2].By != "dev-a@example.com" || !comments[2].At.Equal(t0.Add(3*time.Minute)) {
		t.Fatalf("WEB-1 comments: %+v", comments)
	}
	captions := map[string]int{}
	for _, at := range is.Attachments {
		captions[at.Caption] = at.Round
		if at.Kind != api.AttachImage || at.ContentType != "image/png" {
			t.Errorf("attachment: %+v", at)
		}
	}
	if len(is.Attachments) != 3 || captions["linear: "+up+"org/a/shot.png"] != 0 || captions["linear: "+up+"org/c/c.png"] != comments[2].Seq ||
		len(captions) != 3 {
		t.Fatalf("WEB-1 attachments: %v", captions)
	}
	if got := get("WEB-2"); got.Status != api.IssueTodo || got.Priority != api.PriorityNone || got.CreatedBy != "dev-a@example.com" {
		t.Fatalf("WEB-2: %+v", got)
	}
	if got := get("WEB-3"); got.Status != api.IssueBacklog || got.Priority != api.PriorityLow || len(got.Attachments) != 0 {
		t.Fatalf("WEB-3: %+v", got)
	}
	if got := get("WEB-5"); got.Status != api.IssueInProgress || got.Priority != api.PriorityUrgent {
		t.Fatalf("WEB-5: %+v", got)
	}
	// The key went to the GraphQL API and the upload host only: the redirected image reached the
	// decoy without it, and the image linked from the decoy was never fetched.
	decoyMu.Lock()
	if len(decoyAuth) != 1 || decoyAuth[0] != "" {
		t.Fatalf("decoy requests' Authorization: %q", decoyAuth)
	}
	decoyMu.Unlock()
	for _, a := range fl.auth {
		if a != linearTestKey {
			t.Fatalf("Authorization %q", a)
		}
	}

	// A re-run changes nothing and adds nothing.
	revisions := map[string]int{}
	activity := map[string]int{}
	for _, k := range []string{"WEB-1", "WEB-2", "WEB-3", "WEB-5"} {
		got := get(k)
		revisions[k], activity[k] = got.Revision, len(got.Activity)
	}
	fetched := len(fl.uploads)
	ta, code = run()
	if code != 0 || !strings.Contains(ta.out.String(), "0 created, 0 updated, 4 unchanged; 0 comments and 0 images added") {
		t.Fatalf("re-run: %d %s", code, ta.out.String())
	}
	for k, rev := range revisions {
		if got := get(k); got.Revision != rev || len(got.Activity) != activity[k] || (k == "WEB-1" && len(got.Attachments) != 3) {
			t.Fatalf("re-run changed %s: %+v", k, got)
		}
	}
	// Only the image that is not one is fetched again (it was never attached).
	if len(fl.uploads) != fetched+1 {
		t.Fatalf("re-run fetched %v", fl.uploads[fetched:])
	}

	// Linear moves on: WEB-2 started, with a comment and an image; --state all brings WEB-4.
	fl.mu.Lock()
	two["state"] = map[string]any{"name": "In Progress", "type": "started"}
	two["updatedAt"] = t0.Add(5 * time.Hour).Format(time.RFC3339Nano)
	two["allComments"] = []any{linComment("c9", "Started ![s]("+up+"org/s/s.png)", t0.Add(5*time.Hour), linUser("Dev A", "dev-a@example.com"))}
	fl.mu.Unlock()
	ta, code = run("--state", "all", "--json")
	if code != 0 {
		t.Fatalf("all: %d %s %s", code, ta.out.String(), ta.errb.String())
	}
	var rep linearReport
	if err := json.Unmarshal([]byte(ta.out.String()), &rep); err != nil {
		t.Fatalf("--json: %v %s", err, ta.out.String())
	}
	if rep.Created != 1 || rep.Updated != 1 || rep.Unchanged != 3 || rep.Comments != 1 || rep.Attachments != 1 || len(rep.Issues) != 5 {
		t.Fatalf("all: %+v", rep)
	}
	for _, it := range rep.Issues {
		if it.Key == "WEB-2" && (it.Result != "updated" || !slices.Equal(it.Fields, []string{api.ActStatus}) || it.Comments != 1 || it.Attachments != 1) {
			t.Fatalf("WEB-2: %+v", it)
		}
	}
	if !strings.Contains(ta.errb.String(), "WEB-2 updated: status; 1 comment; 1 image") {
		t.Errorf("progress: %s", ta.errb.String())
	}
	if got := get("WEB-4"); got.Status != api.IssueDone || got.ClosedAt == nil || !got.ClosedAt.Equal(closedAt) || got.Priority != api.PriorityMedium {
		t.Fatalf("WEB-4: %+v", got)
	}
	if got := get("WEB-2"); got.Status != api.IssueInProgress || got.Comments != 1 || len(got.Attachments) != 1 || got.Attachments[0].Round != got.Activity[len(got.Activity)-1].Seq {
		t.Fatalf("WEB-2 after: %+v", got)
	}

	// Closed in Pitlane (say, by a merged pull request): a re-run leaves it closed while Linear
	// keeps its state.
	closeIt := api.IssueDone
	if err := c.Do(ctx, "issues.update", issuePath("WEB-5"), nil, api.IssueUpdate{Status: &closeIt}, &api.Issue{}); err != nil {
		t.Fatal(err)
	}
	if ta, code = run(); code != 0 || !strings.Contains(ta.out.String(), "WEB-5 unchanged") {
		t.Fatalf("re-run after a close in Pitlane: %d %s", code, ta.out.String())
	}
	if got := get("WEB-5"); got.Status != api.IssueDone || got.ClosedAt == nil {
		t.Fatalf("WEB-5 reopened: %+v", got)
	}
}

// An unknown team names the ones the key sees; a refused key says how to make one.
func TestIssueImportLinearErrors(t *testing.T) {
	url, admin := realServer(t)
	fl := &fakeLinear{t: t}
	fl.srv = httptest.NewServer(http.HandlerFunc(fl.serve))
	defer fl.srv.Close()
	c := client.New(client.Config{Server: url, Token: admin})
	spec := api.ProjectSpec{Image: "registry.example.com/web:1", Issues: &api.IssuesSpec{Key: "APP"},
		Scopes: map[string]api.ScopeSpec{"unit": {Command: "make unit", Cost: api.Cost{CPUs: 1, Memory: "1GiB"}}}}
	if err := c.Do(context.Background(), "projects.apply", map[string]string{"project": "web-app"}, nil, api.ApplyRequest{Spec: spec}, &api.ApplyResult{}); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{linearTestKey: "sees no team APP", "lin_api_wrong": "Linear refused the API key (HTTP 401)"} {
		ta := newTestApp(t, nil)
		ta.env["PITLANE_SERVER"], ta.env["PITLANE_TOKEN"], ta.env["LINEAR_API_KEY"] = url, admin, key
		ta.env["PITLANE_LINEAR_URL"], ta.env["PITLANE_LINEAR_UPLOADS_URL"] = fl.srv.URL+"/graphql", fl.uploadsURL()
		if code := ta.run("issue", "import", "linear", "--team", "APP", "--project", "web-app"); code != ExitUsage || !strings.Contains(ta.errb.String(), want) ||
			strings.Contains(ta.errb.String(), key) {
			t.Errorf("%s: %d %s", want, code, ta.errb.String())
		}
	}
	// The key never goes over plain http to anything but a loopback host.
	for name, v := range map[string]string{"PITLANE_LINEAR_URL": "http://linear.example.com/graphql", "PITLANE_LINEAR_UPLOADS_URL": "http://uploads.example.com/"} {
		ta := newTestApp(t, nil)
		ta.env["PITLANE_SERVER"], ta.env["PITLANE_TOKEN"], ta.env["LINEAR_API_KEY"] = url, admin, linearTestKey
		ta.env["PITLANE_LINEAR_URL"], ta.env["PITLANE_LINEAR_UPLOADS_URL"] = fl.srv.URL+"/graphql", fl.uploadsURL()
		ta.env[name] = v
		before := fl.requests
		if code := ta.run("issue", "import", "linear", "--team", "APP", "--project", "web-app"); code != ExitUsage ||
			!strings.Contains(ta.errb.String(), name+" must be https") || fl.requests != before {
			t.Errorf("%s=%s: %d %s", name, v, code, ta.errb.String())
		}
	}
	for _, args := range [][]string{{"issue", "import"}, {"issue", "import", "jira"}, {"issue", "import", "linear"}, {"issue", "import", "linear", "--team", "WEB", "--state", "closed"}} {
		ta := newTestApp(t, nil)
		ta.env["LINEAR_API_KEY"] = linearTestKey
		if code := ta.run(args...); code != ExitUsage {
			t.Errorf("%v: %d", args, code)
		}
	}
}

func TestLinearMapping(t *testing.T) {
	for _, c := range []struct{ typ, name, want string }{{"triage", "Triage", "backlog"}, {"backlog", "Backlog", "backlog"}, {"unstarted", "Todo", "todo"},
		{"started", "In Progress", "in_progress"}, {"started", "Code review", "in_review"}, {"completed", "Done", "done"}, {"canceled", "Duplicate", "cancelled"}} {
		if got, ok := linearStatus(c.typ, c.name); !ok || got != c.want {
			t.Errorf("%s/%s: %s", c.typ, c.name, got)
		}
	}
	for p, want := range []string{"none", "urgent", "high", "medium", "low"} {
		if got := linearPriority(float64(p)); got != want {
			t.Errorf("priority %d: %s", p, got)
		}
	}
	if got := oneLineCut("a\tb\nc "+strings.Repeat("é", 200), 20); len(got) > 20 || !strings.HasPrefix(got, "a b c é") || !strings.HasSuffix(got, "…") {
		t.Errorf("oneLineCut: %q (%d bytes)", got, len(got))
	}
}

// Linear's rate limit is waited out: Retry-After, the reset of an exhausted budget (a GraphQL
// RATELIMITED error with HTTP 400), else a backoff, each announced; a limit that outlasts the
// attempts, or resets too late, stops the run.
func TestIssueImportLinearRateLimit(t *testing.T) {
	url, admin := realServer(t)
	fl := &fakeLinear{t: t}
	fl.srv = httptest.NewServer(http.HandlerFunc(fl.serve))
	defer fl.srv.Close()
	c := client.New(client.Config{Server: url, Token: admin})
	spec := api.ProjectSpec{Image: "registry.example.com/web:1", Issues: &api.IssuesSpec{Key: "WEB"},
		Scopes: map[string]api.ScopeSpec{"unit": {Command: "make unit", Cost: api.Cost{CPUs: 1, Memory: "1GiB"}}}}
	if err := c.Do(context.Background(), "projects.apply", map[string]string{"project": "web-app"}, nil, api.ApplyRequest{Spec: spec}, &api.ApplyResult{}); err != nil {
		t.Fatal(err)
	}
	one := linIssue(1, "Dark mode toggle", "unstarted", "Todo", 0, time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC))
	one["description"] = "![shot](" + fl.uploadsURL() + "org/a/shot.png)"
	fl.issues = []map[string]any{one}
	ratelimited := `{"errors":[{"message":"Rate limit exceeded","extensions":{"code":"RATELIMITED"}}]}`

	run := func(limits ...fakeLimit) (*testApp, int, []time.Duration) {
		fl.mu.Lock()
		fl.limited = limits
		fl.mu.Unlock()
		ta := newTestApp(t, nil)
		ta.env["PITLANE_SERVER"], ta.env["PITLANE_TOKEN"], ta.env["LINEAR_API_KEY"] = url, admin, linearTestKey
		ta.env["PITLANE_LINEAR_URL"], ta.env["PITLANE_LINEAR_UPLOADS_URL"] = fl.srv.URL+"/graphql", fl.uploadsURL()
		var waits []time.Duration
		ta.Sleep = func(ctx context.Context, d time.Duration) error {
			waits = append(waits, d)
			return nil
		}
		code := ta.run("issue", "import", "linear", "--team", "WEB", "--project", "web-app")
		return ta, code, waits
	}

	reset := strconv.FormatInt(time.Now().Add(30*time.Second).UnixMilli(), 10)
	ta, code, waits := run(fakeLimit{kind: "api", status: http.StatusTooManyRequests, header: map[string]string{"Retry-After": "7"}},
		fakeLimit{kind: "api", status: http.StatusBadRequest, body: ratelimited,
			header: map[string]string{"X-RateLimit-Requests-Remaining": "0", "X-RateLimit-Requests-Reset": reset, "X-RateLimit-Complexity-Remaining": "900"}},
		fakeLimit{kind: "upload", status: http.StatusTooManyRequests})
	if code != 0 || len(waits) != 3 || waits[0] != 7*time.Second || waits[1] < 25*time.Second || waits[1] > 31*time.Second ||
		waits[2] < linearBackoff || waits[2] >= linearBackoff*3/2 {
		t.Fatalf("waits: %d %v %s %s", code, waits, ta.out.String(), ta.errb.String())
	}
	if !strings.Contains(ta.errb.String(), "Linear's rate limit (API): waiting 7s, then attempt 2 of 5") ||
		!strings.Contains(ta.errb.String(), "Linear's rate limit (image): waiting") {
		t.Errorf("progress: %s", ta.errb.String())
	}
	var is api.Issue
	if err := c.Do(context.Background(), "issues.get", issuePath("WEB-1"), nil, nil, &is); err != nil || len(is.Attachments) != 1 {
		t.Fatalf("imported after the waits: %+v %v", is, err)
	}

	var always []fakeLimit
	for range linearAttempts {
		always = append(always, fakeLimit{kind: "api", status: http.StatusTooManyRequests})
	}
	if ta, code, waits := run(always...); code != ExitUsage || len(waits) != linearAttempts-1 || !strings.Contains(ta.errb.String(), "still limited after 5 attempts") {
		t.Fatalf("a lasting limit: %d %v %s", code, waits, ta.errb.String())
	}
	if ta, code, waits := run(fakeLimit{kind: "api", status: http.StatusTooManyRequests, header: map[string]string{"Retry-After": "3600"}}); code != ExitUsage ||
		len(waits) != 0 || !strings.Contains(ta.errb.String(), "it resets at") {
		t.Fatalf("a late reset: %d %v %s", code, waits, ta.errb.String())
	}
}
