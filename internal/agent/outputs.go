package agent

import (
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/sunamity/pitlane/internal/api"
)

// DefaultOutputsMax applies when a job spec carries no outputs_max.
const DefaultOutputsMax = 1 << 20

// collectOutputs reads the regular files directly in dir (not recursive), in name order, while
// their total size stays within max. Everything else is skipped with a note for the job log.
// The directory is written by the job container, so nothing here follows a symlink: a job must
// not be able to make the agent read host files.
func collectOutputs(dir string, max int64) (map[string][]byte, []string, error) {
	if max <= 0 {
		max = DefaultOutputsMax
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, err
	}
	out := map[string][]byte{}
	var notes []string
	var total int64
	for _, e := range entries {
		name := e.Name()
		if !e.Type().IsRegular() {
			notes = append(notes, fmt.Sprintf("output %s skipped: not a regular file", name))
			continue
		}
		b, err := readNoFollow(filepath.Join(dir, name), max-total)
		switch {
		case err == errTooBig:
			notes = append(notes, fmt.Sprintf("output %s skipped: outputs_max %s reached", name, api.FormatSize(max)))
			continue
		case err != nil:
			notes = append(notes, fmt.Sprintf("output %s skipped: %v", name, err))
			continue
		}
		out[name] = b
		total += int64(len(b))
	}
	return out, notes, nil
}

var errTooBig = fmt.Errorf("too big")

// readNoFollow reads a regular file without following a final symlink, refusing more than limit bytes.
func readNoFollow(path string, limit int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|oSafeOpen, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file")
	}
	if fi.Size() > limit {
		return nil, errTooBig
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit { // grew while we read it
		return nil, errTooBig
	}
	return b, nil
}
