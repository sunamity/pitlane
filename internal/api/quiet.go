package api

import (
	"fmt"
	"strconv"
	"strings"
)

// String is q as `pitlane settings set --quiet-extra` takes it.
func (q QuietExtra) String() string {
	return fmt.Sprintf("class=%s machines=%s max=%d load1_below=%s host_free_after=%s",
		q.Class, strings.Join(q.Machines, ","), q.Max, strconv.FormatFloat(q.Load1Below, 'g', -1, 64), q.HostFreeAfter)
}

// ParseQuietExtra reads QuietExtra.String's form: space-separated key=value fields, machines
// comma-separated. Every field is required but host_free_after (default 0); the server
// validates the values.
func ParseQuietExtra(s string) (QuietExtra, error) {
	var q QuietExtra
	seen := map[string]bool{}
	for _, f := range strings.Fields(s) {
		k, v, ok := strings.Cut(f, "=")
		if !ok || v == "" {
			return q, fmt.Errorf("%q: want key=value", f)
		}
		if seen[k] {
			return q, fmt.Errorf("%s given twice", k)
		}
		seen[k] = true
		var err error
		switch k {
		case "class":
			q.Class = v
		case "machines":
			q.Machines = strings.Split(v, ",")
		case "max":
			q.Max, err = strconv.Atoi(v)
		case "load1_below":
			q.Load1Below, err = strconv.ParseFloat(v, 64)
		case "host_free_after":
			q.HostFreeAfter = v
		default:
			return q, fmt.Errorf("unknown field %s (want class, machines, max, load1_below, host_free_after)", k)
		}
		if err != nil {
			return q, fmt.Errorf("%s=%s: want a number", k, v)
		}
	}
	for _, k := range []string{"class", "machines", "max", "load1_below"} {
		if !seen[k] {
			return q, fmt.Errorf("%s is required", k)
		}
	}
	return q, nil
}
