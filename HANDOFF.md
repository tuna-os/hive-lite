> **Moved 2026-12-19:** hive-lite lives in **tuna-os/hive-lite** (`main`; crux vendored at `crux/`), worked on by hive-lite itself. Local clone: `~/dev/tuna-os/hive-lite-repo`. The old `tuna-os/hive` branch `feat/hive-lite` is frozen and holds the history up to ee6564309. Guarded paths (`governor.guarded_paths`) merge by review quorum (`quorum.go`); `guarded_paths_owner_only` go to James's queue.

# hive-lite handoff

State as of 2026-12-18 03:30 UTC. Read this file, then `lite/README.md`.

## What hive-lite is

hive-lite is a small AI co-maintainer, forked from hive. It works the tuna-os backlog and merges automatically.
- It has three roles: worker, reviewer and decider. The decider rules on the maintainer's behalf instead of parking items for a person.
- It keeps its state in SQLite, not in GitHub labels or comments.
- It uses crux off the shelf.
- Code: branch `feat/hive-lite` of `tuna-os/hive`, directory `lite/`. The working copy is `~/dev/tuna-os/hive-lite`.
- It stays a fork. No code goes upstream until it has proven itself. The design review is the upstream RFC hivecommons/hive#24964.

Rule from James: add only what an AI co-maintainer cannot do without. Don't slow development down or bulk up the app.

## Where it runs (karnataka, user units)

| Thing | Where |
|---|---|
| Spokes | `hive-lite@school` (21 repos, tuna-desktop included) and `hive-lite@reef` (23 repos; 8 added 2026-12-18 at James's request; tuna-os/media-writer removed 2026-12-19: it is escape-hatch's old name, which school owns), systemd --user units |
| Binary | `~/.local/bin/hive-lite` |
| Config | `~/.config/hive-lite/{school,reef}/hive.toml` |
| Secrets | `~/.config/hive-lite/{school,reef}/env`, mode 0600. Never print them. |
| Data | `~/.local/share/hive-lite/{school,reef}/hive.db` (SQLite), plus `mirrors/`, `work/`, `runs/` |
| Logs | `~/.local/state/hive-lite/{school,reef}.log` |
| Status page | school `127.0.0.1:3107`, reef `127.0.0.1:3109`. Or run `hive-lite status -config <hive.toml>`. |
| Proxy | school `:3108`, reef `:3110`. It holds model keys; each sandboxed run gets only a per-run token. |
| Runner image | `ghcr.io/tuna-os/hive-lite-runner@sha256:2d027d07a85b9172dd152924355ed2c3626656c4e4a4615ebcad2776d96502c8`, built from `deploy/Containerfile.runner` by the `Publish images` workflow. Roll back to `localhost/hive-lite-runner:fedora-prev` if needed. To move to a newer digest, see `deploy/IMAGES.md`. |
| Feeder | `~/.local/share/hive-lite/feed.py`, run by `hive-lite-feed.timer` every 15 min (:08, :23, :38, :53). It keeps 16 items active per spoke; issues triage left for a decision (`stage/045-needs-decision`) get a reserved share (a third of free slots, at most 8 per run) and go to the decider first (James, 2026-12-18). Its local skip list is `~/.local/share/hive-lite/feed-skip.txt`. |
| Cleaner | `~/.local/share/hive-lite/clean.sh`, run by `hive-lite-clean.timer` every 15 min. It keeps the build cache at 15 GB or less. Log: `clean.log`. |
| Comparison log | `~/.local/share/hive-lite/hive-vs-hive-lite.md`, a watch log and gap list |
| James's queue | escalations are assigned to `hanthor`, @-mention him, and go on the org board "Needs you (hive-lite)" (school's config names it; reef's gets the title once the board exists). Frozen until he comments or removes the label. Don't reset queue items by removing the label unless the cause is fixed: that is his signal. |
| Contributors (clankers) | LIVE since 2026-12-18 22:42 at James's request: `[contribute]` on both spokes, listening on karnataka's tailnet IP (school :3111, reef :3112). Spindle Caddy routes `school.tunaos.org` / `reef.tunaos.org` `/api/contribute/*` there (backup `/srv/spindle/Caddyfile.bak-hive-lite-contribute-*`); everything else on those sites still goes to the full hive (off). The full hive's profiles were imported from `/var/srv/hives/{school,reef}/data/contributors` (11 profiles, tiers and token hashes kept): `hive-lite contributors -config <hive.toml> list`. Registration needs the login's GitHub token. To undo: remove the two Caddy lines and reload. |
| James's own relays | the five local contributor containers (claude, agy, kiro, muse, opencode) stay off until `hive-contributors-on.timer` starts them on Wed 2026-12-23 14:00 UTC (James, 2026-12-18), after the agy and muse quotas reset. |
| Workflow edits | `governor.allow_workflows = true` lets agents change `.github/workflows/` behind a deterministic gate and a decider-agent security review (README "Workflow edits and their safety check"). Off unless set. |
| Workflow edits | ON since 2026-12-19 00:52 (`governor.allow_workflows = true`, James): agents may edit `.github/workflows/`; each such PR passes the deterministic workflow gate (workflows.go) and a second, security-focused review by a decider agent, on the exact head, before merge. |
| Sessions | capped at 2 CPUs each (`sandbox.cpus = 2`, tuna-os/hive#378); orphaned `crux-step-*` sandboxes are reaped by each spoke every 10 min. |
| Plumber | runs inside `hive-lite@reef` every hour (`[plumber] repo = "tuna-os/hive-lite"`). It files root-cause issues in tuna-os/hive-lite (fingerprinted, labelled actionable); the pipeline fixes them. Its log lines start with `plumber:`. |
| Deployer | `~/.local/share/hive-lite/hive-lite-deploy.sh` (from `deploy/`), run by `hive-lite-deploy.timer` every 10 min. It builds tuna-os/hive-lite `main` from its own clone in `~/.local/share/hive-lite/deploy/src-hive-lite`, restarts both spokes, and rolls back if one doesn't stay up. The deployed commit is in `deploy/deployed`. |
| Outside measure | `lite/scripts/speed.py --since … --until …`: hive-lite vs the full hive, from GitHub only |

**Build and deploy:** a push to `feat/hive-lite` deploys itself within 10 minutes (the deployer above). Run the suite before pushing. To deploy at once:

```sh
cd lite
GOTMPDIR=~/.cache/gotmp GOWORK=off go test -race -timeout 25m ./...
GOTMPDIR=~/.cache/gotmp GOWORK=off go build -o ~/.local/bin/hive-lite.new . && mv ~/.local/bin/hive-lite.new ~/.local/bin/hive-lite
systemctl --user restart hive-lite@school hive-lite@reef   # a restart costs no tries
```

Keep Go's temp files out of /tmp, which is near its quota; the `GOTMPDIR` above does that. Commits are signed (`git commit -s`), have emoji titles, and end with the Co-Authored-By and Claude-Session trailers.

## Inference sources

hive-lite tries a role's agents least recently used first. An agent that hits a usage limit rests until the reset time its CLI reports ("resets in 3h", an epoch, or "resets at <RFC 3339 time>"; a monthly quota rests to the 1st, at most 8 days), or 30 minutes if it doesn't report one. Fallback agents run only when no other agent can.

| Agent | Source | How it runs | State |
|---|---|---|---|
| `claude`, `opus` | Claude account A (OAuth) | proxied | working; account at 96% of its usage |
| `claude-b`, `opus-b` | Claude account B | proxied | works since 2026-12-18 10:10Z (token in both env files) |
| `agy`, `agy-opus` | Antigravity (agy), Claude/GPT quota | its login is copied into the run's home (`home_files`) | quota out until Dec 21 17:56 UTC |
| `agy-gemini` | Antigravity, Gemini 4 Hydrogen | same | quota out until Dec 19 03:11 UTC |
| `kiro-sonnet`, `kiro-ergo`, `kiro-opus` | Kiro (`pi` + `pi-kiro-api`, patched to read `KIRO_BASE_URL`) | proxied (`KIRO_API_KEY`) | **monthly quota exhausted** (`MONTHLY_REQUEST_COUNT`, 2026-12-18 ~15:30Z); rests until the 1st |
| `muse-spark`, `muse-ember` (fallback) | Meta muse-code (`MUSE_META_API_KEY`) | proxied, via `-c endpoint_transport=…` | subscription quota out until Dec 21 00:00 UTC |
| `opencode` (fallback) | opencode free Zen models | no key | free limit hit at times (no reset time given) |

The resting state is kept in SQLite (`cooling` table), so it survives a restart. As of 2026-12-18 16:30Z only the two Claude accounts have quota; expect fewer runs until Dec 19-21.

## Intake (top of the funnel, since 2026-12-18)

hive-lite now finds its own work. The details are in README "Intake". Both
spokes have the following in `hive.toml` (backups `*.pre-intake`):

```toml
[intake]
triage = true
scan_hours = 24
```

- **Backlog** (2026-12-20, James: "intake all issues and identify if they are good or bad, dropping bad ones"): staged issues with no hive-lite verdict are judged once, `backlog_per_tick = 2`, `focus_repos = ["tuna-os/tuna-desktop", "tuna-os/tunaos"]` first. Bad ones close with category (a)-(e) (`hive-lite status` counts them per repo). Spot-check backlog closes in the spoke logs (`triage (backlog)`).
- **Triage** takes issues with no stage label, stale `stage/040-covered-by-pr` issues and answered `stage/045-needs-decision` issues. Each gets a verdict: ACTIONABLE (with a "Done when"), NEEDS_DECISION (asked once), CLOSE (evidence checked) or SKIP. Verdicts are in SQLite (`triage` table).
- **Scan** runs on a repo with fewer than 5 actionable issues, once a day, and files up to 3 findings as `stage/010-actionable`. Each finding is filed once, tracked in the `findings` table.
- `hive-lite status` shows the 24-hour counts.
- Babysit: spot-check ACTIONABLE and CLOSE verdicts and scan findings. A wrong verdict is fixed by relabelling and commenting; fix its cause in the prompt or code.

## Contributors (opt-in, built 2026-12-18; not yet turned on)

The `contribute` module serves the full hive's contributor relays; README "Contributors (opt-in)"
has the details. James's decisions are in the operator's memory (hive-lite-contribute). To turn it on:
1. On each spoke, set `[contribute] enabled = true`, a `listen` address on karnataka's tailnet IP
   (school `:3111`, reef `:3112`) and a `hive_name`.
2. Import that spoke's full-hive profiles, once: `hive-lite contributors import
   /srv/hives/<spoke>/data/contributors` (copied over from the Spindle VPS).
3. On Spindle, route `school.tunaos.org/contribute`, `/api/contribute/*` (WebSocket upgrade
   included) to karnataka `:3111`, and reef's to `:3112`.

## Safety controls

- **Merge gate:** a merge needs the base branch's required checks green and an APPROVE on the head SHA. The merge is pinned to that SHA and goes through GitHub's native merge queue. While GitHub reports a PR in the queue, no fix round starts on it; a push the queue refuses costs no try.
- **Pause:** `hive-lite pause merge|close|all [why]` and `hive-lite resume …`. The pause is stored in SQLite, so a restart doesn't lift it. While closes are paused, a CLOSE_ISSUE ruling is posted as a proposal and the item goes to a person.
- **Decider evidence:**
  - Every ruling cites evidence that hive-lite checks. The kinds are file, commit, pr, issue, check and comment.
  - A claim that a maintainer wrote a comment needs an author with write access.
  - Any claim that cites an agent-signed comment must say an agent wrote it. Agent signatures: the full hive's `-- hive: backend=` footer, `🐝 **Hive Agent**`, `<!-- hive-decider -->`, `<!-- hive:…`, and hive-lite's own marker. The full hive's agents post as hanthor, so this is the only way to tell them apart from James.
  - A close for a merged fix must show the fix reached the deployed system when the issue is about one.
- **Partial PRs don't close issues:** a PR says `Closes #N` only when the worker did the whole issue. If the worker sets `partial`, or its summary says the issue stays open ("Refs #N", "stays open", "partial", "slice 1 of", "still to come"), the PR says `Refs #N` and closing keywords for that issue are rewritten (507dba5a3).
- **Denied paths:** `deny_paths` defaults to `.github/workflows/`. The check uses `--no-renames`, so a move out of a denied path counts as a change to it.
- **Tests first:** the worker writes a failing test before the fix (red, then green). The reviewer proves red-green with `git apply -R` and runs static analysis.
- **Backpressure:** each repo admits at most `max_open_prs` + 2 queued items. A PR parked on CI is rechecked every 10 minutes and goes back into the pipeline once green.

## Standing limits

- **Full auto mode (James, 2026-12-18):** merges and closes stay unpaused. "I don't care about mistakes, we can catch them quickly." Catch mistakes afterwards with the closed-issue audit (below) and fix their cause in code. Don't recommend pausing. `hive-lite pause` is for emergencies only.
- The full hive stays **off** until the experiment ends. Do not restart it, the decider, `hive-roster-sync` or `hive-fallback`.
- tuna-desktop is back on hive-lite (school) since 2026-12-18 03:35 UTC, at James's request. Its old items, frozen while it was held, resume from where they stopped. Older babysit prompts that say to keep it off are out of date.
- tunaOS's `max_open_prs` stays at 3 (set in school's `max_open_prs_repo`; every other repo has 5 since 2026-12-18).
- Never touch `ublue-os/*`.
- Never print secrets.
- Public posts (the RFC, upstream) need James's approval of the exact text. Pushes to `feat/hive-lite` and comments on our tracking issues need no approval.
- Disk cleanup follows the disk-cleanup skill. Never delete under `~/dev` without approval, never touch `/tmp/claude-1000`, never touch anything changed in the last 48 h. The kubelet taints the node below about 73 GB free on /var.

## Tracking

- tuna-os/hive#366: development checklist, including the RFC round-2 triage.
- tuna-os/hive#367: rulings audit (evidence).
- tuna-os/hive#368: results, updated every 3 h. The format promised on the RFC: proposed, verified, executed, audited and wrong writes by action type; every figure with a window and a unit; "not audited" kept apart from "correct".
  - Last update: 03:30 UTC. Over 24 h: 37 closes, of which 15 audited and 4 wrong; 18 merges, 1 audited; 64 PRs merged.
- RFC hivecommons/hive#24964:
  - Reviews from Danathar and clubanderson have been answered, most recently at 03:2x Dec 18.
  - Watch it for new guidance. Draft any reply for James and post it only after he approves it.

## Closed-issue audit

The first audit ran on 2026-12-18 and covered all 72 issues hive-lite closed from Dec 16 to 18 (40 by decider ruling, 32 by a merged `Closes` PR). Summary on tuna-os/hive#367 (issuecomment-7829356247).
- **Results:** 45 complete; 10 wrongly closed, plus 3 already reopened; 9 with leftover work; 8 whose outcome was never verified.
- **Causes:**
  - "Closes #N" on partial PRs (6 cases), fixed in 507dba5a3.
  - Closes before a deploy, CI run or device check confirmed the outcome. The deploy-evidence rule (2e506e4d2) covers this going forward.
- **Reopened, each with a done/left comment:** bst-ci#152, gtk-office-suite#1407, #1534 and #2537, remora#222, tunaOS#5089, .github#423, iso-builder#657, tuna-desktop#1699, spindle#796.
- **Kept out of the feeder** (`~/.local/share/hive-lite/feed-skip.txt`), because they need a person: spindle#796, .github#423, tuna-desktop#1699, gtk-office-suite#1534, tunaOS#5089, and tuna-mail#14 (a tracker).
- **Follow-ups filed:**
  - With `stage/010-actionable`: tunaOS#5840, gtk-office-suite#3099, spindle#1188, tunaos-packages#1308.
  - For a person: tunaOS#5841, tunaOS#5842, spindle#1189, tunaos-packages#1307, compass#556, brussels#425, iso-builder#763.
- **Hand-off note posted:** tromso#529 (from #532).
- **How to repeat it:**
  1. List the merged `hive-lite/*` PRs that closed an issue (`closingIssuesReferences`), plus the decider's CLOSE_ISSUE rulings in the logs.
  2. Compare each issue's ask and "Done when" with what landed.
  3. Reopen any issue closed too early, with a done/left comment, and file a follow-up for each leftover.

## Adjacent work and plans (from Muse/James, 2026-12-19)

**libghostty-vt pilot lane (do not clobber).** A terminal-session pilot runs isolated on karnataka as `pilot-supervisor` (127.0.0.1:8791, `~/pilot-homes/libghostty`). Its numbers: 0.076–0.16 MB per session, capture identical to tmux, paste gating and session reaping fixed, crux#207 docs. The implementation goes upstream after the pilot. hive-lite must not touch it:
- it starts no podman containers;
- hive-lite's reaper only removes `crux-step-*` containers;
- never edit `~/pilot-homes`, and never stop or restart that process.

If the pilot proves out, hive-lite's sessions could move to it later. That would be a planned change, never done mid-pilot.

**Kubernetes migration (tuna-os/hive#378):**
- Done:
  - hanthor/dotfiles#521 is merged: namespace, quotas, LimitRange, PriorityClasses and a Deployment template at `replicas: 0`. It runs nothing.
  - hanthor/dotfiles#522 is merged: `set-sandbox-cpus.py`. Its `--check` passes, because the live configs already set `sandbox.cpus = 2` (applied 2026-12-19 00:52). It edits only that key, so it cannot clobber the rest of the configs.
  - The CPU cause: per-session CPU was unlimited, and orphaned sandboxes held about 27 cores. The cap and the reaper fix it.
- Blocked on James:
  - placement: school on bihar or karnataka;
  - the namespace quota numbers;
  - who runs the cutover (stop the unit, copy state, start in k8s, roll back by restarting the unit).
- Not started until then. hive-lite's own workers are kept off #378 (feed-skip).

## Live state, 2026-12-19 06:25 UTC (read first)

- **The running binary is hand-built:** `main` (450cfbc) plus #30 (the answer-loop fix), #32 (carry on left PRs) and #33 (maintainer issues), at revision 09846d4. GitHub's hosted CI for tuna-os stalled from about 04:50, so those PRs can't pass their required check. Background jobs merge #30, #27, #28, then #32 and #33, as each turns green.
  - Until all of them are on `main`, the next deploy of `main` drops whichever is missing. After any deploy, check `go tool nm ~/.local/bin/hive-lite | grep -E 'RestartStage|carryOnLeft|maintainerFiled'`. If something is missing, rebuild from `main` plus the missing commits.
- **The answer loop (#30):** a released item kept re-finding the same maintainer comment, so 15 items looped for about 35 minutes and posted 357 @-mentions (deleted). Three unsound closes were reopened (tuna/hive#367).
- **Carry-on (#32, stale.go):** an open PR not on a `hive-lite/` branch, untouched for 48 h and naming its issue, is moved to `hive-lite/<issue>` with its author credited, and the original is closed. At most 3 per repo at a time. 77 were taken over in its first 10 minutes.
- **After #27 and #28 deploy:** set `[roles] in_order = ["worker","reviewer"]`, with worker and reviewer lists starting claude-b, agy-gemini, muse-spark, muse-ember (James's fallback order), and set `[contribute] public_url` on both spokes.
- **Muse MCP clients** need `HIVE_SPOKES` once #28 is in.
- **Archiving repos:** James asked for abandoned repos to be archived. A candidate list is waiting on his OK; nothing has been archived.

## Deploys and CI (2026-12-19 13:35)

- **Deploys are automatic again.** `hive-lite-deploy.timer` builds `main` and restarts school. `hive-lite-deploy-reef.timer` (`~/.local/share/hive-lite/deploy-reef.sh`) builds the reef image from the deployed binary, imports it, rolls `deploy/hive-lite-reef` and rolls back if the rollout fails. A change reaches both spokes within about 10 minutes of merging.
- **CI is GitHub Actions again (hybrid CI, James 2026-12-21).** `.github/workflows/ci.yml` runs gofmt, vet, the race suite and the hive-mcp tests on `pull_request` and pushes to `main`; `main` requires its job `hive-lite-test` (GitHub Actions). The PaC pipeline `.tekton/pull-request.yaml` (2026-12-19 to 2026-12-21) was removed: on the contended cluster the suite queued and hit its 25-minute timeout. `OWNERS` lists the hive-lite bots so PaC runs their PRs without `/ok-to-test`. Re-run a check with a `/retest` comment.
- **Roles applied 2026-12-19 12:25:** `[roles] in_order = ["worker", "reviewer"]`, worker and reviewer lists starting claude-b, agy-gemini, muse-spark, muse-ember (James: "Claude b should fallback to Gemini then muse"), and `[contribute] public_url` on both spokes. reef's config lives in the Secret `hive-lite-reef-files`; keep `~/.config/hive-lite/reef/hive.toml` in step for `cutover-reef.sh to-host`.
- **Cluster:** bihar joined karnataka's k3s as an agent node (hanthor/dotfiles `home-k3s/bihar/README.md`). It is tainted `tuna-os/slow-link`; Tekton pods tolerate it and prefer it. All nodes pull images through the zot cache on bihar. hive-lite's session Jobs stay on karnataka (`[sandbox.kube] node`).

## reef runs in Kubernetes (since 2026-12-19 07:15 UTC, tuna-os/hive#378)

- **Where:** reef runs on karnataka as Deployment `hive-lite/hive-lite-reef`. Its sessions run as crux kubejob Jobs (`engine = "kube"`, PR #40) inside the namespace quota.
  - school is still the systemd unit on the host.
  - Manifests and `cutover-reef.sh` (to-k8s / to-host) live in hanthor/dotfiles `home-k3s/hive-lite` (PR #525).
- **Logs:** the pod writes `/var/lib/hive-lite/logs/reef.log`, and `~/.local/state/hive-lite/reef.log` is a symlink to it, so the babysit routine is unchanged.
- **Status:** still `127.0.0.1:3109` (host network).
- **Secrets:** `hive-lite-reef-env` and `hive-lite-reef-files` are created out of band. `hive-lite-sync-reef.timer` re-syncs the agy token every 15 minutes.
- **Deploys:** the image is built locally and imported with `podman save | sudo k3s ctr images import -`, as `localhost/hive-lite:<rev>`.
  - The auto-deployer covers school only, through a `HIVE_LITE_SPOKES=school` drop-in.
  - To update reef: build the image, import it, then `kubectl -n hive-lite set image deployment/hive-lite-reef hive-lite=<tag>`. Also update the image in the files Secret's `hive.toml` (`sandbox.image`), which the sessions use.
- **Never** set replicas in `reef.yaml`. Re-applying the manifest with `replicas: 0` once scaled the live spoke away for 12 minutes.
- **Rollback:** `cutover-reef.sh to-host`.

## Waiting on James

Done 2026-12-18: Claude account B is live; James approved and we posted the RFC reply to Danathar (hivecommons/hive#24964, comment 7854239715); bst-ci's required check is `Test` instead of the retired `actionlint` (James's approval). Most new questions now reach him through his queue board (orgs/tuna-os/projects/2).

1. **Practice issues:** James (2026-12-18): file fuzzing, mutation-testing and static-analysis issues only where they fit the project. The intake scanner does it (one practice per scan, fingerprinted).
2. **tunaOS PR #5805:** its required "Unit Tests" check never runs, so it can't pass the gate.

## Open bugs

**muse (fixed 2026-12-18, 9f2ca8124).** muse fetches its catalog at the host root, `/muse-code/models`, and posts work under its base URL, `/p/meta/responses`. b6abb5cab routed root paths to the run's provider, but forwarded them under the upstream path, to `api.meta.ai/v1/muse-code/models`, which is 404. Meta serves the catalog at `api.meta.ai/muse-code/models`. A root path now goes to the upstream host's root (`TestProxyRootPathSkipsUpstreamPath`). The first muse run after the fix posted to `/responses`.

**Restart during jobs:** the store closes before running jobs end, so a cancelled worker tries its other agents, each failing with "sql: database is closed". Nothing is saved, so no try is lost and the item is redispatched. Harmless, so not fixed.

## Babysit routine (hourly while James wants it)

1. Health: both spokes active; logs since the last run, filtered on date and time; `df -h /var`; node taints.
2. Stuck work: long stage times, PRs green but not merged, repeated LastError, wrong escalations. Reset an item by removing `hive-lite/needs-human` on GitHub, which is the retry signal.
3. Rulings audit (and intake: spot-check triage verdicts and scan findings, as in the Intake section): read every ruling and its cited comments. Check authors and agent signatures, and whether a close was premature. Also audit the issues closed since the last run (see Closed-issue audit), and reopen and follow up as needed.
4. The RFC (above).
5. Fixes: each with a regression test that fails on the old code, then the suite with `-race`, a signed commit, push and deploy.
6. Records: the comparison log, and #368 every 3 h.
