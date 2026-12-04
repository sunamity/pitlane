package cli

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/agent"
	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/docker"
)

// helperPullTimeout bounds the helper image pull of `machine join` and `doctor`.
const helperPullTimeout = 10 * time.Minute

// ensureImage is App.EnsureImage: the same Docker client and pull path the agent uses.
func ensureImage(ctx context.Context, host, ref string) (bool, error) {
	dk, err := docker.New(host)
	if err != nil {
		return false, err
	}
	defer dk.Close()
	if err := dk.Ping(ctx); err != nil {
		return false, err
	}
	return dk.EnsureImage(ctx, ref, nil)
}

func helperImage(cfg *agent.Config) string {
	if cfg.HelperImage != "" {
		return cfg.HelperImage
	}
	return agent.DefaultHelperImage
}

// registryOf returns the registry host of an image reference ("docker.io" for none).
func registryOf(ref string) string {
	first, _, ok := strings.Cut(ref, "/")
	if ok && (strings.ContainsAny(first, ".:") || first == "localhost") {
		return first
	}
	return "docker.io"
}

// pullHint is the fix for a pull that failed: credentials for a private image, or a runtime that
// does not answer.
func pullHint(ref string, err error) string {
	if !docker.IsAuthError(err) {
		return "start the container runtime (OrbStack, Docker Desktop or Docker Engine), then: pitlane doctor"
	}
	reg := registryOf(ref)
	if reg == "ghcr.io" {
		return "the image is private: log in once on this machine with `docker login ghcr.io -u <your GitHub user>` and, " +
			"as the password, a classic personal access token with the read:packages scope " +
			"(create one at https://github.com/settings/tokens/new?scopes=read:packages&description=pitlane)"
	}
	return "the image is private: log in once on this machine with `docker login " + reg + "`"
}

// helperCheck is doctor's check that the agent can get its helper image. An image that is
// already present costs no network call.
func (a *App) helperCheck(ctx context.Context, cfg *agent.Config) api.Check {
	ref := helperImage(cfg)
	ck := api.Check{Name: "helper image"}
	ctx, cancel := context.WithTimeout(ctx, helperPullTimeout)
	defer cancel()
	pulled, err := a.EnsureImage(ctx, cfg.DockerHost, ref)
	switch {
	case err != nil:
		ck.Detail, ck.Next = fmt.Sprintf("cannot pull %s: %v", ref, err), pullHint(ref, err)
	case pulled:
		ck.OK, ck.Detail = true, ref+" pulled"
	default:
		ck.OK, ck.Detail = true, ref+" present"
	}
	return ck
}
