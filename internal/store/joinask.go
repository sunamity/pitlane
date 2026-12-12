package store

import (
	"regexp"
	"strings"

	"github.com/sunamity/pitlane/internal/api"
)

// What a join request may say. It comes from an unauthenticated caller and is shown to admins
// and their agents, so every field has a strict format: nothing free-form is stored.
var (
	platformRE  = regexp.MustCompile(`^[a-z0-9]+/[a-z0-9_]+$`)
	versionRE   = regexp.MustCompile(`^(dev|v?[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?|[0-9a-f]{7,40})$`) // a release, dev, or a commit (CI builds)
	installIDRE = regexp.MustCompile(`^[0-9a-f]{16}$`)                                                   // agent.NewInstallID
	memoryRE    = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?(KiB|MiB|GiB|TiB|K|M|G)$`)
	tokenHashRE = regexp.MustCompile(`^[0-9a-f]{64}$`)
	verifyRE    = regexp.MustCompile(`^[A-Z]+-[0-9]{4}$`)
)

// Verify normalizes a verification code (any case, spaces around); ok is false when it is not
// one (a request id, for instance).
func Verify(s string) (string, bool) {
	v := strings.ToUpper(strings.TrimSpace(s))
	return v, verifyRE.MatchString(v)
}

// MachineName normalizes a machine name and checks it as a join does.
func MachineName(raw string) (string, error) {
	name := strings.ToLower(strings.TrimSpace(raw))
	if !ValidName(name) {
		return "", api.E(api.CodeBadRequest, "", "name %.64q must match %s", raw, nameRE)
	}
	return name, nil
}

// CheckLabels checks machine labels: the name rule (mac, arm64, gpu), at most MaxJoinAskLabels.
func CheckLabels(labels []string) error {
	if len(labels) > MaxJoinAskLabels {
		return api.E(api.CodeBadRequest, "", "labels: at most %d", MaxJoinAskLabels)
	}
	for _, l := range labels {
		if !ValidName(l) {
			return api.E(api.CodeBadRequest, "", "labels: %.64q must match %s", l, nameRE)
		}
	}
	return nil
}

// ValidBudget checks a machine budget: cpus > 0 and a memory size above 0.
func ValidBudget(b api.Budget) error {
	if b.Jobs < 0 {
		return api.E(api.CodeBadRequest, "", "budget.jobs must be >= 0")
	}
	if b.CPUs <= 0 {
		return api.E(api.CodeBadRequest, "", "budget.cpus %v must be > 0", b.CPUs)
	}
	if mem, err := api.ParseSize(b.Memory); err != nil || mem <= 0 {
		return api.E(api.CodeBadRequest, "", "budget.memory %.64q must be a size like 16GiB", b.Memory)
	}
	return nil
}

// CheckBudget is ValidBudget with the memory in the plain form (16GiB, 512MiB), for budgets a
// join request or an approval gives.
func CheckBudget(b api.Budget) error {
	if !memoryRE.MatchString(b.Memory) {
		return api.E(api.CodeBadRequest, "", "budget.memory %.64q must be a size like 16GiB or 512MiB", b.Memory)
	}
	return ValidBudget(b)
}

// CheckJoinAsk normalizes and checks a join request; the error names the offending field.
func CheckJoinAsk(req api.JoinAsk) (api.JoinAsk, error) {
	name, err := MachineName(req.Name)
	if err != nil {
		return req, err
	}
	req.Name = name
	if err := CheckBudget(req.Budget); err != nil {
		return req, err
	}
	if err := CheckLabels(req.Labels); err != nil {
		return req, err
	}
	for _, f := range []struct {
		name, v string
		re      *regexp.Regexp
		want    string
	}{
		{"platform", req.Platform, platformRE, "os/arch, e.g. darwin/arm64"},
		{"version", req.Version, versionRE, "a release (v1.2.3), dev, or a commit"},
		{"token_hash", req.TokenHash, tokenHashRE, "the hex SHA-256 of the machine token"},
	} {
		if !f.re.MatchString(f.v) {
			return req, api.E(api.CodeBadRequest, "", "%s %.64q must be %s", f.name, f.v, f.want)
		}
	}
	if req.InstallID != "" && !installIDRE.MatchString(req.InstallID) {
		return req, api.E(api.CodeBadRequest, "", "install_id %.64q must be 16 hex characters", req.InstallID)
	}
	if req.Labels == nil {
		req.Labels = []string{}
	}
	return req, nil
}
