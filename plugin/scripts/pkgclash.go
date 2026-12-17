// Command pkgclash finds Go packages whose tests fail when another package's
// tests run at the same time, as they do under go test ./..., and names the
// package they clash with.
//
// It builds each package's test binary once, runs every package alone to get
// a baseline, runs them together in rounds (or takes the failing packages from
// a saved go test log), and bisects the other packages until it finds the one
// that makes the failure happen. It refuses input it can't trust with exit
// code 2: a log that is cut off, from a failed build or from other packages,
// and packages that don't build, have no tests, or whose test binary's exit
// code disagrees with its output.
//
// Standard library only, so go run needs no setup.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const refusePrefix = "pkgclash: nothing was blamed or cleared: "

// Untrusted is an error for input or a run that can't be trusted. It always
// leads to exit code 2 and no report.
type Untrusted struct{ Msg string }

func (e *Untrusted) Error() string { return e.Msg }

func untrusted(format string, args ...any) error {
	return &Untrusted{Msg: fmt.Sprintf(format, args...)}
}

// Options are the command-line settings.
type Options struct {
	Dir        string
	Patterns   []string
	Log        string
	Parallel   int
	Rounds     int
	Tries      int
	Repeat     int
	Timeout    time.Duration
	Race       bool
	Tags       string
	Run        string
	Fail       bool
	JSON       bool
	Markdown   bool
	MaxVictims int
	Stdin      io.Reader
}

// Package is one package with tests, and its compiled test binary.
type Package struct {
	ImportPath string `json:"importPath"`
	Dir        string `json:"-"`
	Rel        string `json:"dir"`
	Binary     string `json:"-"`
}

// Run is the result of one run of a test binary.
type Run struct {
	Exit        int      `json:"exit"`
	Failed      bool     `json:"failed"`
	TimedOut    bool     `json:"timedOut,omitempty"`
	Ran         int      `json:"ran"`
	Skipped     int      `json:"skipped"`
	FailedTests []string `json:"failedTests,omitempty"`
	Detail      []string `json:"detail,omitempty"`
}

// Finding explains one package that failed.
type Finding struct {
	Package       string   `json:"package"`
	Kind          string   `json:"kind"`
	With          []string `json:"with,omitempty"`
	AloneRuns     int      `json:"aloneRuns"`
	AlonePassed   int      `json:"alonePassed"`
	TogetherRuns  int      `json:"togetherRuns,omitempty"`
	TogetherFails int      `json:"togetherFailed,omitempty"`
	AlsoFailed    []string `json:"alsoFailed,omitempty"`
	FailedTests   []string `json:"failedTests,omitempty"`
	Detail        []string `json:"detail,omitempty"`
	Hint          string   `json:"hint,omitempty"`
	Reproduce     string   `json:"reproduce,omitempty"`
}

// Finding kinds.
const (
	KindClash      = "clash"
	KindPersistent = "left-state"
	KindNoRepro    = "no-repro"
)

// Report is the full result.
type Report struct {
	Dir          string    `json:"dir"`
	Packages     []string  `json:"packages"`
	NoTests      []string  `json:"noTestFiles,omitempty"`
	RanNothing   []string  `json:"ranNoTests,omitempty"`
	Source       string    `json:"source"`
	Rounds       int       `json:"rounds,omitempty"`
	Parallel     int       `json:"parallel,omitempty"`
	Repeat       int       `json:"repeat"`
	Tries        int       `json:"tries"`
	Findings     []Finding `json:"findings"`
	Stopped      string    `json:"stopped,omitempty"`
	Skipped      []string  `json:"notExplained,omitempty"`
	BinaryRuns   int       `json:"binaryRuns"`
	module       string
	reproDir     string
	buildFlags   []string
	failedInRuns bool
}

func main() {
	os.Exit(Main(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

// Main runs the command and returns its exit code.
func Main(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("pkgclash", flag.ContinueOnError)
	fs.SetOutput(stderr)
	o := Options{Stdin: stdin}
	var pkgs string
	fs.StringVar(&pkgs, "pkgs", "./...", "package patterns to check, space-separated, relative to DIR")
	fs.StringVar(&o.Log, "log", "", "saved go test output (plain, -v or -json) whose failing packages to explain; - reads standard input")
	fs.IntVar(&o.Parallel, "p", 4, "packages run at the same time in each round, like go test -p")
	fs.IntVar(&o.Rounds, "rounds", 5, "rounds of running every package together")
	fs.IntVar(&o.Tries, "tries", 5, "runs together before a set of packages counts as not clashing")
	fs.IntVar(&o.Repeat, "repeat", 3, "runs of each package alone; it must pass them all")
	fs.DurationVar(&o.Timeout, "timeout", 10*time.Minute, "timeout for each run of a test binary")
	fs.BoolVar(&o.Race, "race", false, "build with the race detector")
	fs.StringVar(&o.Tags, "tags", "", "build tags, as for go test")
	fs.StringVar(&o.Run, "run", "", "only run tests matching this regexp, in every package")
	fs.BoolVar(&o.Fail, "fail", false, "exit 1 when any package failed in any run")
	fs.BoolVar(&o.JSON, "json", false, "print the report as JSON")
	fs.BoolVar(&o.Markdown, "markdown", false, "print the report as a Markdown list, for a pull request comment")
	fs.IntVar(&o.MaxVictims, "max", 10, "most failing packages to explain")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: pkgclash [flags] [DIR]")
		fmt.Fprintln(stderr, "Finds Go packages whose tests fail when another package's tests run at the same time.")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	switch fs.NArg() {
	case 0:
		o.Dir = "."
	case 1:
		o.Dir = fs.Arg(0)
	default:
		fmt.Fprintln(stderr, "pkgclash: give one directory; put flags before it")
		return 2
	}
	o.Patterns = strings.Fields(pkgs)
	if len(o.Patterns) == 0 || o.Parallel < 2 || o.Rounds < 1 || o.Tries < 1 || o.Repeat < 1 || o.MaxVictims < 1 || o.Timeout <= 0 {
		fmt.Fprintln(stderr, "pkgclash: -pkgs must name a pattern, -p must be at least 2, and -rounds, -tries, -repeat, -max and -timeout must be positive")
		return 2
	}
	if o.JSON && o.Markdown {
		fmt.Fprintln(stderr, "pkgclash: give -json or -markdown, not both")
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	rep, err := Check(ctx, o)
	if err != nil {
		var u *Untrusted
		if errors.As(err, &u) {
			fmt.Fprintln(stderr, refusePrefix+u.Msg)
		} else {
			fmt.Fprintln(stderr, "pkgclash: "+err.Error())
		}
		return 2
	}
	if o.JSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		enc.Encode(rep)
	} else if o.Markdown {
		WriteMarkdown(stdout, rep)
	} else {
		WriteText(stdout, rep)
	}
	if o.Fail && (rep.failedInRuns || len(rep.Findings) > 0) {
		return 1
	}
	return 0
}

// ---------------------------------------------------------------------------
// Log parsing

// LogPackage is one package's outcome in a saved go test log.
type LogPackage struct {
	Action      string // pass, fail or skip
	BuildFailed bool
	FailedTests []string
}

var (
	reOK      = regexp.MustCompile(`^ok  \t(\S+)\t`)
	reFail    = regexp.MustCompile(`^FAIL\t(\S+)(?:\t| \[(build|setup) failed\])`)
	reNoTests = regexp.MustCompile(`^\?   \t(\S+)\t\[no test files\]`)
	reTestRes = regexp.MustCompile(`^--- (FAIL|PASS|SKIP): (\S+)`)
	reCompile = regexp.MustCompile(`^(\S+\.go:\d+(:\d+)?: .*|go get .*|vet: .*)$`)
)

// ParseLog reads plain, -v or -json go test output for one or more packages.
// It returns each package's outcome, or an error when the log can't be
// trusted.
func ParseLog(data []byte) (map[string]*LogPackage, error) {
	if bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
		return nil, untrusted("the log is not text (it has NUL bytes or invalid UTF-8)")
	}
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	if strings.TrimSpace(text) == "" {
		return nil, untrusted("the log is empty")
	}
	lines := strings.Split(text, "\n")
	first := ""
	for _, l := range lines {
		if strings.TrimSpace(l) != "" {
			first = strings.TrimSpace(l)
			break
		}
	}
	var pkgs map[string]*LogPackage
	var err error
	if strings.HasPrefix(first, "{") || jsonLines(lines) {
		pkgs, err = parseJSONLog(lines, strings.HasSuffix(text, "\n"))
	} else {
		pkgs, err = parsePlainLog(lines)
	}
	if err != nil {
		return nil, err
	}
	var built []string
	for name, p := range pkgs {
		if p.BuildFailed {
			built = append(built, name)
		}
	}
	sort.Strings(built)
	if len(built) > 0 {
		return nil, untrusted("the log shows %s failed to build, so its tests never ran, and it could be the package the others clash with", strings.Join(built, ", "))
	}
	failed := 0
	for _, p := range pkgs {
		if p.Action == "fail" {
			failed++
		}
	}
	if failed == 0 {
		return nil, untrusted("every package in the log passed or had no tests, so there is no failure to explain")
	}
	return pkgs, nil
}

// MatchLog checks a parsed log against the packages found here (with and
// without test files) and returns the packages the log shows failed. Every
// package with tests here must have a result in the log, which also catches
// a JSON log cut off between two packages.
func MatchLog(log map[string]*LogPackage, with, without []string) ([]string, error) {
	here := map[string]bool{}
	for _, p := range with {
		here[p] = true
	}
	noTests := map[string]bool{}
	for _, p := range without {
		noTests[p] = true
	}
	var foreign, missing, failed []string
	for name, lp := range log {
		if !here[name] && !(noTests[name] && lp.Action == "skip") {
			foreign = append(foreign, name)
		}
	}
	for _, p := range with {
		lp := log[p]
		if lp == nil {
			missing = append(missing, p)
		} else if lp.Action == "fail" {
			failed = append(failed, p)
		}
	}
	sort.Strings(foreign)
	if len(foreign) > 0 {
		return nil, untrusted("the log names packages that aren't tested here: %s. Run pkgclash in the module the log came from, with the same -pkgs", strings.Join(clipList(foreign, 3), ", "))
	}
	if len(missing) > 0 {
		return nil, untrusted("the log has no result for %s, which has tests here, so the log is cut off or came from other packages. Match -pkgs to the packages the log ran", strings.Join(clipList(missing, 3), ", "))
	}
	return failed, nil
}

func jsonLines(lines []string) bool {
	for _, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), `{"`) {
			return true
		}
	}
	return false
}

type testEvent struct {
	Action      string
	Package     string
	Test        string
	Output      string
	ImportPath  string
	FailedBuild string
}

func parseJSONLog(lines []string, endsWithNewline bool) (map[string]*LogPackage, error) {
	pkgs := map[string]*LogPackage{}
	seen := map[string]bool{}
	var order []string
	buildOutput := false
	last := len(lines) - 1
	for last >= 0 && strings.TrimSpace(lines[last]) == "" {
		last--
	}
	for i := 0; i <= last; i++ {
		l := strings.TrimSpace(lines[i])
		if l == "" {
			continue
		}
		var ev testEvent
		if !strings.HasPrefix(l, "{") || json.Unmarshal([]byte(l), &ev) != nil {
			if i == last {
				return nil, untrusted("the last line of the JSON log is incomplete, so the log is cut off")
			}
			// go test prints compiler errors on standard error, so a log
			// saved with 2>&1 has them between the JSON lines.
			if strings.HasPrefix(l, "# ") || (buildOutput && reCompile.MatchString(l)) {
				buildOutput = true
				continue
			}
			return nil, untrusted("line %d of the log is neither go test -json output nor compiler output: %q", i+1, clip(l, 80))
		}
		if ev.Action == "build-fail" {
			name := strings.Fields(ev.ImportPath + " x")[0]
			pkgs[name] = &LogPackage{Action: "fail", BuildFailed: true}
			continue
		}
		if ev.Package == "" {
			continue
		}
		if !seen[ev.Package] {
			seen[ev.Package] = true
			order = append(order, ev.Package)
		}
		p := pkgs[ev.Package]
		if p == nil {
			p = &LogPackage{}
			pkgs[ev.Package] = p
		}
		if strings.Contains(ev.Output, " [build failed]") || strings.Contains(ev.Output, " [setup failed]") {
			p.BuildFailed = true
		}
		if ev.FailedBuild != "" {
			p.BuildFailed = true
		}
		if ev.Test == "" {
			switch ev.Action {
			case "pass", "fail", "skip":
				p.Action = ev.Action
			}
		} else if ev.Action == "fail" && !strings.Contains(ev.Test, "/") {
			p.FailedTests = append(p.FailedTests, ev.Test)
		}
	}
	if !endsWithNewline {
		return nil, untrusted("the JSON log doesn't end with a newline, so its last line may be cut off")
	}
	var cut []string
	for _, name := range order {
		if pkgs[name].Action == "" {
			cut = append(cut, name)
		}
	}
	if len(cut) > 0 {
		return nil, untrusted("the log has no result for %s, so it is cut off", strings.Join(cut, ", "))
	}
	if len(pkgs) == 0 {
		if buildOutput {
			return nil, untrusted("the log has only compiler output, so no package's tests ran")
		}
		return nil, untrusted("the log has no go test results")
	}
	return pkgs, nil
}

func parsePlainLog(lines []string) (map[string]*LogPackage, error) {
	pkgs := map[string]*LogPackage{}
	var pendingFails []string
	lastResult := -1
	for i, raw := range lines {
		l := strings.TrimRight(raw, " \r")
		if m := reTestRes.FindStringSubmatch(l); m != nil {
			if m[1] == "FAIL" && !strings.Contains(m[2], "/") {
				pendingFails = append(pendingFails, m[2])
			}
			continue
		}
		var name, action string
		build := false
		if m := reOK.FindStringSubmatch(l); m != nil {
			name, action = m[1], "pass"
		} else if m := reFail.FindStringSubmatch(l); m != nil {
			name, action, build = m[1], "fail", m[2] != ""
		} else if m := reNoTests.FindStringSubmatch(l); m != nil {
			name, action = m[1], "skip"
		} else {
			continue
		}
		p := &LogPackage{Action: action, BuildFailed: build}
		if action == "fail" {
			p.FailedTests = pendingFails
		}
		pkgs[name] = p
		pendingFails = nil
		lastResult = i
	}
	if lastResult < 0 {
		return nil, untrusted("the log has no go test result lines (ok, FAIL or ?), so it isn't go test output or it was cut off before the first package finished")
	}
	anyFail := false
	for _, p := range pkgs {
		if p.Action == "fail" {
			anyFail = true
		}
	}
	var rest []string
	for _, l := range lines[lastResult+1:] {
		if t := strings.TrimSpace(l); t != "" {
			rest = append(rest, t)
		}
	}
	switch {
	case len(rest) == 1 && rest[0] == "FAIL" && anyFail:
		// go test's final line after a failure.
	case len(rest) == 0 && !anyFail:
	case len(rest) == 0 && anyFail:
		return nil, untrusted("the log ends right after a package result without go test's final FAIL line, so it may be cut off before other packages")
	default:
		return nil, untrusted("the log continues after the last package result with %q, so it is cut off partway through a package's output", clip(rest[0], 60))
	}
	return pkgs, nil
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// ---------------------------------------------------------------------------
// Packages and builds

type listPackage struct {
	ImportPath   string
	Dir          string
	TestGoFiles  []string
	XTestGoFiles []string
	Module       *struct{ Path, Dir string }
	Error        *struct{ Err string }
	DepsErrors   []*struct{ Err string }
}

func goCmd(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return out, errors.New(msg)
	}
	return out, nil
}

func buildFlags(o Options) []string {
	var f []string
	if o.Race {
		f = append(f, "-race")
	}
	if o.Tags != "" {
		f = append(f, "-tags", o.Tags)
	}
	return f
}

// listPackages runs go list in dir and returns the packages with tests and
// the import paths of those without.
func listPackages(ctx context.Context, o Options) (with []*Package, without []string, module string, err error) {
	args := append([]string{"list", "-e", "-json=ImportPath,Dir,TestGoFiles,XTestGoFiles,Module,Error,DepsErrors"}, buildFlags(o)...)
	args = append(args, o.Patterns...)
	out, gerr := goCmd(ctx, o.Dir, args...)
	if gerr != nil {
		return nil, nil, "", untrusted("go list failed in %s: %s", o.Dir, firstLines(gerr.Error(), 3))
	}
	absDir, _ := filepath.Abs(o.Dir)
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var lp listPackage
		if err := dec.Decode(&lp); err == io.EOF {
			break
		} else if err != nil {
			return nil, nil, "", untrusted("can't read go list output: %v", err)
		}
		if lp.Error != nil {
			return nil, nil, "", untrusted("go list reports %s: %s", lp.ImportPath, firstLines(lp.Error.Err, 2))
		}
		if len(lp.DepsErrors) > 0 {
			return nil, nil, "", untrusted("go list reports a broken dependency of %s: %s", lp.ImportPath, firstLines(lp.DepsErrors[0].Err, 2))
		}
		if module == "" && lp.Module != nil {
			module = lp.Module.Path
		}
		if len(lp.TestGoFiles)+len(lp.XTestGoFiles) == 0 {
			without = append(without, lp.ImportPath)
			continue
		}
		rel, rerr := filepath.Rel(absDir, lp.Dir)
		if rerr != nil || strings.HasPrefix(rel, "..") {
			rel = lp.Dir
		} else {
			rel = "./" + filepath.ToSlash(rel)
			if rel == "./." {
				rel = "."
			}
		}
		with = append(with, &Package{ImportPath: lp.ImportPath, Dir: lp.Dir, Rel: rel})
	}
	if len(with)+len(without) == 0 {
		return nil, nil, "", untrusted("the patterns %s match no packages in %s", strings.Join(o.Patterns, " "), o.Dir)
	}
	return with, without, module, nil
}

func firstLines(s string, n int) string {
	ls := strings.Split(strings.TrimSpace(s), "\n")
	if len(ls) > n {
		ls = append(ls[:n], "...")
	}
	return strings.Join(ls, " ")
}

// buildAll compiles each package's test binary into tmp.
func buildAll(ctx context.Context, o Options, pkgs []*Package, tmp string) error {
	exe := ""
	if runtime.GOOS == "windows" {
		exe = ".exe"
	}
	errs := make([]error, len(pkgs))
	sem := make(chan struct{}, runtime.GOMAXPROCS(0))
	var wg sync.WaitGroup
	for i, p := range pkgs {
		p.Binary = filepath.Join(tmp, fmt.Sprintf("p%d.test%s", i, exe))
		wg.Add(1)
		go func(i int, p *Package) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			args := append([]string{"test", "-c", "-o", p.Binary}, buildFlags(o)...)
			args = append(args, p.ImportPath)
			if _, err := goCmd(ctx, o.Dir, args...); err != nil {
				errs[i] = untrusted("the tests of %s don't build, so they can't be run: %s", p.ImportPath, firstLines(err.Error(), 3))
				return
			}
			if _, err := os.Stat(p.Binary); err != nil {
				errs[i] = untrusted("go test -c wrote no test binary for %s", p.ImportPath)
			}
		}(i, p)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Running test binaries

// Runner runs compiled test binaries.
type Runner struct {
	Opts  Options
	mu    sync.Mutex
	Count int
}

// RunSet starts all packages at once and waits for them. The result for each
// package is in the same order.
func (r *Runner) RunSet(ctx context.Context, set []*Package) ([]Run, error) {
	return r.runLimited(ctx, set, len(set))
}

func (r *Runner) runLimited(ctx context.Context, set []*Package, limit int) ([]Run, error) {
	runs := make([]Run, len(set))
	errs := make([]error, len(set))
	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup
	for i, p := range set {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, p *Package) {
			defer wg.Done()
			defer func() { <-sem }()
			runs[i], errs[i] = r.runOne(ctx, p)
		}(i, p)
	}
	wg.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return runs, nil
}

func (r *Runner) runOne(ctx context.Context, p *Package) (Run, error) {
	r.mu.Lock()
	r.Count++
	r.mu.Unlock()
	args := []string{"-test.v", "-test.count=1", "-test.paniconexit0", "-test.timeout=" + r.Opts.Timeout.String()}
	if r.Opts.Run != "" {
		args = append(args, "-test.run="+r.Opts.Run)
	}
	cctx, cancel := context.WithTimeout(ctx, r.Opts.Timeout+time.Minute)
	defer cancel()
	cmd := exec.CommandContext(cctx, p.Binary, args...)
	cmd.Dir = p.Dir
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	exit := 0
	killed := false
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			exit = ee.ExitCode()
			if exit < 0 {
				exit = -1
			}
			killed = cctx.Err() != nil
		} else {
			return Run{}, fmt.Errorf("can't run the test binary of %s: %v", p.ImportPath, err)
		}
	}
	if ctx.Err() != nil {
		return Run{}, ctx.Err()
	}
	run, perr := ParseRun(out.String(), exit)
	if perr != nil {
		return Run{}, untrusted("a run of %s: %v", p.ImportPath, perr)
	}
	if killed {
		run.Failed, run.TimedOut = true, true
	}
	return run, nil
}

var reFileLine = regexp.MustCompile(`^\s+\S+\.go:\d+: `)

// ParseRun reads the -test.v output of one test binary run and checks that
// its exit code agrees with it.
func ParseRun(out string, exit int) (Run, error) {
	run := Run{Exit: exit}
	lines := strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n")
	lastLine := ""
	// cur holds the file:line output since the last test started or
	// resumed. When a test (or subtest) fails, it becomes a failure block.
	var cur, failLines []string
	var panicLine string
	started := map[string]bool{}
	for _, l := range lines {
		if t := strings.TrimSpace(l); t != "" {
			lastLine = t
		}
		if strings.HasPrefix(l, "=== RUN   ") {
			name := strings.TrimSpace(strings.TrimPrefix(l, "=== RUN   "))
			if !strings.Contains(name, "/") {
				started[name] = true
			}
			cur = nil
			continue
		}
		if strings.HasPrefix(l, "=== CONT  ") || strings.HasPrefix(l, "=== NAME  ") {
			cur = nil
			continue
		}
		if strings.HasPrefix(strings.TrimLeft(l, " "), "--- FAIL: ") {
			failLines = append(failLines, cur...)
			cur = nil
		}
		if m := reTestRes.FindStringSubmatch(l); m != nil {
			switch m[1] {
			case "FAIL":
				run.FailedTests = append(run.FailedTests, m[2])
			case "SKIP":
				run.Skipped++
			}
			continue
		}
		if reFileLine.MatchString(l) {
			cur = append(cur, strings.TrimSpace(l))
		}
		if panicLine == "" && strings.HasPrefix(l, "panic: ") {
			panicLine = strings.TrimSpace(l)
		}
	}
	run.Ran = len(started) - run.Skipped
	if strings.Contains(out, "panic: test timed out after ") {
		run.TimedOut = true
	}
	if exit == 0 {
		switch {
		case len(run.FailedTests) > 0:
			return run, fmt.Errorf("the test binary exited 0 although %s failed, so its exit code can't be trusted (a TestMain that calls os.Exit(0) can do this)", run.FailedTests[0])
		case lastLine != "PASS":
			return run, fmt.Errorf("the test binary exited 0 without printing PASS, so it's unclear whether any test ran (a TestMain that never calls m.Run can do this)")
		}
		return run, nil
	}
	run.Failed = true
	// Keep the lines that say why, preferring t.Error output.
	switch {
	case panicLine != "":
		run.Detail = append(run.Detail, panicLine)
	case len(failLines) > 0:
		// Prefer the test's own t.Error lines over log output it printed.
		for _, l := range failLines {
			if strings.Contains(strings.SplitN(l, ": ", 2)[0], "_test.go:") {
				run.Detail = append(run.Detail, l)
			}
		}
		if len(run.Detail) == 0 {
			run.Detail = failLines
			if len(run.Detail) > 3 {
				run.Detail = run.Detail[len(run.Detail)-3:]
			}
		}
	default:
		var tail []string
		for _, l := range lines {
			t := strings.TrimSpace(l)
			if t == "" || t == "FAIL" || strings.HasPrefix(t, "=== ") || strings.HasPrefix(t, "--- ") {
				continue
			}
			tail = append(tail, t)
		}
		if len(tail) > 3 {
			tail = tail[len(tail)-3:]
		}
		if len(tail) == 0 {
			tail = []string{fmt.Sprintf("exited with code %d and printed no reason", exit)}
		}
		run.Detail = tail
	}
	if len(run.Detail) > 4 {
		run.Detail = run.Detail[:4]
	}
	return run, nil
}

// ---------------------------------------------------------------------------
// The check

// Check runs the whole check and returns the report.
func Check(ctx context.Context, o Options) (*Report, error) {
	var logPkgs map[string]*LogPackage
	if o.Log != "" {
		var data []byte
		var err error
		if o.Log == "-" {
			data, err = io.ReadAll(o.Stdin)
		} else {
			data, err = os.ReadFile(o.Log)
		}
		if err != nil {
			return nil, untrusted("can't read the log: %v", err)
		}
		if logPkgs, err = ParseLog(data); err != nil {
			return nil, err
		}
	}

	pkgs, without, module, err := listPackages(ctx, o)
	if err != nil {
		return nil, err
	}
	byPath := map[string]*Package{}
	for _, p := range pkgs {
		byPath[p.ImportPath] = p
	}
	if logPkgs != nil {
		var with []string
		for _, p := range pkgs {
			with = append(with, p.ImportPath)
		}
		if _, err := MatchLog(logPkgs, with, without); err != nil {
			return nil, err
		}
	}
	if len(pkgs) < 2 {
		return nil, untrusted("only %d package in %s has test files, and a clash needs two", len(pkgs), o.Dir)
	}

	tmp, err := os.MkdirTemp("", "pkgclash-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	if err := buildAll(ctx, o, pkgs, tmp); err != nil {
		return nil, err
	}

	rep := &Report{Dir: o.Dir, NoTests: without, Repeat: o.Repeat, Tries: o.Tries, module: module, buildFlags: buildFlags(o), Findings: []Finding{}}
	rep.reproDir = o.Dir
	for _, p := range pkgs {
		rep.Packages = append(rep.Packages, p.ImportPath)
	}
	r := &Runner{Opts: o}

	// Baseline: each package alone.
	alonePassed := map[string]int{}
	aloneFail := map[string]Run{}
	var active []*Package
	for _, p := range pkgs {
		ranAny := false
		for i := 0; i < o.Repeat; i++ {
			runs, err := r.RunSet(ctx, []*Package{p})
			if err != nil {
				return nil, err
			}
			if runs[0].Failed {
				if _, ok := aloneFail[p.ImportPath]; !ok {
					aloneFail[p.ImportPath] = runs[0]
				}
			} else {
				alonePassed[p.ImportPath]++
			}
			if runs[0].Ran > 0 {
				ranAny = true
			}
		}
		if !ranAny && aloneFail[p.ImportPath].Exit == 0 {
			rep.RanNothing = append(rep.RanNothing, p.ImportPath)
			continue
		}
		active = append(active, p)
	}
	for _, p := range pkgs {
		if run, ok := aloneFail[p.ImportPath]; ok {
			what := "its tests fail"
			if len(run.FailedTests) == 0 {
				what = "it fails outside any test (TestMain, init, os.Exit or a timeout)"
			}
			if run.TimedOut {
				what = "it times out"
			}
			detail := ""
			if len(run.Detail) > 0 {
				detail = ": " + run.Detail[0]
			}
			return nil, untrusted("%s failed when run alone (passed %d of %d runs) and %s%s. Another package can't be blamed while it fails on its own. Fix it, or leave it out with -pkgs", p.ImportPath, alonePassed[p.ImportPath], o.Repeat, what, detail)
		}
	}
	if len(active) < 2 {
		return nil, untrusted("fewer than two packages ran any test (every test skipped, or -run matched none), so no clash could show")
	}

	// Victims: from the log, or from rounds of running everything together.
	var victims []string
	if logPkgs != nil {
		rep.Source = "log " + o.Log
		if o.Log == "-" {
			rep.Source = "log from standard input"
		}
		for _, p := range pkgs {
			if lp := logPkgs[p.ImportPath]; lp != nil && lp.Action == "fail" {
				victims = append(victims, p.ImportPath)
			}
		}
		for _, v := range victims {
			if contains(rep.RanNothing, v) {
				return nil, untrusted("the log shows %s failed, but none of its tests run here, so this machine can't show why", v)
			}
		}
	} else {
		rep.Source = "rounds"
		rep.Rounds, rep.Parallel = o.Rounds, o.Parallel
		failedTogether := map[string]bool{}
		for round := 1; round <= o.Rounds; round++ {
			order := append([]*Package(nil), active...)
			rng := rand.New(rand.NewSource(int64(round)))
			rng.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })
			runs, err := r.runLimited(ctx, order, o.Parallel)
			if err != nil {
				return nil, err
			}
			for i, run := range runs {
				if run.Failed {
					failedTogether[order[i].ImportPath] = true
				}
			}
		}
		for _, p := range active {
			if failedTogether[p.ImportPath] {
				victims = append(victims, p.ImportPath)
				rep.failedInRuns = true
			}
		}
	}

	explained := 0
	for _, v := range victims {
		if rep.Stopped != "" {
			rep.Skipped = append(rep.Skipped, v)
			continue
		}
		if explained >= o.MaxVictims {
			rep.Skipped = append(rep.Skipped, v)
			continue
		}
		explained++
		f, stop, err := explain(ctx, r, rep, byPath[v], active, alonePassed[v])
		if err != nil {
			return nil, err
		}
		rep.Findings = append(rep.Findings, f)
		if stop != "" {
			rep.Stopped = stop
		}
	}
	rep.BinaryRuns = r.Count
	return rep, nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func clipList(l []string, n int) []string {
	if len(l) <= n {
		return l
	}
	return append(append([]string(nil), l[:n]...), fmt.Sprintf("and %d more", len(l)-n))
}

// explain finds the packages that make victim fail.
func explain(ctx context.Context, r *Runner, rep *Report, victim *Package, active []*Package, alonePassed int) (Finding, string, error) {
	o := r.Opts
	f := Finding{Package: victim.ImportPath, AloneRuns: o.Repeat, AlonePassed: alonePassed}
	var cands []*Package
	for _, p := range active {
		if p != victim {
			cands = append(cands, p)
		}
	}
	also := map[string]bool{}
	var lastFail Run
	// failsWith runs victim with set up to tries times and reports whether
	// the victim failed in any run.
	failsWith := func(set []*Package) (bool, error) {
		all := append([]*Package{victim}, set...)
		for i := 0; i < o.Tries; i++ {
			runs, err := r.RunSet(ctx, all)
			if err != nil {
				return false, err
			}
			if runs[0].Failed {
				lastFail = runs[0]
				for j, run := range runs[1:] {
					if run.Failed {
						also[set[j].ImportPath] = true
					}
				}
				return true, nil
			}
		}
		return false, nil
	}

	ok, err := failsWith(cands)
	if err != nil {
		return f, "", err
	}
	if !ok {
		f.Kind = KindNoRepro
		f.TogetherRuns, f.TogetherFails = o.Tries, 0
		return f, "", nil
	}
	// leftState checks whether the victim now fails alone too. Then state
	// left behind by a run, not a package running at the same time, explains
	// the failure, and every later result is suspect.
	leftState := func() (bool, error) {
		runs, err := r.RunSet(ctx, []*Package{victim})
		if err != nil {
			return false, err
		}
		if !runs[0].Failed {
			return false, nil
		}
		f.Kind = KindPersistent
		f.With = nil
		f.FailedTests, f.Detail = runs[0].FailedTests, runs[0].Detail
		f.Hint = hint(f.Detail)
		f.Reproduce = ""
		return true, nil
	}
	stopMsg := fmt.Sprintf("%s now fails alone too, so a run left state behind that changes every later result", short(rep, victim.ImportPath))
	if bad, err := leftState(); err != nil || bad {
		return f, stopMsg, err
	}
	set := cands
	for len(set) > 1 {
		half := len(set) / 2
		a, b := set[:half], set[half:]
		if ok, err = failsWith(a); err != nil {
			return f, "", err
		} else if ok {
			set = a
			continue
		}
		if ok, err = failsWith(b); err != nil {
			return f, "", err
		} else if ok {
			set = b
			continue
		}
		// Neither half alone: drop one package at a time.
		for i := 0; i < len(set) && len(set) > 1; {
			rest := append(append([]*Package(nil), set[:i]...), set[i+1:]...)
			if ok, err = failsWith(rest); err != nil {
				return f, "", err
			} else if ok {
				set = rest
			} else {
				i++
			}
		}
		break
	}

	// Confirm.
	also = map[string]bool{}
	fails := 0
	var shown Run
	all := append([]*Package{victim}, set...)
	for i := 0; i < o.Tries; i++ {
		runs, err := r.RunSet(ctx, all)
		if err != nil {
			return f, "", err
		}
		if runs[0].Failed {
			fails++
			if !shown.Failed {
				shown = runs[0]
			}
			for j, run := range runs[1:] {
				if run.Failed {
					also[set[j].ImportPath] = true
				}
			}
		}
	}
	if !shown.Failed {
		shown = lastFail
	}
	for _, p := range set {
		f.With = append(f.With, p.ImportPath)
	}
	for name := range also {
		f.AlsoFailed = append(f.AlsoFailed, name)
	}
	sort.Strings(f.AlsoFailed)
	f.TogetherRuns, f.TogetherFails = o.Tries, fails
	f.FailedTests, f.Detail = shown.FailedTests, shown.Detail
	if shown.TimedOut && len(f.Detail) == 0 {
		f.Detail = []string{"timed out"}
	}
	f.Hint = hint(f.Detail)
	f.Kind = KindClash
	if fails == 0 {
		f.Kind = KindNoRepro
	}
	f.Reproduce = reproduce(rep, victim, set)

	if bad, err := leftState(); err != nil || bad {
		return f, stopMsg, err
	}
	return f, "", nil
}

var hints = []struct{ needle, text string }{
	{"address already in use", "a fixed network port that both packages listen on"},
	{"database is locked", "one SQLite database file that both packages write"},
	{"SQLITE_BUSY", "one SQLite database file that both packages write"},
	{"file exists", "a fixed file or directory path that both packages create"},
	{"no such file or directory", "a fixed file or directory path that one package removes while the other uses it"},
	{"text file busy", "a fixed path for a file that one package runs while the other writes it"},
	{"already exists", "a named resource (a database, table, bucket or file) that both packages create"},
}

func hint(detail []string) string {
	joined := strings.Join(detail, "\n")
	for _, h := range hints {
		if strings.Contains(joined, h.needle) {
			return fmt.Sprintf("the failure says %q, which usually means %s", h.needle, h.text)
		}
	}
	return ""
}

func reproduce(rep *Report, victim *Package, set []*Package) string {
	parts := []string{"go"}
	if rep.reproDir != "." && rep.reproDir != "" {
		parts = append(parts, "-C", shellQuote(rep.reproDir))
	}
	parts = append(parts, "test", "-count=1", "-p", strconv.Itoa(len(set)+1))
	parts = append(parts, rep.buildFlags...)
	parts = append(parts, victim.Rel)
	for _, p := range set {
		parts = append(parts, p.Rel)
	}
	return strings.Join(parts, " ")
}

func shellQuote(s string) string {
	if regexp.MustCompile(`^[A-Za-z0-9_./-]+$`).MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// ---------------------------------------------------------------------------
// Text report

func short(rep *Report, path string) string {
	if rep.module != "" && strings.HasPrefix(path, rep.module+"/") {
		return strings.TrimPrefix(path, rep.module+"/")
	}
	return path
}

func plural(n int, one, many string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, one)
	}
	return fmt.Sprintf("%d %s", n, many)
}

// WriteText prints the report for people.
func WriteText(w io.Writer, rep *Report) {
	bw := bufio.NewWriter(w)
	defer bw.Flush()
	name := rep.module
	if name == "" {
		name = rep.Dir
	}
	fmt.Fprintf(bw, "pkgclash: %s, %s with tests", name, plural(len(rep.Packages), "package", "packages"))
	if len(rep.NoTests) > 0 {
		fmt.Fprintf(bw, " (%d without)", len(rep.NoTests))
	}
	fmt.Fprintln(bw)
	if rep.Source == "rounds" {
		fmt.Fprintf(bw, "Alone: %s each. Together: %s, up to %d at a time\n", plural(rep.Repeat, "run", "runs"), plural(rep.Rounds, "round", "rounds"), rep.Parallel)
	} else {
		fmt.Fprintf(bw, "Alone: %s each. Failing packages from the %s\n", plural(rep.Repeat, "run", "runs"), rep.Source)
	}
	for _, p := range rep.RanNothing {
		fmt.Fprintf(bw, "Not checked: %s ran no tests (all skipped or filtered out)\n", short(rep, p))
	}

	for _, f := range rep.Findings {
		fmt.Fprintln(bw)
		switch f.Kind {
		case KindNoRepro:
			fmt.Fprintf(bw, "%s didn't fail again\n", short(rep, f.Package))
			fmt.Fprintf(bw, "  alone: passed %d of %d runs\n", f.AlonePassed, f.AloneRuns)
			if len(f.With) > 0 {
				fmt.Fprintf(bw, "  with %s: failed 0 of %d runs\n", joinShort(rep, f.With), f.TogetherRuns)
			} else {
				fmt.Fprintf(bw, "  with every other package at once: failed 0 of %d runs\n", f.TogetherRuns)
			}
			fmt.Fprintln(bw, "  It may be flaky, need more load, or depend on something this machine doesn't have.")
			continue
		case KindPersistent:
			fmt.Fprintf(bw, "%s now fails alone too\n", short(rep, f.Package))
			fmt.Fprintf(bw, "  alone, before running with other packages: passed %d of %d runs\n", f.AlonePassed, f.AloneRuns)
			fmt.Fprintln(bw, "  alone, after: failed. A run left state behind (a file, a database row, a lock) that later runs see.")
		default:
			verb := "fails while these run"
			if len(f.With) == 1 {
				verb = "fails while " + short(rep, f.With[0]) + " runs"
			}
			fmt.Fprintf(bw, "%s %s\n", short(rep, f.Package), verb)
			if len(f.With) > 1 {
				fmt.Fprintf(bw, "  needs all of: %s\n", joinShort(rep, f.With))
			}
			fmt.Fprintf(bw, "  alone: passed %d of %d runs\n", f.AlonePassed, f.AloneRuns)
			fmt.Fprintf(bw, "  together: failed %d of %d runs\n", f.TogetherFails, f.TogetherRuns)
			if len(f.AlsoFailed) > 0 {
				fmt.Fprintf(bw, "  %s also failed in those runs\n", joinShort(rep, f.AlsoFailed))
			}
		}
		if len(f.FailedTests) > 0 {
			fmt.Fprintf(bw, "  failed tests: %s\n", strings.Join(clipList(f.FailedTests, 5), ", "))
		}
		if len(f.Detail) > 0 {
			fmt.Fprintln(bw, "  failure:")
			for _, d := range f.Detail {
				fmt.Fprintf(bw, "    %s\n", d)
			}
		}
		if f.Hint != "" {
			fmt.Fprintf(bw, "  hint: %s\n", f.Hint)
		}
		if f.Reproduce != "" {
			fmt.Fprintln(bw, "  reproduce (overlap depends on timing, so it may take a few tries):")
			fmt.Fprintf(bw, "    %s\n", f.Reproduce)
		}
	}

	fmt.Fprintln(bw)
	if rep.Stopped != "" {
		fmt.Fprintf(bw, "Stopped: %s. Find and remove that state, then run pkgclash again.\n", rep.Stopped)
	}
	if len(rep.Skipped) > 0 {
		fmt.Fprintf(bw, "Not explained: %s\n", joinShort(rep, rep.Skipped))
	}
	for _, l := range summary(rep) {
		fmt.Fprintln(bw, l)
	}
}

// summary returns the closing lines of the report.
func summary(rep *Report) []string {
	clashes := 0
	for _, f := range rep.Findings {
		if f.Kind == KindClash {
			clashes++
		}
	}
	var lines []string
	switch {
	case len(rep.Findings) == 0 && rep.Source == "rounds":
		lines = append(lines,
			fmt.Sprintf("No package failed in %s together.", plural(rep.Rounds, "round", "rounds")),
			"That covers only these rounds on this machine. A clash that needs other timing or load can still exist.")
	case clashes == 0:
		lines = append(lines, fmt.Sprintf("No clash was confirmed, but %s failed.", plural(len(rep.Findings), "package", "packages")))
	default:
		lines = append(lines, fmt.Sprintf("%s with other packages running.", plural(clashes, "package fails", "packages fail")))
	}
	return append(lines, fmt.Sprintf("%s.", plural(rep.BinaryRuns, "test binary run", "test binary runs")))
}

func joinShort(rep *Report, l []string) string {
	var out []string
	for _, p := range l {
		out = append(out, short(rep, p))
	}
	return strings.Join(out, ", ")
}

// ---------------------------------------------------------------------------
// Markdown report

// WriteMarkdown prints the same report as WriteText as a Markdown list, for
// a pull request comment. Package names, test names and failure lines are
// code, and each reproduce command is in its own code block.
func WriteMarkdown(w io.Writer, rep *Report) {
	bw := bufio.NewWriter(w)
	defer bw.Flush()
	name := rep.module
	if name == "" {
		name = rep.Dir
	}
	para := func(format string, args ...any) {
		fmt.Fprintf(bw, format+"\n\n", args...)
	}
	head := fmt.Sprintf("**pkgclash**: %s, %s with tests", mdCode(name), plural(len(rep.Packages), "package", "packages"))
	if len(rep.NoTests) > 0 {
		head += fmt.Sprintf(" (%d without)", len(rep.NoTests))
	}
	para("%s", head)
	if rep.Source == "rounds" {
		para("Alone: %s each. Together: %s, up to %d at a time", plural(rep.Repeat, "run", "runs"), plural(rep.Rounds, "round", "rounds"), rep.Parallel)
	} else {
		source := rep.Source
		if path, ok := strings.CutPrefix(source, "log "); ok && source != "log from standard input" {
			source = "log " + mdCode(path)
		}
		para("Alone: %s each. Failing packages from the %s", plural(rep.Repeat, "run", "runs"), source)
	}
	for _, p := range rep.RanNothing {
		para("Not checked: %s ran no tests (all skipped or filtered out)", mdCode(short(rep, p)))
	}

	item := func(format string, args ...any) {
		fmt.Fprintf(bw, "  - "+format+"\n", args...)
	}
	for _, f := range rep.Findings {
		switch f.Kind {
		case KindNoRepro:
			fmt.Fprintf(bw, "- **%s didn't fail again**\n", mdCode(short(rep, f.Package)))
			item("alone: passed %d of %d runs", f.AlonePassed, f.AloneRuns)
			if len(f.With) > 0 {
				item("with %s: failed 0 of %d runs", mdJoin(rep, f.With), f.TogetherRuns)
			} else {
				item("with every other package at once: failed 0 of %d runs", f.TogetherRuns)
			}
			item("It may be flaky, need more load, or depend on something this machine doesn't have.")
			continue
		case KindPersistent:
			fmt.Fprintf(bw, "- **%s now fails alone too**\n", mdCode(short(rep, f.Package)))
			item("alone, before running with other packages: passed %d of %d runs", f.AlonePassed, f.AloneRuns)
			item("alone, after: failed. A run left state behind (a file, a database row, a lock) that later runs see.")
		default:
			verb := "fails while these run"
			if len(f.With) == 1 {
				verb = "fails while " + mdCode(short(rep, f.With[0])) + " runs"
			}
			fmt.Fprintf(bw, "- **%s %s**\n", mdCode(short(rep, f.Package)), verb)
			if len(f.With) > 1 {
				item("needs all of: %s", mdJoin(rep, f.With))
			}
			item("alone: passed %d of %d runs", f.AlonePassed, f.AloneRuns)
			item("together: failed %d of %d runs", f.TogetherFails, f.TogetherRuns)
			if len(f.AlsoFailed) > 0 {
				item("%s also failed in those runs", mdJoin(rep, f.AlsoFailed))
			}
		}
		if len(f.FailedTests) > 0 {
			var tests []string
			for _, t := range clipList(f.FailedTests, 5) {
				if strings.HasPrefix(t, "and ") && strings.HasSuffix(t, " more") {
					tests = append(tests, t)
				} else {
					tests = append(tests, mdCode(t))
				}
			}
			item("failed tests: %s", strings.Join(tests, ", "))
		}
		if len(f.Detail) > 0 {
			item("failure:")
			mdBlock(bw, "", f.Detail)
		}
		if f.Hint != "" {
			item("hint: %s", f.Hint)
		}
		if f.Reproduce != "" {
			item("reproduce (overlap depends on timing, so it may take a few tries):")
			mdBlock(bw, "sh", []string{f.Reproduce})
		}
	}
	if len(rep.Findings) > 0 {
		fmt.Fprintln(bw)
	}

	if rep.Stopped != "" {
		para("Stopped: %s. Find and remove that state, then run pkgclash again.", mdEscape(rep.Stopped))
	}
	if len(rep.Skipped) > 0 {
		para("Not explained: %s", mdJoin(rep, rep.Skipped))
	}
	lines := summary(rep)
	for i, l := range lines {
		fmt.Fprintln(bw, l)
		if i < len(lines)-1 {
			fmt.Fprintln(bw)
		}
	}
}

// mdBlock writes lines as a fenced code block inside a nested list item,
// with a fence longer than any run of backticks in them.
func mdBlock(w io.Writer, lang string, lines []string) {
	fence := strings.Repeat("`", max(3, longestBackticks(strings.Join(lines, "\n"))+1))
	fmt.Fprintf(w, "    %s%s\n", fence, lang)
	for _, l := range lines {
		fmt.Fprintf(w, "    %s\n", l)
	}
	fmt.Fprintf(w, "    %s\n", fence)
}

// mdCode returns s as an inline code span.
func mdCode(s string) string {
	n := longestBackticks(s)
	if n == 0 {
		return "`" + s + "`"
	}
	ticks := strings.Repeat("`", n+1)
	return ticks + " " + s + " " + ticks
}

func longestBackticks(s string) int {
	longest, run := 0, 0
	for _, r := range s {
		if r == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	return longest
}

// mdEscape escapes the characters that would start Markdown formatting.
func mdEscape(s string) string {
	var b strings.Builder
	for _, r := range s {
		if strings.ContainsRune("\\`*_[]<>#|", r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

func mdJoin(rep *Report, l []string) string {
	var out []string
	for _, p := range l {
		out = append(out, mdCode(short(rep, p)))
	}
	return strings.Join(out, ", ")
}
