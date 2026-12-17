# Roadmap

## Next
- Find which package left state behind when a package starts failing alone, by replaying runs in a fresh temp directory
- Point at the shared resource in source: fixed ports in `net.Listen`, fixed paths under `os.TempDir()`, found by reading both packages' tests
- Read `gotestsum --jsonfile` output and GitHub Actions log downloads directly

## Later
- `go.work` workspaces and `-modfile` setups
- Clashes between single tests of two packages, by bisecting `-run` inside the pair
- Test on Windows and macOS hosts and in GitHub Actions
