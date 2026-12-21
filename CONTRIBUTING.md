# Contributing

Thanks for helping! quackback is a small Go program. Please keep it that way: no daemons, no network calls (the exceptions run only when asked: `quackback update`, and the one-time embedding model download for semantic search), and plain files on disk.

## Dev setup

You need Go 1.26.1 or later and a C compiler, because DuckDB is linked through cgo. On macOS, Xcode Command Line Tools is enough.

```sh
make test     # go vet + go test ./...
make build    # ./bin/quackback
QUACKBACK_HOME=/tmp/qb ./bin/quackback recall "something"   # use a scratch data dir
```

## Layout

| Path | What |
|---|---|
| `cmd/quackback` | CLI entry point |
| `internal/capture` | agent readers (Claude Code, OpenCode, Codex) → normalized transcript + turn/session memories |
| `internal/store` | memory schema; append-only JSONL writer (no DuckDB on the write path) |
| `internal/query` | DuckDB views over both datasets; recall, transcript search, session context, insights |
| `internal/compact` | JSONL → monthly Parquet for both datasets, error collapsing, retention |
| `internal/hooks` | Claude Code hook handler (live transcript sync, commits, errors, context injection) |
| `internal/mcpserver` | MCP tools |
| `internal/setup` | per-agent config writers, OpenCode plugin, slash commands |
| `internal/text` | redaction, error signatures, search terms |

## Guidelines

- **Hooks must be fast and must never fail the agent.** Return errors from `hooks.Run`; the CLI logs them and still exits 0.
- **Schema changes:** add columns to `query.Columns` and `store.Event` together. Readers must cope with older files that lack the new column.
- **Agent storage formats change.** Readers in `internal/capture` must tolerate unknown fields and line types, and must never read anything beyond session content (OpenCode's database also holds credentials). Add a fixture-based test for any format change.
- **Error-signature heuristics** live in `internal/text`. If you improve them, add a case to `TestPickErrorLine` using real tool output.
- Run `gofmt` and include tests with behavior changes.

## Releasing

macOS runners are often unavailable for this repo, so releases are finished on a Mac:

1. Tag and push: `git tag -a v0.3.0 -m "quack-back v0.3.0" && git push origin v0.3.0`.
   The release workflow builds the Linux binaries into a **draft** release.
2. On a Mac, once the draft exists: `make release-mac VERSION=v0.3.0`.
   It runs the tests on macOS, builds both macOS binaries (Apple Silicon and
   Intel) from the tag, adds them and their checksums to the draft, and publishes it.
   `DRY_RUN=1 make release-mac VERSION=v0.3.0` tests and builds without touching GitHub.

`install.sh` only sees published releases, so nobody gets a release that's missing a platform.
CI runs the tests on Linux for every push; to run them on macOS too, start the `ci`
workflow by hand (Actions → ci → Run workflow).

## Tuning automatic suggestions

`internal/hooks/replay_test.go` replays the prompts in your own store through the suggestion logic (read-only) and writes what each would get:

```sh
QUACKBACK_REPLAY=/tmp/replay.tsv go test ./internal/hooks -run TestReplayPrompts -v
```

Use it to measure any change to `Recall` scoring or `PromptContext` before and after. It reads your real transcripts, so don't commit its output.

