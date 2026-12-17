# pkgclash: find the Go package whose tests break another package's tests under go test ./...

[![CI](https://github.com/GillMacedo/pkgclash/actions/workflows/ci.yml/badge.svg)](https://github.com/GillMacedo/pkgclash/actions/workflows/ci.yml) [![MIT license](https://img.shields.io/badge/license-MIT-blue)](LICENSE)

**A Claude Code skill and Go CLI for Go developers whose package tests pass alone (`go test ./billing`) but fail in `go test ./...` or in CI, and pass again with `-p 1`. It finds the other package that was running at the same time, shows the failure, names the likely shared resource (a fixed port, a fixed temp path, one SQLite file), and prints a two-package `go test` command that reproduces it.**

`go test ./...` runs the test binaries of several packages at once, `GOMAXPROCS` of them by default. Two packages that both listen on `127.0.0.1:8080`, create `/tmp/myapp-test`, or use the same test database pass on their own and fail together, depending on timing. The usual fix is `-p 1`, which makes CI slower and hides the bug. The failing package is often not the one to fix. `pkgclash` builds each package's test binary once, runs each package alone to make sure it passes, runs them together in rounds (or takes the failing packages from your CI log), and bisects the other packages until one is left. It then confirms the pair with repeated runs.

## What you can ask Claude

- "billing's tests pass alone but fail in `go test ./...`. Which package breaks them?"
- "Here's the CI log. Is this test failure caused by another package running at the same time?"
- "We run `go test -p 1` because tests collide. Which packages collide, so we can drop `-p 1`?"
- "Is TestCharge flaky, or does it clash with another package?"
- "Do any of our packages share a port or temp directory in their tests?"

## Install

As a Claude Code plugin:

    claude plugin marketplace add GillMacedo/pkgclash
    claude plugin install pkgclash@pkgclash-marketplace

Or as a CLI with Go 1.22 or newer. It has no dependencies:

    go run github.com/GillMacedo/pkgclash/plugin/scripts@latest .

## Example

`examples/clinic` is a small made-up module. `booking` starts an SMS gateway stub on the fixed port 47613 for all its tests, and `billing` starts a payment gateway stub on the same port. `export` and `reports` both create the directory `../export-work`. Each package passes alone. From a clone of this repo:

    $ go run ./plugin/scripts examples/clinic
    pkgclash: example.com/clinic, 5 packages with tests (1 without)
    Alone: 3 runs each. Together: 5 rounds, up to 4 at a time

    billing fails while booking runs
      alone: passed 3 of 3 runs
      together: failed 5 of 5 runs
      failed tests: TestCharge
      failure:
        billing_test.go:22: start gateway stub: listen tcp 127.0.0.1:47613: bind: address already in use
      hint: the failure says "address already in use", which usually means a fixed network port that both packages listen on
      reproduce (overlap depends on timing, so it may take a few tries):
        go -C examples/clinic test -count=1 -p 2 ./billing ./booking

    reports fails while export runs
      alone: passed 3 of 3 runs
      together: failed 5 of 5 runs
      failed tests: TestMonthly
      failure:
        reports_test.go:15: mkdir ../export-work: file exists
      hint: the failure says "file exists", which usually means a fixed file or directory path that both packages create
      reproduce (overlap depends on timing, so it may take a few tries):
        go -C examples/clinic test -count=1 -p 2 ./reports ./export

    2 packages fail with other packages running.
    99 test binary runs.

In both pairs, the package named after "while" takes the resource first. Fixing either side works: give the stub a free port (`127.0.0.1:0` or `httptest.NewServer`), or use `t.TempDir()`.

### From a CI log

When CI already failed, pass its log. `pkgclash` reads plain, `-v` and `-json` `go test` output, explains only the packages that failed, and skips the rounds. `examples/logs/clinic.json` is real `go test -json ./...` output of the example:

    $ go run ./plugin/scripts -log examples/logs/clinic.json examples/clinic
    pkgclash: example.com/clinic, 5 packages with tests (1 without)
    Alone: 3 runs each. Failing packages from the log examples/logs/clinic.json

    billing fails while booking runs
      alone: passed 3 of 3 runs
      together: failed 5 of 5 runs
      failed tests: TestCharge
      failure:
        billing_test.go:22: start gateway stub: listen tcp 127.0.0.1:47613: bind: address already in use
      hint: the failure says "address already in use", which usually means a fixed network port that both packages listen on
      reproduce (overlap depends on timing, so it may take a few tries):
        go -C examples/clinic test -count=1 -p 2 ./billing ./booking

    reports fails while export runs
      alone: passed 3 of 3 runs
      together: failed 5 of 5 runs
      failed tests: TestMonthly
      failure:
        reports_test.go:15: mkdir ../export-work: file exists
      hint: the failure says "file exists", which usually means a fixed file or directory path that both packages create
      reproduce (overlap depends on timing, so it may take a few tries):
        go -C examples/clinic test -count=1 -p 2 ./reports ./export

    2 packages fail with other packages running.
    74 test binary runs.

### For a pull request comment

`-markdown` prints the same report as a Markdown list, with each reproduce command in its own code block, so you can paste it into a pull request comment:

    $ go run ./plugin/scripts -markdown -log examples/logs/clinic.json examples/clinic
    **pkgclash**: `example.com/clinic`, 5 packages with tests (1 without)

    Alone: 3 runs each. Failing packages from the log `examples/logs/clinic.json`

    - **`billing` fails while `booking` runs**
      - alone: passed 3 of 3 runs
      - together: failed 5 of 5 runs
      - failed tests: `TestCharge`
      - failure:
        ```
        billing_test.go:22: start gateway stub: listen tcp 127.0.0.1:47613: bind: address already in use
        ```
      - hint: the failure says "address already in use", which usually means a fixed network port that both packages listen on
      - reproduce (overlap depends on timing, so it may take a few tries):
        ```sh
        go -C examples/clinic test -count=1 -p 2 ./billing ./booking
        ```
    - **`reports` fails while `export` runs**
      - alone: passed 3 of 3 runs
      - together: failed 5 of 5 runs
      - failed tests: `TestMonthly`
      - failure:
        ```
        reports_test.go:15: mkdir ../export-work: file exists
        ```
      - hint: the failure says "file exists", which usually means a fixed file or directory path that both packages create
      - reproduce (overlap depends on timing, so it may take a few tries):
        ```sh
        go -C examples/clinic test -count=1 -p 2 ./reports ./export
        ```

    2 packages fail with other packages running.

    74 test binary runs.

### Healthy packages stay quiet

`patients` uses `httptest.NewServer` and `t.TempDir()`, so it can run next to anything. Without `billing` and `reports`, nothing fails, and the report says what it covered instead of calling the module clean:

    $ go run ./plugin/scripts -pkgs "./booking ./export ./patients ./money" examples/clinic
    pkgclash: example.com/clinic, 3 packages with tests (1 without)
    Alone: 3 runs each. Together: 5 rounds, up to 4 at a time

    No package failed in 5 rounds together.
    That covers only these rounds on this machine. A clash that needs other timing or load can still exist.
    24 test binary runs.

### Input it won't trust

A log of a failed build, a cut-off log, or a log of other packages is refused with exit code 2, and nothing is blamed or cleared:

    $ go run ./plugin/scripts -log tests/testdata/logs/build-failed.txt examples/clinic 2>&1 | head -n 1
    pkgclash: nothing was blamed or cleared: the log shows example.com/clinic/billing failed to build, so its tests never ran, and it could be the package the others clash with

    $ head -n 4 examples/logs/clinic.txt | go run ./plugin/scripts -log - examples/clinic 2>&1 | head -n 1
    pkgclash: nothing was blamed or cleared: the log ends right after a package result without go test's final FAIL line, so it may be cut off before other packages

    $ go run ./plugin/scripts -log examples/logs/clinic.json -pkgs "./billing ./booking" examples/clinic 2>&1 | head -n 1
    pkgclash: nothing was blamed or cleared: the log names packages that aren't tested here: example.com/clinic/export, example.com/clinic/money, example.com/clinic/patients, and 1 more. Run pkgclash in the module the log came from, with the same -pkgs

The same goes for the packages: one that doesn't build, fails or hangs when run alone, panics in `init`, has a `TestMain` that skips `m.Run` or hides a failure behind `os.Exit(0)`, or fewer than two packages that run any test. A package that fails on its own makes the whole run stop, because no other package can be blamed for it:

    pkgclash: nothing was blamed or cleared: github.com/hashicorp/serf/cmd/serf/command/agent failed when run alone (passed 0 of 1 runs) and its tests fail: syslog_test.go:20: err: Unix syslog delivery error. Another package can't be blamed while it fails on its own. Fix it, or leave it out with -pkgs

That one is real output from `hashicorp/serf` in a container with no syslog.

## Usage

    pkgclash [flags] [DIR]

`DIR` is the module directory (default `.`). Flags go before it.

- **Rounds** (default): run every package alone `-repeat` times, then all of them together `-rounds` times, `-p` at a time in a different order each round. Each package that failed together is explained.
- `-log FILE`: explain the packages that failed in a saved `go test` log instead of running rounds. `-` reads standard input. Every package with tests in `DIR` must have a result in the log, so match `-pkgs` to what CI ran.
- `-pkgs PATTERNS`: packages to check, space-separated, relative to `DIR` (default `./...`).
- `-p N`: packages at once in each round (default 4, a typical CI runner; `go test` uses `GOMAXPROCS`).
- `-rounds N` (default 5), `-repeat N` (runs alone, default 3), `-tries N` (runs together before a set counts as not clashing, default 5).
- `-run REGEXP`: only run matching tests, in every package.
- `-race`, `-tags LIST`: build flags, as for `go test`.
- `-timeout D`: timeout for each run of a test binary (default 10m).
- `-max N`: most failing packages to explain (default 10).
- `-fail`: exit 1 when any package failed in any run.
- `-json`: print the full report as JSON.
- `-markdown`: print the report as a Markdown list, with the reproduce command in a code block, for a pull request comment. Not with `-json`.

Exit codes: 0 when the run finished, 1 with `-fail` when a package failed, 2 when the input or a test run can't be trusted. `go run` turns every non-zero exit code into 1, so build the tool with `go build` if you need to tell them apart.

## What it reports

| Result | Meaning |
|---|---|
| fails while X runs | The package passes alone in every run and fails when started together with X. With several names, it fails only with all of them |
| now fails alone too | After running with other packages, the package fails even alone. A run left state behind (a file, a database row, a lock). `pkgclash` stops here, because every later result would be suspect |
| didn't fail again | It failed in a round or in the log, but not when started with every other package `-tries` times. Probably flaky, needs more load, or depends on something this machine doesn't have |

It also names packages with no test files and packages that ran no tests (every test skipped, or filtered out by `-run`); those weren't checked.

## How it works

1. `go list` finds the packages, and `go test -c` builds each test binary once. A build failure stops the run.
2. Each binary runs alone `-repeat` times in its package directory, with `-test.v`, `-test.count=1` and `-test.paniconexit0`. A run whose exit code doesn't match its output (exit 0 without `PASS`, or with a failed test) is refused.
3. Rounds start the binaries together, like `go test ./...` does, or the log names the failing packages.
4. For each failing package, it starts it together with all other packages, then with each half, keeping the half that still makes it fail, down to one package. If neither half is enough, it drops one package at a time instead. Each step tries up to `-tries` times, because clashes depend on timing.
5. The final set is run `-tries` more times to count failures, and the package runs alone once more to check that nothing was left behind.

## Limits

- **Clashes depend on timing.** A quiet run covers the rounds it tried on this machine. A machine with more or fewer CPUs can overlap packages differently. Raise `-rounds` and `-tries`, or set `-p` to your CI's value.
- **State left behind between runs** (a file or row that stays after a package finishes) can make a package fail alone, which stops the run. `pkgclash` doesn't find which package left it.
- **Only the test binaries.** Clashes with services outside the test binaries, such as a shared Docker container or a database started by CI, show up only if those services run here too. `pkgclash` runs your tests, so they need whatever they need under `go test`.
- **It runs the tests of every package it checks**, many times. Only use it on code you'd run `go test` on, and narrow it with `-pkgs` and `-run` for big modules.
- **One module at a time.** Workspaces with several modules (`go.work`) and `-modfile` setups weren't tested.
- **Not tested** on Windows or macOS hosts, in GitHub Actions, in a live Claude Code session, or through `go run ...@latest`, which needs the published repo.

## FAQ

**Why do my Go tests pass alone but fail with `go test ./...`?** Often because `go test ./...` runs several packages' test binaries at the same time, and two of them use the same port, temp path or database. Another common cause is state shared within one package between tests; for that, see `go test -shuffle` and the sibling tool `shuffleblame`.

**Should I just use `go test -p 1`?** It hides the clash and makes CI slower. Find the pair with `pkgclash`, then give each test its own port (`127.0.0.1:0`), directory (`t.TempDir()`) or database name.

**Which package do I fix?** Either works. Usually the one with the fixed port or path; the hint line says which resource the failure names.

**Does it detect data races or order dependence inside a package?** No. Use `go test -race` for data races and `go test -shuffle` for test order inside a package.

**Is it an MCP server?** No. It's a skill with one Go source file, so `go run` is all it needs.

## Tested on

- **The example module** in `examples/clinic`, in rounds mode, with plain, `-v` and `-json` logs from Go 1.27.4 and a `-json` log from Go 1.22.12.
- **Modules built in the tests**: a port clash found from rounds and from a real `go test -json` log, with a quiet bystander package; a package that failed in its log only because of an environment variable, reported as not reproduced; a package that leaves a file behind, which stops the run instead of blaming a bystander; and a healthy module with free ports, `t.TempDir()` and a skipped package, which stays quiet.
- **Real projects**, cloned on 2026-12-17: `uber-go/zap` (4892335, 12 packages with tests) and `go-chi/chi` (7a71d40, 2 packages) stay quiet in 5 rounds. `hashicorp/serf` (de09668) is refused as shown above, and its other 5 packages stay quiet with `-repeat 2 -rounds 3`. Standard library packages `container/list`, `container/ring`, `unicode/utf8` and `path` stay quiet in the integration tests. I didn't find a real clash in a public project, so every clash shown here is in made-up code.
- **Bad input** with and without `-fail`, all exit 2 with no report: logs of failed builds (plain, `-json`, and Go 1.22 `-json` with compiler output mixed in), a setup failure, passing runs, a log of another module, empty and blank files, random bytes, prose, UTF-16, `go vet` output, a broken JSON line, and a missing file. Modules where a package doesn't build, its tests don't build, `TestMain` skips `m.Run`, exits 0 after a failure or exits 3 after passing, `init` panics, a test fails or hangs alone, every test skips, only one package has tests, there are no tests or no packages, or there are only benchmarks; each alone, with `-fail`, and with the module's own real `go test` log.
- **Cut logs**: four real logs cut at every byte in the unit tests, and two cut at every line through the tool. All are refused until the log is complete.
- **Go versions**: all tests pass on Go 1.27.4 and Go 1.22.12, both linux/arm64.

## Contributing

Contributions are welcome, from people and from people working with AI agents. See [CONTRIBUTING.md](CONTRIBUTING.md). Good first issues are [listed here](https://github.com/GillMacedo/pkgclash/issues?q=is%3Aissue+is%3Aopen+label%3A%22good+first+issue%22).

### How pull requests work

1. **Open a PR.** Fork the repo, work on a branch, and keep it to one change. Write a title that says what changes for users, because it becomes the changelog line: `feat:` goes under Added and `fix:` under Fixed.
2. **Automatic check.** Code changes need tests, and `make test` must pass. Changes over 30 lines need a linked open issue (`Closes #<number>`), and a PR can have at most 800 changed lines. If something is missing, a comment tells you what to fix.
3. **Review.** Claude reviews each PR automatically. Code PRs also get a security review and are tested in a sandbox. The review then merges the PR or asks for changes, and a small problem may become a follow-up issue instead. A PR with no new commit 14 days after a change request is closed, and you can reopen it. PRs that change CI, agent settings, npm or Python dependencies, vendored code or build files can't be merged this way, and a comment says so. The same goes for anything the security review doesn't clear.
4. **Release.** A merge that changes what users install becomes a new version within about two hours, with a GitHub Release and, if the project has one, its npm package. Docs and CI changes wait for the next release.

## AI disclosure

This project was largely generated with Claude Code and reviewed by its maintainer.

## About me

I'm Giulliano Macedo, and I build developer tools at GoTech Solutions. Follow along or get in touch:

- GitHub: [GillMacedo](https://github.com/GillMacedo)
- LinkedIn: [giulliano](https://www.linkedin.com/in/giulliano/)
- X: [@giumacedo](https://x.com/giumacedo)

If `pkgclash` saved you some prompts, a star helps others find it.

---

Built by [Giulliano Macedo](https://github.com/GillMacedo), GoTech Solutions · [LinkedIn](https://www.linkedin.com/in/giulliano/) · [X](https://x.com/giumacedo)
