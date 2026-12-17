package server

import (
	"bytes"
	"context"
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/server/joinpage"
	"github.com/sunamity/pitlane/scripts"
)

// The join page and its files are the only things served without a login on the public address
// (join_url, through the tunnel on ui_listen) besides logging in: a computer that is not on the
// tailnet yet gets its installer there, and with serve.yaml tailscale, a one-time Tailscale key
// for its join code.

const (
	// tailnetKeyBurst and tailnetKeyRefill limit the keys join.tailnet_key gets server-wide, for
	// valid codes only (behind a tunnel every request has the tunnel's address, so a per-source
	// limit would be one limit anyway).
	tailnetKeyBurst  = 6
	tailnetKeyRefill = 10 * time.Minute
	maxTailnetKeyReq = 1 << 10
)

var joinTmpl = template.Must(template.New("join").Parse(joinpage.HTML))

func (s *Server) joinConfigured() error {
	if s.opts.JoinURL == "" {
		return api.E(api.CodeNotFound, "set join_url in serve.yaml (the server's public address, e.g. through a tunnel)", "this server has no join page")
	}
	return nil
}

func (s *Server) joinPage(c *call) (any, error) {
	if err := s.joinConfigured(); err != nil {
		return nil, err
	}
	var b bytes.Buffer
	server := s.publicURL(c.r)
	direct := strings.HasPrefix(server, "https://")
	err := joinTmpl.Execute(&b, map[string]any{"Server": server, "JoinURL": s.opts.JoinURL, "TailnetKeys": s.tailscale != nil && !direct,
		"Direct": direct, "Pin": s.pinFor(server)})
	if err != nil {
		return nil, err
	}
	h := c.w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	// The code is in the fragment; keep the page out of other sites' Referer headers.
	h.Set("Referrer-Policy", "no-referrer")
	c.w.Write(b.Bytes())
	return written, nil
}

func (s *Server) joinFile(c *call) (any, error) {
	if err := s.joinConfigured(); err != nil {
		return nil, err
	}
	c.w.Header().Set("Cache-Control", "no-cache")
	switch c.r.PathValue("file") {
	case "install.sh":
		return s.installScript(c)
	case "install.ps1":
		c.w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		http.ServeContent(c.w, c.r, "install.ps1", started, bytes.NewReader(scripts.InstallPS1))
	case "join.js":
		c.w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		http.ServeContent(c.w, c.r, "join.js", started, bytes.NewReader(joinpage.JS))
	default:
		return nil, api.E(api.CodeNotFound, "", "no join file %q", c.r.PathValue("file"))
	}
	return written, nil
}

// joinTailnetKey exchanges an unused join code for a one-time Tailscale auth key. The code stays
// usable (the machine joins with it next); each code gets at most api.TailnetKeysPerInvite keys.
func (s *Server) joinTailnetKey(c *call) (any, error) {
	if err := s.joinConfigured(); err != nil {
		return nil, err
	}
	if s.tailscale == nil {
		return nil, api.E(api.CodeNotFound, "sign in to Tailscale on the machine instead, or set tailscale in serve.yaml",
			"this server gives out no Tailscale keys")
	}
	var req api.TailnetKeyRequest
	if err := decode(c, &req, maxTailnetKeyReq); err != nil {
		return nil, err
	}
	if req.Code == "" {
		return nil, api.E(api.CodeInviteInvalid, "open the join link you were sent", "a join code is required")
	}
	// The code first: only a valid one spends the server-wide limit, so requests without one
	// cannot keep real joins from getting keys. Codes are random, so guessing one is hopeless.
	ctx, hash := c.r.Context(), hashSecret(strings.TrimSpace(req.Code))
	if err := s.store.TailnetKey(ctx, c.org(), hash, api.TailnetKeysPerInvite); err != nil {
		return nil, err
	}
	now := s.now()
	if !s.tailnetKeyBuckets.take("all", now) {
		s.store.UntailnetKey(context.WithoutCancel(ctx), c.org(), hash)
		return nil, api.E(api.CodeBusy, "retry in a few minutes", "too many Tailscale key requests; at most %d at once, then one per %s", tailnetKeyBurst, tailnetKeyRefill)
	}
	key, err := s.tailscale.authKey(ctx, now)
	if err != nil {
		s.store.UntailnetKey(context.WithoutCancel(ctx), c.org(), hash) // the code keeps its tries
		s.log.Error("tailscale auth key", "err", err)
		return nil, api.E(api.CodeInternal, "ask the server's admin to check serve.yaml tailscale (the OAuth client, its auth_keys scope and tags)", "the server could not get a Tailscale key")
	}
	s.log.Info("tailscale auth key for a join code")
	return api.TailnetKey{AuthKey: key, ExpiresAt: now.Add(tailnetKeyTTL).UTC().Truncate(time.Second)}, nil
}

// joinLink is the join page's link for an invite: the code (and budget) in the fragment.
func (s *Server) joinLink(inv api.Invite, req api.InviteRequest) string {
	v := url.Values{"code": {inv.Code}}
	if req.CPUs > 0 {
		v.Set("cpus", strconv.FormatFloat(req.CPUs, 'f', -1, 64))
	}
	if req.Memory != "" {
		v.Set("memory", req.Memory)
	}
	return s.opts.JoinURL + "/join#" + v.Encode()
}
