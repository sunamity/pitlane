package server

import (
	"testing"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/savings"
)

func TestSavingsConfigAndReport(t *testing.T) {
	h := newHarness(t)
	var cfg api.SavingsConfig
	h.call("GET", "/v1/savings/config", h.admin, nil, &cfg)
	if !cfg.BuiltinProviders || len(cfg.Providers) != len(savings.Defaults()) || cfg.Currency != "USD" {
		t.Fatalf("default config: %+v", cfg)
	}

	// A config read back and put again keeps following the built-in prices.
	cfg.Machines = map[string]api.MachineCost{"m1": {Monthly: 1900, Currency: "CZK"}}
	cfg.Rates = map[string]float64{"CZK": 21}
	cfg.Providers, cfg.PricesChecked = nil, ""
	h.call("PUT", "/v1/savings/config", h.admin, cfg, &cfg)
	h.call("GET", "/v1/savings/config", h.admin, nil, &cfg)
	if !cfg.BuiltinProviders || cfg.Machines["m1"].Currency != "CZK" || cfg.PricesChecked != savings.PricesChecked {
		t.Fatalf("stored config: %+v", cfg)
	}

	h.fail("PUT", "/v1/savings/config", h.admin, api.SavingsConfig{Rates: map[string]float64{"CZK": -1}}, api.CodeBadRequest)
	h.fail("GET", "/v1/savings", h.token("reader", api.ScopeRead), nil, api.CodeForbidden)
	h.fail("GET", "/v1/savings?from=yesterday", h.admin, nil, api.CodeBadRequest)

	var s api.Savings
	h.call("GET", "/v1/savings", h.admin, nil, &s)
	if !s.Lifetime || s.Jobs != 0 || len(s.Providers) != len(savings.Defaults()) || len(s.OwnCosts) != 1 || len(s.Days) != 1 {
		t.Fatalf("report: %+v", s)
	}
	if p := s.Providers[0]; p.Cost != 0 || p.Saved != -s.OwnCost {
		t.Fatalf("provider: %+v own %v", p, s.OwnCost)
	}
}
