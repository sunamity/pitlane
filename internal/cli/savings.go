package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

const savingsUsage = `Usage: pitlane savings [--days N | --from RFC3339]     hosted-runner equivalent cost and what was saved
       pitlane savings config                            print the prices and machine costs (JSON)
       pitlane savings config set FILE                   replace them (JSON; - reads stdin)
       pitlane savings machine NAME MONTHLY [CURRENCY]   what a machine costs a month (0 removes it)
       pitlane savings rate CURRENCY RATE                units of CURRENCY per one unit of the report's currency`

func (a *App) cmdSavings(ctx context.Context, args []string) int {
	if len(args) > 0 {
		switch args[0] {
		case "config":
			if len(args) > 1 && args[1] == "set" {
				return a.savingsConfigSet(ctx, args[2:])
			}
			return a.savingsConfigShow(ctx, args[1:])
		case "machine":
			return a.savingsMachine(ctx, args[1:])
		case "rate":
			return a.savingsRate(ctx, args[1:])
		case "-h", "--help", "help":
			fmt.Fprintln(a.Stdout, savingsUsage)
			return 0
		}
	}
	return a.savingsReport(ctx, args)
}

func (a *App) savingsReport(ctx context.Context, args []string) int {
	cf := a.newFlags("savings", "[--days N | --from RFC3339]   (default: the whole history)")
	days := cf.Int("days", 0, "the last N days")
	from := cf.String("from", "", "start time, RFC 3339")
	if _, code, ok := a.parseExact(cf, args, 0); !ok {
		return code
	}
	if *days > 0 && *from != "" {
		return a.usageErr(cf, "--days and --from exclude each other")
	}
	if *days < 0 {
		return a.usageErr(cf, "--days: want a number > 0")
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	q := url.Values{}
	if *days > 0 {
		q.Set("from", time.Now().Add(-time.Duration(*days)*24*time.Hour).UTC().Format(time.RFC3339))
	} else if *from != "" {
		q.Set("from", *from)
	}
	var s api.Savings
	if err := c.Do(ctx, "savings.report", nil, q, nil, &s); err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(s)
		return 0
	}
	what := "since " + s.Since.Format(time.DateOnly)
	if s.Lifetime {
		what = "whole history, " + what
	}
	fmt.Fprintf(a.Stdout, "%s: %d runs, %d minutes; prices checked %s\n", what, s.Jobs, s.Minutes, dash(s.PricesChecked))
	for _, o := range s.OwnCosts {
		fmt.Fprintf(a.Stdout, "%s costs %s %s a month: %s over the window\n", o.Machine, num(o.Monthly), o.Currency, money(o.Cost, s.Currency))
	}
	fmt.Fprintln(a.Stdout)
	w := tabwriter.NewWriter(a.Stdout, 0, 4, 2, ' ', tabwriter.AlignRight)
	fmt.Fprintln(w, "PROVIDER\tWOULD COST\tSAVED\tSAVED PER MONTH\t")
	for _, p := range s.Providers {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t\n", p.Name, money(p.Cost, s.Currency), money(p.Saved, s.Currency), money(p.PerMonth, s.Currency))
	}
	w.Flush()
	for _, warn := range s.Warnings {
		fmt.Fprintf(a.Stderr, "pitlane: warning: %s\n", warn)
	}
	return 0
}

func num(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

func money(f float64, cur string) string {
	if cur == "USD" {
		if f < 0 {
			return fmt.Sprintf("-$%.2f", -f)
		}
		return fmt.Sprintf("$%.2f", f)
	}
	return fmt.Sprintf("%.2f %s", f, cur)
}

func (a *App) savingsConfigShow(ctx context.Context, args []string) int {
	cf := a.newFlags("savings config", "   (prints JSON)")
	if _, code, ok := a.parseExact(cf, args, 0); !ok {
		return code
	}
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	var cfg api.SavingsConfig
	if err := c.Do(ctx, "savings.config_get", nil, nil, nil, &cfg); err != nil {
		return a.fail(cf.c, err)
	}
	a.printJSON(cfg)
	return 0
}

func (a *App) savingsConfigSet(ctx context.Context, args []string) int {
	cf := a.newFlags("savings config set", "FILE   (JSON SavingsConfig; - reads stdin; providers absent restores the built-in list)")
	pos, code, ok := a.parseExact(cf, args, 1)
	if !ok {
		return code
	}
	var cfg api.SavingsConfig
	if err := a.readJSONArg(pos[0], &cfg); err != nil {
		return a.usageErr(cf, "%v", err)
	}
	return a.putSavingsConfig(ctx, cf, cfg)
}

func (a *App) putSavingsConfig(ctx context.Context, cf *cmdFlags, cfg api.SavingsConfig) int {
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	var out api.SavingsConfig
	if err := c.Do(ctx, "savings.config_put", nil, nil, cfg, &out); err != nil {
		return a.fail(cf.c, err)
	}
	if cf.c.json {
		a.printJSON(out)
		return 0
	}
	fmt.Fprintln(a.Stdout, "savings config saved")
	return 0
}

// editSavingsConfig changes the stored config: read, change, put. Built-in providers stay
// unpinned, so they keep following the built-in list.
func (a *App) editSavingsConfig(ctx context.Context, cf *cmdFlags, edit func(*api.SavingsConfig)) int {
	c, err := a.client(cf.c)
	if err != nil {
		return a.fail(cf.c, err)
	}
	var cfg api.SavingsConfig
	if err := c.Do(ctx, "savings.config_get", nil, nil, nil, &cfg); err != nil {
		return a.fail(cf.c, err)
	}
	if cfg.BuiltinProviders {
		cfg.Providers, cfg.PricesChecked = nil, ""
	}
	edit(&cfg)
	return a.putSavingsConfig(ctx, cf, cfg)
}

func (a *App) savingsMachine(ctx context.Context, args []string) int {
	cf := a.newFlags("savings machine", "NAME MONTHLY [CURRENCY]   (what the machine costs a month; 0 removes it)")
	pos, code, ok := a.parseExact(cf, args, -1)
	if !ok {
		return code
	}
	if len(pos) < 2 || len(pos) > 3 {
		return a.usageErr(cf, "expected NAME MONTHLY [CURRENCY]")
	}
	monthly, err := strconv.ParseFloat(pos[1], 64)
	if err != nil || monthly < 0 {
		return a.usageErr(cf, "MONTHLY %q: want a number >= 0", pos[1])
	}
	cur := ""
	if len(pos) == 3 {
		cur = strings.ToUpper(pos[2])
	}
	return a.editSavingsConfig(ctx, cf, func(c *api.SavingsConfig) {
		if monthly == 0 {
			delete(c.Machines, pos[0])
			return
		}
		if c.Machines == nil {
			c.Machines = map[string]api.MachineCost{}
		}
		c.Machines[pos[0]] = api.MachineCost{Monthly: monthly, Currency: cur}
	})
}

func (a *App) savingsRate(ctx context.Context, args []string) int {
	cf := a.newFlags("savings rate", "CURRENCY RATE   (units of CURRENCY per one unit of the report's currency; 0 removes it)")
	pos, code, ok := a.parseExact(cf, args, 2)
	if !ok {
		return code
	}
	r, err := strconv.ParseFloat(pos[1], 64)
	if err != nil || r < 0 {
		return a.usageErr(cf, "RATE %q: want a number >= 0", pos[1])
	}
	cur := strings.ToUpper(pos[0])
	return a.editSavingsConfig(ctx, cf, func(c *api.SavingsConfig) {
		if r == 0 {
			delete(c.Rates, cur)
			return
		}
		if c.Rates == nil {
			c.Rates = map[string]float64{}
		}
		c.Rates[cur] = r
	})
}

// readJSONArg decodes the JSON file path (- reads stdin) into v, refusing unknown fields.
func (a *App) readJSONArg(path string, v any) error {
	var b []byte
	var err error
	if path == "-" {
		b, err = io.ReadAll(a.Stdin)
	} else {
		b, err = os.ReadFile(path)
	}
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%s: %v", path, err)
	}
	return nil
}
