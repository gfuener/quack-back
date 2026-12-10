# Contributing

Thanks for helping! quackback is a small Go program. Please keep it that way: no daemons, no network calls, and plain files on disk.

## Dev setup

You need Go 1.25 or later and a C compiler, because DuckDB is linked through cgo. On macOS, Xcode Command Line Tools is enough.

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
