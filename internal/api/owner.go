package api

import "strings"

// SameSubmitter reports whether caller is who submitted a job. Names compare without regard to
// case: a person logged in through a proxy is named by an email, and emails are not case
// sensitive in practice (Alice@example.com and alice@example.com are one person).
func SameSubmitter(submittedBy, caller string) bool { return strings.EqualFold(submittedBy, caller) }
