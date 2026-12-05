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

// FoldName compares as SameSubmitter does.
func TestFoldName(t *testing.T) {
	names := []string{"agent", "AGENT", "Agent-1", "dev@example.com", "Dev@Example.COM", "Ünïcode", "üNÏCODE", "ſtraße", "STRASSE", "Kelvin", "Kelvin", "kelvin", ""}
	for _, a := range names {
		for _, b := range names {
			if got, want := FoldName(a) == FoldName(b), SameSubmitter(a, b); got != want {
				t.Errorf("FoldName(%q) == FoldName(%q) is %v, SameSubmitter %v", a, b, got, want)
			}
		}
	}
}

// Only people decide approvals: approvals.decide takes a web session, never an MCP tool.
func TestPeopleOps(t *testing.T) {
	op, _ := OpByName("approvals.decide")
	if !op.People || op.MCP {
		t.Fatalf("approvals.decide: %+v", op)
	}
	for _, op := range Ops {
		if op.People && op.MCP {
			t.Errorf("%s: a people-only op is an MCP tool", op.Name)
		}
	}
}
