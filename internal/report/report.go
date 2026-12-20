// Package report turns a finished job's test reports and log into a short, structured result
// for coding agents: which tests failed, where, and the few log lines around the first error.
// It knows formats, not stacks: JUnit XML, `go test -json` and TAP files the job writes to
// $PITLANE_OUT, and, failing those, common failure lines in the log itself.
package report

import (
	"bufio"
	"bytes"
	"encoding/json"
	"encoding/xml"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Failure is one failing test.
type Failure struct {
	Test    string `json:"test"`
	Suite   string `json:"suite,omitempty"` // JUnit classname or suite, Go package
	File    string `json:"file,omitempty"`
	Line    int    `json:"line,omitempty"`
	Message string `json:"message,omitempty"` // first lines of the failure, at most MessageMax bytes
	Source  string `json:"source"`            // the output file, or "log"
}

// Limits keep a digest small.
const (
	MessageMax  = 400
	FailuresMax = 20
)

// Files parses every report among a job's output files, in name order, and returns their
// failures (all of them; the caller caps).
func Files(outputs map[string][]byte) []Failure {
	var out []Failure
	for _, name := range slices.Sorted(maps.Keys(outputs)) {
		out = append(out, Parse(name, outputs[name])...)
	}
	return out
}

// Parse detects the format of one file by its content and returns its failures; nil for a file
// that is no report it knows.
func Parse(name string, b []byte) []Failure {
	head := bytes.TrimSpace(b[:min(len(b), 4096)])
	var fs []Failure
	switch {
	case bytes.Contains(head, []byte("<testsuite")) || bytes.Contains(head, []byte("<testsuites")):
		fs = junit(b)
	case bytes.HasPrefix(head, []byte("{")) && bytes.Contains(head, []byte(`"Action"`)):
		fs = goJSON(b)
	case bytes.HasPrefix(head, []byte("TAP version")) || tapPlan.Match(firstLine(head)):
		fs = tap(b)
	}
	for i := range fs {
		fs[i].Source = name
	}
	return fs
}

func firstLine(b []byte) []byte {
	if i := bytes.IndexByte(b, '\n'); i >= 0 {
		return b[:i]
	}
	return b
}

// fileLine finds the first "path/file.ext:123" in s: where a failure points to.
var fileLineRe = regexp.MustCompile(`([A-Za-z0-9_./\\-]+\.[A-Za-z][A-Za-z0-9]{0,5}):(\d+)`)

func fileLine(s string) (string, int) {
	for _, m := range fileLineRe.FindAllStringSubmatch(s, -1) {
		n, err := strconv.Atoi(m[2])
		if err != nil || n == 0 || strings.HasPrefix(m[1], "http") {
			continue
		}
		f := strings.TrimPrefix(m[1], "./")
		if strings.HasPrefix(f, "//") { // file:///abs/path
			f = "/" + strings.TrimLeft(f, "/")
		}
		return f, n
	}
	return "", 0
}

// clip trims s to its first lines, at most MessageMax bytes, without ANSI colours.
func clip(s string) string {
	s = strings.TrimSpace(ansi.ReplaceAllString(s, ""))
	if len(s) <= MessageMax {
		return s
	}
	cut := s[:MessageMax]
	for !utfStart(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut + "…"
}

// utfStart reports whether s does not end inside a multi-byte character.
func utfStart(s string) bool {
	for i := len(s) - 1; i >= 0 && i >= len(s)-4; i-- {
		c := s[i]
		if c < 0x80 {
			return true
		}
		if c >= 0xC0 {
			need := 2
			if c >= 0xF0 {
				need = 4
			} else if c >= 0xE0 {
				need = 3
			}
			return len(s)-i >= need
		}
	}
	return true
}

var ansi = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)

// JUnit XML: <testsuites><testsuite><testcase name classname file line><failure message>…

type junitCase struct {
	Name      string      `xml:"name,attr"`
	Classname string      `xml:"classname,attr"`
	File      string      `xml:"file,attr"`
	Line      int         `xml:"line,attr"`
	Failures  []junitFail `xml:"failure"`
	Errors    []junitFail `xml:"error"`
}

type junitFail struct {
	Message string `xml:"message,attr"`
	Type    string `xml:"type,attr"`
	Text    string `xml:",chardata"`
}

func junit(b []byte) []Failure {
	var out []Failure
	d := xml.NewDecoder(bytes.NewReader(b))
	d.Strict = false
	suite := ""
	for {
		tok, err := d.Token()
		if err != nil {
			return out
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		switch se.Name.Local {
		case "testsuite":
			for _, a := range se.Attr {
				if a.Name.Local == "name" {
					suite = a.Value
				}
			}
		case "testcase":
			var c junitCase
			if d.DecodeElement(&c, &se) != nil {
				return out
			}
			for _, f := range append(c.Failures, c.Errors...) {
				fl := Failure{Test: c.Name, Suite: c.Classname, File: c.File, Line: c.Line}
				if fl.Suite == "" {
					fl.Suite = suite
				}
				body := strings.TrimSpace(f.Message + "\n" + f.Text)
				if fl.File == "" || fl.Line == 0 {
					if file, line := fileLine(f.Text + "\n" + f.Message); file != "" {
						if fl.File == "" || strings.HasSuffix(file, fl.File) || strings.HasSuffix(fl.File, file) {
							fl.File, fl.Line = file, line
						}
					}
				}
				fl.Message = clip(body)
				out = append(out, fl)
			}
		}
	}
}

// go test -json: one event per line, {"Action","Package","Test","Output"}.

type goEvent struct {
	Action  string
	Package string
	Test    string
	Output  string
}

func goJSON(b []byte) []Failure {
	type key struct{ pkg, test string }
	output := map[key]*strings.Builder{}
	var failed []key
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		var ev goEvent
		if json.Unmarshal(sc.Bytes(), &ev) != nil {
			continue
		}
		k := key{ev.Package, ev.Test}
		switch ev.Action {
		case "output":
			sb := output[k]
			if sb == nil {
				sb = &strings.Builder{}
				output[k] = sb
			}
			if sb.Len() < 16<<10 {
				sb.WriteString(ev.Output)
			}
		case "fail":
			failed = append(failed, k)
		}
	}
	// A failing subtest fails its parents too: report the leaves only.
	leaf := func(k key) bool {
		for _, o := range failed {
			if o.pkg == k.pkg && k.test != "" && strings.HasPrefix(o.test, k.test+"/") {
				return false
			}
		}
		return true
	}
	var out []Failure
	tests := map[string]bool{}
	for _, k := range failed {
		if k.test != "" {
			tests[k.pkg] = true
		}
	}
	for _, k := range failed {
		if !leaf(k) || (k.test == "" && tests[k.pkg]) {
			continue // a package failing because its tests did
		}
		text := ""
		if sb := output[k]; sb != nil {
			text = goFailureText(sb.String())
		}
		f := Failure{Test: k.test, Suite: k.pkg}
		if f.Test == "" {
			f.Test = k.pkg // the package itself failed: a build error, a panic in init, a timeout
		}
		f.File, f.Line = fileLine(text)
		f.Message = clip(text)
		out = append(out, f)
	}
	return out
}

// goFailureText drops go test's own bookkeeping lines (=== RUN, --- FAIL, PASS/FAIL/ok lines).
func goFailureText(s string) string {
	var keep []string
	for _, l := range strings.Split(s, "\n") {
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "=== ") || strings.HasPrefix(t, "--- ") || t == "FAIL" || t == "PASS" ||
			strings.HasPrefix(t, "FAIL\t") || strings.HasPrefix(t, "ok  \t") || strings.HasPrefix(t, "exit status") {
			continue
		}
		keep = append(keep, t)
	}
	return strings.Join(keep, "\n")
}

// TAP: "not ok 3 - description" with an optional YAML block (message, at/file/line).

var (
	tapPlan   = regexp.MustCompile(`^\d+\.\.\d+`)
	tapNotOK  = regexp.MustCompile(`^\s*not ok\b\s*\d*\s*(?:-\s*)?(.*)$`)
	tapTodo   = regexp.MustCompile(`(?i)#\s*(todo|skip)\b`)
	yamlField = regexp.MustCompile(`^\s*(message|at|file|line|stack|location)\s*:\s*['"]?(.*?)['"]?\s*$`)
)

func tap(b []byte) []Failure {
	var out []Failure
	var cur *Failure
	inYAML := false
	// where says how cur's file was found: "file" (file/line fields) wins over the failing
	// assertion in "at" or a stack, which wins over "location" (where the test is declared).
	where := ""
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		l := sc.Text()
		t := strings.TrimSpace(l)
		switch {
		case t == "---" && cur != nil:
			inYAML = true
			continue
		case t == "..." && inYAML:
			inYAML = false
			continue
		}
		if inYAML && cur != nil {
			m := yamlField.FindStringSubmatch(l)
			key, val := "stack", t // a line of a block (stack: |-)
			if m != nil {
				key, val = m[1], m[2]
			}
			switch key {
			case "message":
				cur.Message = clip(val)
			case "file":
				cur.File, where = val, "file"
			case "line":
				cur.Line, _ = strconv.Atoi(val)
			case "at", "stack", "location":
				if where == "file" || (where == "stack" && key != "location") || (key == "location" && where != "") {
					break
				}
				if f, n := fileLine(val); f != "" {
					cur.File, cur.Line = f, n
					where = "stack"
					if key == "location" {
						where = "location"
					}
				}
			}
			continue
		}
		if m := tapNotOK.FindStringSubmatch(l); m != nil && !tapTodo.MatchString(m[1]) {
			out = append(out, Failure{Test: strings.TrimSpace(m[1])})
			cur, where = &out[len(out)-1], ""
			continue
		}
		if !strings.HasPrefix(t, "#") {
			cur = nil
		}
	}
	return out
}

// Log reads failures from a plain log when the job wrote no report: Go's "--- FAIL: TestX" with
// the "file_test.go:12: message" lines under it, pytest's "FAILED path::test - message" summary,
// and Jest/Vitest's "FAIL path" and "● Suite › test" lines.
func Log(log []byte) []Failure {
	var out []Failure
	var cur *Failure
	seen := map[string]bool{}
	add := func(f Failure) {
		k := f.Suite + "\x00" + f.Test
		if seen[k] {
			cur = nil
			return
		}
		seen[k] = true
		f.Source = "log"
		out = append(out, f)
		cur = &out[len(out)-1]
	}
	sc := bufio.NewScanner(bytes.NewReader(log))
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		l := ansi.ReplaceAllString(sc.Text(), "")
		t := strings.TrimSpace(l)
		switch {
		case strings.HasPrefix(t, "--- FAIL: "):
			name := strings.TrimPrefix(t, "--- FAIL: ")
			if i := strings.Index(name, " ("); i >= 0 {
				name = name[:i]
			}
			add(Failure{Test: name})
		case strings.HasPrefix(t, "FAILED ") && strings.Contains(t, "::"):
			rest := strings.TrimPrefix(t, "FAILED ")
			msg := ""
			if i := strings.Index(rest, " - "); i >= 0 {
				rest, msg = rest[:i], rest[i+3:]
			}
			file, test, _ := strings.Cut(rest, "::")
			add(Failure{Test: test, File: file, Message: clip(msg)})
		case strings.HasPrefix(t, "● ") && strings.Contains(t, " › "):
			add(Failure{Test: strings.TrimPrefix(t, "● ")})
		case cur != nil && cur.Message == "" && t != "" && !strings.HasPrefix(t, "=== ") && !strings.HasPrefix(t, "--- "):
			cur.Message = clip(t)
			if cur.File == "" {
				cur.File, cur.Line = fileLine(t)
			}
		case cur != nil && cur.File == "":
			cur.File, cur.Line = fileLine(t)
		}
	}
	return out
}

// errorLine matches lines that usually start a failure, in any stack.
var errorLine = regexp.MustCompile(`(?i)(^|\s|\[)(--- FAIL|FAIL\b|FAILED|panic:|fatal error|error[:\[]|Error:|exception|Traceback|AssertionError|not ok\b|✗|×|✕|● )`)

// Excerpt returns at most max lines of the log around the first line that looks like an error
// (a few lines before it, the rest after), else its last max lines. Pitlane's own "[pitlane]"
// lines are dropped except the last, which says how the job ended.
func Excerpt(log []byte, max int) string {
	if max <= 0 {
		return ""
	}
	var lines []string
	last := ""
	for _, l := range strings.Split(strings.TrimRight(ansi.ReplaceAllString(string(log), ""), "\n"), "\n") {
		if strings.HasPrefix(l, "[pitlane] ") {
			last = l
			continue
		}
		lines = append(lines, strings.TrimRight(l, "\r "))
	}
	first := -1
	for i, l := range lines {
		if errorLine.MatchString(l) {
			first = i
			break
		}
	}
	room := max
	if last != "" {
		room--
	}
	var pick []string
	if first < 0 {
		pick = lines[max0(len(lines)-room):]
	} else {
		start := max0(first - 3)
		pick = lines[start:min(len(lines), start+room)]
	}
	for len(pick) > 0 && strings.TrimSpace(pick[0]) == "" {
		pick = pick[1:]
	}
	for i, l := range pick {
		if len(l) > 300 {
			pick[i] = clipLine(l)
		}
	}
	if last != "" {
		pick = append(pick, last)
	}
	return strings.Join(pick, "\n")
}

func clipLine(l string) string {
	cut := l[:300]
	for !utfStart(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut + "…"
}

func max0(n int) int { return max(n, 0) }
