package api

import "time"

// ---- hosted-runner equivalent cost ----

// RunnerPrice is one size of hosted runner and what it costs per started minute.
type RunnerPrice struct {
	Name      string  `json:"name"`       // e.g. "linux-8-core"
	CPUs      float64 `json:"cpus"`       // vCPUs
	Memory    string  `json:"memory"`     // e.g. "32GiB"
	PerMinute float64 `json:"per_minute"` // in SavingsConfig.Currency
}

// HostedProvider is a hosted CI runner offering: its runner sizes, smallest first or in any order.
type HostedProvider struct {
	Name    string        `json:"name"`
	Runners []RunnerPrice `json:"runners"`
}

// MachineCost is what one machine costs to run: a monthly amount in a currency.
type MachineCost struct {
	Monthly  float64 `json:"monthly"`
	Currency string  `json:"currency"` // ISO 4217, e.g. "EUR"; empty = SavingsConfig.Currency
}

// SavingsConfig prices the runs of the org's machines as if they had run on hosted runners
// (savings.report). Each run is priced at the smallest runner of a provider with at least the
// run's declared cpus and memory, its run time rounded up to whole minutes.
type SavingsConfig struct {
	// Currency of the runner prices and of the report. Default "USD".
	Currency string `json:"currency"`
	// PricesChecked is the date the prices were last checked (YYYY-MM-DD), shown with the report.
	PricesChecked string `json:"prices_checked,omitempty"`
	// Providers to compare against. Absent: the built-in list (savings.config_get shows it).
	Providers []HostedProvider `json:"providers"`
	// BuiltinProviders is set in a config read back when no providers were put, so Providers is
	// the built-in list, which follows the built-in prices as they are updated. Ignored on put.
	BuiltinProviders bool `json:"builtin_providers,omitempty"`
	// Machines maps a machine name to what it costs; the report subtracts it. Machines not
	// listed cost nothing.
	Machines map[string]MachineCost `json:"machines,omitempty"`
	// Rates converts machine costs: units of a currency per one unit of Currency, e.g.
	// {"EUR": 0.92} when Currency is USD.
	Rates map[string]float64 `json:"rates,omitempty"`
}

// Savings is the hosted-runner equivalent cost of the runs that finished in a window, against
// each provider, less what the org's own machines cost over it.
type Savings struct {
	Since time.Time `json:"since"` // the window; for the whole history, the first recorded run's day
	Until time.Time `json:"until"`
	// Lifetime is set when the window is the whole recorded history. Runs are kept after their
	// jobs are deleted (retention), as daily totals.
	Lifetime      bool   `json:"lifetime"`
	Currency      string `json:"currency"`
	PricesChecked string `json:"prices_checked,omitempty"`
	Jobs          int    `json:"jobs"`    // runs counted: finished after starting, not served from cache
	Minutes       int64  `json:"minutes"` // their run time, each rounded up to a whole minute
	// OwnCost is what the machines in SavingsConfig.Machines cost over the window, prorated by day.
	OwnCost   float64           `json:"own_cost"`
	OwnCosts  []SavingsOwnCost  `json:"own_costs"`
	Providers []SavingsProvider `json:"providers"`
	Days      []SavingsDay      `json:"days"` // every day of the window, oldest first
	Warnings  []string          `json:"warnings,omitempty"`
}

type SavingsOwnCost struct {
	Machine  string  `json:"machine"`
	Monthly  float64 `json:"monthly"`
	Currency string  `json:"currency"`
	Cost     float64 `json:"cost"` // over the window, in Savings.Currency
}

type SavingsProvider struct {
	Name  string  `json:"name"`
	Cost  float64 `json:"cost"`  // what the runs would have cost on it
	Saved float64 `json:"saved"` // Cost less Savings.OwnCost
	// PerMonth is the cost per month at the rate of the window's last 7 days (fewer when the
	// window is shorter), less the own cost per month.
	PerMonth float64          `json:"per_month"`
	Runners  []SavingsRunner  `json:"runners"`  // sizes used, largest cost first
	Machines []SavingsMachine `json:"machines"` // largest cost first
}

type SavingsRunner struct {
	RunnerPrice
	Jobs    int     `json:"jobs"`
	Minutes int64   `json:"minutes"`
	Cost    float64 `json:"cost"`
}

type SavingsMachine struct {
	Machine string  `json:"machine"`
	Jobs    int     `json:"jobs"`
	Minutes int64   `json:"minutes"`
	Cost    float64 `json:"cost"`
}

type SavingsDay struct {
	Day     string             `json:"day"` // YYYY-MM-DD, UTC
	Jobs    int                `json:"jobs"`
	Minutes int64              `json:"minutes"`
	OwnCost float64            `json:"own_cost"`
	Costs   map[string]float64 `json:"costs"` // provider name -> cost of the day's runs
}
