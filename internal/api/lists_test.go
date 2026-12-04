package api

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"
)

// Every exported Ev*/Code* string constant must be listed in EventTypes/ErrorCodes.
func TestEnumerationsComplete(t *testing.T) {
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, s := range append(append([]string{}, EventTypes...), ErrorCodes...) {
		listed[s] = true
	}
	ev, codes := 0, 0
	for _, p := range pkgs {
		for _, f := range p.Files {
			for _, d := range f.Decls {
				g, ok := d.(*ast.GenDecl)
				if !ok || g.Tok != token.CONST {
					continue
				}
				for _, sp := range g.Specs {
					vs := sp.(*ast.ValueSpec)
					for i, n := range vs.Names {
						isEv := strings.HasPrefix(n.Name, "Ev")
						isCode := strings.HasPrefix(n.Name, "Code")
						if !isEv && !isCode || i >= len(vs.Values) {
							continue
						}
						lit, ok := vs.Values[i].(*ast.BasicLit)
						if !ok {
							continue
						}
						v := strings.Trim(lit.Value, `"`)
						if isEv {
							ev++
						} else {
							codes++
						}
						if !listed[v] {
							t.Errorf("%s (%q) missing from EventTypes/ErrorCodes", n.Name, v)
						}
					}
				}
			}
		}
	}
	if ev != len(EventTypes) || codes != len(ErrorCodes) {
		t.Errorf("counts: consts ev=%d codes=%d, lists ev=%d codes=%d", ev, codes, len(EventTypes), len(ErrorCodes))
	}
}
