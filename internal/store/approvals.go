package store

import (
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

// CheckDecision normalizes a decision and checks its comment: required when changes are
// requested, at most api.ApprovalCommentMax bytes.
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
	case dec == api.ApprovalChangesRequested && strings.TrimSpace(d.Comment) == "":
		return d, api.E(api.CodeBadRequest, "say what to change in comment", "requesting changes needs a comment")
	}
	return d, nil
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
