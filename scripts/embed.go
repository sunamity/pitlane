// Package scripts embeds the machine installer, so `pitlane serve` serves the same file the
// release attaches (GET /install.sh).
package scripts

import _ "embed"

// Install is scripts/install.sh.
//
//go:embed install.sh
var Install []byte

// InstallPS1 is scripts/install.ps1, the Windows installer (GET /join/install.ps1).
//
//go:embed install.ps1
var InstallPS1 []byte
