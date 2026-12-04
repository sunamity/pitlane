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
)

// helperPullTimeout bounds getting the helper image at `machine join`.
const helperPullTimeout = 10 * time.Minute

// ensureImage is App.EnsureImage: the agent's own BaseLoader against the daemon at host, so
// the default helper image is loaded from the server (never a registry).
func ensureImage(ctx context.Context, host, server, ref string) (string, error) {
	dk, err := dockerClient(ctx, host)
	if err != nil {
		return "", err
	}
	defer dk.Close()
	info, err := dk.Info(ctx)
	if err != nil {
		return "", err
	}
	return agent.BaseLoader{Docker: dk, Server: server, Arch: docker.GoArch(info.Architecture), TmpDir: os.TempDir()}.Ensure(ctx, ref)
}

// imageAccess is App.ImageAccess: whether the agent will get its helper image, without getting
// it. A present image costs no network call. A missing pitlane-base of a release is checked
// against the server's downloads, a development build's needs nothing (the agent builds it), and
// any other image is asked of its registry (GET /distribution/{ref}/json, anonymously).
func imageAccess(ctx context.Context, host, server, ref string) (string, error) {
	dk, err := dockerClient(ctx, host)
	if err != nil {
		return "", err
	}
	defer dk.Close()
	if ok, err := dk.ImageExists(ctx, ref); err != nil || ok {
		return "present", err
	}
	repo, tag := docker.SplitRef(ref)
	switch {
	case repo == api.BaseImageRepo && api.IsReleaseVersion(tag):
		info, err := dk.Info(ctx)
		if err != nil {
			return "", err
		}
		file := api.BaseImageFile("linux/" + docker.GoArch(info.Architecture))
		req, err := http.NewRequestWithContext(ctx, "HEAD", strings.TrimRight(server, "/")+"/dl/"+file, nil)
		if err != nil {
			return "", err
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return "", err
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("the server does not serve %s (%s)", file, resp.Status)
		}
		return "not loaded yet; the server serves " + file + " (the agent loads it for the first job)", nil
	case repo == api.BaseImageRepo:
		return "not built yet; this development build builds it for the first job", nil
	}
	if err := dk.DistributionInspect(ctx, ref); err != nil {
		return "", err
	}
	return "not pulled yet; the registry serves it (the agent pulls it for the first job)", nil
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
	state, err := a.ImageAccess(ctx, host, cfg.Server, ref)
	if err != nil {
		ck.Detail, ck.Next = fmt.Sprintf("%s is not on this machine and cannot be got: %v", ref, err), pullHint(ref, err)
		return ck
	}
	ck.OK, ck.Detail = true, ref+" "+state
	return ck
}
