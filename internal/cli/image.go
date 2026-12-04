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

// helperPullTimeout bounds the helper image pull of `machine join`.
const helperPullTimeout = 10 * time.Minute

// ensureImage is App.EnsureImage: the same Docker client and pull path the agent uses.
func ensureImage(ctx context.Context, host, ref string) (bool, error) {
	dk, err := dockerClient(ctx, host)
	if err != nil {
		return false, err
	}
	defer dk.Close()
	return dk.EnsureImage(ctx, ref, nil)
}

// imageAccess is App.ImageAccess: a local inspect, then, for a missing image, the registry's
// answer to GET /distribution/{ref}/json. Nothing is pulled.
func imageAccess(ctx context.Context, host, ref string) (bool, error) {
	dk, err := dockerClient(ctx, host)
	if err != nil {
		return false, err
	}
	defer dk.Close()
	if ok, err := dk.ImageExists(ctx, ref); err != nil || ok {
		return ok, err
	}
	return false, dk.DistributionInspect(ctx, ref)
}

func dockerClient(ctx context.Context, host string) (*docker.Client, error) {
	dk, err := docker.New(host)
	if err != nil {
		return nil, err
	}
	if err := dk.Ping(ctx); err != nil {
		dk.Close()
		return nil, err
	}
	return dk, nil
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

// helperCheck is doctor's check that the agent can get its helper image from the runtime at
// host. It pulls nothing: an image that is present costs no network call; for a missing one it
// asks the registry (anonymously) whether it would serve it.
func (a *App) helperCheck(ctx context.Context, host string, cfg *agent.Config) api.Check {
	ref := helperImage(cfg)
	ck := api.Check{Name: "helper image"}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	present, err := a.ImageAccess(ctx, host, ref)
	switch {
	case present:
		ck.OK, ck.Detail = true, ref+" present"
	case err != nil:
		ck.Detail, ck.Next = fmt.Sprintf("%s is not on this machine and the registry check failed: %v", ref, err), pullHint(ref, err)
		if docker.IsAuthError(err) {
			// The check is anonymous; the agent's pull also uses a stored login.
			ck.Next += "; if you have logged in already, run `docker pull " + ref + "` once"
		}
	default:
		ck.OK, ck.Detail = true, ref+" not pulled yet; the registry serves it (the agent pulls it for the first job)"
	}
	return ck
}
