package server

import (
	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/cloud"
)

// cloudPause turns cloud overflow off and leaves the rest of the config as stored: the emergency
// stop for an operate token (a phone), which cloud.config_put (admin) is not. Like config_put
// with enabled false it always works: no worker starts any more, and the workers take no new job
// and are deleted once theirs end.
func (s *Server) cloudPause(c *call) (any, error) { return s.cloudSetEnabled(c, false) }

// cloudResume turns cloud overflow on again with the stored config, under the same checks as
// cloud.config_put turning it on.
func (s *Server) cloudResume(c *call) (any, error) { return s.cloudSetEnabled(c, true) }

func (s *Server) cloudSetEnabled(c *call, on bool) (any, error) {
	ctx, org := c.r.Context(), c.org()
	s.cloud.admit.Lock() // as cloud.config_put: one config change, reservation or bake start at a time
	defer s.cloud.admit.Unlock()
	cur, err := s.store.CloudConfig(ctx, org)
	if err != nil {
		return nil, err
	}
	if on && len(cur.Providers) == 0 {
		return nil, api.E(api.CodeConflict, "cloud.config_put", "cloud overflow has no provider to turn on")
	}
	if cur.Enabled == on {
		return s.cloudStatusOf(ctx, org)
	}
	_, err = s.store.PutCloudConfig(ctx, org, cur, c.p.Name, func(old api.CloudConfig, live []api.CloudWorker) (api.CloudConfig, error) {
		// The stored config as it is in the transaction (sealed credentials included), only the
		// switch turned.
		in := old
		in.Enabled = on
		if !on {
			return in, nil // the emergency stop never fails
		}
		pol, err := cloud.ParsePolicy(in)
		if err != nil {
			return in, api.E(api.CodeConflict, "cloud.config_put", "the stored config does not parse: %v", err)
		}
		if err := oneAccountEach(old, in); err != nil {
			return in, err
		}
		return in, capsHold(pol, old, in, live)
	})
	if err != nil {
		return nil, err
	}
	return s.cloudStatusOf(ctx, org)
}
