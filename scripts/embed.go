// Package scripts embeds the machine installer, so `pitlane serve` serves the same file the
// release attaches (GET /install.sh).
package scripts

import _ "embed"

// Install is scripts/install.sh.
//
//go:embed install.sh
var Install []byte

// Uninstall is scripts/uninstall.sh.
//
//go:embed uninstall.sh
var Uninstall []byte
