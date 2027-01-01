package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/markimg"
	"github.com/sunamity/pitlane/internal/store"
	"github.com/sunamity/pitlane/internal/vcs"
)

// Approvals (architecture, "Approvals"). Attachment files live under
// attachments/<org>/<project>/<file> in the data dir, each under a random name of its own; their
// rows say which subject they belong to. A file is accepted only when its first bytes are those
// of a png, jpeg, webp, gif, mp4 or webm, whatever the uploader says it is, and it is served back
// with that type, inline, under a sandboxing CSP.

// Upload rate limit per token: attachBurst uploads at once, then one every attachRefill.
const (
	attachBurst  = 30
	attachRefill = 2 * time.Second
)

func (s *Server) attachmentsDir() string { return filepath.Join(s.opts.DataDir, "attachments") }

// attachmentFile is where a stored attachment's file is ("" for a link, or a name that is not
// a plain file name).
func (s *Server) attachmentFile(org string, a api.Attachment) string {
	if a.File == "" || filepath.Base(a.File) != a.File || strings.HasPrefix(a.File, ".") {
		return ""
	}
	return filepath.Join(s.attachmentsDir(), org, a.Project, a.File)
}

// approvalSubject reads the project and subject of an approvals.* path.
func (s *Server) approvalSubject(c *call) (api.Project, string, error) {
	p, err := s.store.Project(c.r.Context(), c.org(), c.r.PathValue("project"))
	if err != nil {
		return p, "", err
	}
	subject := c.r.PathValue("subject")
	if _, _, err := api.ParseSubject(subject); err != nil {
		return p, "", err
	}
	return p, subject, nil
}

// approvalVisible reports whether the caller may read a subject's approval: within the
// project's vcs.expose scope (like work.list), or as one who requested it or attached to it,
// so an agent below vcs.expose reads the decision on its own request.
func (s *Server) approvalVisible(c *call, p api.Project, subject string) (bool, error) {
	if workVisible(c, p) {
		return true, nil
	}
	ps, err := s.store.Participants(c.r.Context(), c.org(), p.Name, subject)
	return slices.ContainsFunc(ps, func(n string) bool { return api.SameSubmitter(n, c.p.Name) }), err
}

// belowExpose is the caller's name when it is below the project's vcs.expose ("" otherwise): it
// writes only to subjects it alone takes part in (the store checks, in its transaction), never
// to a pull request's (whose data it may not see), and sees only what it supplied
// (api.WithoutHostData).
func belowExpose(c *call, p api.Project, subject string) (string, error) {
	if workVisible(c, p) {
		return "", nil
	}
	if pr, _, _ := api.ParseSubject(subject); pr > 0 {
		return "", api.E(api.CodeForbidden, "use branch:<name> with head_sha, or ask an admin to set vcs.expose: read in project "+p.Name,
			"the pull requests of project %s are visible to %s and above; %s may ask for approval of a branch only", p.Name, p.Spec.VCS.ExposeScope(), c.p.Name)
	}
	return c.p.Name, nil
}

// approvalHidden is workHidden for a subject's approval: forbidden unless approvalVisible.
func (s *Server) approvalHidden(c *call, p api.Project, subject string) error {
	if ok, err := s.approvalVisible(c, p, subject); ok || err != nil {
		return err
	}
	return workHidden(c, p)
}

// shownApproval is an approval as the caller sees it: below the project's vcs.expose (a
// participant) without what was synced from the repository host, else with the branch's page on
// it, which the store cannot fill.
func (s *Server) shownApproval(c *call, p api.Project, a api.Approval) api.Approval {
	if !workVisible(c, p) {
		return api.WithoutHostData(a, c.p.Name)
	}
	if v := p.Spec.VCS; v != nil && a.URL == "" && a.Branch != "" {
		a.URL = vcs.BranchURL(s.opts.GitHubAPIURL, v.Repo, a.Branch)
	}
	return a
}

// approvalStates maps approvals.list's state filter to states.
func approvalStates(v string) ([]string, error) {
	switch v {
	case "", api.ApprovalPending, "stale":
		return []string{api.ApprovalPending}, nil
	case "decided":
		return []string{api.ApprovalApproved, api.ApprovalChangesRequested}, nil
	case api.ApprovalApproved, api.ApprovalChangesRequested, api.ApprovalDraft:
		return []string{v}, nil
	case "all":
		return nil, nil
	}
	return nil, api.E(api.CodeBadRequest, "", "state %q: want pending, stale, decided, draft or all", v)
}

func (s *Server) approvalsList(c *call) (any, error) {
	ctx, org, q := c.r.Context(), c.org(), c.r.URL.Query()
	states, err := approvalStates(q.Get("state"))
	if err != nil {
		return nil, err
	}
	limit, err := queryInt(c, "limit", 200)
	if err != nil {
		return nil, err
	}
	f := store.ApprovalFilter{Project: q.Get("project"), States: states, StaleOnly: q.Get("state") == "stale", Subject: q.Get("subject"), Before: q.Get("before"), Limit: int(limit)}
	projects := map[string]api.Project{}
	if f.Project != "" {
		p, err := s.store.Project(ctx, org, f.Project)
		if err != nil {
			return nil, err
		}
		projects[p.Name] = p
	} else {
		ps, err := s.store.Projects(ctx, org)
		if err != nil {
			return nil, err
		}
		for _, p := range ps {
			projects[p.Name] = p
		}
	}
	// Below a project's vcs.expose, only the subjects the caller asked about or attached to.
	f.Visible = []string{}
	for _, p := range projects {
		if workVisible(c, p) {
			f.Visible = append(f.Visible, p.Name)
		}
	}
	if len(f.Visible) < len(projects) {
		f.Participant = c.p.Name
	}
	as, err := s.store.Approvals(ctx, org, f)
	if err != nil {
		return nil, err
	}
	out := make([]api.Approval, 0, len(as))
	for _, a := range as {
		if p, ok := projects[a.Project]; ok {
			out = append(out, s.shownApproval(c, p, a))
		}
	}
	return out, nil
}

func (s *Server) approvalsGet(c *call) (any, error) {
	p, subject, err := s.approvalSubject(c)
	if err != nil {
		return nil, err
	}
	if err := s.approvalHidden(c, p, subject); err != nil {
		return nil, err
	}
	wait, err := waitParam(c)
	if err != nil {
		return nil, err
	}
	round, err := queryInt(c, "round", 0)
	if err != nil {
		return nil, err
	}
	// Wait for a decision, or for the approval to move on: with round, until withdrawal or the next round
	// (a waiter on its round ignores new requests and evidence in it); else any change.
	ctx, org := c.r.Context(), c.org()
	var start store.ApprovalPosition
	err = s.poll(ctx, wait, func() (bool, error) {
		pos, err := s.store.ApprovalState(ctx, org, p.Name, subject)
		if start == (store.ApprovalPosition{}) {
			start = pos
		}
		moved := pos != start
		if round > 0 {
			moved = pos.Round != int(round) || pos.State == api.ApprovalDraft
		}
		return err != nil || api.Decided(pos.State) || moved, err
	})
	if err != nil {
		return nil, err
	}
	a, err := s.store.Approval(ctx, org, p.Name, subject)
	if err != nil {
		return nil, err
	}
	return s.shownApproval(c, p, a), nil
}

// agentOf is the agent session the standard agent labels of a request name, each value cut to
// 200 bytes.
func agentOf(labels map[string]string) *api.WorkAgent {
	cut := map[string]string{}
	for k, v := range labels {
		cut[k] = v[:min(len(v), 200)]
	}
	return api.AgentFromLabels(cut)
}

func (s *Server) approvalsRequest(c *call) (any, error) {
	p, subject, err := s.approvalSubject(c)
	if err != nil {
		return nil, err
	}
	only, err := belowExpose(c, p, subject)
	if err != nil {
		return nil, err
	}
	var req api.ApprovalRequest
	if err := decode(c, &req, maxJSON); err != nil {
		return nil, err
	}
	if only != "" && req.HeadSHA == "" {
		// The server would take the head from the host, which this caller may not see.
		return nil, api.E(api.CodeBadRequest, "send head_sha: the commit the evidence shows (git rev-parse HEAD)",
			"below vcs.expose of project %s, a request names its commit", p.Name)
	}
	a, err := s.store.RequestApproval(c.r.Context(), c.org(), store.ApprovalInput{Project: p.Name, Subject: subject, Summary: req.Summary,
		Title: req.Title, HeadSHA: req.HeadSHA, Agent: agentOf(req.Labels), Actor: c.p.Name, Only: only})
	if err != nil {
		return nil, err
	}
	return s.shownApproval(c, p, a), nil
}

func (s *Server) approvalsWithdraw(c *call) (any, error) {
	p, subject, err := s.approvalSubject(c)
	if err != nil {
		return nil, err
	}
	if err := s.approvalHidden(c, p, subject); err != nil {
		return nil, err
	}
	var req api.WithdrawRequest
	if err := decode(c, &req, maxJSON); err != nil {
		return nil, err
	}
	a, err := s.store.WithdrawApproval(c.r.Context(), c.org(), p.Name, subject, req, c.p.Name, api.ScopeAllows(c.p.Scopes, api.ScopeAdmin))
	if err != nil {
		return nil, err
	}
	return s.shownApproval(c, p, a), nil
}

func (s *Server) approvalsDecide(c *call) (any, error) {
	p, subject, err := s.approvalSubject(c)
	if err != nil {
		return nil, err
	}
	if err := s.approvalHidden(c, p, subject); err != nil {
		return nil, err
	}
	var req api.DecideRequest
	if err := decode(c, &req, maxJSON); err != nil {
		return nil, err
	}
	req, err = store.CheckDecision(req)
	if err != nil {
		return nil, err
	}
	ctx, org := c.r.Context(), c.org()
	var lim store.AttachLimits
	if len(req.Marks) > 0 {
		// Drawing the marks is the costly part: only for a decision that would be recorded now
		// (DecideApproval checks again, atomically, when it records it).
		if err := s.store.CheckDecide(ctx, org, p.Name, subject, req, c.p.Name); err != nil {
			return nil, err
		}
		st, err := s.store.Settings(ctx, org)
		if err != nil {
			return nil, err
		}
		_, lim.Project, lim.Total = store.AttachmentLimits(st)
		// The marked screenshots, drawn before the decision is recorded: it names their files.
		if req.Marked, err = s.renderMarks(c, p, subject, req.Marks); err != nil {
			return nil, err
		}
	}
	a, err := s.store.DecideApproval(ctx, org, p.Name, subject, req, lim, c.p.Name)
	// The files no decision names: all of them when it was refused, those over the caps when not.
	var named []api.MarkedImage
	if err == nil && a.Decision != nil {
		named = a.Decision.Marked
	}
	s.removeAttachmentFiles(org, unnamedFiles(p.Name, req.Marked, named))
	if err != nil {
		return nil, err
	}
	s.commentDecision(p, a)
	return s.shownApproval(c, p, a), nil
}

// unnamedFiles are the files of the marked screenshots drawn that the decision does not name, as
// attachments of project, for removeAttachmentFiles.
func unnamedFiles(project string, drawn, named []api.MarkedImage) []api.Attachment {
	var out []api.Attachment
	for _, m := range drawn {
		if !slices.ContainsFunc(named, func(n api.MarkedImage) bool { return n.Attachment == m.Attachment }) {
			out = append(out, api.Attachment{Project: project, File: m.File})
		}
	}
	return out
}

// renderConcurrency is how many marked screenshots the server draws at once: each takes up to
// a few hundred MiB while it does (markimg.MaxPixels).
const renderConcurrency = 2

// renderMarks draws marks on the screenshots of the subject's current round they name, each
// into a PNG of its own in the project's attachment directory, at most renderConcurrency at once
// server-wide. A screenshot that cannot be drawn on (gone from disk, not decodable, too large)
// gets no marked copy: its marks still go with the decision. Marks naming other attachments are
// the store's to refuse. It fails only when the request ends while it waits.
func (s *Server) renderMarks(c *call, p api.Project, subject string, marks []api.ApprovalMark) ([]api.MarkedImage, error) {
	ctx, org := c.r.Context(), c.org()
	ap, err := s.store.Approval(ctx, org, p.Name, subject)
	if err != nil {
		return nil, nil
	}
	var out []api.MarkedImage
	for _, at := range ap.Attachments {
		var on []api.ApprovalMark
		for _, m := range marks {
			if m.Attachment == at.ID {
				on = append(on, m)
			}
		}
		if len(on) == 0 || at.Kind != api.AttachImage || !at.Stored() {
			continue
		}
		select {
		case s.renderSlots <- struct{}{}:
		case <-ctx.Done():
			s.removeAttachmentFiles(org, unnamedFiles(p.Name, out, nil))
			return nil, ctx.Err()
		}
		s.renders.Add(1)
		m, err := s.renderMarked(org, at, on)
		<-s.renderSlots
		if err != nil {
			s.log.Warn("approvals: drawing marks on a screenshot", "project", p.Name, "attachment", at.ID, "err", err)
			continue
		}
		out = append(out, m)
	}
	return out, nil
}

// renderMarked draws marks on attachment at into a new file next to it.
func (s *Server) renderMarked(org string, at api.Attachment, marks []api.ApprovalMark) (api.MarkedImage, error) {
	src, err := os.Open(s.attachmentFile(org, at))
	if err != nil {
		return api.MarkedImage{}, err
	}
	defer src.Close()
	tmpDir := filepath.Join(s.attachmentsDir(), ".tmp")
	if err := os.MkdirAll(tmpDir, 0o750); err != nil {
		return api.MarkedImage{}, err
	}
	f, err := os.CreateTemp(tmpDir, "marked-*")
	if err != nil {
		return api.MarkedImage{}, err
	}
	defer os.Remove(f.Name()) // a no-op once renamed into place
	err = markimg.Render(f, src, marks)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return api.MarkedImage{}, err
	}
	info, err := os.Stat(f.Name())
	if err != nil {
		return api.MarkedImage{}, err
	}
	m := api.MarkedImage{Attachment: at.ID, File: newSecret("")[:24] + ".png", Size: info.Size()}
	return m, os.Rename(f.Name(), filepath.Join(s.attachmentsDir(), org, at.Project, m.File))
}

// commentTimeout bounds posting a decision to the pull request.
const commentTimeout = 30 * time.Second

// commentDecision posts the decision as a comment on the pull request, in the background and
// best-effort, when serve.yaml names github_write_token_file and the approval is a pull
// request's of a project with vcs.
func (s *Server) commentDecision(p api.Project, a api.Approval) {
	if s.opts.GitHubWriteTokenFile == "" || p.Spec.VCS == nil || a.PR == 0 || a.Decision == nil {
		return
	}
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		token, err := vcs.ReadTokenFile(s.opts.GitHubWriteTokenFile, "github_write_token_file")
		if err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), commentTimeout)
			defer cancel()
			err = vcs.Comment(ctx, s.httpClient, s.opts.GitHubAPIURL, p.Spec.VCS.Repo, token, a.PR, decisionComment(a))
		}
		if err != nil {
			s.log.Warn("approvals: commenting the decision on the pull request", "project", p.Name, "pr", a.PR, "err", err)
		}
	}()
}

// Bounds of a decision's pull request comment, in bytes (at least its characters): GitHub refuses
// a body over 65,536 characters. The decider's comment takes at most commentQuoteMax of it, then
// marks are listed while they fit.
const (
	commentBodyMax  = 60_000
	commentQuoteMax = 40_000
)

// decisionComment is the pull request comment of a decision: what, who, at which commit, the
// decider's comment quoted, and the marks listed by number, each with its screenshot's name.
// Nothing in it mentions anybody, and the marks' text links nothing (no URL, #123 or commit).
func decisionComment(a api.Approval) string {
	d := a.Decision
	what := "Approved"
	if d.Decision == api.ApprovalChangesRequested {
		what = "Changes requested"
	}
	var b strings.Builder
	// Not the decider's name: it may be an email address.
	fmt.Fprintf(&b, "**%s** by the owner in Pitlane", what)
	if d.HeadSHA != "" {
		fmt.Fprintf(&b, " at %s", d.HeadSHA[:min(12, len(d.HeadSHA))])
	}
	b.WriteString(".")
	// Quoted markdown, with @ escaped so nothing written mentions anybody.
	if c := strings.TrimSpace(d.Comment); c != "" {
		b.WriteString("\n\n> ")
		quoted := 0
		for _, r := range c {
			part := string(r)
			switch r {
			case '@':
				part = "&#64;"
			case '\n':
				part = "\n> "
			}
			if quoted+len(part) > commentQuoteMax {
				b.WriteString("…")
				break
			}
			quoted += len(part)
			b.WriteString(part)
		}
	}
	if len(d.Marks) > 0 {
		b.WriteString("\n\nOn the screenshots:\n")
		for i, m := range d.Marks {
			text := strings.Join(strings.Fields(m.Text), " ") // one line: the list stays a list
			line := fmt.Sprintf("\n%d. %s: %s", m.N, codeSpan(m.Screenshot), codeSpan(text))
			if text == "" {
				line = fmt.Sprintf("\n%d. %s: (no comment)", m.N, codeSpan(m.Screenshot))
			}
			more := fmt.Sprintf("\n\n…and %d more marks, see the approval in Pitlane.", len(d.Marks)-i)
			if b.Len()+len(line)+len(more) > commentBodyMax {
				b.WriteString(more)
				break
			}
			b.WriteString(line)
		}
	}
	return b.String()
}

// codeSpan is s as a markdown code span: shown as written, the agent's caption or the
// reviewer's text, with no markdown, link, mention or reference made of it (GitHub makes none
// inside code).
func codeSpan(s string) string {
	longest, run := 0, 0
	for _, r := range s {
		if r == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	fence := strings.Repeat("`", longest+1)
	if strings.HasPrefix(s, "`") || strings.HasSuffix(s, "`") || (strings.HasPrefix(s, " ") && strings.HasSuffix(s, " ")) {
		s = " " + s + " " // one space each side is taken off again
	}
	return fence + s + fence
}

// sniffAttachment names the type of a file by its first bytes: png, jpeg, webp, gif, mp4 or
// webm, else "" (SVG, HTML and everything else are refused).
func sniffAttachment(b []byte) (ctype, kind, ext string) {
	switch {
	case bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png", api.AttachImage, ".png"
	case bytes.HasPrefix(b, []byte("\xff\xd8\xff")):
		return "image/jpeg", api.AttachImage, ".jpg"
	case bytes.HasPrefix(b, []byte("GIF87a")) || bytes.HasPrefix(b, []byte("GIF89a")):
		return "image/gif", api.AttachImage, ".gif"
	case len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		return "image/webp", api.AttachImage, ".webp"
	case len(b) >= 12 && string(b[4:8]) == "ftyp" && mp4Brands[string(b[8:12])]:
		return "video/mp4", api.AttachVideo, ".mp4"
	case bytes.HasPrefix(b, []byte("\x1a\x45\xdf\xa3")) && webmDocType(b):
		return "video/webm", api.AttachVideo, ".webm"
	}
	return "", "", ""
}

// mp4Brands are the major brands of MP4 video (ISO base media); HEIF images and QuickTime
// carry others.
var mp4Brands = map[string]bool{"isom": true, "iso2": true, "iso4": true, "iso5": true, "iso6": true, "mp41": true, "mp42": true,
	"avc1": true, "dash": true, "M4V ": true, "mmp4": true, "MSNV": true}

// webmDocType reports whether an EBML header's DocType (element 0x4282) is "webm".
func webmDocType(b []byte) bool {
	head := b[:min(len(b), 64)]
	i := bytes.Index(head, []byte{0x42, 0x82})
	return i >= 0 && i+7 <= len(head) && bytes.Contains(head[i+2:min(len(head), i+8)], []byte("webm"))
}

// multipartSlack is what a multipart upload may carry besides the file: boundaries, headers and
// the metadata fields.
const multipartSlack = 64 << 10

// approvalsAttach stores an attachment: a file (the raw body, or the multipart field "file")
// of at most attachment_max, checked by its first bytes, or an external https link.
func (s *Server) approvalsAttach(c *call) (any, error) {
	p, subject, err := s.approvalSubject(c)
	if err != nil {
		return nil, err
	}
	only, err := belowExpose(c, p, subject)
	if err != nil {
		return nil, err
	}
	if id := c.r.URL.Query().Get("artifact"); id != "" {
		// A screenshot screens.capture stored: its file is the upload.
		f, size, err := s.openArtifact(c.org(), id)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		if c.r.ContentLength > 0 || strings.HasPrefix(c.r.Header.Get("Content-Type"), "multipart/") {
			return nil, api.E(api.CodeBadRequest, "", "send a file, a url or an artifact, not several")
		}
		c.r.Body, c.r.ContentLength = f, size
		c.r.Header.Del("Content-Type")
	}
	return s.receiveAttachment(c, api.Attachment{Project: p.Name, Subject: subject}, nil,
		func(ctx context.Context, a api.Attachment, lim store.AttachLimits) (api.Attachment, error) {
			return s.store.Attach(ctx, c.org(), a, lim, only)
		})
}

// receiveAttachment reads an upload (approvals.attach, issues.attach) into an attachment of
// base's project and subject: its metadata from the query or the multipart fields before the
// file (fill reads what else the operation takes), the file checked by its first bytes and
// stored under a random name, or an external link; save records its row, and the file is
// removed when that fails.
func (s *Server) receiveAttachment(c *call, base api.Attachment, fill func(meta url.Values, a *api.Attachment) error,
	save func(ctx context.Context, a api.Attachment, lim store.AttachLimits) (api.Attachment, error)) (any, error) {
	if !s.attachBuckets.take(c.p.Name, s.now()) {
		return nil, api.E(api.CodeBusy, "retry in a few seconds", "%s uploads too fast: at most %d at once, then one every %s", c.p.Name, attachBurst, attachRefill)
	}
	ctx, org := c.r.Context(), c.org()
	st, err := s.store.Settings(ctx, org)
	if err != nil {
		return nil, err
	}
	one, projectMax, totalMax := store.AttachmentLimits(st)
	tooLarge := api.E(api.CodeTooLarge, "attach a smaller file (a shorter video, a cropped screenshot), or raise attachment_max (settings.put)",
		"the attachment is larger than attachment_max (%s)", api.FormatSize(one))

	meta := c.r.URL.Query() // or multipart fields before the file
	var body io.Reader
	var mr *multipart.Reader
	mediaType, _, _ := mime.ParseMediaType(c.r.Header.Get("Content-Type"))
	if mediaType == "multipart/form-data" {
		if c.r.ContentLength > one+multipartSlack {
			return nil, tooLarge
		}
		c.r.Body = http.MaxBytesReader(c.w, c.r.Body, one+multipartSlack)
		if mr, err = c.r.MultipartReader(); err != nil {
			return nil, api.E(api.CodeBadRequest, "", "multipart body: %v", err)
		}
		for body == nil {
			part, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return nil, attachReadError(err, tooLarge)
			}
			if name := part.FormName(); name == "file" {
				body = part
			} else {
				v, err := io.ReadAll(io.LimitReader(part, 4<<10))
				if err != nil {
					return nil, attachReadError(err, tooLarge)
				}
				meta.Set(name, string(v))
			}
		}
		if body == nil {
			body = http.NoBody
		}
	} else {
		if c.r.ContentLength > one {
			return nil, tooLarge
		}
		body = http.MaxBytesReader(c.w, c.r.Body, one)
	}

	a := api.Attachment{Project: base.Project, Subject: base.Subject, Kind: meta.Get("kind"), Variant: meta.Get("variant"), Role: meta.Get("role"),
		Caption: meta.Get("caption"), URL: meta.Get("url"), UploadedBy: c.p.Name}
	if fill != nil {
		if err := fill(meta, &a); err != nil {
			return nil, err
		}
	}
	lim := store.AttachLimits{Project: projectMax, Total: totalMax}
	if a.URL != "" {
		if n, _ := io.ReadFull(body, make([]byte, 1)); n > 0 {
			return nil, api.E(api.CodeBadRequest, "", "send a file or a url, not both")
		}
		if a.Kind == "" {
			a.Kind = api.AttachPreview
		}
		return save(ctx, a, lim)
	}

	head := make([]byte, 512)
	n, err := io.ReadFull(io.LimitReader(body, one+1), head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return nil, attachReadError(err, tooLarge)
	}
	head = head[:n]
	if n == 0 {
		return nil, api.E(api.CodeBadRequest, "send the file as the body, or a url", "the attachment is empty")
	}
	ctype, kind, ext := sniffAttachment(head)
	switch {
	case ctype == "":
		return nil, api.E(api.CodeUnsupportedType, "attach a png, jpeg, webp or gif screenshot, or an mp4 or webm video",
			"the file is not a png, jpeg, webp, gif, mp4 or webm (by its first bytes)")
	case a.Kind == "":
		a.Kind = kind
	case a.Kind != kind:
		return nil, api.E(api.CodeBadRequest, "", "kind %s, but the file is %s", a.Kind, ctype)
	}
	a.ContentType = ctype
	if err := store.CheckAttachment(a); err != nil {
		return nil, err
	}

	dir := filepath.Join(s.attachmentsDir(), org, base.Project)
	tmpDir := filepath.Join(s.attachmentsDir(), ".tmp")
	for _, d := range []string{dir, tmpDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return nil, err
		}
	}
	f, err := os.CreateTemp(tmpDir, "upload-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name()) // a no-op once renamed into place
	size, err := io.Copy(f, io.MultiReader(bytes.NewReader(head), io.LimitReader(body, one+1-int64(n))))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	switch {
	case err != nil:
		return nil, attachReadError(err, tooLarge)
	case size > one:
		return nil, tooLarge
	}
	if mr != nil {
		// Metadata after the file would not be what the file was checked and stored with.
		if _, err := mr.NextPart(); !errors.Is(err, io.EOF) {
			return nil, api.E(api.CodeBadRequest, "send the metadata fields before the file", "a multipart field after the file")
		}
	}
	a.Size, a.File = size, newSecret("")[:24]+ext
	dst := filepath.Join(dir, a.File)
	if err := os.Rename(f.Name(), dst); err != nil {
		return nil, err
	}
	stored, err := save(ctx, a, lim)
	if err != nil {
		os.Remove(dst)
		return nil, err
	}
	return stored, nil
}

// attachReadError turns an error reading an upload into the API's: too_large past the limit.
func attachReadError(err error, tooLarge *api.Error) error {
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		return tooLarge
	}
	return api.E(api.CodeBadRequest, "", "reading the upload: %v", err)
}

var attachmentID = regexp.MustCompile(`^at[0-9a-v]{16}$`)

// attachment is the attachment of an attachments.* path, if the caller may see its subject.
func (s *Server) attachment(c *call) (api.Attachment, error) {
	id := c.r.PathValue("id")
	if !attachmentID.MatchString(id) {
		return api.Attachment{}, api.E(api.CodeNotFound, "approvals.get", "attachment %q not found", id)
	}
	a, err := s.store.AttachmentByID(c.r.Context(), c.org(), id)
	if err != nil {
		return a, err
	}
	p, err := s.store.Project(c.r.Context(), c.org(), a.Project)
	if err != nil {
		return a, err
	}
	if _, issue := api.ParseIssueSubject(a.Subject); issue {
		if !issuesVisible(c, p) {
			// As issues.get: a hidden issue's attachment does not exist for the caller.
			return a, api.E(api.CodeNotFound, "issues.get", "attachment %q not found", id)
		}
		return a, nil
	}
	return a, s.approvalHidden(c, p, a.Subject)
}

// attachmentCSP applies to a served attachment, opened in the page or on its own: no scripts,
// no plugins, no navigation (sandbox), only itself as an image or a video.
const attachmentCSP = "default-src 'none'; img-src 'self'; media-src 'self'; style-src 'unsafe-inline'; sandbox"

// attachmentsGet serves an attachment's file with the type its bytes have, inline, under a
// sandboxing CSP; Range requests work (video seeks).
func (s *Server) attachmentsGet(c *call) (any, error) {
	a, err := s.attachment(c)
	if err != nil {
		return nil, err
	}
	if !a.Stored() {
		return nil, api.E(api.CodeNotFound, a.URL, "attachment %s is a link, not a file", a.ID)
	}
	f, err := os.Open(s.attachmentFile(c.org(), a))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, api.E(api.CodeNotFound, "approvals.attach again", "attachment %s is gone from the server's disk", a.ID)
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	h := c.w.Header()
	h.Set("Content-Type", a.ContentType)
	h.Set("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": a.ID + filepath.Ext(a.File)}))
	h.Set("Content-Security-Policy", attachmentCSP)
	h.Set("Cache-Control", "private, no-cache") // revalidated: an attachment may be deleted
	h.Set("ETag", `"`+a.ID+`"`)                 // an attachment's file never changes
	http.ServeContent(c.w, c.r, "", a.CreatedAt, f)
	return written, nil
}

// attachmentsMarked serves a screenshot with a decision's marks drawn on it (a PNG the server
// rendered), as attachmentsGet serves the screenshot, to whoever may see the screenshot.
func (s *Server) attachmentsMarked(c *call) (any, error) {
	a, err := s.attachment(c)
	if err != nil {
		return nil, err
	}
	seq, err := strconv.Atoi(c.r.PathValue("decision"))
	if err != nil || seq <= 0 {
		return nil, api.E(api.CodeBadRequest, "", "decision %q: want the decision's seq", c.r.PathValue("decision"))
	}
	ms, err := s.store.MarkedImages(c.r.Context(), c.org(), a.ID)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(ms, func(m api.MarkedImage) bool { return m.Path == api.MarkedPath(a.ID, seq) })
	if i < 0 {
		return nil, api.E(api.CodeNotFound, "approvals.get: a decision's marked list", "decision %d drew no marks on attachment %s", seq, a.ID)
	}
	m := ms[i]
	f, err := os.Open(s.attachmentFile(c.org(), api.Attachment{Project: a.Project, File: m.File}))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, api.E(api.CodeNotFound, "", "the marked copy of attachment %s is gone from the server's disk", a.ID)
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	h := c.w.Header()
	h.Set("Content-Type", "image/png")
	h.Set("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": fmt.Sprintf("%s-marked-%d.png", a.ID, seq)}))
	h.Set("Content-Security-Policy", attachmentCSP)
	h.Set("Cache-Control", "private, no-cache")
	h.Set("ETag", fmt.Sprintf(`"%s-%d"`, a.ID, seq)) // never changes
	http.ServeContent(c.w, c.r, "", a.CreatedAt, f)
	return written, nil
}

func (s *Server) attachmentsDelete(c *call) (any, error) {
	a, err := s.attachment(c)
	if err != nil {
		return nil, err
	}
	// Its marked copies go with it (the store deletes their rows).
	marked, err := s.store.MarkedImages(c.r.Context(), c.org(), a.ID)
	if err != nil {
		return nil, err
	}
	// submit deletes its own uploads from a round not yet decided (of an issue: any time);
	// operate deletes any, also from a decided round (a screenshot that shows what it should
	// not). The store tells issues' from approvals'.
	operate := api.ScopeAllows(c.p.Scopes, api.ScopeOperate)
	if !api.SameSubmitter(a.UploadedBy, c.p.Name) && !operate {
		return nil, api.E(api.CodeForbidden, "ask its uploader or someone with operate scope", "attachment %s was uploaded by %s; deleting another's needs operate scope", a.ID, a.UploadedBy)
	}
	if a, err = s.store.DeleteAttachment(c.r.Context(), c.org(), a.ID, c.p.Name, !operate); err != nil {
		return nil, err
	}
	s.removeAttachmentFiles(c.org(), append([]api.Attachment{a}, unnamedFiles(a.Project, marked, nil)...))
	return a, nil
}

// removeAttachmentFiles deletes the stored files of attachments.
func (s *Server) removeAttachmentFiles(org string, as []api.Attachment) {
	for _, a := range as {
		if file := s.attachmentFile(org, a); file != "" {
			if err := os.Remove(file); err != nil && !errors.Is(err, fs.ErrNotExist) {
				s.log.Error("removing an attachment file", "file", file, "err", err)
			}
		}
	}
}

// retainApprovals applies approval_retention, then deletes attachment files no row names (a
// crash between storing a file and its row) and unfinished uploads, both once older than
// staleUpload.
func (s *Server) retainApprovals(ctx context.Context, org string, st api.Settings, now time.Time) {
	if keep := store.ApprovalRetention(st); keep > 0 {
		files, n, err := s.store.PurgeApprovals(ctx, org, now.Add(-keep))
		if err != nil {
			s.log.Error("retention: approvals", "err", err)
		}
		s.removeAttachmentFiles(org, files)
		if n > 0 {
			s.log.Info("retention: removed old approvals", "approvals", n, "files", len(files))
		}
	}
	known, err := s.store.AttachmentFiles(ctx, org)
	if err != nil {
		s.log.Error("retention: attachments", "err", err)
		return
	}
	cutoff := now.Add(-staleUpload)
	projects, _ := os.ReadDir(filepath.Join(s.attachmentsDir(), org))
	for _, p := range projects {
		if p.IsDir() {
			sweepFiles(filepath.Join(s.attachmentsDir(), org, p.Name()), cutoff, known[p.Name()])
		}
	}
}

// attachmentsUsage is the disk the stored attachments take.
func (s *Server) attachmentsUsage() (int64, error) { return dirSize(s.attachmentsDir()) }
