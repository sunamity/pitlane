package cli

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/sunamity/pitlane/internal/agent"
	"github.com/sunamity/pitlane/internal/api"
	"github.com/sunamity/pitlane/internal/docker"
	"github.com/sunamity/pitlane/internal/tlspin"
)

// helperPullTimeout bounds getting the helper image at `machine join`.
const helperPullTimeout = 10 * time.Minute

// ensureImage is App.EnsureImage: the agent's own BaseLoader against the daemon at host, so
// the default helper image is loaded from the server (never a registry).
func ensureImage(ctx context.Context, host, server, pin, ref string) (string, error) {
	return withBaseLoader(ctx, host, server, pin, func(b agent.BaseLoader) (string, error) { return b.Ensure(ctx, ref) })
}

// imageAccess is App.ImageAccess: the agent's BaseLoader.Check, which says how the agent would
// get the helper image without getting it.
func imageAccess(ctx context.Context, host, server, pin, ref string) (string, error) {
	return withBaseLoader(ctx, host, server, pin, func(b agent.BaseLoader) (string, error) { return b.Check(ctx, ref) })
}

// The server's files come over the agent's own trust: its pin, else the system's roots.
func withBaseLoader(ctx context.Context, host, server, pin string, fn func(agent.BaseLoader) (string, error)) (string, error) {
	dk, err := dockerClient(ctx, host)
	if err != nil {
		return "", err
	}
	defer dk.Close()
	info, err := dk.Info(ctx)
	if err != nil {
		return "", err
	}
	return fn(agent.BaseLoader{Docker: dk, Server: server, HTTP: &http.Client{Transport: tlspin.Transport(pin)}, Arch: docker.GoArch(info.Architecture), TmpDir: os.TempDir()})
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
	return agent.DefaultHelperImage()
}

// registryOf returns the registry host of an image reference ("docker.io" for none).
func registryOf(ref string) string {
	first, _, ok := strings.Cut(ref, "/")
	if ok && (strings.ContainsAny(first, ".:") || first == "localhost") {
		return first
	}
	return "docker.io"
}

// pullHint is the fix for a helper image the agent cannot get: the server's release files for
// the default image, the runtime for a runtime that does not answer, credentials for a private
// image of an explicit helper_image.
func pullHint(ref string, err error) string {
	if repo, _ := docker.SplitRef(ref); repo == api.BaseImageRepo {
		return "on the server, put the release files in place, base image tars included (pitlane release fetch); " +
			"or set helper_image in the agent config to an image this machine has"
	}
	if !docker.IsAuthError(err) {
		return "start the container runtime (OrbStack, Docker Desktop or Docker Engine), then: pitlane doctor"
	}
	return "the helper_image " + ref + " is private on " + registryOf(ref) + ": remove helper_image from the agent config, " +
		"so the agent uses the default base image it loads from the server"
}

// helperCheck is doctor's check that the agent can get its helper image from the runtime at
// host. It gets nothing: a present image costs no network call; for a missing one it asks the
// server (or the registry of an explicit helper_image) whether it would serve it.
func (a *App) helperCheck(ctx context.Context, host string, cfg *agent.Config) api.Check {
	ref := helperImage(cfg)
	ck := api.Check{Name: "helper image"}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	state, err := a.ImageAccess(ctx, host, cfg.Server, cfg.ServerPin, ref)
	if err != nil {
		ck.Detail, ck.Next = fmt.Sprintf("%s is not on this machine and cannot be got: %v", ref, err), pullHint(ref, err)
		return ck
	}
	ck.OK, ck.Detail = true, ref+" "+state
	return ck
}
