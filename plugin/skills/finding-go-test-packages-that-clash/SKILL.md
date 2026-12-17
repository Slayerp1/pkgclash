---
name: finding-go-test-packages-that-clash
description: Finds which other Go package makes a package's tests fail when go test ./... runs several packages' test binaries at the same time. Runs each package alone, runs them together or reads a CI log, bisects the other packages to the one that clashes, confirms it with repeated runs, and prints a two-package go test command that reproduces it. Use when the user says Go tests pass for one package but fail with go test ./..., fail only in CI, pass with -p 1, show "address already in use", "database is locked" or "file exists" in tests, or asks which packages collide so they can drop -p 1.
---

# Finding Go test packages that clash

`go test ./...` runs several packages' test binaries at the same time. Two packages that use the same fixed port, temp path or database pass alone and fail together. The bundled tool finds the pair. It needs Go 1.22 or newer and runs the module's tests many times, so use it only on code the user would run `go test` on.

If one package's tests fail only in a certain order within that package, this is the wrong tool: that's order dependence inside a package (see `go test -shuffle`).

## Pick the mode

1. **The user has a failed CI or terminal log:** save the whole output of the failing `go test ./...` run (plain, `-v` or `-json`) to a file, and pass it with `-log`. Ask for the full log if it was pasted in part: a cut-off log is refused. Every package with tests in the module must appear in the log, so pass `-pkgs` with the same patterns CI used.
2. **No log:** run with no flags. It runs every package alone, then together in 5 rounds, 4 at a time. Set `-p` to the CI runner's CPU count, and raise `-rounds` if nothing shows.

Pass the module directory. For big modules, narrow with `-pkgs "./internal/... ./api"` and `-run`. For a failure that only shows with `-race` or build tags, pass `-race` or `-tags` too. Ask before running tests that talk to real databases or services.

## Run the tool

    go run "${CLAUDE_PLUGIN_ROOT}/scripts/pkgclash.go" [-log FILE] [-pkgs "PATTERNS"] [-p N] ./path/to/module

- `-json` gives the full report for further work.
- `-markdown` gives the same report as a Markdown list, with the reproduce command in a code block, for a pull request comment.
- Exit code 2 means the log or the module can't be trusted: a failed build, a cut-off or foreign log, a package that fails or hangs alone, or a test binary whose exit code disagrees with its output. Report the message. Never present a run that ended with exit code 2 as "no clash".

## Explain each result

1. **"X fails while Y runs":** open both packages' tests and find what they share: a fixed port (`net.Listen("tcp", ":8080")`), a fixed path (`os.TempDir()` plus a constant name, a relative path outside the package), one SQLite file, a database or table name, an environment the tests change on disk. The hint line names the resource the failure mentions. Suggest a free port (`127.0.0.1:0`, `httptest.NewServer`), `t.TempDir()`, or a per-package database name. With several names, X fails only with all of them.
2. **"now fails alone too":** a run left state behind (a file, a row, a lock). Find it and remove it, then run again. The tool doesn't name the package that left it.
3. **"didn't fail again":** probably flaky, needs more load, or depends on something this machine lacks. Say so; don't blame a package.
4. Run the printed reproduce command to show the user the failure before changing code. It may take a few tries, because overlap depends on timing.

## Report

1. Lead with the pair, the shared resource, and the reproduce command.
2. Propose the smallest fix, and offer to make it. Fixing either side works.
3. Say how many rounds were tried. A quiet run covers those rounds on this machine only.

## Don't

- Don't call a module free of clashes because a run was quiet.
- Don't recommend `-p 1` as the fix; it hides the clash.
- Don't edit tests or code unless the user asks.
