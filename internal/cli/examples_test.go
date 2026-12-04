package cli

import (
	"path/filepath"
	"testing"

	"github.com/sunamity/pitlane/internal/store"
)

// The example project specs parse as `project apply` reads them (unknown fields refused) and
// pass the server's validation.
func TestExampleProjectsValidate(t *testing.T) {
	files, err := filepath.Glob("../../examples/projects/*.yaml")
	if err != nil || len(files) == 0 {
		t.Fatalf("no examples: %v", err)
	}
	ta := newTestApp(t, nil)
	for _, f := range append(files, "../../test/e2e/fixture/project.yaml") {
		spec, err := ta.App.readSpec(f)
		if err != nil {
			t.Errorf("%s: %v", f, err)
			continue
		}
		if spec.Image == "__IMAGE__" { // the e2e fixture's placeholder
			spec.Image = "example:1"
		}
		if err := store.ValidateSpec(spec); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
}
