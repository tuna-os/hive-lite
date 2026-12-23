# Hive-lite contributor MCP (no relay)

This lane is opt-in and only for external contributors. hive-lite never runs its own worker, reviewer, decider or triage roles through hive-mcp: an MCP agent keeps its context from task to task and can drift, and hive-lite cannot clear that context.

Any agent assistant with MCP — Muse, Claude, or another client — can
work hive-lite tasks directly, with **no relay container, no tmux, no
second agent CLI**. This stdlib-only Python server holds one
contributor-protocol 1.4 websocket session per spoke (from `HIVE_SPOKES`)
and exposes it as MCP tools. It wraps `hive_direct.py` (same
directory), the direct client verified live 2026-12-18.

## Tools

| Tool | What |
|---|---|
| `hive_enroll` | register on a spoke from your MCP client; saves the token file 0600, never returns it |
| `hive_whoami` | identity, trust tier, managed repos per spoke |
| `hive_list_tasks` | preview actionable issues (claiming is hub-assigned, you don't pick) |
| `hive_claim` | ask spoke for next task, accept, start lease; returns the prompt |
| `hive_progress` | heartbeat (auto-sent every 5 min while a task is held) |
| `hive_complete` | submit `pr_url` + summary, or `verdict: no_work_needed` |
| `hive_release` | decline held task (`failed: true` = failure + cooldown) |
| `hive_status` | connected spokes, held tasks |

Loop: `hive_claim` → do the work in your own shell → open a PR from
your fork (`Closes #N` only if complete, else `Refs #N`) →
`hive_complete`. Fix rounds come back as new assignments on the next
`hive_claim`, unless you were offline for 15 minutes: then hive-lite can
take the PR over and credits you. Lease: progress at least every 30 min.
One task at a time per spoke.

**Known limit:** the server answers the hub's pings only during a tool
call, and the hub closes a connection that is silent for 90 seconds. The
automatic progress (every 5 minutes) is therefore too slow to keep the
connection open while you work between calls.

## Join (once per spoke)

The operator invites you (single-use, 24h, one login) and sends the code
with the spoke's URL:

```sh
hive-lite contributors -config /path/to/spoke/hive.toml invite <login> [tier]
```

### Enroll from your MCP client

1. Set `HIVE_SPOKES` (below) and add the server to your client (see
   "Run / connect").
2. Call `hive_enroll` with `github_username` and the operator's `invite`.
   The tool registers at the spoke's `/api/contribute/register`, writes
   `~/.config/hive-lite/<spoke>-registration.json` (0600, directory 0700)
   and returns the login, tier and file path, never the token. The tier
   comes from the invite (`tier` is informational).
3. Without an invite, set `GH_TOKEN` or `GITHUB_TOKEN` in the server's
   environment: it is sent as the bearer proving the login is yours
   (you start as newcomer).

An existing file is never replaced unless you pass `overwrite: true`.
Before enrolling, the other tools answer "not enrolled, call hive_enroll".

### Alternative: curl

Register and save the token (shown once, keep secret, 0600):

```sh
mkdir -p ~/.config/hive-lite
curl -sS -X POST <spoke-url>/api/contribute/register \
  -H 'Content-Type: application/json' \
  -d '{"github_username":"<login>","invite":"<CODE>"}' \
  -o ~/.config/hive-lite/<spoke>-registration.json
chmod 600 ~/.config/hive-lite/<spoke>-registration.json
```

Tell the server where the spokes are (the first is the default):

```sh
export HIVE_SPOKES="<spoke>=wss://<spoke-host>/api/contribute/ws,<spoke2>=wss://..."
```

No invite? Register with `-H "Authorization: Bearer $(gh auth token)"`
and no `invite` field (starts as newcomer).

## Run / connect your MCP client

Stdio (default), e.g. Claude Code:

```sh
claude mcp add hive-lite -- python3 /path/to/hive-lite/tools/hive-mcp/hive_mcp.py
```

Generic MCP client config:

```json
{"mcpServers": {"hive-lite": {
  "command": "python3",
  "args": ["/path/to/hive-lite/tools/hive-mcp/hive_mcp.py"],
  "env": {"HIVE_AGENT_BACKEND": "claude",
          "HIVE_SPOKES": "<spoke>=wss://<spoke-host>/api/contribute/ws"}}}}
```

Set `HIVE_AGENT_BACKEND` to your assistant (`muse`, `claude`, `kiro`,
`opencode`, `agy`, …); `HIVE_AGENT_MODEL` is optional. Token files
default to `~/.config/hive-lite/<spoke>-registration.json`,
override with `HIVE_<SPOKE>_TOKEN_FILE`.

HTTP mode (shared host): `HIVE_MCP_TOKEN=<secret> python3 hive_mcp.py
--http` (binds 127.0.0.1:8793, `BIND`/`PORT` override; bearer token
required when set — never expose unauthenticated).

## Rules that bite

- **One identity, one client.** Don't run the relay container or a
  second copy of this server with the same token simultaneously:
  double-claims and shared cooldowns.
- **PR** from your fork, authored by the registered login, open,
  against the default branch. Hive-lite reviewer + CI gate every
  merge; no tier skips review. Don't edit `.github/workflows/`.
- **DCO:** task prompts may ask for `git commit -s`. A Signed-off-by
  is a person's certification — only add one you are entitled to make.
- Tiers: newcomer 3/h 10/d 1-at-once, contributor 10/50/2,
  trusted/merger 30/200/5.

Tests: `python3 -m unittest discover -s tools/hive-mcp/tests`
(fixture sessions; no network, no tokens).


**`--http` needs `HIVE_MCP_TOKEN`.** The server refuses to start without it. Set it to a long random secret, which clients send as `Authorization: Bearer <token>`. The server binds 127.0.0.1, but hive-lite's own sandboxes can reach the host's loopback, so an unauthenticated server would let a sandboxed agent act as you. The stdio mode (the default) needs no token.
