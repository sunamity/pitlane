package server

import (
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/savings"
)

func (s *Server) savingsConfig(c *call) (api.SavingsConfig, error) {
	cfg, err := s.store.SavingsConfig(c.r.Context(), c.org())
	if err != nil {
		return cfg, err
	}
	return savings.Normalize(cfg)
}

func (s *Server) savingsReport(c *call) (any, error) {
	cfg, err := s.savingsConfig(c)
	if err != nil {
		return nil, err
	}
	until := s.now()
	var from time.Time
	if v := c.r.URL.Query().Get("from"); v != "" {
		if from, err = time.Parse(time.RFC3339, v); err != nil {
			return nil, api.E(api.CodeBadRequest, "", "from=%q is not RFC 3339 (e.g. 2026-01-01T00:00:00Z)", v)
		}
	}
	runs, err := s.store.Runs(c.r.Context(), c.org(), from, until)
	if err != nil {
		return nil, err
	}
	// The history starts on the first recorded run's day (today when there is none): the whole
	// history's window, and the machines cost nothing before it.
	first, err := s.store.FirstRun(c.r.Context(), c.org())
	if err != nil {
		return nil, err
	}
	if first.IsZero() {
		first = until.UTC().Truncate(24 * time.Hour)
	}
	since := from
	if from.IsZero() {
		since = first
	}
	return savings.Compute(cfg, runs, since, until, first, from.IsZero()), nil
}

func (s *Server) savingsConfigGet(c *call) (any, error) { return s.savingsConfig(c) }

func (s *Server) savingsConfigPut(c *call) (any, error) {
	var in api.SavingsConfig
	if err := decode(c, &in, maxJSON); err != nil {
		return nil, err
	}
	cfg, err := savings.Normalize(in)
	if err != nil {
		return nil, err
	}
	// Without providers the built-in list applies, and keeps applying as it is updated.
	stored := cfg
	if cfg.BuiltinProviders {
		stored.Providers, stored.PricesChecked, stored.BuiltinProviders = nil, in.PricesChecked, false
	}
	return cfg, s.store.PutSavingsConfig(c.r.Context(), c.org(), stored, c.p.Name)
}
