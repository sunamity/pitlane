package docker

import (
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeDaemon answers inspect calls with fixed labels and records every request.
type fakeDaemon struct {
	mu     sync.Mutex
	reqs   []string // "METHOD path?query"
	labels map[string]string
}

func (f *fakeDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.reqs = append(f.reqs, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
	labels := f.labels
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == "DELETE":
		w.WriteHeader(204)
	case strings.HasPrefix(r.URL.Path, "/containers/json"):
		json.NewEncoder(w).Encode([]Container{{ID: "c1", Labels: labels}})
	case r.URL.Path == "/networks":
		json.NewEncoder(w).Encode([]Network{{ID: "n1", Labels: labels}})
	case r.URL.Path == "/volumes":
		json.NewEncoder(w).Encode(map[string]any{"Volumes": []Volume{{Name: "v1", Labels: labels}}})
	case strings.HasPrefix(r.URL.Path, "/containers/"), strings.HasPrefix(r.URL.Path, "/images/"):
		json.NewEncoder(w).Encode(map[string]any{"Config": map[string]any{"Labels": labels}})
	default: // network or volume inspect
		json.NewEncoder(w).Encode(map[string]any{"Labels": labels})
	}
}

func (f *fakeDaemon) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.reqs...)
}

// Every list and delete request carries, or is checked against, the agent and install labels:
// nothing unlabelled can be listed or removed through this client.
func TestLabelGuard(t *testing.T) {
	if _, err := Select(map[string]string{LabelAgent: "m1"}); err == nil {
		t.Fatal("a selector without the install label was accepted")
	}
	if _, err := Select(map[string]string{LabelInstall: "i1"}); err == nil {
		t.Fatal("a selector without the agent label was accepted")
	}
	f := &fakeDaemon{}
	srv := httptest.NewServer(f)
	defer srv.Close()
	c, err := New("tcp://" + strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	sel, _ := Select(map[string]string{LabelAgent: "m1", LabelInstall: "i1"})

	// The zero Selector sends nothing at all.
	var zero Selector
	if _, err := c.ContainerList(ctx, zero); err == nil {
		t.Error("list with the zero selector")
	}
	if err := c.VolumeRemove(ctx, zero, "v"); !errors.Is(err, ErrNotOwned) {
		t.Errorf("remove with the zero selector: %v", err)
	}
	if n := len(f.requests()); n != 0 {
		t.Fatalf("the zero selector sent %d requests", n)
	}

	// Objects of someone else (no labels, or another install): lists return nothing, removes
	// refuse and never send DELETE.
	for _, labels := range []map[string]string{nil, {LabelAgent: "m1"}, {LabelAgent: "m1", LabelInstall: "other"}} {
		f.labels = labels
		cs, _ := c.ContainerList(ctx, sel)
		ns, _ := c.NetworkList(ctx, sel)
		vs, _ := c.VolumeList(ctx, sel)
		if len(cs)+len(ns)+len(vs) != 0 {
			t.Errorf("labels %v: listed %d/%d/%d foreign objects", labels, len(cs), len(ns), len(vs))
		}
		for name, rm := range map[string]func() error{
			"container":           func() error { return c.ContainerRemove(ctx, sel, "c1") },
			"network":             func() error { return c.NetworkRemove(ctx, sel, "n1") },
			"volume":              func() error { return c.VolumeRemove(ctx, sel, "v1") },
			"image":               func() error { return c.ImageRemove(ctx, sel, "img:1") },
			"image tag":           func() error { return c.ImageUntag(ctx, sel, "alpine:3.20") }, // outside pitlane.local/
			"base tag":            func() error { return c.BaseUntag(ctx, sel, "alpine:3.20") },  // not pitlane-base
			"base latest":         func() error { return c.BaseUntag(ctx, sel, "pitlane-base:latest") },
			"base, zero selector": func() error { return c.BaseUntag(ctx, Selector{}, "pitlane-base:v0.9.6") },
		} {
			if err := rm(); !errors.Is(err, ErrNotOwned) {
				t.Errorf("labels %v: %s remove = %v, want ErrNotOwned", labels, name, err)
			}
		}
	}
	for _, r := range f.requests() {
		if strings.HasPrefix(r, "DELETE") {
			t.Fatalf("DELETE sent for a foreign object: %s", r)
		}
		if strings.Contains(r, "filters=") && !(strings.Contains(r, "dev.pitlane.agent%3Dm1") && strings.Contains(r, "dev.pitlane.install%3Di1")) {
			t.Errorf("list without both labels: %s", r)
		}
	}

	// Our own objects are removed.
	f.labels = map[string]string{LabelAgent: "m1", LabelInstall: "i1", "dev.pitlane.job": "j"}
	if err := c.VolumeRemove(ctx, sel.With("dev.pitlane.job", "j"), "v1"); err != nil {
		t.Fatal(err)
	}
	if reqs := f.requests(); !strings.HasPrefix(reqs[len(reqs)-1], "DELETE /volumes/v1") {
		t.Fatalf("owned volume not removed: %v", reqs[len(reqs)-1])
	}
	if err := c.BaseUntag(ctx, sel, "pitlane-base:v0.9.6"); err != nil {
		t.Fatal(err)
	}
	if reqs := f.requests(); reqs[len(reqs)-1] != "DELETE /images/pitlane-base:v0.9.6?noprune=0" {
		t.Fatalf("an older base image tag not removed: %v", reqs[len(reqs)-1])
	}
}

// Source guard: in this package, every function that sends a DELETE takes a Selector and
// checks ownership (c.owned) first, and every list endpoint goes through Selector.filter.
func TestDeletesAreGuardedInSource(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "docker.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	deletes := 0
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		var hasDelete, hasOwned, hasFilter bool
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.BasicLit:
				if x.Value == `"DELETE"` {
					hasDelete = true
				}
			case *ast.SelectorExpr:
				hasOwned = hasOwned || x.Sel.Name == "owned"
				hasFilter = hasFilter || x.Sel.Name == "filter"
			case *ast.Ident:
				hasOwned = hasOwned || x.Name == "ownedTag" || x.Name == "ownedBase" // a tag in Pitlane's own namespace, or of its base image
			}
			return true
		})
		takesSelector := false
		for _, p := range fn.Type.Params.List {
			if id, ok := p.Type.(*ast.Ident); ok && id.Name == "Selector" {
				takesSelector = true
			}
		}
		if hasDelete {
			deletes++
			if !takesSelector || !hasOwned {
				t.Errorf("%s sends DELETE without a Selector ownership check", fn.Name.Name)
			}
		}
		if strings.HasSuffix(fn.Name.Name, "List") && fn.Recv != nil && (!takesSelector || !hasFilter) {
			t.Errorf("%s lists without a Selector filter", fn.Name.Name)
		}
	}
	if deletes != 6 {
		t.Errorf("found %d DELETE senders, want 6 (container, image, image tag, base image tag, network, volume): update this test", deletes)
	}
}
