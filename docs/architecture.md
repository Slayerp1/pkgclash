# Architecture

`pkgclash` is one standard-library Go file, `plugin/scripts/pkgclash.go`, plus a skill that tells Claude when and how to run it.

## Flow

1. **Read the log** (with `-log`). `ParseLog` reads plain, `-v` or `-json` `go test` output. Plain text is split at package result lines (`ok  \tpkg`, `FAIL\tpkg`, `?   \tpkg`); JSON events are grouped by package, and compiler output mixed in by `2>&1` is allowed. It refuses a log that is empty, binary, cut off (text after the last result, a failure without go test's final `FAIL` line, a JSON package with no result, an unfinished last line), from a failed build or setup, or with no failed package.
2. **List and build.** `go list -json` finds the packages and their test files. `MatchLog` refuses a log that names packages not found here or lacks a package that has tests here; the second check also catches a JSON log cut between two packages, which has no other end marker. `go test -c` builds one test binary per package into a temporary directory. A build failure exits 2.
3. **Baseline.** Each binary runs alone `-repeat` times in its package directory with `-test.v`, `-test.count=1`, `-test.paniconexit0` and `-test.timeout`. `ParseRun` refuses a run whose exit code and output disagree: exit 0 with a failed test, or exit 0 without `PASS`. Any failure alone exits 2. Packages that ran no test are set aside; fewer than two left exits 2.
4. **Find failing packages.** Either the failed packages in the log, or rounds: all packages start in a shuffled order (seeded by the round number), at most `-p` at once, like `go test -p`. Every package that failed in a round is explained.
5. **Explain.** `explain` starts the failing package together with every other package at once, up to `-tries` times. If it never fails, the result is "didn't fail again". Then it checks the package alone once: if it fails now, a run left state behind and the whole check stops. Otherwise it halves the other packages, keeping a half that still makes it fail, down to one. If neither half is enough, it drops one package at a time. The final set runs `-tries` more times to count failures, and the package runs alone once more.
6. **Report.** Text, Markdown (`-markdown`, for pull request comments) or JSON, with failed tests, failure lines from the failing tests (their own `_test.go` lines first), a hint for well-known messages, and a `go -C DIR test -count=1 -p N` command.

## Why the checks are strict

A tool like this can say "no package failed" for the wrong reason: a package didn't build, `TestMain` returned before running tests, every test skipped, a hang was cut short, or the log was cut off before the failure. Each check in steps 1 to 3 exists so that none of these produces a quiet report or exit code 0. See `docs/decisions/0002-refuse-untrusted-input.md`.
