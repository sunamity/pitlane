package savings

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

const gib = 1 << 30

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

func config(t *testing.T, c api.SavingsConfig) api.SavingsConfig {
	t.Helper()
	c, err := Normalize(c)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func provider(s api.Savings, name string) api.SavingsProvider {
	for _, p := range s.Providers {
		if p.Name == name {
			return p
		}
	}
	return api.SavingsProvider{}
}

func TestPicksSmallestRunnerThatFits(t *testing.T) {
	c := config(t, api.SavingsConfig{})
	since := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	until := since.Add(2 * 24 * time.Hour)
	runs := []Run{
		{Day: "2026-12-05", Machine: "a", CPUs: 4, Mem: 15 * gib, Jobs: 3, Minutes: 100}, // 4-core, 16 GiB
		{Day: "2026-12-06", Machine: "b", CPUs: 6, Mem: 27 * gib, Jobs: 2, Minutes: 50},  // 8-core, 32 GiB
		{Day: "2026-12-06", Machine: "b", CPUs: 2, Mem: 20 * gib, Jobs: 1, Minutes: 10},  // memory decides: 8-core
		{Day: "2026-12-06", Machine: "a", CPUs: 100, Mem: 1 * gib, Jobs: 1, Minutes: 1},  // too big: 64-core
		{Day: "2026-11-01", Machine: "a", CPUs: 1, Mem: 1 * gib, Jobs: 1, Minutes: 1},    // outside the days, still counted
	}
	s := Compute(c, runs, since, until, time.Time{}, true)
	gh := provider(s, "GitHub Actions")
	want := 100*0.012 + 60*0.022 + 1*0.162 + 1*0.006
	if !near(gh.Cost, want) || !near(gh.Saved, want) {
		t.Fatalf("cost %v saved %v, want %v", gh.Cost, gh.Saved, want)
	}
	if s.Jobs != 8 || s.Minutes != 162 || len(s.Days) != 2 || s.Days[1].Minutes != 61 {
		t.Fatalf("totals: %+v", s)
	}
	if gh.Runners[0].Name != "linux-8-core" || gh.Runners[0].Jobs != 3 || gh.Runners[1].Name != "linux-4-core" || gh.Runners[1].Minutes != 100 {
		t.Fatalf("runners: %+v", gh.Runners)
	}
	if gh.Machines[0].Machine != "a" {
		t.Fatalf("machines: %+v", gh.Machines)
	}
	if len(s.Warnings) == 0 || !strings.Contains(s.Warnings[0], "largest runner") {
		t.Fatalf("warnings: %v", s.Warnings)
	}
	if !near(s.Days[0].Costs["GitHub Actions"], 1.2) {
		t.Fatalf("day: %+v", s.Days[0])
	}
}

func TestOwnCostIsProratedAndConverted(t *testing.T) {
	c := config(t, api.SavingsConfig{
		Machines: map[string]api.MachineCost{"hukot": {Monthly: 2100, Currency: "czk"}, "mac": {Monthly: 10, Currency: "EUR"}},
		Rates:    map[string]float64{"CZK": 21},
	})
	since := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	until := since.Add(3 * 24 * time.Hour)
	s := Compute(c, []Run{{Day: "2026-12-02", Machine: "hukot", CPUs: 4, Mem: gib, Jobs: 10, Minutes: 10000}}, since, until, time.Time{}, false)
	perDay := 100 / DaysPerMonth
	if !near(s.OwnCost, 3*perDay) || len(s.OwnCosts) != 1 || !near(s.Days[0].OwnCost, perDay/2) || len(s.Days) != 4 {
		t.Fatalf("own cost %v %+v days %+v", s.OwnCost, s.OwnCosts, s.Days)
	}
	if len(s.Warnings) != 1 || !strings.Contains(s.Warnings[0], "EUR") {
		t.Fatalf("warnings: %v", s.Warnings)
	}
	gh := provider(s, "GitHub Actions")
	if !near(gh.Saved, 10000*0.012-3*perDay) {
		t.Fatalf("saved %v", gh.Saved)
	}
	// The whole window is shorter than 7 days: the rate is over the days since the first one began.
	if want := (10000*0.012 - 3*perDay) / 3.5 * DaysPerMonth; !near(gh.PerMonth, want) {
		t.Fatalf("per month %v, want %v", gh.PerMonth, want)
	}
}

func TestNoOwnCostBeforeTheHistory(t *testing.T) {
	c := config(t, api.SavingsConfig{Machines: map[string]api.MachineCost{"m": {Monthly: DaysPerMonth}}})
	since := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	s := Compute(c, nil, since, since.Add(10*24*time.Hour), since.Add(8*24*time.Hour), false)
	if !near(s.OwnCost, 2) || s.Days[7].OwnCost != 0 || !near(s.Days[8].OwnCost, 1) {
		t.Fatalf("own cost %v days %+v", s.OwnCost, s.Days)
	}
}

func TestNormalize(t *testing.T) {
	c := config(t, api.SavingsConfig{})
	if c.Currency != "USD" || !c.BuiltinProviders || len(c.Providers) != 4 || c.PricesChecked != PricesChecked {
		t.Fatalf("defaults: %+v", c)
	}
	own := config(t, api.SavingsConfig{Providers: []api.HostedProvider{{Name: "x", Runners: []api.RunnerPrice{{Name: "r", CPUs: 2, Memory: "8GiB", PerMinute: 0.01}}}}})
	if own.BuiltinProviders || own.PricesChecked != "" {
		t.Fatalf("own providers: %+v", own)
	}
	for _, bad := range []api.SavingsConfig{
		{Currency: "dollars"},
		{PricesChecked: "yesterday"},
		{Providers: []api.HostedProvider{{Name: "x"}}},
		{Providers: []api.HostedProvider{{Name: "x", Runners: []api.RunnerPrice{{Name: "r", CPUs: 0, Memory: "8GiB"}}}}},
		{Providers: []api.HostedProvider{{Name: "x", Runners: []api.RunnerPrice{{Name: "r", CPUs: 2, Memory: "lots"}}}}},
		{Rates: map[string]float64{"CZK": 0}},
		{Machines: map[string]api.MachineCost{"m": {Monthly: -1}}},
	} {
		if _, err := Normalize(bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}
