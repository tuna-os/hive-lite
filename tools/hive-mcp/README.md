# Hive-lite contributor MCP (no relay)

Any agent assistant with MCP — Muse, Claude, or another client — can
work hive-lite tasks directly, with **no relay container, no tmux, no
second agent CLI**. This stdlib-only Python server holds one
contributor-protocol 1.4 websocket session per spoke (reef/school)
and exposes it as MCP tools. It wraps `hive_direct.py` (same
directory), the direct client verified live 2026-12-18.

## Tools

| Tool | What |
|---|---|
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
`hive_claim`. Lease: progress at least every 30 min (server
auto-progresses). One task at a time per spoke.

## Join (once per spoke)

Maintainer invites you (single-use, 24h, one login):

```sh
hive-lite contributors -config ~/.config/hive-lite/reef/hive.toml   invite <login> [tier]
hive-lite contributors -config ~/.config/hive-lite/school/hive.toml invite <login> [tier]
```

Register and save the token (shown once, keep secret, 0600):

```sh
mkdir -p ~/.config/hive-lite
curl -sS -X POST https://reef.tunaos.org/api/contribute/register \
  -H 'Content-Type: application/json' \
  -d '{"github_username":"<login>","invite":"<CODE>"}' \
  -o ~/.config/hive-lite/reef-registration.json
chmod 600 ~/.config/hive-lite/reef-registration.json
# school: https://school.tunaos.org/... -> school-registration.json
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
  "env": {"HIVE_AGENT_BACKEND": "claude"}}}}
```

Set `HIVE_AGENT_BACKEND` to your assistant (`muse`, `claude`, `kiro`,
`opencode`, `agy`, …); `HIVE_AGENT_MODEL` is optional. Token files
default to `~/.config/hive-lite/{reef,school}-registration.json`,
override with `HIVE_REEF_TOKEN_FILE` / `HIVE_SCHOOL_TOKEN_FILE`.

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
