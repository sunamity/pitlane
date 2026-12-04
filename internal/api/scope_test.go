package api

import "testing"

func TestScopeAllows(t *testing.T) {
	for _, c := range []struct {
		scopes []string
		need   string
		want   bool
	}{
		{[]string{"read"}, ScopeRead, true},
		{[]string{"read"}, ScopeSubmit, false},
		{[]string{"submit"}, ScopeRead, true},
		{[]string{"submit"}, ScopeOperate, false},
		{[]string{"operate"}, ScopeRead, true},
		{[]string{"operate"}, ScopeAdmin, false},
		{[]string{"admin"}, ScopeRead, true},
		{[]string{"admin"}, ScopeOperate, true},
		{[]string{"admin"}, ScopeMachine, false},
		{[]string{"machine"}, ScopeMachine, true},
		{[]string{"machine"}, ScopeRead, false},
		{nil, ScopeNone, true},
		{nil, ScopeAny, false},
		{[]string{"read"}, ScopeAny, true},
		{[]string{"bogus"}, ScopeRead, false},
	} {
		if got := ScopeAllows(c.scopes, c.need); got != c.want {
			t.Errorf("ScopeAllows(%v, %q) = %v", c.scopes, c.need, got)
		}
	}
	// Writes never take the read scope.
	for _, op := range Ops {
		if op.Scope == ScopeRead && op.Method != "GET" {
			t.Errorf("%s: %s with read scope", op.Name, op.Method)
		}
	}
}
