# hive-lite

A small, deterministic AI software factory: the Hive pattern ("code decides,
agents work") as one Go binary. It follows the *Hive-Lite: Bare-Minimum
Implementation Specification*; where it deviates, the reason is below.

## How it works

Code moves every item through fixed stages, and agents do the work inside each stage. When an
item stalls, it gets a ruling, never a silent wait. Square boxes are hive-lite's deterministic
code; rounded boxes are LLM agents, each run in a sandbox with no forge access.

```mermaid
flowchart TD
    subgraph intake [Intake: the top of the funnel]
        SCAN(["scanner agent<br/>finds work in a repo"]) --> NEW[new issue]
        TRIAGE(["triager agent"]) -->|ACTIONABLE| LBL[label intake.actionable_label]
        NEW --> TRIAGE
    end
    LBL --> A["010 actionable<br/>admission: per-repo PR and queue caps"]
    A --> C[020 claimed]
    C --> W(["worker agent<br/>edits a fresh worktree"])
    W -->|daemon commits, pushes, opens the PR| P["030 PR open<br/>forge CI runs"]
    P -->|CI red, conflict or REQUEST_CHANGES| F[040 fixing]
    F --> W
    P -->|CI green| R(["reviewer agent<br/>independent: not the author's agent"])
    R -->|REQUEST_CHANGES| F
    R -->|APPROVE on the head sha| M["050 merge-ready<br/>merge gate: green CI + approval, sha-pinned"]
    M --> D[060 merged]
    D -->|"partial PR: Refs, next part"| A
    D -->|"PR closes the issue"| X[070 closed]

    W -. made no change / tries used .-> DEC
    F -. rounds did not converge .-> DEC
    P -. stall sweep: over 6 h in a PR stage .-> DEC
    DEC(["decider agent<br/>rules on the maintainer's behalf<br/>evidence checked by code"])
    DEC -->|DIRECT: binding direction| A
    DEC -->|MERGE| M
    DEC -->|CLOSE_ISSUE| X
    DEC -->|RUN: a CI run nobody else can start| RUN["RUN<br/>dispatch with publish=false,<br/>or wait for the next run"]
    RUN -->|conclusion, jobs, log tails, artifacts| DEC
    DEC -->|WAIT_UNTIL: a date at most 30 days ahead| WAIT["046 waiting<br/>off the board, no ruling used,<br/>no stall sweep"]
    WAIT -->|the date arrives, with the note| DEC
    DEC -->|ESCALATE, or rulings used up| H["045 needs you<br/>assigned, @-mentioned, on the board;<br/>frozen: no agent touches it"]
    H -->|your comment: the decider rules on it| DEC
    H -->|you remove the label: try again| A
```

Agents per role, as configured on karnataka. Each role tries the least recently used agent first
and skips any that is resting: a usage limit rests an agent until the reset time its CLI reports.

| Role | Agents | Sees | Answers |
|---|---|---|---|
| worker | claude, claude-b, agy, kiro-sonnet, kiro-ergo, muse-spark, agy-gemini; fallback muse-ember, opencode | issue, discussion, ruling, CI logs or review | a summary; the daemon commits |
| reviewer | the same, never the PR's author | diff, issue, checks that have not passed | APPROVE or REQUEST_CHANGES, with what it `needs` when no push can supply it (a re-run, a proof, PR metadata) |
| decider | opus, opus-b, agy-opus, kiro-opus | issue, discussion, PR, checks, why it is stuck | DIRECT, MERGE, CLOSE_ISSUE, RUN, WAIT_UNTIL or ESCALATE, with evidence |
| triager / scanner | the decider's / the reviewer's agents | an issue, or a repo | a verdict, or findings |
| security | the reviewer's agents; off by default | a repo read-only, whole or what changed | findings with a CVSS vector; code decides where each is filed |
| plumber | the workers, then a reviewer | the last 6 h of clogs | a fix to hive-lite itself |

The plumber keeps the pipeline itself healthy: it finds the *cause* of a clog in hive-lite's own
code and files it, and the pipeline fixes it like any other issue, so the next item does not hit it.

```mermaid
flowchart LR
    LOGS[spoke logs and databases] --> DIG["digest: recurring clogs,<br/>stuck and parked items"]
    DIG --> PL(["plumber agent<br/>reads hive-lite's source,<br/>diagnoses the root cause"])
    PL --> ISS["issue in tuna-os/hive-lite:<br/>symptom, evidence, cause,<br/>done-when test (fingerprinted)"]
    ISS --> W(["worker agent<br/>fix + regression test"])
    W --> CI["CI: vet, gofmt,<br/>race suite"]
    CI --> RV(["independent reviewer"])
    RV -->|REQUEST_CHANGES| W
    RV -->|APPROVE| G{"guarded path?"}
    G -->|owner-only| PERSON[the maintainer's queue]
    G -->|yes| Q(["review quorum: 2 model families<br/>+ decider MERGE"])
    Q --> MERGE
    G -->|no| MERGE[merge to main]
    MERGE --> DEP["deployer timer: build, restart,<br/>roll back if a spoke fails"]
    DEP --> LOGS
```

The stages as text:

```
issue labelled [labels] actionable or [intake] actionable_label
  → governor claims it (SQLite)                          010 → 020
  → worker runs in a sandbox, daemon pushes + opens PR   → 030
  → forge CI runs
  → independent reviewer runs on the head  (verdict in SQLite)
  → CI red / REQUEST_CHANGES → worker fix round          → 040 (stuck → decider → 045 needs-human)
  → REQUEST_CHANGES that only `needs` a re-run         → one re-run per head (once its workflow run is over), then a new review; a proof, PR metadata (its author first, on a contributor's PR) or a dispatched run → decider; an edited PR text, or the park label taken off → a new review
  → CI green + APPROVE + not draft + no hold             → 050
  → merge gate: one merge per repo per tick              → 060
```

## Modules

| Spec module | File | Notes |
|---|---|---|
| Forge adapter | `forge.go`, `github.go` | GitHub REST, App or PAT auth, ETag-cached polls (a 304 is free against the rate limit) |
| Governor loop | `governor.go` | ticker + webhook kick; stage derivation, idle/busy/drain backpressure, daily budget, exponential backoff, leases |
| Merge gate | `governor.go` (`mergeGate`) | serialized, ≤1 merge per repo per tick, checks mode, CI, verdict on the exact head sha, draft, hold |
| State store | `store.go` | SQLite WAL: the spec's `beads` / `runs` / `audit_log`, plus internal tracking columns |
| Sandbox launcher | `sandbox.go` | **Crux off the shelf**: `crux/agentstep` runs each step over Podman by default or optional Kubernetes Jobs ([RBAC and Job template](docs/kubernetes-sessions.md)) |
| Tuner | `tune.go` | off by default: finds how many agents at once finish the most work, and cuts the number when the host is under pressure |
| Footprint | `footprint.go` | samples each run's memory and CPU inside its sandbox, reports them by day and agent |
| Policy proxy | `proxy.go` | model traffic only: per-run token → real key, method/path allowlist, `audit_log`, idle-watchdog signal |
| Review-only run | `commit_review.go` | independent security review of a fixed commit ([below](#review-only-runs-an-independent-security-review)) |
| Advisory triage | `advisory.go` | off by default: triages undisclosed security advisories, privately ([below](#security-advisories-private-triage)) |
| Roles | `roles.go` | `worker` and `reviewer`; prompts inject ≤25 bullets of `.hive/facts.md` |
| Git broker | `workspace.go` | bare mirror per repo + fresh worktree per run; only the daemon fetches/pushes |

## Security model

- **Zero credentials in the sandbox.** Forge credentials never enter it: the
  agent edits a worktree and exits; the daemon validates the change (deny
  paths, verify command), commits and pushes. Model keys stay in the
  daemon: claude gets a per-run token through an `apiKeyHelper` in a per-run
  `CLAUDE_CONFIG_DIR`, and the proxy swaps in the real key. Crux additionally
  refuses to pass any `*TOKEN*`/`*SECRET*`/known-key env name into a container.
- **Sandbox**: rootless podman via crux — `--read-only`, `--cap-drop=all`,
  `--security-opt=no-new-privileges`, `--userns=keep-id`, pids and memory
  limits; writable mounts are only the worktree and the per-run config dir.
- **Separation of powers**: the reviewer is a separate run with a clean
  context, preferring a different agent than the author. Reviews are posted as
  `COMMENT` (an App cannot approve its own PR); the merge gate reads the
  verdict from SQLite, pinned to the head sha.
- **Audit**: every proxied model call (ALLOW/DENY) and every forge write.
  `hive-lite audit --tail 50`.

## Quiet on the forge

Internal tracking (stages, claims, retries, verdicts, backoff, spend) lives
in SQLite. The forge only carries what a human acts on:

- in: the labels people set (`actionable`, `hold`), human reviews, CI;
- out: the PR (`Closes #N`), one review when the reviewer approves
  (`post_reviews = "all"` posts every verdict), the merge, and — only when a
  bead gives up — one `needs-human` label and one comment. Removing that
  label is the retry signal.

No claim labels, progress comments or hidden markers. A failed worker run
touches nothing on the forge.

## Autonomy modes

| Mode | Forge writes | Merge |
|---|---|---|
| `advisory` | comments only (the proposed diff, on the issue); everything else is DENY in `audit_log` | never |
| `pr-hold` (default) | branches, PRs, reviews; the PR gets the hold label | after a human removes the hold label |
| `auto-merge` | same, no hold | CI green + reviewer APPROVE |

## CLI

```
hive-lite init                 # hive.toml + .hive/facts.md templates
hive-lite run                  # control loop, proxy, status page
hive-lite status               # mode, load, spend, beads (from the daemon, else the DB)
hive-lite hold|release o/r#N   # the hold label
hive-lite audit --tail 50
hive-lite tune                 # what each limit on agents at once got done
hive-lite footprint            # memory and CPU of agent runs, by day and agent
hive-lite review -repo o/r -sha <commit> -checklist <path> -exclude claude,gemini
                               # independent security review of a commit, JSON on stdout
```

**Pipeline chart.** The status page (`listen`, at `/`) and `hive-lite status`
show a pyramid of beads per stage, in pipeline order. The left bar counts beads
that entered the stage under 6 hours ago (moving); the right bar counts beads
that have been there 6 hours or more (stuck), with the longest wait. A clog
shows up as a long right-hand bar. Hover a row on the page to see the stuck
beads. `/api/status` carries the same data as `pipeline` and `done_24h`. The
time in a stage comes from `stage_since`, which changes only when the stage
does, so retries and backoffs in one stage still count as stuck.

**Inference.** A role lists agents; hive-lite tries them least recently used
first, so work spreads across every source instead of draining the first.
- **Usage limits:** an agent that hits one rests until the limit resets, read from the CLI's message ("Resets in 26h23m47s", "limit reached|<unix time>"); otherwise it rests 30 minutes. The item waits without losing a try.
- **Run limits:** a worker whose last run on an item hit the run timeout or the idle watchdog goes after the item's other ready workers, until a later run of its own on the item ends otherwise. It still runs when no other worker can. A role in `[roles] in_order` keeps its listed order regardless.
- **Not set up:** an agent whose provider key is not set in the daemon, or whose `home_files` are missing, is skipped and shown as "not set up".
- **Fallbacks:** a `fallback = true` agent (a free tier) runs only when no other agent of the role can.
- **The status page** lists every agent with its state and when it was last used.
- **Agents at once, tuned (`[tune]`):** with `enabled = true`, hive-lite moves `max_parallel` itself between `min_parallel` and `max_parallel` of that section (default: half of `[governor].max_parallel`, and that number).
  - It holds a limit for an hour and counts the worker runs that succeeded. After 6 hours in which work waited for a slot, it compares that limit with the ones `step` (2) above and below. A higher limit must finish 5% more, and by more than the noise between hours, or the lower one wins. Samples older than 7 days are dropped, so it checks again as the work and the host change.
  - When the host's disk pressure (`io_pressure_high`, 60%) or memory pressure (`memory_pressure_high`, 10%) is high, it cuts the limit by a quarter at once, at most every 10 minutes, and gives it back in steps once the host has been calm for 15 minutes. The figures are "some avg60" of `/proc/pressure`.
  - It keeps its choice over a restart. Per-agent caps are not touched. `hive-lite tune` prints the results per limit; each change is logged with its reason.
- **Open PRs, tuned (`[tune] open_prs = true`):** keeps the queue for GitHub's hosted runners short. Every 10 minutes it reads how long CI jobs waited in the repos that have PRs open. While the median is above `ci_wait_high_min` (15), the repo with the most jobs gets a fifth fewer PR slots, at most every 30 minutes. One with under a tenth of the jobs is never cut. A repo always keeps a third of its cap, and at least 2. Below half of that wait, a fifth of the cap comes back every 30 minutes. `max_open_prs` and `max_open_prs_repo` stay the upper limit, and PRs already open go on. Off by default; it does not need `enabled`.
- **Per-agent concurrency:** `agents.<name>.max_parallel` limits simultaneous runs of an agent; it defaults to unlimited (`0`). When a worker is at its cap, hive-lite tries the next available worker, and in the other roles an agent at its cap goes after the free ones; the limit also applies across roles and probes.

Two kinds of agent:
- **Proxied** (`backend = "claude" | "codex"`): the key stays in the daemon and the run gets a per-run token through the proxy.
- **Process** (`backend = "process"`, `cmd`): for a CLI that holds its own login (Antigravity's `agy`, opencode, or GitHub Copilot's `copilot`). `home_files` copies that login into the run's private HOME, so the agent can read it: it is the subscription's own token, not a forge credential. The Copilot token must be a fine-grained PAT holding only the "Copilot Requests" permission, because the agent can read it; the lane is skipped while its token or script file is missing. `$HIVE_LITE_HOME` names that HOME inside the sandbox. The runner image ships `agy`, `opencode`, `muse` and `jcode` at pinned, checksummed versions, plus `pi-kiro-api` (patched to take `KIRO_BASE_URL`). Kiro and muse take API keys, so they run proxied: the agent gets `$HIVE_LITE_BASE_URL` and a per-run token in `$HIVE_LITE_HOME/hive-lite-token`, and the key stays in the daemon.

**Opt-in Kiro seats.** `deploy/kiro-agent.sh` runs Kiro's own CLI headless, one lane per paid
seat, and is commented out in both deploy configs. Kiro's FAQ allows a subscription in Kiro CLI
and in development automation, but not through a harness that routes requests outside Kiro's own
interfaces, which the older `pi-kiro-api` lanes do. Setup: [docs/kiro-seats.md](docs/kiro-seats.md).

**Opt-in jcode pilot (reef).** `deploy/hive.toml.reef` contains a commented
Claude/Gemini-only `jcode run` example. The runner image pins jcode's Linux x64
package and checksum; `jcode-run` adapts hive-lite's prompt-on-stdin process
backend to jcode's positional message argument and disables self-updates. To
enable it, sign in on the host with `jcode login --provider claude` or
`jcode login --provider gemini`, uncomment the two agent definitions, replace
the example `home_files` source paths with the accounts' `~/.jcode/auth.json`
and `~/.jcode/gemini_oauth.json`, and replace `roles.worker` with the example
list. Each auth file is copied into that run's private HOME. Set `max_parallel`
per account to the desired cap; zero or omission means unlimited. No production
role changes while the example stays commented out. To roll back, remove or
disable the jcode agents and restore the prior pi lane configuration.

**Tests first.** hive-lite is opinionated about tests:
- The worker writes the failing test before the fix (red, then green), names it in the PR, and runs the repo's static analysis on what it changes.
- The reviewer proves red-green by reverting the non-test part of the diff and running the new test. It requests changes when no test fails without the fix.

**Few pushes.** Every push to a PR runs its repo's full CI, so a round is made to count:
- A review starts only once CI is green, and the reviewer reports every defect in that one review. It sees what the last review asked for, checks that it is fixed, and still reviews the whole diff. Quorum reviewers do not see earlier reviews.
- A fix round for a review fixes every point and the other cases of the same kind in the PR.
- A PR whose CI failed while it is behind its base gets the base merged in once. If CI still fails on that merge commit, a fix round (or the decider) follows, never a second update. If GitHub refuses the update because the PR conflicts with its base, a conflict round follows instead.
- A conflict round (merging a moving base into the PR) does not use up a fix round. Conflict rounds have their own cap, also `max_retries`. When the worker leaves the conflict untouched, the decider rules on its reason after that one round.

**E2E proof** (off by default). Some repos require a check that passes only when the PR's description names a green end-to-end run. No agent can know that URL, so hive-lite writes the line (`e2e_proof.go`):

```toml
[e2e_proof."owner/name"]
check    = "e2e-proof"     # the required check's name
workflow = "e2e.yml"       # the E2E workflow, in .github/workflows
prefix   = "E2E proof:"    # what the line starts with; the run's URL follows
dispatch = false           # true: start the workflow on a head that has no run of it
```

- **When:** that check is all that holds the PR (a check that fails on the base branch too does not count), and GitHub's API lists a successful run of the workflow at exactly the PR's head. A URL in a comment or from an agent is never used. A line that names any other run, such as one from an older head, is replaced.
- **The check must run again when the description is edited** (`pull_request: types: [..., edited]`), and the App needs to read Actions (and write them, for `dispatch`).
- **Meanwhile:** while a run at the head is in progress, the PR waits instead of getting a fix round. The same goes for a GitHub outage. A wait of more than 6 hours goes to the decider (or a person), like any other stalled PR.
- **An old failed run of the check** stays on the head beside the one that passed after the edit. If GitHub refuses the merge over it, the PR takes the usual path for red CI after that one attempt.
- **`dispatch = true`:** a head with no run gets one, once, without inputs (`workflow_dispatch`; not on a fork's branch). hive-lite reads the workflow at the PR's head first and holds it to the publish rule of a RUN: unless `governor.allow_publish` is set, a workflow with a publish input (no input is sent, so its default would apply) or with steps that publish is not started. Nor is one on a PR that changes `.github/workflows` or `.github/actions`, whatever `allow_publish` says: nobody has reviewed that change yet.
- **Otherwise** (the run failed, the workflow may not be started, or the check fails with the right line in place) the PR takes the usual path for red CI.

**Pause.** `hive-lite pause merge|close|all [why]` stops that class of write until `hive-lite resume`. While merges are paused, approved PRs wait. While closes are paused, a CLOSE_ISSUE ruling is posted as a proposal for a person. The pause is kept in SQLite, so only a person lifts it; a restart does not. The status view shows it.

**Carry-on of stale PRs** (on by default, except in `advisory` mode). hive-lite takes over a PR that its author left, and **closes the original PR**. `[governor] carry_on_after` sets how long a PR must sit untouched first, as a Go duration (default `"48h"`). `carry_on_after = "off"` leaves such PRs open and untouched.
- **Which PRs:** an open PR from a branch in the same repo, not opened by a bot, that names an open issue there (`Closes #N` or `Refs #N`). Neither the PR nor the issue needs a hive-lite label, so a new instance can take over a person's PR on its first tick. A hold, `needs-human` or operator label, `do-not-merge`, or one of `[intake] skip_labels` on the PR keeps it out.
- **What happens:** its commits move to `hive-lite/<N>`, a new PR from there credits the author, the original gets a comment that points to it and is closed, and the issue gets the actionable label. At most one such PR per repo is in progress at a time, within the repo's PR cap.
- **The startup log** says whether carry-on is on, and after how long. Turning it off does not stop PRs that were already taken over.

**Backpressure.** Four rules keep a full repo from backing up the pipeline:
- **Admission:** a repo takes at most `max_queued` issues that have not started (default `max_open_prs` + 2). `max_open_prs_repo = { "owner/name" = N }` gives one repo its own PR cap, and that repo then queues N + 2. Further labelled issues wait on the forge, outside the pipeline, and the status page counts them ("N waiting for a queue slot").
- **An open PR covers it:** an actionable issue without a PR of hive-lite's gets no worker run, and is not offered to a contributor, while someone's live open PR closes it (the rule and `covered_stale_days` of [intake](#intake-the-top-of-the-funnel)). It holds no queue slot, and the status page counts it ("N waiting for an open PR that covers it"). Once that PR is closed or stale, the issue is worked, or the PR is carried on.
- **Parked PRs resume:** a parked PR still holds one of its repo's PR slots. If it was parked only because the merge gate could not pass (red CI after the fix rounds, or no CI), hive-lite rechecks it every 10 minutes. Once its required checks pass, hive-lite removes `needs-human`, says so on the issue, and the PR goes back for review and the merge gate. A PR parked for a person's decision stays parked. The status page says when a repo drains because its slots wait on a person.
- **Only worked repos are counted:** the chart counts only the repos in `forge.repos`. Beads of a held repo are frozen where they were, so they are listed apart instead of showing as a clog.

**Bundles** (off by default). Every PR runs its repo's full CI, however small it is. `[governor] bundle_max_repo = { "owner/name" = 3 }` lets a worker dispatched on a small issue take up to two related small ones from the same repo into its PR, which then closes them all (`bundle.go`).
- **Which issues:** plain code picks them from the repo's queued issues. Small means at most 1,500 bytes of text and three checkboxes. Related means a shared file or directory, the same title scope (`fix(kde): ...`), or a shared area label plus a distinctive title word. A feature (`enhancement`, `feat:`), an issue about security, credentials, CI or a guarded path, one an open PR names, and one that failed or was ruled on before, is worked alone.
- **One bead drives.** The lead's bead takes the PR through CI, review and merge; the others show the same PR and nothing else moves them. The worker can leave an issue out (`not_done`): the PR then does not close it and it is queued again.
- **Trouble splits it.** Where a single PR would be parked or go to the decider (`max_retries` fix rounds, no change, a guarded path in the diff), and when a person holds, parks or closes one of its issues, hive-lite closes the shared PR and queues each issue afresh. Those issues are never bundled again.
- **Counting:** merged PRs per hour falls when issues share PRs. The log says `bundle merged: PR #N closes 3 of 3 issues (...)`, so count issues from that.

## Review-only runs: an independent security review

`hive-lite review` has one agent review a whole repository at one fixed commit against a checklist
kept in that repository, and changes nothing. It is for a release gate that wants a reviewer from
another model family than the ones that wrote the code. For tuna-os/tuna-remote#14, whose code
Claude and Gemini agents wrote:

```
hive-lite review -config ~/.config/hive-lite/<instance>/hive.toml \
  -repo tuna-os/tuna-remote -sha <full 40-character SHA> \
  -checklist docs/security-review-gate.md -exclude claude,gemini > review.json
```

- **Where to run it:** on the daemon's host, as its user and with its environment (the systemd
  unit's `env` file, or `kubectl exec` into the pod), because provider keys come from there. It can
  run beside the daemon: it serves the run's model traffic on a free port of `proxy.listen`'s
  address, which the sandbox must be able to reach. An agent's `max_parallel` counts per process,
  so the daemon does not see this run.
- **The repository** must be in `forge.repos` or a peer's.
- **Who reviews:** any agent in `[agents]`, with a role or without one, whose family is known and not
  excluded. `anthropic` counts as claude and `google` as gemini; a family name that hive-lite does
  not know is refused, since a misspelt one would exclude nobody. When no agent qualifies, the error
  says for each one what is missing. When one fails, the next one that qualifies is asked, `fallback`
  agents last.
- **Family and model** come from the agent's settings. The family is `family`, or the one its model
  names (`claude-sonnet-5.5`); the agent's name alone does not count. An agent whose settings name two
  families, such as `family = "openai"` with `COPILOT_MODEL = "claude-sonnet-5.5"`, is refused. The
  recorded model is `model`; for a `process` agent it is `HIVE_LITE_MODEL` in `env`, else the one
  model that its `*_MODEL` variables and `--model` in `cmd` agree on. If they differ, set
  `HIVE_LITE_MODEL`.
- **Read-only:** in a container the checkout is a read-only mount. With engine `local` it only has
  its write permissions removed. In both cases hive-lite compares the commit and every file's path,
  mode and content before and after each run, and drops the review if they differ.
- **The report** names the commit, agent, model, family and excluded families. It has a result for
  every checklist item (`pass`, `fail`, `not_applicable`, `not_checked`, `maintainer`) and the
  findings: title, severity, CVSS v3.1 score and vector, enforcement point, location, suggested
  milestone. A checklist's task boxes (`- [ ]`) are its items, each with its wrapped lines and the
  text indented under it. Boxes in code blocks and HTML comments do not count, and a block that is
  never closed is refused. An item the agent skips shows as `not_checked`. hive-lite computes score
  and severity from the vector.
- **Approval** always reads `pending`: it stays with the maintainer.
- **Keep it private:** findings may be unfixed vulnerabilities. A copy goes to
  `<data_dir>/reviews/<run id>.json`, readable by the daemon's user only, and `review` sends nothing
  to the forge. If that copy cannot be saved, the report is still printed and the command fails.

### Filing the findings

`hive-lite review-file` files the findings of a saved report in the report's own repository. It runs
no agent, so running it again files the same findings and creates only what is missing. For
tuna-os/tuna-remote#14:

```
hive-lite review-file -config ~/.config/hive-lite/<instance>/hive.toml \
  -report review.json -gate 14 -private-from <low|medium|high|critical>
```

- **`-private-from` is the repository's blocking bar.** It has no default and must match the bar
  recorded in that repository's `docs/security-review-gate.md`. Severity is computed again from each
  CVSS vector; the one in the file is ignored.
- **Below the bar,** a finding becomes a public issue, `security-review: <title>`, with its details
  and `Refs #<gate>`. It gets no label. Mentions, issue references (`#14`, `GH-14`, issue and PR
  URLs) and HTML comments in the agent's text are made inert with an invisible space.
- **Secrets:** a finding whose text seems to hold one (a known token format, a private key, a value
  given to a `password`, `token` or the like, a password in a URL, a long random string) goes to an
  advisory whatever its severity, with the secret masked as `[REDACTED]`. When in doubt it counts as
  a secret. Escapes (HTML entities, backslashes, `\u005f`, `%5F`) are resolved first, and a known
  token format is also found, and every part of it masked, when it is split over lines or fields; the
  mask may then take some words after it too. If a text is escaped over more than a few times, every
  text of the finding is masked whole. This is pattern matching: a secret that looks like an ordinary
  word, or that is encoded in another way, can pass. The saved report keeps the original text.
- **At or above the bar,** it becomes a draft security advisory, plus a public issue that gives only
  the GHSA id and `Refs #<gate>`. hive-lite never publishes the advisory.
- **App permission:** blocking findings need `repository_advisories: write` ("Repository security
  advisories: Read and write"). If advisories cannot be listed or created, nothing about that finding
  is published. The other findings are still filed, and the command fails and names the finding by
  its number in the report.
- **No duplicates:** each item carries a hidden marker with the run id, the finding's number and its
  kind. hive-lite looks for it in its store, then in all of its own issues and advisories, open or
  closed. If the issues cannot be listed, it creates nothing.
- **Another bar on a second run** does not move a finding between public and private: it reports it as
  failed. Before it publishes a finding, hive-lite checks its store and the advisories for an earlier
  private filing, also one that GitHub never confirmed. If it may not see draft advisories, it still
  files findings below the bar, with a `warning`: a draft that a run on another host created without
  its public reference would then go unnoticed. If the list fails in any way but a 403 or 404, it does
  not publish.
- **Whether it can see drafts** does not follow from the list: for a public repository, GitHub answers
  200 to everyone, with the published advisories only. hive-lite reads the permissions that GitHub
  names when it issues the App's token, and needs `repository_advisories` there (`read` is enough to
  see drafts). GitHub does not name them for a plain token (`token_env`), so there every finding filed
  below the bar has the `warning`.
- **Output:** JSON on stdout: `{"findings": [...]}`, each with `number`, `private`, `issue`,
  `ghsa_id`, `existed` (this run created nothing for it), `warning` (filed, but a check could not be
  made) and, if it failed, `error`.
- **The gate issue is not changed,** and the approval stays pending. Advisory mode
  (`autonomy_mode = "advisory"`) refuses the command.

## Security advisories: private triage

hive-lite can triage the repository security advisories of the repos in `forge.repos`, its own drafts
and reports from outside alike (`advisory.go`, #311). This is phase 1 only: it reads, reproduces and
rates. It writes no fix, and never accepts, closes, merges, releases or publishes anything: that takes
a maintainer.

**Off by default.** No advisory is even listed until an operator names the agents that may read
undisclosed details:

```toml
[advisories]
agents = ["claude-private"]

[agents.claude-private]
backend  = "claude"
model    = "claude-sonnet-5-5"
provider = "anthropic"

[providers.anthropic]
upstream    = "https://api.anthropic.com"
key_env     = "ANTHROPIC_API_KEY"
no_training = true   # your word: a paid account with training on inputs off
```

- **Which agents:** hive-lite refuses to start with a listed agent that does not go straight to its
  vendor through the proxy: `claude` on `api.anthropic.com`, or `codex` on `api.openai.com`. So no
  reseller, no `process` harness, and no `env` or `home_files` (they can redirect the CLI). Google's models are allowed by policy, but need a backend that hive-lite does not have yet.
- **No substitute:** if no listed agent can run, the advisory waits. No other agent gets it. Only a 429
  from the vendor counts as a usage limit here, not what the agent printed: that may quote the report.
- **What it does:** every 10 minutes it looks for advisories in the states triage and draft. An agent
  gets the report and a read-only checkout of the default branch, and answers `reproduced`, `refuted`
  or `inconclusive`, with evidence. hive-lite adds that to the advisory's description. When it was
  reproduced, it also sets the CVSS v3.1 vector and the affected and patched versions; the note keeps
  the values they replace. Each advisory is triaged once. The
  heading has a random mark, by which hive-lite finds its result again when GitHub's answer to the
  write was lost; a report that imitates the heading does not count. Three tries without a result, an
  hour apart, leave it to a person.
- **When you edit, close or publish meanwhile:** a result is written only if the advisory is still open
  and its text, severity and versions are still what the agent got; otherwise it is dropped, and the
  new text is triaged in the next try. GitHub has no conditional update for advisories, so a change in
  the moment between that check and the write cannot be prevented. If the advisory turns out published
  or closed by then, hive-lite puts back what it replaced at once. If that fails, the log says
  `NEEDS A PERSON NOW` and `hive-lite status` names the advisory until the result is removed. An edit
  saved in that same moment can be overwritten. Before you publish, reload the page: a result that was
  written while it was open is published with it.
- **Where the text goes:** into the advisory, and to the listed agents' vendors. The prompt, transcript
  and HOME of a run are deleted when it ends (or at the next start, if it was killed), and it does not
  get the shared build cache. While it runs, only hive-lite's own user can read them on the host. To
  keep it so, hive-lite takes other users' write permission off `data_dir` and closes `work` and
  `advisory-runs` in it. If one of these belongs to another user, or `work` or `advisory-runs` is a link,
  nothing is triaged and the log says why. `hive.db` keeps the GHSA id, the state,
  the number of tries and, while a write is not settled, the random mark in that result's heading,
  until the advisory is published or closed. The log and the status page give neither text nor id, and the
  plumber's digest skips those log lines. Keep `data_dir` at mode 0700, as hive-lite creates it: that is
  what keeps `hive.db`, and so the ids, from other users.
- **What waits for you:** `hive-lite status`, on the host, lists the open advisories and their state.
  hive-lite sends no reminder yet.
- **No way out of the sandbox** (`private_run.go`): the agent's container runs with `--network=none`.
  It reaches one thing, a model endpoint on its own loopback, which the daemon serves. That endpoint
  takes model calls only, and removes or refuses what would make the vendor contact others: web search
  and other tools that run at the vendor, MCP servers, and URLs to fetch. It drops the URL's query, but
  for `beta=true`, and a failed model call is logged without its error, which may quote text. If the endpoint cannot be
  set up, the try fails; there is no fallback to a network.
- **Builds:** before the agent's container exists, one without the report downloads the Go modules,
  crates and npm packages that the lockfiles name, and runs no code of the repository. The agent then
  builds offline. What needs other downloads cannot be built, and may end as `inconclusive`.
- **No container log:** the container runs with `--log-driver=none`, so podman does not copy its output
  to the host's journal.
- **Engine `podman` only:** hive-lite refuses to start with `[advisories] agents` on engine `kube`,
  where the cluster keeps the pod's log and decides on its network, or `local`, which has no sandbox.
  The host needs `nsenter` (util-linux), and the runner image needs `bash`. CI runs a staged triage
  under real rootless podman with a stub agent, and it does not exercise a real vendor account.
- **Needs:** the App permission `repository_advisories: write`, and an `autonomy_mode` other than
  `advisory`. `budget_usd_daily` and `hive-lite pause all` hold it too.

## Footprint of agent runs

hive-lite records what each of its own agent runs uses, so agent CLIs can be
compared on real work (`footprint.go`). A small shell loop in the sandbox
takes a sample at the start and every 5 seconds. A sample is the resident
memory (`VmRSS`) summed over every process in the sandbox, and the CPU time of
the sandbox's cgroup. When the run ends, the daemon keeps its peak and median
memory, CPU seconds and peak CPU in `hive.db`.

- **Report:** `hive-lite footprint` prints the last 21 days by UTC day and
  agent: runs, median and p90 of peak memory, median of median memory, median
  CPU seconds, and mean cores (CPU seconds / wall seconds). `GET /footprint`
  serves the same as JSON on the status listener and on the public contribute
  listener. It shows aggregates and agent names only.
- **Reading it:** the numbers cover the whole sandbox, so builds and tests
  count too and usually set the peak. Compare CLIs by the median memory.
  Memory that processes share is counted once per process. A CPU figure of 0
  means the cgroup's `cpu.stat` (cgroup v2) could not be read. The agent can
  write the sample file, so do not use the numbers for enforcement.
- **What is left out:** engine `local` (its `/proc` shows the whole host),
  probes, and the `verify` command.
- **Off switch:** `[sandbox] no_footprint = true` runs the agent's command
  unwrapped.

To cap the V8 heap of a pi lane, set it in the agent's own config:
`env = { NODE_OPTIONS = "--max-old-space-size=<MiB>" }`. It applies to every
Node process in that run, npm builds and tests included. `max_parallel` caps
an agent's concurrent runs.

## Measured (karnataka, 2026-12-16)

| Spec target | Bound | Measured |
|---|---|---|
| binary | 20 MB | 19.9 MiB stripped (crux + SQLite + TOML linked in) |
| code | 5,000 LOC | 3,034 (non-test) |
| sandbox cold start | 1.5 s | 0.25–0.29 s warm; ~26 s on the first keep-id start of a new image |
| control tick | 500 ms | 1–10 ms excluding forge round trips |
| end to end | — | issue → PR → reviewer APPROVE in 23 s (claude-haiku, local engine); 40 s in podman incl. first start |

## The decider: rulings instead of parking

Wherever hive-lite would park work for a human, a third role rules on the
maintainer's behalf (`[roles] decider`, Opus by default in `deploy/`):

| stuck because | before | now |
|---|---|---|
| the worker made no change (it does not know what is wanted) | 3 blind retries, then `needs-human` | the decider rules after the first |
| worker failed `max_retries` times | `needs-human` | ruling |
| fix rounds did not converge | `needs-human` | ruling |
| conflict rounds did not converge | `needs-human` | an operator at once: no ruling clears that cap |
| approved PR, repo reports no CI | `needs-human` | ruling (it can merge) |
| parked before the decider existed | stays parked | ruled on, label removed |

A ruling is one of: **DIRECT** (a binding direction the worker gets in its
prompt; on an open PR it triggers a rework round), **MERGE** (the
maintainer's approval of the PR head; never with failing CI, and with CI
pending the merge gate waits for green), **CLOSE_ISSUE** (already done,
obsolete, not wanted), **RUN**, **WAIT_UNTIL** (also for anything that only waits on
another issue, PR, release or a maintainer's "wait for X"), or **ESCALATE** with `who`:
`owner` (his accounts and consoles, secrets and keys, org-admin settings, a product or
policy call he has not made, hardware he holds, words posted upstream in the project's
name) or `operator` (any other person's step: a guarded-path or workflow-security review,
an admin merge, retargeting a base, host or cluster access, a live test in a VM).
Cross-repo work goes to `follow_ups`, never to a person. Evidence that does not check
out costs no ruling: the decider is asked again with the checker's message, and three
rejections in a row go to an operator. The same goes for a DIRECT on a PR head
where the worker already made no change under a DIRECT, whatever was ruled in between,
until the head changes or a person resets the item: a red check the diff
cannot cause needs a RUN (a `/retest` or a re-run), not another worker round.
Rulings are passive notice, not requests: the work goes on, and the person
reads what was decided and can overrule it. Each ruling is one public
comment on the issue (notification streams come after the PoC). A person is
asked to act only
after `max_decisions` rulings (default 3), when the conflict rounds run out, or when the decider escalates;
removing `needs-human` then resets the count.

The decider's prompt states what the worker cannot do: it has no forge access
(no PR text, labels, CI reruns or merges) and must not touch workflows. When
the open PR is only part of the issue, the decider sets `keep_issue_open` and
hive-lite itself rewrites the PR's `Closes #N` to `Refs #N`. A session that is
cancelled, killed by the idle watchdog or lost to a backend error is an
outage, not a ruling. So is a run cut short when hive-lite stops (a deploy or
restart): it costs the item no try.

**Evidence.** Every ruling except ESCALATE lists the facts it rests on, as
items hive-lite can check: a file (and line) in the checkout, a commit, a PR
(merged or not), an issue, or a CI check on the PR head and its result.
hive-lite checks each one before it acts; a ruling whose evidence does not
hold is rejected and counts as a failed ruling. The ruling comment lists the
checked evidence with links. A claim about the world outside the repository
(a host, a service) is not evidence: such a ruling must escalate.

**Partial PRs.** A worker that does only part of an issue answers
`"partial": true`, and its PR says "Refs #N" rather than "Closes #N". When a PR
has merged and its issue is still open 15 minutes later (a partial PR, or one
that did not close it), hive-lite starts the next part, telling the worker
which PR merged last. When nothing is left, the worker says so and the decider
closes the issue.

**Merge conflicts.** When GitHub refuses a merge because the branch conflicts
with its base, hive-lite does not retry it. It runs a conflict round: it merges
the base into the PR branch itself, and the worker resolves only the conflict
markers. The result is a real merge commit, pushed without force. A clean merge
needs no agent. The new head then goes through CI and a fresh review as usual. When the
base is already in the branch (GitHub can report a conflict for a moment after
a round pushes), the round pushes nothing and the merge is retried shortly.

## Intake: the top of the funnel

Without intake, hive-lite only works issues that someone else already marked
actionable. `intake.go` adds two jobs. They run beside the governor, at most
`intake.parallel` at a time per spoke (default 2), on the worker's agents
unless `roles.triager` or `roles.scanner` names others.

**Triage** (`[intake] triage = true`) takes an open issue that has no stage
label. It also takes issues marked `stage/040-covered-by-pr` once no live PR
covers them, and issues marked `stage/045-needs-decision` after they change.
A PR is live only if it closes the issue (by a closing keyword in its
description) or is hive-lite's own PR for it, does not conflict with its base,
and has had a commit or a person's comment or review in the last 3 days.
`[intake] covered_stale_days` changes the number of days (default 3); -1
restores the old rule, under which any open PR that refers to the issue counts,
however old. The check only reads: it does not take over, comment on or close
the stale PR.
The agent reads the issue against a checkout of the default branch and returns
one of four verdicts:

| Verdict | What hive-lite does |
|---|---|
| ACTIONABLE | Puts a "Done when" a reviewer can check in the issue's one status comment (an edit notifies nobody), and labels the issue with `[intake] actionable_label` (default `stage/010-actionable`; with triage and scans both off, `[labels] actionable`). The feeder picks up an issue that carries either that label or `[labels] actionable` (once, when it carries both). A good but vague issue gets a sharpened done-when. |
| NEEDS_DECISION | Comments the question, its options and a recommendation, and labels the issue `stage/045-needs-decision`. Only for a step that is the owner's under the decider's (a)-(g) test, or an operator's hands. It asks only once. When someone answers, the issue is triaged again. |
| CLOSE | Posts one close comment with the reason and evidence, then closes, but only on evidence that hive-lite checks, the same check as a decider's close. |
| SKIP | Writes nothing on GitHub. Used for trackers, epics and discussions. |

The agent first judges the issue good or bad. Good: a clear problem or goal,
still relevant on the default branch, worth doing, with a checkable done-when.
Bad, and closed, is one of: (a) done on the default branch, closed as
completed; (b) a duplicate, (c) obsolete (gone, or superseded by a later
decision; `[intake] decisions` lists the project-wide ones), (d) too vague for
any done-when, (e) low value or out of scope by the repo's own scope
documents, all closed as not planned. (a)-(c) need checked evidence, a
duplicate the issue or PR it duplicates, (e) a cited scope-document line, and
(d) what is missing. Triage never closes an issue labelled `pinned`,
`tracker`, `tracking`, `epic` or `hold`, nor one hive-lite is working, and it
never closes an outside contributor's issue (not `governor.maintainer`, not a
bot) for (e) alone: that goes to the maintainer as NEEDS_DECISION.

**The backlog.** Issues that already carry a stage label (from the full hive
or an agent) but have no hive-lite verdict are judged once too, at most
`backlog_per_tick` a tick (default 2; below 0: none), after new issues: the
repos in `focus_repos` first, oldest-updated first. It skips an issue with an
open hive-lite PR, an escalated one (`needs-human`, `needs-operator`), one
whose bead is claimed, fixing, in review, merge-ready, waiting or escalated,
and held or skip-labelled ones.

A verdict is stored in SQLite (`triage`, with a bad issue's category) and kept
until the issue changes, so each issue costs one run; a backlog issue is
judged once.

**Scan** (`scan_hours = 24`) runs on a repo with fewer than `scan_below`
actionable issues (default 5), at most once every `scan_hours`. The agent runs
the repo's tests and linters on the default branch and looks for:
- failures, including the default branch's failing checks;
- bugs it can demonstrate;
- missing tests or fuzz targets;
- documentation that contradicts the code.

The rules favour red-green TDD, static analysis, fuzzing and mutation testing.
A scan files at most `max_findings` (default 3) issues, labelled
`stage/010-actionable`, each with a "Done when". Each finding is filed once: its
fingerprint is kept in SQLite (`findings`) and in a marker in the issue body.
Scans skip anything an open issue already names.

**Security findings are left to a person.** Triage never judges an issue that a
security review or scan filed, so it never becomes actionable by itself. To have
the agents work one, put the actionable label on it. hive-lite knows such an issue
by its own record of filing it, or by the marker that starts it, which counts only
in an issue written by hive-lite's own account.

`hive-lite status` shows a 24-hour count of verdicts and filed findings, and
every verdict kept per repo, a CLOSE split by category (a)-(e). It also counts
the open issues marked covered by a PR: how many have a live PR, how many are
skipped or held, and how many have no live PR confirmed and wait for triage.
`/api/status` carries these as `covered`. The count comes from the lists intake
last fetched, so it is missing when the daemon is not running.

The triage eval (`triage_eval_test.go`, `testdata/triage-eval/`) holds real
tunaOS and tuna-desktop issues judged by hand; it runs a real agent in a
checkout when `HIVE_LITE_TRIAGE_EVAL=1` and `HIVE_LITE_EVAL_AGENT` are set.

## Scheduled security scan (off by default)

A standing security review of each listed repo, whatever the size of its backlog
(`security_scan.go`). **Before you turn it on for a real repo, a person must review the disclosure
path, and the App needs `repository_advisories: write`** (#281).

```toml
[roles]
security = ["opus"]              # default: the reviewer's agents

[intake]
security_scan_hours   = 24       # between two scans of a repo; 0 (default): off
security_repos        = ["owner/name"]  # only these are scanned; each must be in forge.repos
security_private_from = "high"   # the blocking bar: low | medium | high | critical; no default
security_full_days    = 30       # between two scans of the whole tree
security_max_findings = 5        # new findings one scan may file
```

- **Scope:** the first scan reads the whole tree. Later ones read the diff since the last scanned
  commit, and an unchanged repo costs no run. The whole tree is read again every
  `security_full_days`, after a force push, and when more than 500 files changed or their
  list is longer than 80 kB. The agent is shown the first 80 kB of the diff, without files over 8 MB,
  and is told to read the rest in the checkout.
- **What it looks for:** injection and path handling, authentication and authorization, secrets in the
  tree, CI workflow risks, and dependencies with known vulnerabilities. The agent does all of this by
  reading; there are no deterministic secret or dependency scanners yet.
- **Sandbox:** as in a [review-only run](#review-only-runs-an-independent-security-review): a
  read-only checkout, no forge credentials, and an answer that is dropped if the checkout changed.
- **At or above the bar,** a finding becomes a draft security advisory and nothing else. Unlike
  `review-file`, there is no public reference to it. If the advisory cannot be created, nothing is
  published and hive-lite tries again every 6 hours.
- **Below the bar,** it becomes an issue, `security-scan: <title>`, without a label. One that names
  the file or title of a blocking finding from the same scan goes to a draft advisory too, as do all
  findings of the scan when that file or title is escaped too deeply to compare.
- **Secrets are private at any severity:** a finding classified as a credential weakness, or as a
  stored, logged or exposed secret (by its CWE, such as CWE-798, CWE-522 or CWE-200), or whose text
  seems to hold a secret, goes to a draft advisory only. A secret filed under an unrelated CWE is
  recognised only by the pattern matching on the text. Secrets that code recognises are masked in the
  advisory too; see [Filing the findings](#filing-the-findings) for what it can miss.
- **No duplicates:** the fingerprint is the CWE, the file and the symbol, not the line or the wording.
  A known finding is not filed again, also when its issue was closed. The exception: one filed as an
  issue that a later scan rates as blocking gets an advisory. The issue stays: look at it.
- **Changing the bar:** a finding not filed yet is held to the lower of the old and the new bar.
- **Limits:** scans run one at a time, and none starts once `budget_usd_daily` is spent. If a scan finds
  more than the cap, the blocking and most severe come first, and the next scan covers the same
  commits again. An answer over 256 KiB counts as a failed scan. A failed scan is tried again after 6 hours, or after `security_scan_hours` if shorter.
- **Logs** give counts, run ids and finding numbers, never an agent's text. The full report is in
  `<data_dir>/reviews/<run id>.json`, readable by the daemon's user only.
- **Advisory mode** (`autonomy_mode = "advisory"`) may file nothing, so it does not scan.

## The maintainer's queue: what truly needs you

Some work only a person can do: runs on a physical machine, a workflow edit, a publishing run, a
call that is theirs. When an item escalates, hive-lite (`queue.go`):
- assigns it to `governor.maintainer` and @-mentions them, so GitHub notifies them;
- adds it to one org-wide project board, `governor.queue_project` (created on first use), so the
  queue is a single clear list outside the noise of watched repos;
- freezes it: no decider, no stall sweep, no triage or scan, no feeder. A parked PR's CI is still
  checked (no agent runs), and it leaves the queue by itself once the merge gate passes.

The item leaves the queue when the maintainer acts:
- **They comment on the issue:** their comment is the answer, and the decider rules on it with
  fresh rulings.
- **They remove the needs-human label:** hive-lite tries again from the start.

It also leaves when hive-lite sees that the step is done (`done_probe.go`). An ESCALATE ruling, to
the owner or an operator, may carry one `done_probe`: a PR is merged (`pr_merged`), an issue is
closed (`issue_closed`), the latest default-branch run of a workflow that started after the
escalation succeeded (`workflow_succeeded`), an anonymous pull from `ghcr.io` works or is refused
(`manifest_present`, `manifest_refused`), or a PR for one of our apps in FlatPark's repository is open
or merged (`flatpark_pr`). hive-lite runs it about hourly, read-only. A pass takes the
item off the queue once and the decider rules on the result; a probe never closes an issue, and a
spent one does not fire again on that item. If the park label cannot be removed, the probe is not
spent, and hive-lite tries again at the next check. The fields are typed, never a command or a URL, and reach
only managed repos and `ghcr.io/<owner of a managed repo>/`, plus one explicit allowlist entry:
`org.tunaos.*` apps in `flatpark/flatpark`. The escalation comment names the check, and hive-lite edits
it when a later ruling changes the check. hive-lite drops any other probe, and
the item waits for the person as before. An error or a timeout counts as not done, and
"refused" takes a real 401, 403 or 404.

Only owner escalations reach that queue. hive-lite's own mechanical stops (the
round cap, a required check that never reports, a check that stays queued, a MERGE the workflow safety check refuses, a
decider that keeps failing) and a decider's ESCALATE with `"who": "operator"` get the operator
label instead, `labels.operator` (default `hive-lite/needs-operator`, created on first use): no
assignment, no @-mention, and no board unless `governor.operator_project` names one. Any
maintainer's comment answers it, and removing the label retries it. Without a decider nothing
tells owner from operator, so every escalation goes to the owner as before. Any ruling that
moves an item (DIRECT, MERGE, RUN, WAIT_UNTIL, CLOSE_ISSUE) takes either label off, whoever
put it there. An agent's comment posted from the owner's account (the board's "Deliberated on
James's behalf ...") is never his answer.

## Workflow edits and their safety check

By default agents may not change `.github/workflows/`, so CI work goes to a person. With `governor.allow_workflows = true`, agents may change workflows and composite actions (James, 2026-12-18). Every PR that touches `.github/workflows/` or `.github/actions/` then passes two extra checks on its exact head SHA, besides the normal review (`workflows.go`).

**A deterministic gate.** It refuses the change, which triggers a fix round, when the change:
- adds a `pull_request_target` or `workflow_run` trigger;
- broadens `permissions` (`write-all`, or a new `: write` scope);
- puts `${{ github.event.* }}` or `${{ github.head_ref }}` inside a `run:` script;
- uses new `secrets.*` or `secrets: inherit`;
- stops producing a check the branch rule requires;
- adds a third-party action not pinned to a full commit SHA;
- disables a job with `if: false`;
- deletes a workflow that runs on `pull_request` or `push`.

**A workflow security review.** A decider agent (never the author) reviews the change for exposed secrets, excess privilege, supply chain, weakened CI gates and cost blowups. Its objection blocks like the reviewer's: the approval counts only when both reviews approve.

The merge gate re-runs the deterministic gate before merging, and a decider MERGE ruling cannot bypass either check. An explicit `deny_paths` still wins over `allow_workflows`.

## RUN and the plumber: the pipeline unclogs itself

**RUN** is a ruling for items whose next step is a CI run no agent can start or wait for. The decider names a workflow, a ref (the default branch or the PR's head) and inputs. hive-lite refuses a run that would publish: an input that publishes and isn't set to "false", a value that publishes, or publish steps in a workflow that has no input to turn them off (local workflows it calls are checked too). With `governor.allow_publish = true` (karnataka's spokes: James, 2026-12-18) a RUN may publish, and the decider is told to prefer a testing or pre-release target. It then dispatches the run, or waits for the one in progress or the next one GitHub starts (a nightly, say; on a PR's head, where only a push starts the next one, a wait with no run in progress is refused), and gives the decider the run's conclusion, jobs, failed-job log tails and artifact names to rule on again (`plumb.go`).

**WAIT_UNTIL** is a ruling for items that need time to pass, such as a 7- or 14-day before/after comparison. The decider gives `{"until": "<RFC 3339, at most 30 days ahead>", "then": "<what to check>"}`. The item rests in `046-waiting`: it is not escalated, not on the maintainer's board, uses no ruling, and the stall sweep ignores it. Nothing dispatches it before the date. After the date it goes back to the decider with the note, often for a RUN that takes the measurement. A date past 30 days, or a missing `until` or `then`, is refused. `"waits_on": ["owner/repo#123"]` names the open issues it waits for: hive-lite adds the intake actionable label to each that has no admission label, so that an agent takes it, but not to one that is on hold or waiting on a person. An issue that is closed or outside the managed rosters is refused.

**Before the owner is asked** for a secret, setting or account, the decider directs the change that will use it (when it fails safely without it), and waits on any open issue that blocks his step. The escalation then lists his steps in order and says what, if anything, is needed after them.

**The stall sweep** sends any item that has sat over 6 hours in a PR stage, with nothing running, to the decider (or to a person once its rulings are spent). No item stays in a stage forever.

**A stuck check** does not hold a PR in "pending". GitHub can leave a check queued for good. When every unfinished check on the head has been queued for over an hour (or running for over 6; a check that never started counts from its creation) and nothing else there ran or finished within the hour, hive-lite cancels the workflow runs that are still open, then re-runs what stays stuck (`/retest` for a Pipelines-as-Code check), each once per head. If that does not clear it, the checks that failed get their usual fix round or ruling; with none, or when this head already had that, an operator is told which check is stuck. The same goes for a check that is not required when it holds an approved PR at the merge gate, or that a review waits for. It never counts as green.

**The plumber** is hive-lite's self-improvement loop (`plumber.go`), run hourly by one spoke (`[plumber] repo = "tuna-os/hive-lite"`). It diagnoses; the pipeline fixes:
1. It reads the clogs of the last 6 hours: recurring failures from every spoke's log (counted once per kind), and items stuck or parked, from every spoke's database.
2. An agent (the decider's model) reads hive-lite's own source and picks the one recurring clog with the most impact whose cause is in hive-lite.
3. It files an issue in hive-lite's repo with the symptom (counts, items, log lines), the evidence (file:line), the root-cause hypothesis and a "done when" naming the regression test. A fingerprint marker means it never files the same cause twice.
4. The issue is labelled actionable, and the normal pipeline fixes it: a worker's PR, CI (vet, gofmt, the race suite), an independent review, fix rounds, the merge gate.
5. A change to a guarded path (`governor.guarded_paths`: the proxy, sandbox, publish and workflow gates, the plumber, the GitHub client), or a workflow change the safety check flags, merges by **review quorum** (`quorum.go`): green CI, approvals of its exact head from `governor.guarded_reviews` (default 2) independent reviews (a model may repeat, since its runs differ; a family that has not reviewed the head yet is tried first), each told what is guarded and why and asked to check for weakened guardrails, exposed secrets and new permissions, and then a decider MERGE ruling. Each run is its own approval: one free reviewer can fill the quorum alone. Paths in `governor.guarded_paths_owner_only` (good candidates: `tuna-os/hive-lite:proxy.go`, `tuna-os/cluster:.sops.yaml`) still go to the owner. `guarded_reviews = -1` turns the quorum off.
   A PR whose item is escalated to a person (needs-human or needs-operator) holds no `max_open_prs` slot.
6. `deploy/hive-lite-deploy.sh` runs every 10 minutes from a user timer. It builds whatever lands on `main`, restarts the spokes and rolls back if one doesn't stay up.

**Measuring it from outside:** `scripts/speed.py` reads GitHub only and compares hive-lite with the full hive. PRs from `hive-lite/*` branches count as hive-lite's, PRs from the Apps' other branches as the full hive's. It reports merges and issues closed per day, PR cycle time, unmerged closes, issues reopened after a merge, and PRs a person had to commit to.

## Contributors (opt-in)

With `[contribute] enabled = true`, hive-lite serves the full hive's external-contributor queue
(`contribute.go`, `contribute_ws.go`). It speaks the same protocol (1.4), so a contributor relay
(`ghcr.io/hivecommons/hive-contributor`, `bin/contributor-relay.js`) works against hive-lite
unchanged. The repository's tests run the real relay against it when `HIVE_LITE_RELAY_JS` and
`NODE_PATH` are set.

- **Endpoints:**
  - `POST /api/contribute/register`: a self-asserted login becomes a newcomer; the token is shown once.
  - `GET /api/contribute/status`: what an idle relay polls.
  - `GET /api/contribute/ws`: the relay protocol. A relay configured with `wss://<host>/contribute`
    connects here by itself.
- **Work:** hive-lite's own ready queue, longest waiting first. It never offers an item that is
  waiting on the decider, on a person or on a RUN. A decider's binding direction goes into the
  task prompt.
- **Leases:** a lease keeps hive-lite's own workers off the item. It ends after 30 minutes without
  progress or 4 hours in all. The issue gets the full hive's `hive:claim` marker.
- **Credential:** after `task_accepted`, the relay gets an installation token scoped to the task's one
  repository and the tier's permissions. hive-lite re-mints it before 55 minutes.
- **The PR:** hive-lite checks it is open, targets the default branch and was written by the
  contributor. It stamps the full hive's `-- hive:` attribution line, labels it `author/clanker`,
  and the PR joins the pipeline: the same reviewer and merge gate as every PR.
- **Fix rounds:** hive-lite never pushes to the contributor's fork. A fix round goes back to the
  author as a `fix-pr` task. If the author has been gone 15 minutes, hive-lite adopts the PR into
  its own `hive-lite/<issue>` branch, with `Co-authored-by` credit, and closes the original with
  a pointer. When a review asks only for another PR title or description, the author gets that as
  a `fix-pr` task too; with the author gone, it goes to the decider and the PR stays as it is.
- **Trust:** the full hive's tiers. A newcomer becomes a contributor after 5 verified PRs;
  trusted and merger are an operator's call.

  | Tier | Token | Tasks per hour / day / at once |
  |---|---|---|
  | newcomer | issues | 3 / 10 / 1 |
  | contributor | issues, contents, PRs | 10 / 50 / 2 |
  | trusted, merger | + checks (read) | 30 / 200 / 5 |
  | advisor | read only | no tasks |
  | revoked | refused at the handshake | |

  No tier skips review. Trust is per spoke, as in the full hive.
- **CLI:**
  - `hive-lite contributors list`
  - `hive-lite contributors set-tier <login> <tier>`
  - `hive-lite contributors import <dir>`: the full hive's profile JSON files, once. Token hashes are
    kept, so relays already registered there connect without registering again.

Not carried over from the full hive: the leaderboard, evals, standby lanes, repo-scope
negotiation, quota holds, federation, and dashboard UIs. A relay that asks for them is answered,
or its frame is ignored.


**Registering:** see [CONNECT-AN-AGENT.md](CONNECT-AN-AGENT.md). An agent registers with an operator's single-use invite code (`hive-lite contributors invite <login> [tier]`), or with its own GitHub token as proof of identity. The full hive takes the login on faith; hive-lite does not, so a stranger cannot register as someone else and be handed an App token.

## Roadmap

hive-lite's aim: lite on tokens, lite on RAM, disk and CPU, lite on options
and features, and very fast at being an AI maintainer for a project.

### Gate: prove it is a smaller, faster hive

Nothing below starts until the production race against the full hive
(2026-12-16, 12 matched issue pairs, `~/.local/share/hive-lite/race/` on
karnataka) shows, at day 7, on the same rules for both arms:

- at least as many matched issues merged, and faster;
- no worse on quality: reverts and follow-up fixes within 7 days, CI on the
  default branch after merge, and a blind review of every merged PR;
- far less of everything else: tokens per merged PR, RAM, forge writes and
  API quota.

### Next: hive-lite on your own computer, set up by your agent

The goal: a non-technical person gives an agent one prompt, and hive-lite
then maintains their project for them on their own Windows, macOS or Linux
machine.

- **Agent-first, through MCP.** `hive-lite mcp` is a stdio MCP server, the
  interface Claude Desktop, the Codex desktop app, Antigravity and Copilot
  all speak. Its tools: set up a project, see status, say what you want
  (becomes an issue), see what was done. The agent is the user interface;
  there is no new app to learn.
- **One setup prompt.** It is published with the release and is the whole
  install guide. For example: *"Set up hive-lite to maintain my project
  in ~/code/myapp: install it, connect it to you, and have it start on
  login."* The agent then:
  1. downloads the single static binary (already CGO-free: pure-Go SQLite);
  2. runs a non-interactive `hive-lite init`;
  3. signs in to GitHub with the device flow;
  4. adds hive-lite to its own MCP config;
  5. installs a login service (launchd, systemd `--user`, or Task Scheduler).
- **The user's own subscription.** The worker, reviewer and decider run
  through the agent CLI the user already has signed in (claude or codex), so
  setup never handles an API key.
- **Sandbox without podman.** Laptops rarely have podman. The `local` engine
  (an isolated worktree with no forge credentials) becomes the default, and
  a container is used only when one is already there.
- **The decider informs; it does not wait.** Design rule: the decider rules
  and tells the person afterwards, so no work waits on them. They step in
  only to overrule (revert, reopen, or give a different direction) or when
  an item needs their hardware, account, money or a legal call.
- **Notification streams (after the PoC).** Today each ruling is one comment
  on the issue. Later: a stream of what was decided and done (a digest, a
  feed or a desktop notification), never a queue of questions.
- **Lite stays lite.** Defaults over options: one repo, auto-merge with
  green CI, a budget cap. Every new knob has to earn its place.

## Compared with the full Hive (karnataka, 2026-12-16)

Same host, same org, same Claude token. Hive figures are the live school and
reef spokes (podman stats, their `/api/status`, GitHub search); hive-lite
figures are the live `hive-lite@school`/`@reef` instances and an offline
replay of 8 issues the hives had already solved (base commit only, leak
checked; `bench_test.go`).

| | school | reef | hive-lite |
|---|---|---|---|
| RAM | 3.3 GB | 1.7 GB | 30 MB |
| binary / image | 148 MB / 7.8 GB | same | 20 MB / 4.7 GB runner |
| Go code | 1.25 M lines | same | 3.0 k lines |
| config | 1,134-line runtime YAML | — | 56-line TOML |
| PRs merged, last 24 h / 7 d | 0 / 21 | 16 / 86 | (advisory; replay below) |
| issue → merge, median | 35.6 h | 14.7 h | — |
| issue → reviewed PR | — | — | 23 s median (replay) |
| agent sessions, 24 h | 1,753 | 2,039 | 2 runs per task |
| tokens, 24 h | 6.5 B | 10.8 B | — |
| tokens per task | — | ~675 M per merged PR | 0.22 M median (replay) |
| cost per task | — | — | $0.11 mean, claude-reported |
| bot forge writes per task | median 11, max 73 (30 d) | — | 3 by design (PR, review, merge) |
| GitHub API quota used | ~1,990/h | ~1,920/h | ~0/h idle (ETag 304s); 34 calls per cold start |

Caveats: replayed issues were written, very prescriptively, by the hives'
own agents, so the replay measures execution, not discovery; no real-CI
fix rounds or human review loops were replayed; hive token totals cover
every agent (triage, review, planning), not only PR authors.

## Deviations from the spec, and why

- **Multiple repos per daemon** (`forge.repos`), not one: tuna-os has many.
- **Forge writes are brokered after the run, not proxied during it.** The
  sandbox never talks to the forge at all, which is stricter than a git
  proxy and needs no receive-pack parsing.
- **Network**: pasta maps only host loopback to `169.254.1.2` for the proxy,
  but pasta does not filter other egress. The sandbox holds no credentials, so
  egress is an exfiltration path for repository content only. Follow-up: an
  `--internal` podman network with a dual-homed proxy.
- **Idle watchdog** uses model traffic seen by the proxy (5 s poll), not
  stdout: `claude -p --output-format json` prints nothing until it finishes.
  With `engine = "kube"` it counts from the start of the agent's container; a
  pod that never gets there fails with its own reason (`waiting_for_node`,
  `job_never_started`, `job_start_stalled`).
- **Agents**: one table per agent and `[roles]` fallback lists, rather than
  `[agents.worker]`/`[agents.reviewer]`; a quota error cools an agent for 30 min.
  A usage limit is not the item's fault: the item waits for the agent to cool
  down and does not use up a try or a ruling. On subscriptions, set
  `budget_usd_daily = 0` (no dollar cap) and let the usage limits stop work.
- **Forgejo** is not implemented yet.
- **Runner image** (`deploy/Containerfile.runner`, 4.4 GB) is Fedora with the
  agent CLIs and the toolchains the tuna-os repos build with: Rust via rustup,
  gcc/clang, the GTK 4, libadwaita, GStreamer and WebKitGTK headers, Go, Node,
  Python, headless LibreOffice and xvfb-run. Fedora rather than Debian because
  gtk-office-suite needs GTK 4.20+ and libadwaita 1.8+. It has no podman and
  no KVM; the worker prompt says so and asks for the part it can do, with CI
  confirming the rest. The `Publish images` workflow builds the GHCR daemon
  and runner images; see [`deploy/IMAGES.md`](deploy/IMAGES.md) for digest
  handling.
- **Build cache** (`[sandbox] cache_dir`): one host directory shared by every
  run, holding rustup toolchains, cargo crates and a target dir per repo, so a
  toolchain pin installs once and later builds are incremental. crux mounts it
  as `VenvEntryDir`, the one mount it labels `:z` (shared), because concurrent
  runs use it; an ordinary mount gets `:Z` and would lock the others out.

## Crux gotcha

`crux/sandbox.PodmanLauncher` passes env to podman **by name** (`--env K`),
so podman itself runs with the step's env. Never put `PATH`, `HOME`, `XDG_*`
or `TMPDIR` in a step's env; host variables podman needs go in
`agentstep.Host.EnvAllowlist`, which reaches the podman process but not the
container.

## Tests

```
GOWORK=off go test -race ./...                                  # fake forge, local git remote
LITE_REAL_CLAUDE=1 CLAUDE_CODE_OAUTH_TOKEN=... go test -run RealClaudeThroughProxy
LITE_REAL_PODMAN_IMAGE=ghcr.io/tuna-os/hive-lite-runner:testing CLAUDE_CODE_OAUTH_TOKEN=... go test -run RealClaudePodman
```

The suite asserts the exact list of forge writes on the happy path (one PR,
one review, one merge) so status spam cannot creep back in.

**The decider eval set** (`testdata/decider-eval/`) holds real items the decider fumbled, each
as the prompt inputs hive-lite builds (issue, comments with their author tags, why it is stuck,
PR and checks, runs used) and the rulings that would have been right. The model's judgement
cannot be tested with a fake agent, so the eval runs a real one and costs model calls:

```
HIVE_LITE_DECIDER_EVAL=1 HIVE_LITE_EVAL_AGENT='claude -p --model claude-opus-5-5 --tools ""' \
  go test -run 'TestDeciderEval$' -v -timeout 2h
```

It prints each case's ruling and a score. `HIVE_LITE_EVAL_RULES_FILE` swaps in other rules text
to compare prompts. `TestDeciderEvalFixtures` runs in the normal suite: every case loads and
builds a prompt that carries the rules it tests. Add a case when the decider fumbles a new way.

## Deploy (karnataka, rootless)

See `deploy/hive-lite.service` and `deploy/hive.toml.tuna-os`. It runs as a
`systemd --user` service beside the `hives` stack and shares nothing with
it: its own labels (`hive-lite/*`), ports `127.0.0.1:3107` (status) and
`:3108` (proxy), and state in `~/.local/share/hive-lite/hive.db`. It does
not follow the hives' bihar/karnataka failover lease.
