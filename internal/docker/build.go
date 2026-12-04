package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
)

// BuildOptions are the parameters of POST /build (the classic builder: its output is plain text
// lines, and a build runs with no session). The context is a tar of the build context.
type BuildOptions struct {
	Tag        string
	Dockerfile string            // path inside the context
	Args       map[string]string // build args
	Labels     map[string]string // labels on the built image
	Platform   string            // e.g. linux/amd64
	// Limits of the build's RUN containers: memory (bytes, 0 none), CPUs (0 none) and the parent
	// cgroup.
	Memory       int64
	CPUs         float64
	CgroupParent string
}

// streamLine is one JSON line of the build, load and pull streams.
type streamLine struct {
	Stream      string `json:"stream"`
	Status      string `json:"status"`
	Error       string `json:"error"`
	ErrorDetail struct {
		Message string `json:"message"`
	} `json:"errorDetail"`
	Aux struct {
		ID string `json:"ID"`
	} `json:"aux"`
}

// readStream reads a JSON line stream to its end, writing its text to out (may be nil). The
// daemon answers 200 and reports a failure inside the stream, which readStream returns.
func readStream(r io.Reader, out io.Writer, each func(streamLine)) error {
	dec := json.NewDecoder(r)
	for {
		var m streamLine
		if err := dec.Decode(&m); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if m.Error != "" || m.ErrorDetail.Message != "" {
			msg := m.ErrorDetail.Message
			if msg == "" {
				msg = m.Error
			}
			return &Error{Status: 500, Message: strings.TrimSpace(msg)}
		}
		if out != nil {
			if text := m.Stream + m.Status; text != "" {
				io.WriteString(out, text)
			}
		}
		if each != nil {
			each(m)
		}
	}
}

// ImageBuild builds an image from a context tar (streamed: the caller may produce it as the
// daemon reads) and returns its id. The build's output goes to out as the daemon sends it.
// Base images that are present are used as they are (pull=false); missing ones are pulled.
func (c *Client) ImageBuild(ctx context.Context, buildContext io.Reader, o BuildOptions, out io.Writer) (string, error) {
	q := url.Values{"t": {o.Tag}, "dockerfile": {o.Dockerfile}, "rm": {"1"}, "forcerm": {"1"}, "version": {"1"}}
	for name, m := range map[string]map[string]string{"buildargs": o.Args, "labels": o.Labels} {
		if len(m) > 0 {
			b, _ := json.Marshal(m)
			q.Set(name, string(b))
		}
	}
	if o.Platform != "" {
		q.Set("platform", o.Platform)
	}
	if o.Memory > 0 {
		q.Set("memory", strconv.FormatInt(o.Memory, 10))
		q.Set("memswap", strconv.FormatInt(o.Memory, 10)) // no swap, as for the job's containers
	}
	if o.CPUs > 0 {
		q.Set("cpuperiod", "100000")
		q.Set("cpuquota", strconv.FormatInt(int64(o.CPUs*100000), 10))
	}
	if o.CgroupParent != "" {
		q.Set("cgroupparent", o.CgroupParent)
	}
	resp, err := c.doRaw(ctx, "POST", "/build", q, buildContext, "application/x-tar")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var id string
	err = readStream(resp.Body, out, func(m streamLine) {
		if m.Aux.ID != "" {
			id = m.Aux.ID
		}
	})
	if err != nil {
		return "", err
	}
	if id == "" { // older daemons only print it
		if ii, err := c.ImageInspect(ctx, o.Tag); err == nil {
			id = ii.ID
		}
	}
	return id, nil
}

// ImageSave streams `docker save` of one image (GET /images/{name}/get).
func (c *Client) ImageSave(ctx context.Context, ref string) (io.ReadCloser, error) {
	resp, err := c.do(ctx, "GET", "/images/"+ref+"/get", nil, nil)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// ImageLoad loads a docker-save tar (POST /images/load), streamed from r, and returns the image
// names it loaded ("Loaded image: <name>").
func (c *Client) ImageLoad(ctx context.Context, r io.Reader) ([]string, error) {
	resp, err := c.doRaw(ctx, "POST", "/images/load", url.Values{"quiet": {"1"}}, r, "application/x-tar")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var loaded []string
	err = readStream(resp.Body, nil, func(m streamLine) {
		for _, line := range strings.Split(m.Stream, "\n") {
			if name, ok := strings.CutPrefix(strings.TrimSpace(line), "Loaded image: "); ok {
				loaded = append(loaded, name)
			}
		}
	})
	if err != nil {
		return loaded, fmt.Errorf("docker load: %w", err)
	}
	return loaded, nil
}

// ImageTag gives an image another name (POST /images/{name}/tag).
func (c *Client) ImageTag(ctx context.Context, src, target string) error {
	repo, tag := SplitRef(target)
	return c.call(ctx, "POST", "/images/"+src+"/tag", url.Values{"repo": {repo}, "tag": {tag}}, nil, nil)
}

// ContainerArchive streams a tar of path in a container's file system, mounts included; the
// container need not run (GET /containers/{id}/archive). The entries are named after path's
// last element (path "/workspace/ci" gives "ci/...").
func (c *Client) ContainerArchive(ctx context.Context, id, path string) (io.ReadCloser, error) {
	resp, err := c.do(ctx, "GET", "/containers/"+url.PathEscape(id)+"/archive", url.Values{"path": {path}}, nil)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}
