package main

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

var clinicWith = []string{
	"example.com/clinic/billing",
	"example.com/clinic/booking",
	"example.com/clinic/export",
	"example.com/clinic/patients",
	"example.com/clinic/reports",
}

var clinicWithout = []string{"example.com/clinic/money"}

// goodLogs are real go test runs of examples/clinic. billing and reports
// failed in each.
var goodLogs = []string{
	"../../examples/logs/clinic.txt",
	"../../examples/logs/clinic.json",
	"../../tests/testdata/logs/clinic-verbose.txt",
	"../../tests/testdata/logs/clinic-go122.json",
}

func checkLog(data []byte) ([]string, error) {
	pkgs, err := ParseLog(data)
	if err != nil {
		return nil, err
	}
	return MatchLog(pkgs, clinicWith, clinicWithout)
}

func isUntrusted(err error) bool {
	var u *Untrusted
	return errors.As(err, &u)
}

func TestGoodLogs(t *testing.T) {
	want := []string{"example.com/clinic/billing", "example.com/clinic/reports"}
	for _, name := range goodLogs {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		failed, err := checkLog(data)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		sort.Strings(failed)
		if !reflect.DeepEqual(failed, want) {
			t.Errorf("%s: failed %v, want %v", name, failed, want)
		}
		pkgs, _ := ParseLog(data)
		if got := pkgs["example.com/clinic/billing"].FailedTests; !reflect.DeepEqual(got, []string{"TestCharge"}) {
			t.Errorf("%s: billing failed tests %v", name, got)
		}
	}
}

// Every log here must be refused: none may yield failing packages to explain.
func TestBadLogs(t *testing.T) {
	cases := map[string]string{
		"../../tests/testdata/bad/empty.txt":                "empty",
		"../../tests/testdata/bad/blank.txt":                "empty",
		"../../tests/testdata/bad/random.bin":               "not text",
		"../../tests/testdata/bad/prose.txt":                "no go test result lines",
		"../../tests/testdata/bad/utf16.txt":                "not text",
		"../../tests/testdata/bad/go-vet-failed.txt":        "no go test result lines",
		"../../tests/testdata/bad/broken-json-line.json":    "neither go test -json output",
		"../../tests/testdata/logs/build-failed.txt":        "failed to build",
		"../../tests/testdata/logs/build-failed.json":       "failed to build",
		"../../tests/testdata/logs/build-failed-go122.json": "failed to build",
		"../../tests/testdata/logs/setup-failed.txt":        "failed to build",
		"../../tests/testdata/logs/setup-failed.json":       "failed to build",
		"../../tests/testdata/logs/passed.txt":              "every package in the log passed",
		"../../tests/testdata/logs/passed.json":             "every package in the log passed",
		"../../tests/testdata/logs/other-module.txt":        "aren't tested here",
	}
	for name, want := range cases {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		failed, err := checkLog(data)
		if err == nil || !isUntrusted(err) {
			t.Errorf("%s: accepted, failed=%v", filepath.Base(name), failed)
			continue
		}
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error %q, want it to mention %q", filepath.Base(name), err, want)
		}
	}
}

// A log cut at any byte is either refused or gives exactly the full log's
// answer. Nothing in between may be trusted.
func TestCutLogsAreNeverTrusted(t *testing.T) {
	for _, name := range goodLogs {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		full, err := checkLog(data)
		if err != nil {
			t.Fatal(err)
		}
		fullPkgs, _ := ParseLog(data)
		accepted := 0
		for i := 0; i < len(data); i++ {
			got, err := checkLog(data[:i])
			if err != nil {
				if !isUntrusted(err) {
					t.Fatalf("%s cut at %d: %v is not an Untrusted error", name, i, err)
				}
				continue
			}
			accepted++
			pkgs, _ := ParseLog(data[:i])
			if !reflect.DeepEqual(got, full) || len(pkgs) != len(fullPkgs) {
				t.Fatalf("%s cut at byte %d of %d was trusted: failed %v, want %v", name, i, len(data), got, full)
			}
		}
		// Only the last newline can be missing.
		if accepted > 1 {
			t.Errorf("%s: %d cut versions were accepted", name, accepted)
		}
	}
}

func TestMatchLogMissingPackage(t *testing.T) {
	data, err := os.ReadFile("../../examples/logs/clinic.txt")
	if err != nil {
		t.Fatal(err)
	}
	pkgs, err := ParseLog(data)
	if err != nil {
		t.Fatal(err)
	}
	_, err = MatchLog(pkgs, append(append([]string(nil), clinicWith...), "example.com/clinic/new"), clinicWithout)
	if err == nil || !strings.Contains(err.Error(), "no result for example.com/clinic/new") {
		t.Fatalf("got %v", err)
	}
}

func TestParseRun(t *testing.T) {
	pass := "=== RUN   TestA\n--- PASS: TestA (0.00s)\n=== RUN   TestB\n--- SKIP: TestB (0.00s)\n    b_test.go:3: later\nPASS\n"
	run, err := ParseRun(pass, 0)
	if err != nil || run.Failed || run.Ran != 1 || run.Skipped != 1 {
		t.Fatalf("pass: %+v %v", run, err)
	}

	fail := "=== RUN   TestCharge\n    billing_test.go:22: listen tcp 127.0.0.1:47613: bind: address already in use\n--- FAIL: TestCharge (0.00s)\nFAIL\n"
	run, err = ParseRun(fail, 1)
	if err != nil || !run.Failed || !reflect.DeepEqual(run.FailedTests, []string{"TestCharge"}) {
		t.Fatalf("fail: %+v %v", run, err)
	}
	if !strings.Contains(run.Detail[0], "address already in use") {
		t.Fatalf("detail %v", run.Detail)
	}
	if h := hint(run.Detail); !strings.Contains(h, "fixed network port") {
		t.Fatalf("hint %q", h)
	}

	// Exit 0 with a failing test: a TestMain that ends with os.Exit(0).
	if _, err := ParseRun(fail, 0); err == nil {
		t.Fatal("exit 0 with a failing test was trusted")
	}
	// Exit 0 with no output: a TestMain that never calls m.Run.
	if _, err := ParseRun("", 0); err == nil {
		t.Fatal("exit 0 with no output was trusted")
	}
	// Exit 0, cut before PASS.
	if _, err := ParseRun("=== RUN   TestA\n--- PASS: TestA (0.00s)\n", 0); err == nil {
		t.Fatal("exit 0 without PASS was trusted")
	}
	// A failure outside any test.
	run, err = ParseRun("panic: listen tcp 127.0.0.1:47613: bind: address already in use\n\ngoroutine 1 [running]:\nmain.main()\n", 2)
	if err != nil || !run.Failed || len(run.FailedTests) != 0 || !strings.HasPrefix(run.Detail[0], "panic: listen") {
		t.Fatalf("panic: %+v %v", run, err)
	}
	// A failure with no output at all.
	run, err = ParseRun("", 1)
	if err != nil || !run.Failed || !strings.Contains(run.Detail[0], "printed no reason") {
		t.Fatalf("silent: %+v %v", run, err)
	}
	// The testing package's own timeout.
	run, err = ParseRun("=== RUN   TestSlow\npanic: test timed out after 2s\n\trunning tests:\n\t\tTestSlow (2s)\n", 2)
	if err != nil || !run.TimedOut || !run.Failed {
		t.Fatalf("timeout: %+v %v", run, err)
	}
}

// The failure lines come from the failing test, and its own t.Error lines
// win over log output, as in hashicorp/serf's agent package.
func TestRunDetailPrefersFailingTest(t *testing.T) {
	out := "=== RUN   TestOK\n    log.go:244: agent: starting\n--- PASS: TestOK (0.00s)\n" +
		"=== RUN   TestSyslog\n    log.go:244: agent: starting\n    syslog_test.go:20: err: Unix syslog delivery error\n--- FAIL: TestSyslog (0.00s)\n" +
		"=== RUN   TestSub\n=== RUN   TestSub/a\n    sub_test.go:9: wrong\n    --- FAIL: TestSub/a (0.00s)\n=== RUN   TestSub/b\n--- FAIL: TestSub (0.00s)\nFAIL\n"
	run, err := ParseRun(out, 1)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"syslog_test.go:20: err: Unix syslog delivery error", "sub_test.go:9: wrong"}
	if !reflect.DeepEqual(run.Detail, want) || !reflect.DeepEqual(run.FailedTests, []string{"TestSyslog", "TestSub"}) || run.Ran != 3 {
		t.Fatalf("%+v", run)
	}
}

func TestReproduce(t *testing.T) {
	rep := &Report{reproDir: "examples/clinic", buildFlags: []string{"-race"}}
	got := reproduce(rep, &Package{Rel: "./billing"}, []*Package{{Rel: "./booking"}})
	want := "go -C examples/clinic test -count=1 -p 2 -race ./billing ./booking"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	rep.reproDir = "my dir"
	if got := reproduce(rep, &Package{Rel: "./a"}, []*Package{{Rel: "./b"}}); !strings.Contains(got, "-C 'my dir'") {
		t.Fatalf("got %q", got)
	}
}

// The Markdown report has the same lines as the text report, as a list. Code
// spans and blocks stay intact when the failure itself has backticks.
func TestWriteMarkdown(t *testing.T) {
	rep := &Report{
		Dir: "m", module: "example.com/m", Source: "rounds", Rounds: 2, Parallel: 4, Repeat: 3, Tries: 5,
		Packages:   []string{"example.com/m/a", "example.com/m/b", "example.com/m/d", "example.com/m/e"},
		NoTests:    []string{"example.com/m/plain"},
		RanNothing: []string{"example.com/m/c"},
		Findings: []Finding{{
			Package: "example.com/m/a", Kind: KindClash, With: []string{"example.com/m/b"},
			AloneRuns: 3, AlonePassed: 3, TogetherRuns: 5, TogetherFails: 4,
			AlsoFailed: []string{"example.com/m/d"}, FailedTests: []string{"TestA"},
			Detail: []string{"a_test.go:9: got ```x```", "a_test.go:10: listen tcp: address already in use"},
			Hint:   hint([]string{"address already in use"}), Reproduce: "go test -count=1 -p 2 ./a ./b",
		}, {
			Package: "example.com/m/e", Kind: KindNoRepro, AloneRuns: 3, AlonePassed: 3, TogetherRuns: 5,
		}},
		Skipped:    []string{"example.com/m/d"},
		BinaryRuns: 42,
	}
	var b strings.Builder
	WriteMarkdown(&b, rep)
	want := "**pkgclash**: `example.com/m`, 4 packages with tests (1 without)\n" +
		"\n" +
		"Alone: 3 runs each. Together: 2 rounds, up to 4 at a time\n" +
		"\n" +
		"Not checked: `c` ran no tests (all skipped or filtered out)\n" +
		"\n" +
		"- **`a` fails while `b` runs**\n" +
		"  - alone: passed 3 of 3 runs\n" +
		"  - together: failed 4 of 5 runs\n" +
		"  - `d` also failed in those runs\n" +
		"  - failed tests: `TestA`\n" +
		"  - failure:\n" +
		"    ````\n" +
		"    a_test.go:9: got ```x```\n" +
		"    a_test.go:10: listen tcp: address already in use\n" +
		"    ````\n" +
		"  - hint: the failure says \"address already in use\", which usually means a fixed network port that both packages listen on\n" +
		"  - reproduce (overlap depends on timing, so it may take a few tries):\n" +
		"    ```sh\n" +
		"    go test -count=1 -p 2 ./a ./b\n" +
		"    ```\n" +
		"- **`e` didn't fail again**\n" +
		"  - alone: passed 3 of 3 runs\n" +
		"  - with every other package at once: failed 0 of 5 runs\n" +
		"  - It may be flaky, need more load, or depend on something this machine doesn't have.\n" +
		"\n" +
		"Not explained: `d`\n" +
		"\n" +
		"1 package fails with other packages running.\n" +
		"\n" +
		"42 test binary runs.\n"
	if got := b.String(); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestMarkdownCode(t *testing.T) {
	for in, want := range map[string]string{
		"billing":   "`billing`",
		"a`b":       "`` a`b ``",
		"``x":       "``` ``x ```",
		"my_pkg/v2": "`my_pkg/v2`",
	} {
		if got := mdCode(in); got != want {
			t.Errorf("mdCode(%q) = %q, want %q", in, got, want)
		}
	}
}
