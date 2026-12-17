// Package tests runs pkgclash the way the skill and the README do: as a
// single Go file, on modules built here, on the example module and on
// standard library packages.
package tests

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

var bin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "pkgclash-bin")
	if err != nil {
		panic(err)
	}
	bin = filepath.Join(dir, "pkgclash")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	// Build the single file, as the skill runs it.
	out, err := exec.Command("go", "build", "-o", bin, "../plugin/scripts/pkgclash.go").CombinedOutput()
	if err != nil {
		panic(string(out))
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// pkgclash runs the tool from the repository root.
func pkgclash(t *testing.T, env []string, args ...string) (int, string, string) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Dir = ".."
	cmd.Env = append(os.Environ(), env...)
	var out, errOut strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return code, out.String(), errOut.String()
}

// module writes a throwaway Go module and returns its directory.
func module(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	files["go.mod"] = "module example.com/m\n\ngo 1.22\n"
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// goTestLog runs go test ./... in dir and returns the path of its saved
// output, as a user would save a CI log.
func goTestLog(t *testing.T, dir string, env []string, args ...string) string {
	t.Helper()
	cmd := exec.Command("go", append([]string{"test", "-count=1"}, append(args, "./...")...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	out, _ := cmd.CombinedOutput()
	p := filepath.Join(t.TempDir(), "go-test.log")
	if err := os.WriteFile(p, out, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

const quick = "-repeat=1 -tries=2 -rounds=2"

func args(extra ...string) []string {
	return append(strings.Fields(quick), extra...)
}

// Two packages that pass alone. port holds a fixed port while late binds it
// 150ms after starting.
func portClash() map[string]string {
	return map[string]string{
		"holder/holder_test.go": `package holder

import (
	"net"
	"testing"
	"time"
)

func TestHold(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:47691")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	time.Sleep(700 * time.Millisecond)
}
`,
		"late/late_test.go": `package late

import (
	"net"
	"testing"
	"time"
)

func TestBind(t *testing.T) {
	time.Sleep(150 * time.Millisecond)
	ln, err := net.Listen("tcp", "127.0.0.1:47691")
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
}
`,
		"calm/calm_test.go": `package calm

import (
	"testing"
	"time"
)

func TestCalm(t *testing.T) { time.Sleep(100 * time.Millisecond) }
`,
		"plain/plain.go": "package plain\n",
	}
}

func TestFindsPortClash(t *testing.T) {
	dir := module(t, portClash())
	code, out, errOut := pkgclash(t, nil, args(dir)...)
	if code != 0 {
		t.Fatalf("exit %d\n%s%s", code, out, errOut)
	}
	for _, want := range []string{
		"pkgclash: example.com/m, 3 packages with tests (1 without)",
		"late fails while holder runs",
		"address already in use",
		"hint: the failure says \"address already in use\"",
		"test -count=1 -p 2 ./late ./holder",
		"1 package fails with other packages running.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	if strings.Contains(out, "calm fails") || strings.Contains(out, "holder fails") {
		t.Errorf("blamed the wrong package:\n%s", out)
	}
	if code, _, _ := pkgclash(t, nil, args("-fail", dir)...); code != 1 {
		t.Errorf("-fail: exit %d, want 1", code)
	}
}

func TestJSONReport(t *testing.T) {
	dir := module(t, portClash())
	code, out, errOut := pkgclash(t, nil, args("-json", dir)...)
	if code != 0 {
		t.Fatalf("exit %d\n%s%s", code, out, errOut)
	}
	var rep struct {
		Findings []struct {
			Package, Kind string
			With          []string
		}
		NoTestFiles []string
	}
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(rep.Findings) != 1 || rep.Findings[0].Package != "example.com/m/late" || rep.Findings[0].Kind != "clash" ||
		strings.Join(rep.Findings[0].With, ",") != "example.com/m/holder" {
		t.Fatalf("findings: %+v", rep.Findings)
	}
}

// -markdown prints the same report as a Markdown list, with the reproduce
// command in its own code block, ready to paste into a pull request comment.
func TestMarkdownReport(t *testing.T) {
	dir := module(t, portClash())
	code, out, errOut := pkgclash(t, nil, args("-markdown", dir)...)
	if code != 0 {
		t.Fatalf("exit %d\n%s%s", code, out, errOut)
	}
	for _, want := range []string{
		"**pkgclash**: `example.com/m`, 3 packages with tests (1 without)",
		"- **`late` fails while `holder` runs**\n",
		"  - alone: passed 1 of 1 runs\n",
		"  - failed tests: `TestBind`\n",
		"address already in use",
		"  - hint: the failure says \"address already in use\"",
		"1 package fails with other packages running.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	lines := strings.Split(out, "\n")
	found := false
	for i, l := range lines {
		if !strings.HasSuffix(l, "test -count=1 -p 2 ./late ./holder") {
			continue
		}
		found = true
		if !strings.HasPrefix(l, "    go ") || i < 1 || i+1 >= len(lines) || lines[i-1] != "    ```sh" || lines[i+1] != "    ```" {
			t.Errorf("reproduce command is not alone in a code block:\n%s", out)
		}
	}
	if !found {
		t.Errorf("no reproduce command in\n%s", out)
	}
	if strings.Contains(out, "calm` fails") || strings.Contains(out, "holder` fails") {
		t.Errorf("blamed the wrong package:\n%s", out)
	}
	if code, _, _ := pkgclash(t, nil, args("-markdown", "-fail", dir)...); code != 1 {
		t.Errorf("-markdown -fail: exit %d, want 1", code)
	}
}

// From a real failing log, only the failing package is explained.
func TestFromRealLog(t *testing.T) {
	dir := module(t, portClash())
	log := goTestLog(t, dir, nil, "-json")
	code, out, errOut := pkgclash(t, nil, args("-log", log, dir)...)
	if code != 0 || !strings.Contains(out, "late fails while holder runs") || !strings.Contains(out, "Failing packages from the log") {
		t.Fatalf("exit %d\n%s%s", code, out, errOut)
	}
}

// A package that failed in the log only because of something that isn't
// here (an environment variable stands in for it) is reported as not
// reproduced, never as a clash or as clean.
func TestLogFailureThatDoesNotReproduce(t *testing.T) {
	files := portClash()
	files["calm/calm_test.go"] = `package calm

import (
	"os"
	"testing"
)

func TestCalm(t *testing.T) {
	if os.Getenv("PKGCLASH_TEST_BREAK") != "" {
		t.Fatal("broken in CI")
	}
}
`
	delete(files, "late/late_test.go")
	dir := module(t, files)
	log := goTestLog(t, dir, []string{"PKGCLASH_TEST_BREAK=1"})
	code, out, errOut := pkgclash(t, nil, args("-log", log, dir)...)
	if code != 0 || !strings.Contains(out, "calm didn't fail again") || !strings.Contains(out, "No clash was confirmed, but 1 package failed.") {
		t.Fatalf("exit %d\n%s%s", code, out, errOut)
	}
	if code, _, _ := pkgclash(t, nil, args("-fail", "-log", log, dir)...); code != 1 {
		t.Fatalf("-fail: exit %d, want 1", code)
	}
}

// A package that leaves a file behind breaks another for good. pkgclash must
// stop and say so, not blame a package that happened to run with it.
func TestStateLeftBehindStops(t *testing.T) {
	state := t.TempDir()
	dir := module(t, map[string]string{
		"a/a_test.go": `package a

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFresh(t *testing.T) {
	if _, err := os.Stat(filepath.Join(os.Getenv("PKGCLASH_TEST_STATE"), "seeded")); err == nil {
		t.Fatal("found data from another run")
	}
}
`,
		"b/b_test.go": `package b

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSeed(t *testing.T) {
	os.WriteFile(filepath.Join(os.Getenv("PKGCLASH_TEST_STATE"), "seeded"), nil, 0o644)
}
`,
		"c/c_test.go": "package c\n\nimport \"testing\"\n\nfunc TestC(t *testing.T) {}\n",
	})
	env := []string{"PKGCLASH_TEST_STATE=" + state}
	code, out, errOut := pkgclash(t, env, args(dir)...)
	if code != 0 || !strings.Contains(out, "a now fails alone too") || !strings.Contains(out, "Stopped: a now fails alone too") {
		t.Fatalf("exit %d\n%s%s", code, out, errOut)
	}
	if strings.Contains(out, "fails while") {
		t.Fatalf("blamed a package for state left behind:\n%s", out)
	}
	os.Remove(filepath.Join(state, "seeded"))
	if code, _, _ := pkgclash(t, env, args("-fail", dir)...); code != 1 {
		t.Fatalf("-fail: exit %d, want 1", code)
	}
}

// Healthy packages that use free ports and t.TempDir stay quiet, and the
// report says what it covered.
func TestHealthyModuleStaysQuiet(t *testing.T) {
	dir := module(t, map[string]string{
		"a/a_test.go": `package a

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestServer(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	os.WriteFile(filepath.Join(t.TempDir(), "x"), nil, 0o644)
	time.Sleep(200 * time.Millisecond)
}
`,
		"b/b_test.go": `package b

import (
	"net"
	"testing"
	"time"
)

func TestListen(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	time.Sleep(200 * time.Millisecond)
}
`,
		"c/c_test.go": "package c\n\nimport \"testing\"\n\nfunc TestSkipped(t *testing.T) { t.Skip(\"needs a database\") }\n",
	})
	for _, extra := range [][]string{nil, {"-fail"}} {
		code, out, errOut := pkgclash(t, nil, args(append(extra, dir)...)...)
		if code != 0 || !strings.Contains(out, "No package failed in 2 rounds together.") || !strings.Contains(out, "can still exist") ||
			!strings.Contains(out, "Not checked: c ran no tests") {
			t.Fatalf("%v: exit %d\n%s%s", extra, code, out, errOut)
		}
	}
}

// Real standard library packages stay quiet.
func TestStandardLibraryStaysQuiet(t *testing.T) {
	if testing.Short() {
		t.Skip("builds standard library test binaries")
	}
	goroot, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(strings.TrimSpace(string(goroot)), "src")
	code, out, errOut := pkgclash(t, nil, args("-pkgs", "container/list container/ring unicode/utf8 path", src)...)
	if code != 0 || !strings.Contains(out, "4 packages with tests") || !strings.Contains(out, "No package failed in 2 rounds together.") {
		t.Fatalf("exit %d\n%s%s", code, out, errOut)
	}
}

// badModules can't give a trustworthy answer. Each must exit 2 with nothing
// on standard output, with and without -fail, alone and with its own real
// go test log.
var badModules = map[string]map[string]string{
	"package does not compile": {
		"a/a.go":      "package a\n\nfunc A() int { return \"x\" }\n",
		"a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {}\n",
		"b/b_test.go": "package b\n\nimport \"testing\"\n\nfunc TestB(t *testing.T) {}\n",
	},
	"test file does not compile": {
		"a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) { undefined() }\n",
		"b/b_test.go": "package b\n\nimport \"testing\"\n\nfunc TestB(t *testing.T) {}\n",
	},
	"TestMain skips m.Run": {
		"a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestMain(m *testing.M) {}\n\nfunc TestA(t *testing.T) {}\n",
		"b/b_test.go": "package b\n\nimport \"testing\"\n\nfunc TestB(t *testing.T) {}\n",
	},
	"TestMain hides a failure with os.Exit(0)": {
		"a/a_test.go": "package a\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestMain(m *testing.M) { m.Run(); os.Exit(0) }\n\nfunc TestA(t *testing.T) { t.Fatal(\"broken\") }\n",
		"b/b_test.go": "package b\n\nimport \"testing\"\n\nfunc TestB(t *testing.T) {}\n",
	},
	"TestMain exits 3 after passing": {
		"a/a_test.go": "package a\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestMain(m *testing.M) { m.Run(); os.Exit(3) }\n\nfunc TestA(t *testing.T) {}\n",
		"b/b_test.go": "package b\n\nimport \"testing\"\n\nfunc TestB(t *testing.T) {}\n",
	},
	"init panics": {
		"a/a.go":      "package a\n\nfunc init() { panic(\"no config\") }\n",
		"a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {}\n",
		"b/b_test.go": "package b\n\nimport \"testing\"\n\nfunc TestB(t *testing.T) {}\n",
	},
	"a test fails alone": {
		"a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) { t.Fatal(\"broken\") }\n",
		"b/b_test.go": "package b\n\nimport \"testing\"\n\nfunc TestB(t *testing.T) {}\n",
	},
	"a test hangs": {
		"a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) { select {} }\n",
		"b/b_test.go": "package b\n\nimport \"testing\"\n\nfunc TestB(t *testing.T) {}\n",
	},
	"every test skips": {
		"a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) { t.Skip() }\n",
		"b/b_test.go": "package b\n\nimport \"testing\"\n\nfunc TestB(t *testing.T) { t.Skip() }\n",
	},
	"only one package has tests": {
		"a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {}\n",
		"b/b.go":      "package b\n",
	},
	"no tests at all": {
		"a/a.go": "package a\n",
	},
	"no packages": {
		"README": "nothing here\n",
	},
	"only examples and benchmarks with no output check": {
		"a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc BenchmarkA(b *testing.B) {}\n",
		"b/b_test.go": "package b\n\nimport \"testing\"\n\nfunc BenchmarkB(b *testing.B) {}\n",
	},
}

func TestBadModules(t *testing.T) {
	for name, files := range badModules {
		t.Run(strings.ReplaceAll(name, " ", "_"), func(t *testing.T) {
			dir := module(t, files)
			log := goTestLog(t, dir, nil, "-timeout=3s")
			for _, extra := range [][]string{nil, {"-fail"}, {"-log", log}, {"-fail", "-log", log}} {
				a := args(append(append([]string{"-timeout=2s"}, extra...), dir)...)
				code, out, errOut := pkgclash(t, nil, a...)
				if code != 2 || out != "" || !strings.HasPrefix(errOut, "pkgclash: nothing was blamed or cleared: ") {
					t.Errorf("%v: exit %d, want 2 with no report\nstdout:\n%s\nstderr:\n%s", extra, code, out, errOut)
				}
			}
		})
	}
}

// Bad logs against the real example module: each must exit 2 with nothing on
// standard output, with and without -fail.
func TestBadLogsAgainstRealModule(t *testing.T) {
	var logs []string
	for _, pattern := range []string{"testdata/bad/*", "testdata/logs/build-failed*", "testdata/logs/setup-failed*", "testdata/logs/passed*", "testdata/logs/other-module.txt"} {
		m, _ := filepath.Glob(pattern)
		logs = append(logs, m...)
	}
	logs = append(logs, "testdata/does-not-exist.txt")
	if len(logs) < 14 {
		t.Fatalf("only %d bad logs", len(logs))
	}
	for _, log := range logs {
		for _, extra := range [][]string{nil, {"-fail"}} {
			a := append(append([]string{}, extra...), "-log", filepath.Join("tests", log), "examples/clinic")
			code, out, errOut := pkgclash(t, nil, a...)
			if code != 2 || out != "" || !strings.HasPrefix(errOut, "pkgclash: nothing was blamed or cleared: ") {
				t.Errorf("%s %v: exit %d\nstdout:\n%s\nstderr:\n%s", log, extra, code, out, errOut)
			}
		}
	}
}

// A real log cut at every line, through the tool: everything short of the
// whole log is refused before any test runs.
func TestCutLogsThroughTool(t *testing.T) {
	for _, name := range []string{"../examples/logs/clinic.txt", "../examples/logs/clinic.json"} {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.SplitAfter(string(data), "\n")
		for i := 0; i < len(lines)-1; i++ {
			cut := strings.Join(lines[:i], "")
			cmd := exec.Command(bin, "-log", "-", "examples/clinic")
			cmd.Dir = ".."
			cmd.Stdin = strings.NewReader(cut)
			var out, errOut strings.Builder
			cmd.Stdout, cmd.Stderr = &out, &errOut
			err := cmd.Run()
			ee, ok := err.(*exec.ExitError)
			if !ok || ee.ExitCode() != 2 || out.String() != "" {
				t.Fatalf("%s cut after %d lines: %v\n%s%s", name, i, err, out.String(), errOut.String())
			}
		}
	}
}

func TestBadArguments(t *testing.T) {
	for _, a := range [][]string{
		{"-p", "1", "examples/clinic"},
		{"-tries", "0", "examples/clinic"},
		{"-pkgs", "", "examples/clinic"},
		{"examples/clinic", "extra"},
		{"-nope"},
		{"tests/testdata/no-such-dir"},
		{"-pkgs", "./nothing/...", "examples/clinic"},
		{"-json", "-markdown", "examples/clinic"},
		{"-markdown", "-log", "tests/testdata/logs/build-failed.txt", "examples/clinic"},
	} {
		code, out, _ := pkgclash(t, nil, a...)
		if code != 2 || out != "" {
			t.Errorf("%v: exit %d\n%s", a, code, out)
		}
	}
}

type readmeExample struct {
	line int
	cmd  string
	want string
}

func readmeExamples(t *testing.T) []readmeExample {
	f, err := os.Open("../README.md")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var lines []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	var examples []readmeExample
	for i := 0; i < len(lines); i++ {
		if !strings.HasPrefix(lines[i], "    $ ") {
			continue
		}
		ex := readmeExample{line: i + 1, cmd: strings.TrimPrefix(lines[i], "    $ ")}
		var out []string
		j := i + 1
		for ; j < len(lines); j++ {
			l := lines[j]
			if strings.HasPrefix(l, "    $ ") || (l != "" && !strings.HasPrefix(l, "    ")) {
				break
			}
			out = append(out, strings.TrimPrefix(l, "    "))
		}
		for len(out) > 0 && out[len(out)-1] == "" {
			out = out[:len(out)-1]
		}
		ex.want = strings.Join(out, "\n")
		examples = append(examples, ex)
		i = j - 1
	}
	return examples
}

// TestReadmeExamples runs every `$ ` line in the README from the repository
// root and checks that the output shown under it is what the command prints.
func TestReadmeExamples(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the README examples, which take about a minute")
	}
	examples := readmeExamples(t)
	if len(examples) < 4 {
		t.Fatalf("only %d README examples found", len(examples))
	}
	for _, ex := range examples {
		t.Run(fmt.Sprintf("line%d", ex.line), func(t *testing.T) {
			cmd := exec.Command("sh", "-c", ex.cmd)
			cmd.Dir = ".."
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("README line %d: %s: %v\n%s", ex.line, ex.cmd, err, out)
			}
			got := strings.TrimRight(string(out), "\n")
			if got != ex.want {
				t.Fatalf("README line %d: %s\n--- README\n%s\n--- actual\n%s", ex.line, ex.cmd, ex.want, got)
			}
		})
	}
}
