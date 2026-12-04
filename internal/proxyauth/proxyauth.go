// Package proxyauth logs people in through an authenticating proxy in front of the server (a
// tunnel with single sign-on). The proxy signs an assertion of who the person is; a Provider
// verifies it, and a ScopeMap turns the identity into a token scope. The server never trusts an
// identity header the proxy merely forwards, only a signed assertion it checked itself.
//
// Cloudflare Access is the first provider (CloudflareAccess).
package proxyauth

import (
	"fmt"
	"net/http"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/sunamity/pitlane/internal/api"
)

// Identity is a person the proxy authenticated.
type Identity struct {
	Email  string
	Groups []string // only when the assertion carries groups (see CloudflareAccess)
}

// Provider verifies a proxy's assertion on a request. ok is false when the request carries none;
// an error means it carries one that does not verify.
type Provider interface {
	Name() string      // shown to people, e.g. "Cloudflare Access"
	LogoutURL() string // where the browser ends the proxy's session ("" if nowhere)
	Identify(r *http.Request) (id Identity, ok bool, err error)
}

// ScopeMap gives an identity its scope: the highest scope that lists its email or one of its
// groups, else DefaultScope. An empty DefaultScope lets only listed people in.
type ScopeMap struct {
	DefaultScope string             `yaml:"default_scope"`
	Scopes       map[string]Members `yaml:"scopes"` // scope -> who has it
}

// Members are the people a scope lists: by email, and by group when the proxy's assertion carries
// one. In serve.yaml either {emails: [...], groups: [...]} or, the older form, a list of emails.
type Members struct {
	Emails []string `yaml:"emails"`
	Groups []string `yaml:"groups"`
}

// UnmarshalYAML takes the mapping form, refusing unknown keys, or a plain list as emails.
func (m *Members) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.SequenceNode:
		*m = Members{}
		return n.Decode(&m.Emails)
	case yaml.MappingNode:
		for i := 0; i < len(n.Content); i += 2 {
			if k := n.Content[i].Value; k != "emails" && k != "groups" {
				return fmt.Errorf("line %d: %q: want emails or groups", n.Content[i].Line, k)
			}
		}
		type plain Members
		return n.Decode((*plain)(m))
	case yaml.ScalarNode:
		if n.Tag == "!!null" {
			*m = Members{}
			return nil
		}
	}
	return fmt.Errorf("line %d: want {emails: [...], groups: [...]} or a list of emails", n.Line)
}

// Validate checks the scope names.
func (m ScopeMap) Validate() error {
	if m.DefaultScope != "" && api.ScopeRank(m.DefaultScope) < 0 {
		return fmt.Errorf("default_scope %q: want one of %s", m.DefaultScope, strings.Join(api.PersonScopes, ", "))
	}
	for sc := range m.Scopes {
		if api.ScopeRank(sc) < 0 {
			return fmt.Errorf("scopes: %q is not a scope (%s)", sc, strings.Join(api.PersonScopes, ", "))
		}
	}
	return nil
}

// Scope returns the identity's scope, or "" when it has none. Emails and groups match without
// regard to case.
func (m ScopeMap) Scope(id Identity) string {
	best := m.DefaultScope
	for sc, who := range m.Scopes {
		if api.ScopeRank(sc) <= api.ScopeRank(best) {
			continue
		}
		if slices.ContainsFunc(who.Emails, func(e string) bool { return strings.EqualFold(e, id.Email) }) ||
			slices.ContainsFunc(who.Groups, func(g string) bool {
				return slices.ContainsFunc(id.Groups, func(h string) bool { return strings.EqualFold(g, h) })
			}) {
			best = sc
		}
	}
	return best
}

// Login is a provider with its scope map: what the server consults on each request.
type Login struct {
	Provider
	ScopeMap
	// ApplyOnMain also honours the proxy's assertion on the main listener; by default only
	// ui_listen, the listener the proxy's tunnel reaches, does.
	ApplyOnMain bool
}
