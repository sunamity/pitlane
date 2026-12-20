package report

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

func want(t *testing.T, got []Failure, wants ...Failure) {
	t.Helper()
	if len(got) != len(wants) {
		t.Fatalf("got %d failures, want %d: %+v", len(got), len(wants), got)
	}
	for i, w := range wants {
		g := got[i]
		if g.Test != w.Test || g.Suite != w.Suite || g.File != w.File || g.Line != w.Line || !strings.Contains(g.Message, w.Message) {
			t.Errorf("failure %d:\n got %+v\nwant %+v", i, g, w)
		}
	}
}

func TestJUnitPytest(t *testing.T) {
	x := `<?xml version="1.0" encoding="utf-8"?><testsuites><testsuite name="pytest" errors="0" failures="1" tests="3">
<testcase classname="tests.test_cart" name="test_add" time="0.01"/>
<testcase classname="tests.test_cart" name="test_total" time="0.02"><failure message="AssertionError: assert 41 == 42">def test_total():
&gt;       assert cart.total() == 42
E       AssertionError: assert 41 == 42

tests/test_cart.py:18: AssertionError</failure></testcase>
<testcase classname="tests.test_cart" name="test_skip"><skipped message="later"/></testcase>
</testsuite></testsuites>`
	got := Parse("junit.xml", []byte(x))
	want(t, got, Failure{Test: "test_total", Suite: "tests.test_cart", File: "tests/test_cart.py", Line: 18, Message: "assert 41 == 42"})
	if got[0].Source != "junit.xml" {
		t.Fatalf("source: %q", got[0].Source)
	}
}

func TestJUnitFileAttrAndErrors(t *testing.T) {
	x := `<testsuite name="vitest"><testcase classname="src/cart.test.ts" name="cart &gt; totals" file="src/cart.test.ts" line="12">
<failure message="expected 41 to be 42" type="AssertionError">AssertionError: expected 41 to be 42
 ❯ src/cart.test.ts:14:20</failure></testcase>
<testcase name="boot" classname=""><error message="ECONNREFUSED 127.0.0.1:5432"/></testcase></testsuite>`
	want(t, Parse("r.xml", []byte(x)),
		Failure{Test: "cart > totals", Suite: "src/cart.test.ts", File: "src/cart.test.ts", Line: 12, Message: "expected 41 to be 42"},
		Failure{Test: "boot", Suite: "vitest", Message: "ECONNREFUSED"})
}

func goEvents(evs ...map[string]string) []byte {
	var b strings.Builder
	for _, e := range evs {
		j, _ := json.Marshal(e)
		b.Write(j)
		b.WriteByte('\n')
	}
	return []byte(b.String())
}

func TestGoJSON(t *testing.T) {
	pkg := "example.com/app/cart"
	b := goEvents(
		map[string]string{"Action": "run", "Package": pkg, "Test": "TestTotal"},
		map[string]string{"Action": "output", "Package": pkg, "Test": "TestTotal", "Output": "=== RUN   TestTotal\n"},
		map[string]string{"Action": "run", "Package": pkg, "Test": "TestTotal/discount"},
		map[string]string{"Action": "output", "Package": pkg, "Test": "TestTotal/discount", "Output": "    cart_test.go:31: total = 41, want 42\n"},
		map[string]string{"Action": "output", "Package": pkg, "Test": "TestTotal/discount", "Output": "--- FAIL: TestTotal/discount (0.00s)\n"},
		map[string]string{"Action": "fail", "Package": pkg, "Test": "TestTotal/discount"},
		map[string]string{"Action": "fail", "Package": pkg, "Test": "TestTotal"},
		map[string]string{"Action": "pass", "Package": pkg, "Test": "TestAdd"},
		map[string]string{"Action": "output", "Package": pkg, "Output": "FAIL\n"},
		map[string]string{"Action": "fail", "Package": pkg},
		// A package that does not build fails without a test.
		map[string]string{"Action": "output", "Package": "example.com/app/db", "Output": "# example.com/app/db\ndb/store.go:12:2: undefined: sqlx\n"},
		map[string]string{"Action": "fail", "Package": "example.com/app/db"},
	)
	want(t, Parse("go.json", b),
		Failure{Test: "TestTotal/discount", Suite: pkg, File: "cart_test.go", Line: 31, Message: "total = 41, want 42"},
		Failure{Test: "example.com/app/db", Suite: "example.com/app/db", File: "db/store.go", Line: 12, Message: "undefined: sqlx"})
}

func TestTAP(t *testing.T) {
	x := `TAP version 13
# Subtest: cart
ok 1 - adds
not ok 2 - totals
  ---
  duration_ms: 1.2
  failureType: 'testCodeFailure'
  message: 'Expected values to be strictly equal: 41 !== 42'
  location: '/app/test/cart.test.js:9:3'
  stack: |-
    TestContext.<anonymous> (file:///app/test/cart.test.js:12:10)
  ...
not ok 3 - later # TODO
1..3
`
	want(t, Parse("t.tap", []byte(x)), Failure{Test: "totals", File: "/app/test/cart.test.js", Line: 12, Message: "41 !== 42"})
}

func TestUnknownFilesIgnored(t *testing.T) {
	if fs := Files(map[string][]byte{"coverage.txt": []byte("mode: set\n"), "shot.png": {0x89, 'P', 'N', 'G'}}); len(fs) != 0 {
		t.Fatalf("%+v", fs)
	}
}

func TestLogFallbacks(t *testing.T) {
	log := "=== RUN   TestTotal\n    cart_test.go:31: total = 41, want 42\n--- FAIL: TestTotal (0.00s)\n" +
		"\x1b[31mFAILED\x1b[0m tests/test_api.py::test_login - assert 401 == 200\n" +
		" ● Cart › totals\n\n    expect(received).toBe(expected)\n    at Object.<anonymous> (src/cart.test.ts:14:20)\n"
	got := Log([]byte(log))
	want(t, got,
		Failure{Test: "TestTotal"},
		Failure{Test: "test_login", File: "tests/test_api.py", Message: "assert 401 == 200"},
		Failure{Test: "Cart › totals", File: "src/cart.test.ts", Line: 14, Message: "expect(received)"})
}

func TestExcerpt(t *testing.T) {
	var lines []string
	for i := range 100 {
		lines = append(lines, "step "+string(rune('a'+i%26)))
	}
	lines[60] = "Error: connection refused"
	log := "[pitlane] queued\n" + strings.Join(lines, "\n") + "\n[pitlane] failed (exit 1)\n"
	ex := strings.Split(Excerpt([]byte(log), 10), "\n")
	if len(ex) != 10 || ex[3] != "Error: connection refused" || ex[9] != "[pitlane] failed (exit 1)" {
		t.Fatalf("excerpt: %q", ex)
	}
	// No error line: the end of the log.
	ex = strings.Split(Excerpt([]byte("a\nb\nc\nd\n"), 2), "\n")
	if strings.Join(ex, ",") != "c,d" {
		t.Fatalf("tail: %q", ex)
	}
	if long := Excerpt([]byte(strings.Repeat("é", 400)), 5); len(long) > 310 || !strings.HasSuffix(long, "…") {
		t.Fatalf("long line: %d bytes", len(long))
	}
}

func TestBuild(t *testing.T) {
	start := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	end := start.Add(83 * time.Second)
	one := 1
	j := api.Job{ID: "j1", Project: "web", Scope: "unit", Commit: strings.Repeat("ab", 20), State: api.StateFailed, ExitCode: &one,
		Machine: "m1", StartedAt: &start, FinishedAt: &end}
	junit := []byte(`<testsuite name="s"><testcase name="t1" classname="c"><failure message="boom">x.py:3</failure></testcase></testsuite>`)
	d := Build(j, map[string][]byte{"junit.xml": junit}, []byte("Error: boom\n"))
	if d.Duration != "1m23s" || len(d.Failures) != 1 || d.Failures[0].File != "x.py" || d.LogExcerpt != "Error: boom" ||
		!strings.HasPrefix(d.Advice, "failed: fix") || d.Commit != "abababababab" {
		t.Fatalf("%+v", d)
	}
	// Too many failures are capped and counted.
	var many strings.Builder
	many.WriteString(`<testsuite name="s">`)
	for range FailuresMax + 5 {
		many.WriteString(`<testcase name="t"><failure message="m"/></testcase>`)
	}
	many.WriteString(`</testsuite>`)
	if d := Build(j, map[string][]byte{"r.xml": []byte(many.String())}, nil); len(d.Failures) != FailuresMax || d.MoreFailures != 5 {
		t.Fatalf("cap: %d + %d", len(d.Failures), d.MoreFailures)
	}
	// A pass carries no detail; a cached one says where it came from.
	zero := 0
	p := api.Job{ID: "j2", Project: "web", Scope: "unit", Commit: "abc", State: api.StatePassed, ExitCode: &zero, CachedFrom: "j0",
		Reason: "cached from job j0: it passed with the same inputs, so this job was not run again"}
	d = Build(p, nil, []byte("Error: in a passing log\n"))
	if d.LogExcerpt != "" || d.Failures != nil || d.Reason != "" || !strings.Contains(d.Advice, "job j0") {
		t.Fatalf("pass: %+v", d)
	}
	if txt := Text(Build(j, map[string][]byte{"junit.xml": junit}, []byte("Error: boom\n"))); !strings.Contains(txt, "FAIL t1  x.py:3") ||
		!strings.Contains(txt, "j1 web/unit @ abababababab: failed (exit 1) in 1m23s on m1") {
		t.Fatalf("text:\n%s", txt)
	}
	j.Flaky = true
	if d := Build(j, nil, nil); !strings.Contains(d.Advice, "flaky") {
		t.Fatalf("flaky: %+v", d)
	}
}
