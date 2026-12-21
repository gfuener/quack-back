# 🦆 quack-back

**Your coding agents' work, kept across sessions, days, repos and agents.**

🌐 **[gfuener.github.io/quack-back](https://gfuener.github.io/quack-back/)**

[![M8ven Score](https://m8ven.ai/badge/mcp/gfuener-quack-back-jg2ewc?v=2e52fc66d2e29f5af8b10b521a26b9c1)](https://m8ven.ai/mcp/gfuener-quack-back-jg2ewc?s=readme)

quack-back copies everything from your Claude Code, OpenCode and Codex sessions into one local store: prompts, responses, tool calls, and their output. Any agent can then search it and read it back.

- Start a fresh session and pick up where you left off yesterday, even if yesterday was a different agent.
- Ask "how did I do X in that other repo last month?" and get the actual transcript, not a guess.
- Working in two terminals? Pull the live context of one into the other.

The agent reads the raw context and works out what matters for the current task itself. quack-back does not try to decide in advance what is worth keeping.

```
you (in OpenCode):  /pull-session the rate limiter work
agent:  → sessions()                        finds a Claude Code session, active 2 min ago
        → session_context(tail=true)        reads its latest turns
        "In the other session you replaced the token bucket with a sliding window
         (gw/limit.go), tests pass, and the README still needs updating. Continuing..."
```

## What you can do with it

- **Pick up where you left off.** Start a fresh session tomorrow and run `/where-was-i`. The agent reads your last sessions in the repo, from any agent, and tells you what was done, what's half-finished, and what's next.
- **Merge two live sessions.** You're deep in one terminal and realize the context you need is in another. Run `/pull-session` and the current agent reads the other session's latest turns, live, and brings over what matters.
- **Switch agents mid-task.** Start a feature in Claude Code, run out of budget, and continue in OpenCode on a different model with the full history available.
- **"How did I do this last time?"** Run `/recall stripe webhooks` to find the session, in any repo, where you solved it, then read the actual transcript instead of a summary.
- **Stop repeating dead ends.** Failed commands are recorded with normalized error signatures, so the same error in another repo turns up the fix and the approaches that didn't work.
- **Outlive transcript cleanup.** Claude Code deletes transcripts after 30 days. quack-back keeps a compact copy for 180 days, and its memory index for a year.
- **See where your time went.** `quackback insights` shows the repos you worked in, recurring themes, files you keep touching, and errors that keep coming back without a fix.
- **Keep your conventions.** Agents can record `pattern`s ("how we do auth here") and `decision`s, which come back the next time the topic does, even in a brand-new session.

quack-back is a single binary with no server and no API keys. Data stays on your machine, stored as plain JSONL and Parquet files and queried with [DuckDB](https://duckdb.org).

## Why

Every agent already persists sessions in some form, but only narrowly:

| | Native persistence | Limits |
|---|---|---|
| Claude Code | `--continue` / `--resume` | one transcript at a time, same directory only, deleted after 30 days by default (`cleanupPeriodDays`) |
| OpenCode | `/sessions` | one project's sessions, OpenCode only |
| Codex | `codex resume` | one session at a time, Codex only |

None of them let you search across sessions, repos or agents, or let one agent use another's context. quack-back fills that gap. It complements native resume and does not replace it.

## How it works

```
 Claude Code ── hooks: every prompt, turn, tool call ─┐
 OpenCode ───── plugin: after every step & response ──┼─► transcripts/  everything, redacted (JSONL)
 Codex ──────── import (experimental) ────────────────┘   memories/     sessions, turns, commits, patterns,
                                                                         decisions, fixes, errors (JSONL)
 Any agent ◄── MCP tools: recall · search_transcripts · sessions · session_context · record · ...
           ◄── slash commands: /recall  /where-was-i  /pull-session
           ◄── Claude Code: relevant past work added to prompts automatically
```

- **Two layers.** *Transcripts* are the complete record. *Memories* are a small index over them: one row per session, per turn (prompt, final response, files, commands), per commit, plus anything an agent records deliberately, such as patterns, decisions, fixes, and dead ends. Recall searches the index, `search_transcripts` does full-text search over everything, and `session_context` returns the complete original context, paged.
- **Frequent writes.** Claude Code syncs on every prompt, at the end of every turn, and every ~10 s during long turns. OpenCode syncs after every step and every response. Each sync copies only new data.
- **Sync on read.** Before any quack-back tool answers, it pulls in recently active sessions from all agents. A session running in another terminal is visible up to its latest written turn.
- **No single-writer problem.** Every session appends to its own file, so any number of agents can write at once. DuckDB is only the query engine: each query reads the files directly, so new data is searchable immediately with nothing to load or schedule.
- **Housekeeping.** At most once a day by default, raw files older than 30 days are compacted into monthly Parquet files, and data past retention is pruned. This runs in the background, triggered by Claude Code's session end or an MCP server start, so no cron job is needed.

## Install

```sh
# macOS / Linux
curl -fsSL https://raw.githubusercontent.com/gfuener/quack-back/main/install.sh | sh

# or from source (Go 1.26.1+ and a C compiler; DuckDB is linked via cgo)
go install github.com/gfuener/quack-back/cmd/quackback@latest
```

Then:

```sh
quackback init
```

`init` detects which agents you have, shows what it will change, and then:

| | Claude Code | OpenCode | Codex |
|---|---|---|---|
| MCP server | `claude mcp add --scope user` | `~/.config/opencode/opencode.json` | `~/.codex/config.toml` |
| Live capture | hooks in `~/.claude/settings.json` | plugin `~/.config/opencode/plugins/quackback.js` (1.x or 2.x format, kept in step with your OpenCode version) | on import / MCP start |
| Slash commands | `~/.claude/commands/` | `~/.config/opencode/commands/` | `~/.codex/prompts/` |
| Instructions | MCP server instructions | `~/.config/opencode/AGENTS.md` | `~/.codex/AGENTS.md` |
| History import | last 30 days | last 30 days | last 30 days |

Every config file is backed up before it is changed. To change one agent at a time, use `quackback setup <claude|opencode|codex>`, which prints the changes, and add `--write` to apply them.

**Updating:**

```sh
quackback update --check   # is there a newer release?
quackback update           # download it, verify the checksum, replace the binary
```

`update` only works on release builds installed with `install.sh`. Builds from source (`go install`) are left alone; rebuild them instead. Releases before v0.3.0 don't have `update`, so rerun the install command once to get it.

## Using it

**In your agent** (slash commands):

| Command | What it does |
|---|---|
| `/recall <topic>` | Finds related past work across all sessions, repos and agents, reads the relevant transcripts, and briefs you. |
| `/where-was-i` | Shows the latest sessions in this repo from any agent: what was done, what is in progress, and next steps. |
| `/pull-session [which]` | Brings the context of another session, including a live one in another terminal, into this one. |

**MCP tools** (agents call these on their own, too):

| Tool | Use |
|---|---|
| `recall(query, this_repo?, days?, kinds?)` | Search the memory index for sessions, turns, commits, patterns, decisions, fixes, and errors. |
| `search_transcripts(query, this_repo?, agent?, days?)` | Full-text search over every prompt, response, tool call, and output. |
| `sessions(this_repo?, agent?, hours?)` | List active and recent sessions across agents and terminals. The caller's own session is flagged "likely this session". |
| `session_context(ref, tail?, offset?, max_chars?)` | Read the full transcript of a session or one turn, paged. `tail` starts from the latest context. |
| `recent(this_repo?, kinds?)` | Show the latest memories. |
| `record(kind, summary, ...)` | Save a `pattern`, `decision`, `fix`, `dead_end`, `task`, `note`, or a `session` summary (for agents without automatic capture). |
| `mark_outcome(id, outcome)` | Mark a memory `worked`, `partial`, or `reverted`. Reverted memories rank lower. |
| `insights(this_repo?, days?)` | Summarize where you worked, recurring themes, hot files, recurring errors, and failing commands. |

**Claude Code automatic context:** on each prompt, strongly matching past work from *other* sessions is added as context. A match has to score above `min_score` *and* share at least two uncommon words with your prompt, so conversational prompts like "ok, push it" get nothing. On startup, Claude sees where you left off in the repo. Both can be turned off in config.

**CLI:**

```sh
quackback sessions                          # what's active / recent, all agents
quackback session 4f1c2a9e --tail           # read a session's latest context
quackback recall "stripe webhook retries"
quackback search "token bucket" --days 30
quackback insights --this-repo
quackback sql "SELECT agent, count(DISTINCT session_id) FROM transcripts GROUP BY 1"
quackback forget 4f1c2a9e                   # delete a session from quack-back, for good
pbpaste | quackback forget --stdin          # replace a leaked string everywhere with [forgotten]
```

## Data and retention

```
~/.quackback/
├── config.toml
├── transcripts/YYYY-MM-DD/<agent>-<session>.jsonl   # everything, redacted
├── events/YYYY-MM-DD/<session>.jsonl                # memory index
├── archive/{transcripts,events}-YYYY-MM.parquet     # compacted
├── state/                                           # per-session sync cursors
├── forgotten/                                       # sessions removed with `quackback forget`
├── embeddings/<model>/vectors.jsonl                 # semantic search vectors (if turned on)
└── models/                                          # the embedding model (if turned on)
```

Defaults: compaction after 30 days, transcripts kept **180 days**, and memories kept **365 days**. Everything is configurable in `config.toml`. Measured on real use, 198 MB of native Claude Code transcripts became **8.4 MB** in quack-back. Most of the native size is API request blobs and file snapshots, not conversation.

## Privacy

quack-back stores **full transcripts**, including your prompts, the agent's responses, commands, and tool output such as file contents the agent read. Know that before you turn it on.

- **Local only.** quack-back makes no network calls, with two exceptions that only happen when you choose them: `quackback update` fetches a release from GitHub, and turning on semantic search downloads its model from Hugging Face once. There are no background update checks, and your data is never sent anywhere: embeddings are computed on your machine. Files are `0600` in a `0700` directory.
- **Redacted before writing.** It removes API keys (AWS, GitHub, OpenAI/Anthropic, Slack, Google), bearer tokens, JWTs, private keys, URL credentials, and `*_TOKEN=` / `*_PASSWORD=`-style values. Add your own patterns with `redact_patterns`. Redaction is pattern-based, so it **will** miss secrets that match no pattern.
- **Capped.** Each tool call and its output is truncated to `max_tool_output_chars` (default 8,000).
- **Read-only sources.** quack-back opens OpenCode's database read-only and reads only its session tables (`session`, `message`, `part` on 1.x; `session_v2`, `session_message`, `session_part` on 2.x). It never queries the account, credential or `env_secret` tables in the same file.
- **Forgetting.** `quackback forget <session>` deletes a session's transcript, memories and sync state, and marks it so it is never captured again, even if it continues. `quackback forget --text S` (or `--stdin`, which keeps it out of shell history) replaces a string such as a leaked token with `[forgotten]` everywhere it is stored. Both show what will change and ask first; `--dry-run` only shows. They change **quack-back's copy only**: the agent's own transcript keeps it, and a leaked secret still needs rotating. To keep a string out of future captures, add it to `redact_patterns`.
- **Turning it down or off.** Set `capture.transcripts = false` to keep only the memory index, or `rm -rf ~/.quackback` to delete everything.

## Limitations

Honest notes on where it falls short today:

- **One machine.** There is no sync between computers. Putting `QUACKBACK_HOME` in a synced folder may work but is untested.
- **Capture depends on each agent's storage format.** These formats are undocumented and change. Claude Code and OpenCode readers are tested against current versions: OpenCode **1.x and 2.x** are both supported, including the 1.x → 2.x database migration (already-captured sessions continue without duplicates). **Codex support is experimental**: it follows the rollout file format but has seen little real data.
- **Capture timing differs.** Claude Code is captured live, OpenCode after each step and response (plugin), and Codex only when imported (on MCP server start, on daily upkeep, or with `quackback import codex`).
- **Agents decide when to use it.** MCP tools and slash commands are available, but an agent may not call `recall` unprompted. Claude Code's automatic context helps. Elsewhere, use the slash commands.
- **Search is lexical by default**, by keywords and error signatures. "Auth" won't match "login" unless both words appear. Optional semantic search (below) fixes that for `recall`, but it's new, it uses a young one-person library ([rembed](https://github.com/rostamlabs/rembed)), and automatic suggestions don't use it yet.
- **Old memories can mislead.** Results show their age and outcome, and the agent is told to verify them, but stale context is a real risk.
- **Sub-agent sessions are skipped** for now (Claude Code sidechains, OpenCode child sessions).
- **Scale.** Queries scan files directly. That is instant at personal scale (tested with ~8k transcript records at ~80 ms per hook) but will slow down with very large histories. A compacted DuckDB snapshot is the planned fix.

## Configuration

`~/.quackback/config.toml` is created on first run with comments. The main settings:

```toml
raw_days = 30               # compact raw JSONL into Parquet after this
archive_days = 365          # keep memories this long
transcript_days = 180       # keep transcripts this long
compact_every_hours = 24    # housekeeping frequency (never affects freshness)

[capture]
transcripts = true          # full transcripts; false = memory index only
max_tool_output_chars = 8000
commits = true              # every git commit an agent makes becomes a task memory
bash_errors = true          # failed commands, with normalized error signatures
sessions = true

[inject]                    # Claude Code automatic context
enabled = true
min_score = 2.1
session_start = true
```

### Semantic search (optional)

Keyword search can't find "the app-ads.txt problem" when you ask about "my ad network can't verify the file on my website". Semantic search can: it compares meaning, not words.

```toml
[search]
semantic = true
model = "BAAI/bge-small-en-v1.5"   # or sentence-transformers/all-MiniLM-L6-v2 (smaller, faster)
```

Then run `quackback embed` once. The model (~130 MB) is downloaded from Hugging Face into `~/.quackback/models` the first time; after that everything runs on your machine, in pure Go ([rembed](https://github.com/rostamlabs/rembed)), with nothing sent anywhere.

- `recall` (the MCP tool, `/recall` and the CLI) then combines keyword and semantic rankings: exact names and error messages still match by keyword, paraphrases match by meaning.
- New memories are embedded in the background by the MCP server, and by `quackback maintain`.
- Measured on a MacBook (Apple Silicon), 566 memories: first embedding 32 s, then about 55 ms per new memory; a CLI `recall` takes about 0.4 s (0.3 s is loading the model, which the MCP server does only once); vectors take about 2 MB.
- Automatic suggestions on prompts don't use it yet: they keep the stricter keyword rule until semantic matching is measured on real prompts.

## Roadmap

- [x] Optional semantic search, fully local
- [ ] Use semantic similarity for automatic suggestions (measured with the replay tool first)
- [ ] Compacted read-only DuckDB snapshot for large histories
- [ ] Sub-agent transcripts
- [ ] Codex `notify` hook for live capture
- [ ] Sync across machines
- [ ] Windows builds
- [ ] Suggest promoting recurring patterns into `CLAUDE.md` / `AGENTS.md`

## Contributing

Issues and PRs are welcome. See [CONTRIBUTING.md](CONTRIBUTING.md). Agent storage formats change often, so reports such as "OpenCode X.Y broke import" are especially useful.

## License

[MIT](LICENSE)
