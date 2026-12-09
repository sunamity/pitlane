package store

import (
	"fmt"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/sunamity/pitlane/internal/api"
)

// Rules of approvals every store shares (architecture, "Approvals").

// CheckApprovalInput validates a request: a valid subject, a summary of at most
// api.ApprovalSummaryMax bytes, a title of at most api.ApprovalTitleMax.
func CheckApprovalInput(in ApprovalInput) error {
	if _, _, err := api.ParseSubject(in.Subject); err != nil {
		return err
	}
	switch {
	case len(in.Summary) > api.ApprovalSummaryMax:
		return api.E(api.CodeBadRequest, "", "summary is %d bytes; at most %d", len(in.Summary), api.ApprovalSummaryMax)
	case len(in.Title) > api.ApprovalTitleMax:
		return api.E(api.CodeBadRequest, "", "title is %d bytes; at most %d", len(in.Title), api.ApprovalTitleMax)
	case !utf8.ValidString(in.Summary) || !utf8.ValidString(in.Title):
		return api.E(api.CodeBadRequest, "", "summary and title must be UTF-8")
	case in.HeadSHA != "" && !ValidCommit(in.HeadSHA):
		return api.E(api.CodeBadRequest, "pass the full commit hash (git rev-parse HEAD)", "head_sha %q is not a full object name", in.HeadSHA)
	}
	return nil
}

// CheckDecision normalizes a decision and checks its comment and marks: changes requested need a
// comment or a mark's text; a comment of at most api.ApprovalCommentMax bytes; at most
// api.MaxMarks marks (CheckMarks). Which screenshots the marks name is the store's to check.
func CheckDecision(d api.DecideRequest) (api.DecideRequest, error) {
	dec, err := api.NormalizeDecision(d.Decision)
	if err != nil {
		return d, err
	}
	if d.Request <= 0 {
		return d, api.E(api.CodeBadRequest, "approvals.get", "name the request you decide (request, from approvals.get)")
	}
	d.Decision = dec
	switch {
	case len(d.Comment) > api.ApprovalCommentMax:
		return d, api.E(api.CodeBadRequest, "", "comment is %d bytes; at most %d", len(d.Comment), api.ApprovalCommentMax)
	case !utf8.ValidString(d.Comment):
		return d, api.E(api.CodeBadRequest, "", "comment must be UTF-8")
	}
	marks, err := CheckMarks(d.Marks)
	if err != nil {
		return d, err
	}
	d.Marks = marks
	said := strings.TrimSpace(d.Comment) != ""
	for _, m := range marks {
		said = said || strings.TrimSpace(m.Text) != ""
	}
	if dec == api.ApprovalChangesRequested && !said {
		return d, api.E(api.CodeBadRequest, "say what to change in comment, or on a mark", "requesting changes needs a comment")
	}
	return d, nil
}

// CheckMarks validates a decision's marks and returns them normalized: numbered 1, 2, … in
// order, shape rect when none, an arrow's box set around its points. Each names an attachment,
// lies within its screenshot (coordinates 0 to 1, a box of some size) and has at most
// api.MarkTextMax bytes of UTF-8 text; at most api.MaxMarks marks.
func CheckMarks(marks []api.ApprovalMark) ([]api.ApprovalMark, error) {
	if len(marks) > api.MaxMarks {
		return nil, api.E(api.CodeBadRequest, "", "%d marks; at most %d", len(marks), api.MaxMarks)
	}
	in01 := func(v ...float64) bool {
		for _, x := range v {
			if math.IsNaN(x) || x < 0 || x > 1 {
				return false
			}
		}
		return true
	}
	const eps = 1e-9 // rounding of x + w
	out := make([]api.ApprovalMark, 0, len(marks))
	for i, m := range marks {
		bad := func(format string, args ...any) error {
			return api.E(api.CodeBadRequest, "", "mark %d: %s", i+1, fmt.Sprintf(format, args...))
		}
		m.N, m.Screenshot = i+1, ""
		if m.Attachment == "" {
			return nil, bad("name the screenshot (attachment)")
		}
		if len(m.Text) > api.MarkTextMax || !utf8.ValidString(m.Text) {
			return nil, bad("text: at most %d bytes of UTF-8", api.MarkTextMax)
		}
		switch m.Shape {
		case "", api.MarkRect:
			m.Shape, m.Points = api.MarkRect, nil
			if !in01(m.X, m.Y, m.W, m.H) || m.X+m.W > 1+eps || m.Y+m.H > 1+eps {
				return nil, bad("the box must lie within the screenshot: x, y, w and h are fractions 0 to 1 of its size")
			}
			if m.W <= 0 || m.H <= 0 {
				return nil, bad("the box has no size (w and h must be above 0)")
			}
		case api.MarkArrow:
			if len(m.Points) != 2 {
				return nil, bad("an arrow has two points, its tail and its head")
			}
			p, q := m.Points[0], m.Points[1]
			if !in01(p[0], p[1], q[0], q[1]) {
				return nil, bad("the arrow must lie within the screenshot: points are fractions 0 to 1 of its size")
			}
			if p == q {
				return nil, bad("the arrow has no length")
			}
			m.X, m.Y = min(p[0], q[0]), min(p[1], q[1])
			m.W, m.H = max(p[0], q[0])-m.X, max(p[1], q[1])-m.Y
		default:
			return nil, bad("shape %q: want rect or arrow", m.Shape)
		}
		out = append(out, m)
	}
	return out, nil
}

// CheckAttachment validates an attachment's metadata: an approval's subject or an issue's
// (issue:<number>), kind, variant and role for images, a caption of at most api.CaptionMax
// bytes, and either a stored file (a known type) or an external https URL.
func CheckAttachment(a api.Attachment) error {
	if _, issue := api.ParseIssueSubject(a.Subject); !issue {
		if _, _, err := api.ParseSubject(a.Subject); err != nil {
			return err
		}
	}
	bad := func(format string, args ...any) error { return api.E(api.CodeBadRequest, "", format, args...) }
	switch a.Kind {
	case api.AttachImage, api.AttachVideo:
	case api.AttachPreview:
		if a.Stored() {
			return bad("a preview is a link: pass url")
		}
	default:
		return bad("kind %q: want image, video or preview", a.Kind)
	}
	if a.Variant != "" && a.Variant != api.VariantLight && a.Variant != api.VariantDark {
		return bad("variant %q: want light or dark", a.Variant)
	}
	if a.Role != "" && a.Role != api.RoleBefore && a.Role != api.RoleAfter {
		return bad("role %q: want before or after", a.Role)
	}
	if len(a.Caption) > api.CaptionMax || !utf8.ValidString(a.Caption) {
		return bad("caption: at most %d bytes of UTF-8", api.CaptionMax)
	}
	if !a.Stored() {
		if err := api.CheckExternalURL(a.URL); err != nil {
			return bad("url: %v", err)
		}
	}
	return nil
}
