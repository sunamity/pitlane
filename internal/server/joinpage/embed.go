// Package joinpage holds the page a join link opens (GET /join) and its script.
package joinpage

import _ "embed"

//go:embed join.html
var HTML string

//go:embed join.js
var JS []byte
