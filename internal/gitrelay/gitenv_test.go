package gitrelay

import (
	"os"
	"testing"

	"github.com/sunamity/pitlane/internal/testutil/gitenv"
)

func TestMain(m *testing.M) {
	gitenv.Quiet()
	os.Exit(m.Run())
}
