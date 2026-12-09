package server

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/markimg"
	"github.com/sunamity/pitlane/internal/vcs/vcstest"
)

// pageShot is a 400×240 PNG: a light page with a dark panel in its lower half.
func pageShot() (*image.RGBA, []byte) {
	img := image.NewRGBA(image.Rect(0, 0, 400, 240))
	for y := range 240 {
		for x := range 400 {
			c := color.RGBA{R: 0xfa, G: 0xfa, B: 0xfa, A: 0xff}
			if y >= 120 {
				c = color.RGBA{R: 0x20, G: 0x20, B: 0x24, A: 0xff}
			}
			img.SetRGBA(x, y, c)
		}
	}
	var b bytes.Buffer
	png.Encode(&b, img)
	return img, b.Bytes()
}

// TestApprovalMarks: the owner requests changes with marks on a screenshot; the server checks
// them (the round's screenshots only, coordinates within it, the text's and count's limits),
// draws them on a copy of the screenshot served with the screenshot's visibility, gives both to
// the agent's poll and lists them in the pull request comment. No bearer token and no read login
// decides with marks; deleting the screenshot deletes its marked copy.
func TestApprovalMarks(t *testing.T) {
	h, gh := newApprovalHarness(t, nil)
	reader := h.token("viewer", "read")
	agent := h.token("agent", "operate")
	ops := h.token("owner", "operate")
	sha := strings.Repeat("a", 40)
	gh.Do(func(f *vcstest.Fake) {
		f.PRs = []vcstest.PR{{Number: 7, Title: "feat: inbox", Author: "dev-a", HeadRef: "feat/inbox", HeadSHA: sha, BaseRef: "main", State: "open", Updated: time.Now()}}
	})
	p, err := h.srv.store.Project(context.Background(), api.DefaultOrg, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.srv.vcs.SyncNow(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	src, raw := pageShot()
	shot := h.attach(agent, "pr:7", url.Values{"variant": {"dark"}, "role": {"after"}, "caption": {"Inbox @dev-a"}}, raw)
	other := h.attach(agent, "pr:7", url.Values{"caption": {"Settings"}}, pngOf(color.White))
	elsewhere := h.attach(agent, "pr:8", url.Values{"caption": {"Another"}}, pngOf(color.White))
	var a api.Approval
	h.call("POST", approvalPath("pr:7", "/request"), agent, api.ApprovalRequest{Summary: "Inbox"}, &a)

	marks := []api.ApprovalMark{
		{Attachment: shot.ID, X: 0.25, Y: 0.25, W: 0.5, H: 0.5, Text: "The review link is weirdly hanging there"},
		{Attachment: shot.ID, Shape: api.MarkArrow, Points: [][2]float64{{0.9, 0.9}, {0.8, 0.8}}, Text: "this box is a mess,\nsee @dev-a"},
	}
	seen := api.DecideRequest{Decision: "changes_requested", Request: a.Request, Evidence: a.Evidence, HeadSHA: a.HeadSHA, Marks: marks}
	// No bearer token decides, with marks or without; nor a read login.
	for _, tok := range []string{agent, ops, h.admin} {
		h.fail("POST", approvalPath("pr:7", "/decide"), tok, seen, api.CodePersonRequired)
	}
	resp, data := h.login(reader).decide("pr:7", seen)
	h.wantError("a read login decides", resp, data, api.CodeForbidden)

	owner := h.login(ops)
	with := func(ms ...api.ApprovalMark) api.DecideRequest { d := seen; d.Marks = ms; return d }
	for name, d := range map[string]api.DecideRequest{
		"another subject's screenshot": with(api.ApprovalMark{Attachment: elsewhere.ID, X: 0.1, Y: 0.1, W: 0.1, H: 0.1, Text: "x"}),
		"off the screenshot":           with(api.ApprovalMark{Attachment: shot.ID, X: 0.5, Y: 0.1, W: 0.6, H: 0.1, Text: "x"}),
		"too long a text":              with(api.ApprovalMark{Attachment: shot.ID, X: 0.1, Y: 0.1, W: 0.1, H: 0.1, Text: strings.Repeat("x", api.MarkTextMax+1)}),
		"too many": with(func() []api.ApprovalMark {
			ms := make([]api.ApprovalMark, api.MaxMarks+1)
			for i := range ms {
				ms[i] = api.ApprovalMark{Attachment: shot.ID, X: 0.1, Y: 0.1, W: 0.1, H: 0.1, Text: "x"}
			}
			return ms
		}()...),
	} {
		resp, data := owner.decide("pr:7", d)
		h.wantError(name, resp, data, api.CodeBadRequest)
	}
	// Refused decisions leave no marked files behind.
	files, _ := filepath.Glob(filepath.Join(h.srv.attachmentsDir(), api.DefaultOrg, "demo", "*"))
	if len(files) != 3 {
		t.Fatalf("files after refused decisions: %v", files)
	}

	resp, data = owner.decide("pr:7", seen)
	var decided api.Approval
	if json.Unmarshal(data, &decided); resp.StatusCode != 200 || decided.State != api.ApprovalChangesRequested {
		t.Fatalf("decided: %d %s", resp.StatusCode, data)
	}
	d := decided.Decision
	if len(d.Marks) != 2 || d.Marks[0].N != 1 || d.Marks[1].N != 2 || d.Marks[0].Screenshot != `"Inbox @dev-a" (after, dark)` || len(d.Marked) != 1 {
		t.Fatalf("the decision's marks: %+v", d)
	}
	mi := d.Marked[0]
	if mi.Attachment != shot.ID || len(mi.Marks) != 2 || !strings.HasPrefix(mi.Path, "/v1/attachments/"+shot.ID+"/marked/") || mi.Size == 0 {
		t.Fatalf("marked: %+v", mi)
	}

	// The agent's poll has them, in the decision and in the history.
	var polled api.Approval
	h.call("GET", approvalPath("pr:7", "?wait_ms=1000&round=1"), agent, nil, &polled)
	last := polled.History[len(polled.History)-1]
	if polled.Decision == nil || len(polled.Decision.Marks) != 2 || last.Kind != api.EntryDecided || len(last.Marks) != 2 || len(last.Marked) != 1 ||
		last.Marked[0].Path != mi.Path || !strings.Contains(polled.Notice, "marks") {
		t.Fatalf("the agent's poll: %+v", polled)
	}

	// The marked PNG: the box's border drawn, the rest as the screenshot had it, a label.
	resp, body := h.do("GET", mi.Path, agent, nil)
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "image/png" || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("marked: %d %v", resp.StatusCode, resp.Header)
	}
	img, err := png.Decode(bytes.NewReader(body))
	if err != nil || img.Bounds() != src.Bounds() {
		t.Fatalf("marked png: %v %v", err, img)
	}
	same := func(x, y int) bool {
		r1, g1, b1, _ := img.At(x, y).RGBA()
		r2, g2, b2, _ := src.At(x, y).RGBA()
		return r1 == r2 && g1 == g2 && b1 == b2
	}
	for _, pt := range [][2]int{{100, 90}, {100, 150}, {300, 90}} { // the box's left and right edges, on light and dark
		if same(pt[0], pt[1]) {
			t.Errorf("the box's edge at %v is not drawn", pt)
		}
	}
	for _, pt := range [][2]int{{200, 120}, {10, 10}, {390, 10}, {150, 200}, {10, 230}} { // inside the box, and away from the marks
		if !same(pt[0], pt[1]) {
			t.Errorf("%v changed", pt)
		}
	}
	label := markimg.LabelBox(d.Marks[0], 400, 240)
	drawn := 0
	for y := label.Min.Y; y < label.Max.Y; y++ {
		for x := label.Min.X; x < label.Max.X; x++ {
			if !same(x, y) {
				drawn++
			}
		}
	}
	if drawn < label.Dx()*label.Dy()/2 {
		t.Errorf("label 1 at %v: %d pixels drawn", label, drawn)
	}

	// Visible as the screenshot is: not to read below vcs.expose, then with expose read.
	h.fail("GET", mi.Path, reader, nil, api.CodeForbidden)
	h.fail("GET", "/v1/attachments/"+other.ID+"/marked/"+strings.TrimPrefix(mi.Path, "/v1/attachments/"+shot.ID+"/marked/"), ops, nil, api.CodeNotFound)
	h.fail("GET", "/v1/attachments/"+shot.ID+"/marked/999", ops, nil, api.CodeNotFound)
	h.fail("GET", "/v1/attachments/"+shot.ID+"/marked/x", ops, nil, api.CodeBadRequest)

	// The pull request comment lists the marks with their numbers and screenshot, mentioning nobody.
	waitUntil(t, func() bool {
		var n int
		gh.Do(func(f *vcstest.Fake) { n = len(f.Comments) })
		return n == 1
	})
	gh.Do(func(f *vcstest.Fake) {
		c := f.Comments[0].Body
		for _, want := range []string{"**Changes requested**", "On the screenshots:", "1. `\"Inbox @dev-a\" (after, dark)`: `The review link is weirdly hanging there`",
			"2. `\"Inbox @dev-a\" (after, dark)`: `this box is a mess, see @dev-a`"} {
			if !strings.Contains(c, want) {
				t.Errorf("no %q in the comment:\n%s", want, c)
			}
		}
		if out := outsideCode(c); strings.Contains(out, "@") || strings.Contains(out, "![") {
			t.Errorf("the comment mentions or embeds: %s", c)
		}
	})

	h.applyVCS("read")
	if resp, _ := h.do("GET", mi.Path, reader, nil); resp.StatusCode != 200 {
		t.Fatalf("read with expose read: %d", resp.StatusCode)
	}
	// Deleting the screenshot (operate, from a decided round) deletes its marked copy.
	files, _ = filepath.Glob(filepath.Join(h.srv.attachmentsDir(), api.DefaultOrg, "demo", "*"))
	if len(files) != 4 {
		t.Fatalf("files with the marked copy: %v", files)
	}
	h.call("DELETE", "/v1/attachments/"+shot.ID, ops, nil, &api.Attachment{})
	files, _ = filepath.Glob(filepath.Join(h.srv.attachmentsDir(), api.DefaultOrg, "demo", "*"))
	if len(files) != 2 {
		t.Fatalf("files after deleting the screenshot: %v", files)
	}
	h.fail("GET", mi.Path, ops, nil, api.CodeNotFound)

	// Approving with a mark: a note; the retention sweep keeps marked files.
	h.attach(agent, "pr:7", url.Values{"caption": {"Inbox, again"}}, raw)
	h.call("POST", approvalPath("pr:7", "/request"), agent, api.ApprovalRequest{Summary: "Inbox, tidied"}, &a)
	resp, data = owner.decide("pr:7", api.DecideRequest{Decision: "approved", Request: a.Request, Evidence: a.Evidence, HeadSHA: a.HeadSHA,
		Marks: []api.ApprovalMark{{Attachment: a.Attachments[len(a.Attachments)-1].ID, X: 0.1, Y: 0.1, W: 0.2, H: 0.2, Text: "nit: a little more space"}}})
	if json.Unmarshal(data, &decided); resp.StatusCode != 200 || decided.State != api.ApprovalApproved || len(decided.Decision.Marked) != 1 {
		t.Fatalf("approved with a note: %d %s", resp.StatusCode, data)
	}
	marked := filepath.Join(h.srv.attachmentsDir(), api.DefaultOrg, "demo", decided.Decision.Marked[0].File)
	if decided.Decision.Marked[0].File != "" {
		t.Fatal("the marked file's name is server-internal")
	}
	files, _ = filepath.Glob(filepath.Join(h.srv.attachmentsDir(), api.DefaultOrg, "demo", "*"))
	old := time.Now().Add(-48 * time.Hour)
	for _, f := range files {
		os.Chtimes(f, old, old)
	}
	h.srv.retainApprovals(context.Background(), api.DefaultOrg, api.Settings{}, time.Now())
	after, _ := filepath.Glob(filepath.Join(h.srv.attachmentsDir(), api.DefaultOrg, "demo", "*"))
	if len(after) != len(files) {
		t.Fatalf("the sweep removed files rows name: %v -> %v (%s)", files, after, marked)
	}
}

// outsideCode is markdown without its code spans (fenced by single backticks), where GitHub
// makes mentions and links.
func outsideCode(md string) string {
	var b strings.Builder
	for i, part := range strings.Split(md, "`") {
		if i%2 == 0 {
			b.WriteString(part)
		}
	}
	return b.String()
}

// The pull request comment stays under GitHub's 65,536 characters with the most and the longest
// marks and comment there may be, @ escaped five times over: the marks that do not fit are
// counted. Marks' text and screenshot names are code: no link, mention or reference.
func TestDecisionCommentBounded(t *testing.T) {
	long := strings.Repeat("@x\n", api.ApprovalCommentMax/3)
	d := &api.ApprovalDecision{Decision: api.ApprovalChangesRequested, Comment: long, HeadSHA: "0123456789abcdef"}
	for i := range api.MaxMarks {
		d.Marks = append(d.Marks, api.ApprovalMark{N: i + 1, Screenshot: `"Inbox" (after, dark)`, Text: strings.Repeat("@", api.MarkTextMax)})
	}
	c := decisionComment(api.Approval{Decision: d})
	if len(c) > commentBodyMax || utf8.RuneCountInString(c) > 65536 {
		t.Fatalf("comment of %d bytes", len(c))
	}
	if !strings.Contains(c, "\n1. `\"Inbox\" (after, dark)`: `@@@") || !regexp.MustCompile(`…and \d+ more marks, see the approval in Pitlane\.$`).MatchString(c) {
		t.Fatalf("comment: %s…%s", c[:200], c[len(c)-200:])
	}
	if strings.Contains(outsideCode(c), "@") {
		t.Fatal("a mention outside code")
	}

	// A few marks with links, references and backticks in them: all in code, and all listed.
	d = &api.ApprovalDecision{Decision: api.ApprovalApproved, Marks: []api.ApprovalMark{
		{N: 1, Screenshot: `"Docs https://example.com" (after, light)`, Text: "see https://example.com/a #123, commit abc1234def and owner/repo#4"},
		{N: 2, Screenshot: "`x`", Text: "a `tick` and `` two"},
		{N: 3, Screenshot: "y"},
	}}
	c = decisionComment(api.Approval{Decision: d})
	for _, want := range []string{
		"\n1. `\"Docs https://example.com\" (after, light)`: `see https://example.com/a #123, commit abc1234def and owner/repo#4`",
		"\n2. `` `x` ``: ```a `tick` and `` two```",
		"\n3. `y`: (no comment)",
	} {
		if !strings.Contains(c, want) {
			t.Errorf("no %q in:\n%s", want, c)
		}
	}
	if strings.Contains(c, "more marks") {
		t.Errorf("marks counted as left out:\n%s", c)
	}
}

// A decision with marks that would be refused (stale, by its requester, on a screenshot of
// another round) is refused before any screenshot is drawn; one that is recorded draws each
// marked screenshot once.
func TestApprovalMarksDrawnForADecisionOnly(t *testing.T) {
	h, gh := newApprovalHarness(t, nil)
	agent := h.token("agent", "operate")
	ops := h.token("owner", "operate")
	sha := strings.Repeat("a", 40)
	gh.Do(func(f *vcstest.Fake) {
		f.PRs = []vcstest.PR{{Number: 7, Title: "feat: inbox", Author: "dev-a", HeadRef: "feat/inbox", HeadSHA: sha, BaseRef: "main", State: "open", Updated: time.Now()}}
	})
	p, err := h.srv.store.Project(context.Background(), api.DefaultOrg, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.srv.vcs.SyncNow(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	_, raw := pageShot()
	shot := h.attach(agent, "pr:7", url.Values{"caption": {"Inbox"}}, raw)
	elsewhere := h.attach(agent, "pr:8", url.Values{"caption": {"Another"}}, raw)
	var a api.Approval
	h.call("POST", approvalPath("pr:7", "/request"), agent, api.ApprovalRequest{Summary: "Inbox"}, &a)
	ok := api.DecideRequest{Decision: "changes_requested", Request: a.Request, Evidence: a.Evidence, HeadSHA: a.HeadSHA,
		Marks: []api.ApprovalMark{{Attachment: shot.ID, X: 0.1, Y: 0.1, W: 0.5, H: 0.5, Text: "here"}}}
	owner := h.login(ops)
	refused := []struct {
		name string
		by   *browser
		d    api.DecideRequest
		code string
	}{
		{"another request", owner, func() api.DecideRequest { d := ok; d.Request++; return d }(), api.CodeConflict},
		{"other evidence", owner, func() api.DecideRequest { d := ok; d.Evidence++; return d }(), api.CodeConflict},
		{"an old head", owner, func() api.DecideRequest { d := ok; d.HeadSHA = strings.Repeat("b", 40); return d }(), api.CodeConflict},
		{"another round's screenshot", owner, func() api.DecideRequest {
			d := ok
			d.Marks = append([]api.ApprovalMark{{Attachment: elsewhere.ID, X: 0.1, Y: 0.1, W: 0.1, H: 0.1}}, ok.Marks...)
			return d
		}(), api.CodeBadRequest},
		{"its requester", h.login(agent), ok, api.CodeForbidden},
	}
	for _, r := range refused {
		resp, data := r.by.decide("pr:7", r.d)
		h.wantError(r.name, resp, data, r.code)
	}
	if n := h.srv.renders.Load(); n != 0 {
		t.Fatalf("%d screenshots drawn for refused decisions", n)
	}
	resp, data := owner.decide("pr:7", ok)
	var decided api.Approval
	if json.Unmarshal(data, &decided); resp.StatusCode != 200 || len(decided.Decision.Marked) != 1 {
		t.Fatalf("decided: %d %s", resp.StatusCode, data)
	}
	if n := h.srv.renders.Load(); n != 1 {
		t.Fatalf("%d screenshots drawn, want 1", n)
	}
}
