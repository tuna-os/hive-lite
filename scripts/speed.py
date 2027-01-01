#!/usr/bin/env python3
"""Outside speed and quality measure: hive-lite against the full hive.

Reads GitHub only, never hive-lite's own database, so either system can be
checked by anyone with read access. Both systems post as the same GitHub
Apps; the head branch tells them apart: hive-lite's PRs come from
`hive-lite/<issue>`, the full hive's from any other branch.

For each system and window it reports, over PRs the Apps authored:
  merged        PRs merged in the window, and per day
  cycle         median and p90 hours from PR opened to merged
  pr_size       median changed lines (additions+deletions) of merged PRs,
                upstream syncs and generated files included
  by_size       (--json) merged PRs and median cycle hours per size band
  closed_unmerged  PRs closed without a merge (wasted work)
  issues_closed issues a merged PR closed (via its closing keywords), and per
                day: the fairer throughput, since hive-lite ships an issue in
                several partial PRs where the full hive often used one
  reopened      of those, issues reopened after the merge (closed too early)
  human_touch   merged PRs a person committed to (rescued by hand)
  linked_rate   share of merged PRs whose body closes or refs an issue, or that
                GitHub lists as closing one
  closing_rate  share of merged PRs GitHub lists as closing an issue
  issue_to_merge_h_median  median hours from a closed issue opened to the merge
                of the PR that closed it (PRs that only ref an issue not counted)

Usage: speed.py [--since 2026-12-01] [--until 2026-12-19] [--split 2026-12-17T00:00Z] [--json] [--json-out FILE] [--daily] [--weekly] [--backlog] [--ci [--sample N] [--repo owner/name]...] [--stages] [--jobs --split T[..T] [--sample N]]
--daily prints one row per day and system: the trend. Reopens falling and
human touches staying near zero is hive-lite getting better.
--weekly is the same in rows of 7 days counted from --since; the last row may
be shorter.
--json-out FILE also writes the --json result to FILE, without reading GitHub
again; it goes with the system report, --stages and --jobs.
.github/workflows/speed.yml runs --weekly with --json-out over the four weeks
before today every Monday, or by hand over a given window; the numbers are in
the run's summary and `speed` artifact.
.github/workflows/speed-report.yml does the same for --stages over the last 7
days (by hand: `days`), with the JSON in the `speed-stages` artifact.
A call GitHub rate-limits waits for the limit's reset (a secondary limit: a
growing pause) and is retried; after 4 hours of waiting in all, the run fails.
--split compares the full hive before it with hive-lite after it, the fair
reading when one ran instead of the other. Without it, both systems are
counted over the whole window.
--backlog prints a UTC-dated snapshot of open issues and PRs in tunaOS and
tuna-desktop.

--ci prints one row per tuna-os repository for every PR merged in the window,
whoever wrote it: what its CI cost. It only reads.
  merged            PRs merged in the window
  merged_per_day    merged divided by the days in the window
  sampled           PRs the columns below are measured on (see --sample). A PR
                    whose head repository is gone (a deleted fork) is never one:
                    its runs cannot be told from others on a same-named branch.
                    With none sampled, the columns below have no value (None)
  no_ci             sampled PRs with no Actions run; they count as 0 below
  heads_per_pr      mean distinct PR head SHAs that got a pull_request,
                    pull_request_target or push run on the PR's branch, from
                    the PR's opening to its merge
  runner_min_per_pr mean summed job durations of those runs, all attempts, in
                    minutes, merge-queue runs not included
  queue_min_per_pr  the same for the PR's merge_group runs
  stale_base_reruns heads, after the first, that only merge the base branch into
                    the PR: a merge commit of the previous head and a commit of
                    the base branch that leaves the PR's added and removed lines
                    as they were. A total over the sampled PRs
  stale_base_min    runner-minutes of the runs on those heads, a total
  stale_after_failure  of the stale_base_reruns heads, those whose previous head
                    had a run that concluded failure: the branch was updated
                    after CI failed. A total
  stale_after_failure_then_fix  of those, the ones followed by at least one head
                    that is not itself such a base merge: the update was not
                    enough. A total
For these two: only merged PRs are counted, so updates on PRs that were closed or
are still open are not seen; a later conflict round counts as a fix; PaC failures
are not seen; a later head counts only if it got a run; and a run shows the
conclusion of its latest attempt, so a failure that a re-run turned green is not
seen.
Not counted: Tekton/PaC and every other CI outside GitHub Actions; skipped and
unfinished jobs; jobs that never got a runner, such as one cancelled while
queued (their times are queue wait), though their run's head still counts; runs made after the merge or by other events (comments,
workflow_run, schedules); billing multipliers and rounding. A base merge that
was rebased, or pushed together with other commits, is not seen as stale-base.
A merge-queue run of a group goes to the PR its branch names. GitHub lists at
most 300 files of a diff; changes past them are not compared.
--sample N measures at most N PRs per repository, spread evenly over the merge
times (0, the default, measures all). merged and merged_per_day always count
every PR. A full run costs one request per PR and one per run, against GitHub's
limit of 5000 per hour.
--repo owner/name (repeatable) limits the rows and the per-PR requests to those
repositories; the search for merged PRs still covers all of tuna-os.
.github/workflows/ci-cost.yml runs --ci --json over the repositories it names
every Tuesday for the last 7 days, or by hand (`since`, `until`, `sample`, and
`repo` for one of those repositories only); the
JSON is in the run's summary and `ci-cost` artifact.

--stages prints where PR age accumulates: one row per tuna-os repository and ISO
week (UTC, by merge time) for every PR merged in the window, whoever wrote it.
Each cell is the median hours and, in brackets, the PRs measured out of the PRs
merged. The stages follow each other from PR opened to merged:
  fix_rounds       opened to the final head's push (its first check suite); 0
                   when the PR was opened with its final head
  ci_queue         to the first check run starting on the final head
  ci_run           to the last check run on it completing, required or not.
                   Left out: skipped runs, check suites made after the merge, and
                   runs that started after the merge when the same check in the
                   same suite had completed before it (a re-run)
  review_after_ci  to the first approval of the final head; 0 when it came before
                   CI finished. An approval is a GitHub APPROVED review, or a
                   bot's review that begins with hive-lite's APPROVE or review
                   quorum line and whose workflow security review, if any, did
                   not request changes. A decider's MERGE ruling is a comment,
                   not a review, and is not seen
  ready_idle       CI finished and approved, until queued or merged
  merge_queue      first queued (on the final head) to merged; 0 if never queued
A stage that ends after the PR was queued or merged is cut there. A boundary
GitHub does not give (no check suite, no finished check run, one still
unfinished or not yet started, an unfinished Actions workflow with no check run,
no approval before the merge, a list too long to read whole) makes the stages that
need it unavailable for that PR: they are left out of the median, never
estimated, so compare the counts before comparing medians. When the queue time
is not known (more queue events than were read, or a queue event and no known
final push), only fix_rounds can be measured. Commit statuses are not check runs and are not seen. The
"largest" wait is the stage with the highest median; the last line takes the
medians over all PRs.
Long poles, per row and over all PRs: of the PRs with a measurable ci_run, the
check run on the final head (as in ci_run) that completed last. The 3 check
names most often last are kept, with:
  last             PRs where it completed last
  late start       median hours from the first check run's start to its start
                   (a needs: chain or waiting for a runner)
  run              median hours from its start to its completion
  after queue/merge  those completed after the PR was queued or merged: the PR
                   did not wait for them
Over all PRs, checks of the same name in different repositories are one.

--jobs times tuna-desktop's check, check-scripts and ci-gate jobs before and
after a change. --split is its merge time; FIRST..LAST for several merges, and
what falls between them is in neither period. --since defaults to 7 days before
the split, --until to 7 days after it, or now. Per period and event
(pull_request, merge_group), over successful runs of ci.yml created in it:
  duration       median minutes from a job's start to its completion
  start delay    median minutes from the run's (latest attempt's) start to the
                 job's, so it includes a needs: wait. Jobs kept from an earlier
                 attempt are left out
  check steps    the 5 steps of check with the highest median minutes
--sample N reads the jobs of at most N runs per period and event, spread evenly
(0, the default, reads all; one request per run). Beside them: the --stages
medians ci_run, merge_queue and cycle_h over the repository's PRs merged in the
period, with the W52 values of speed-baseline-2026-12-25.md. A PR merged just
after the split may have run its CI before it.
.github/workflows/speed-report.yml runs this instead of --stages when started by
hand with `split`; the JSON is in the `speed-jobs` artifact.
"""
import argparse, json, re, statistics, subprocess, sys, time
from datetime import datetime, timedelta, timezone
from urllib.parse import quote

APPS = ["hanthor-hive-agent", "tuna-reef-hive"]
# Upper bounds, inclusive; 200 is the worker's split-or-justify limit.
BANDS = [("0-50", 50), ("51-200", 200), ("201-500", 500), ("501+", float("inf"))]
Q = """query($q:String!,$after:String){search(query:$q,type:ISSUE,first:50,after:$after){
 pageInfo{hasNextPage endCursor}
 nodes{... on PullRequest{number headRefName body createdAt mergedAt closedAt merged additions deletions repository{nameWithOwner}
  commits(last:30){nodes{commit{author{user{login}} committer{user{login}}}}}
  closingIssuesReferences(first:10){nodes{id number createdAt repository{nameWithOwner}}}}}}}"""
# Asked apart from Q: nested under each PR's issues they made a page cost 6
# points, not 1, of the 1,000 an hour a workflow's GITHUB_TOKEN gets.
REOPENS_Q = """query{nodes(ids:%s){... on Issue{id
 timelineItems(last:20,itemTypes:[REOPENED_EVENT]){nodes{... on ReopenedEvent{createdAt}}}}}}"""


def gql(q, after=None):
    args = ["graphql", "-f", "query=" + Q, "-f", "q=" + q]
    if after:
        args += ["-f", "after=" + after]
    return api(args)["data"]["search"]


def prs(app, since, until):
    """Every PR the App authored that was closed, merged or not, in the window:
    all that measure() counts. Search returns at most 1000 per query, so the window is cut by day."""
    out, day = [], since
    while day < until:
        nxt = min(until, day + timedelta(days=1))
        q = f"org:tuna-os is:pr author:app/{app} closed:{day:%Y-%m-%dT%H:%M:%SZ}..{nxt:%Y-%m-%dT%H:%M:%SZ}"
        after = None
        while True:
            s = gql(q, after)
            out += [n for n in s["nodes"] if n]
            if not s["pageInfo"]["hasNextPage"]:
                break
            after = s["pageInfo"]["endCursor"]
        day = nxt
    return out


def add_reopens(merged):
    """Give every issue the merged PRs closed its reopen events."""
    issues = {}
    for p in merged:
        for i in p["closingIssuesReferences"]["nodes"]:
            issues.setdefault(i["id"], []).append(i)
    ids = list(issues)
    for at in range(0, len(ids), 100):
        batch = ids[at:at + 100]
        nodes = api(["graphql", "-f", "query=" + REOPENS_Q % json.dumps(batch)])["data"]["nodes"]
        found = {n["id"]: n["timelineItems"] for n in nodes if n}
        for key in batch:
            for i in issues[key]:
                i["timelineItems"] = found.get(key, {"nodes": []})


def ts(s):
    return datetime.fromisoformat(s.replace("Z", "+00:00")) if s else None


def system(pr):
    return "hive-lite" if pr["headRefName"].startswith("hive-lite/") else "hive"


def pct(xs, p):
    xs = sorted(xs)
    return round(xs[min(len(xs) - 1, int(len(xs) * p))], 2) if xs else None


ISSUE_LINK = re.compile(r"\b(?:refs?|close[sd]?|fix(?:e[sd])?|resolve[sd]?):?\s+"
                        r"(?:(?:[\w.-]+/[\w.-]+)?#|https://github\.com/[\w.-]+/[\w.-]+/issues/)\d+", re.I)


def size(pr):
    return pr["additions"] + pr["deletions"]


def cycle_h(pr):
    return (ts(pr["mergedAt"]) - ts(pr["createdAt"])).total_seconds() / 3600


def median(xs):
    return round(statistics.median(xs), 2) if xs else None


def measure(rows, start, end):
    days = max((end - start).total_seconds() / 86400, 1e-9)
    merged = [p for p in rows if p["merged"] and start <= ts(p["mergedAt"]) < end]
    unmerged = [p for p in rows if not p["merged"] and p["closedAt"] and start <= ts(p["closedAt"]) < end]
    cycle = [cycle_h(p) for p in merged]
    by_size, low = {}, 0
    for band, high in BANDS:
        hours = [cycle_h(p) for p in merged if low <= size(p) <= high]
        by_size[band] = {"merged": len(hours), "cycle_h_median": median(hours)}
        low = high + 1
    closed = reopened = touched = linked = closing = 0
    to_merge = []
    for p in merged:
        logins = {c["commit"][k]["user"]["login"] for c in p["commits"]["nodes"] for k in ("author", "committer")
                  if c["commit"][k] and c["commit"][k]["user"]}
        if logins - {"web-flow"} - {a + "[bot]" for a in APPS} - set(APPS):
            touched += 1
        issues = p["closingIssuesReferences"]["nodes"]
        closing += bool(issues)
        linked += bool(issues or ISSUE_LINK.search(p.get("body") or ""))
        for i in issues:
            closed += 1
            to_merge.append((ts(p["mergedAt"]) - ts(i["createdAt"])).total_seconds() / 3600)
            if any(ts(e["createdAt"]) > ts(p["mergedAt"]) for e in i["timelineItems"]["nodes"] if e):
                reopened += 1
    return {"window": f"{start:%Y-%m-%dT%H:%MZ}..{end:%Y-%m-%dT%H:%MZ}", "days": round(days, 2),
            "merged": len(merged), "merged_per_day": round(len(merged) / days, 1),
            "cycle_h_median": median(cycle), "cycle_h_p90": pct(cycle, 0.9),
            "pr_size_median": median([size(p) for p in merged]), "by_size": by_size,
            "closed_unmerged": len(unmerged), "issues_closed": closed, "issues_closed_per_day": round(closed / days, 1),
            "reopened": reopened, "reopen_rate": round(reopened / closed, 3) if closed else None, "human_touch": touched,
            "linked_rate": round(linked / len(merged), 3) if merged else None,
            "closing_rate": round(closing / len(merged), 3) if merged else None,
            "issue_to_merge_h_median": median(to_merge)}


MERGED_Q = """query($q:String!,$after:String){search(query:$q,type:ISSUE,first:100,after:$after){
 issueCount pageInfo{hasNextPage endCursor}
 nodes{... on PullRequest{number headRefName baseRefName createdAt mergedAt
  repository{nameWithOwner} headRepository{nameWithOwner}}}}}"""
CI_EVENTS = ("pull_request", "pull_request_target", "push")
QUEUE_BRANCH = re.compile(r"^gh-readonly-queue/(.+)/pr-(\d+)-[0-9a-f]+$")


def stamp(t):
    return f"{t:%Y-%m-%dT%H:%M:%SZ}"


RATE_LIMITED = re.compile(r"rate limit|HTTP 429|submitted too quickly", re.I)
MAX_WAIT_S = 4 * 3600  # in all; below speed-report.yml's job timeout
waited = 0


def wait_for_limit(resource, pause, error):
    """Sleep until resource's limit resets; pause seconds when it is not used up (a secondary limit)."""
    global waited
    r = subprocess.run(["gh", "api", "rate_limit"], capture_output=True, text=True)
    limit = json.loads(r.stdout)["resources"][resource] if r.returncode == 0 else None
    if limit and limit["remaining"] == 0:
        delay = max(limit["reset"] - time.time(), 0) + 5
    else:
        delay, pause = pause, min(pause * 2, 900)
    if waited + delay > MAX_WAIT_S:
        sys.exit(f"gh api: rate limit still hit after waiting {waited:.0f}s: {error[:300]}")
    print(f"gh api: {resource} rate limit, waiting {delay:.0f}s", file=sys.stderr, flush=True)
    time.sleep(delay)
    waited += delay
    return pause


def api(args, missing_ok=False):
    """`gh api` output as JSON; None for a 404 or 422 when missing_ok."""
    failures, pause = 0, 60
    while failures < 3:
        r = subprocess.run(["gh", "api", *args], capture_output=True, text=True)
        if r.returncode == 0:
            return json.loads(r.stdout)
        if missing_ok and ("HTTP 404" in r.stderr or "HTTP 422" in r.stderr):
            return None
        if RATE_LIMITED.search(r.stderr):
            pause = wait_for_limit("graphql" if args[0] == "graphql" else "core", pause, r.stderr)
        else:
            failures += 1
    sys.exit("gh api failed: " + r.stderr[:300])


def merged_prs(since, until, gql_query=MERGED_Q, scope="org:tuna-os"):
    """Every PR merged in [since, until), halving the window past search's 1000."""
    query = f"{scope} is:pr is:merged merged:{stamp(since)}..{stamp(until)}"
    out, after = {}, None
    while True:
        args = ["graphql", "-f", "query=" + gql_query, "-f", "q=" + query]
        if after:
            args += ["-f", "after=" + after]
        s = api(args)["data"]["search"]
        if s["issueCount"] > 1000 and until - since > timedelta(minutes=1):
            mid = since + (until - since) / 2
            return list({(p["repository"]["nameWithOwner"], p["number"]): p
                         for p in merged_prs(since, mid, gql_query, scope) + merged_prs(mid, until, gql_query, scope)}.values())
        for p in s["nodes"]:
            if p and since <= ts(p["mergedAt"]) < until:
                out[(p["repository"]["nameWithOwner"], p["number"])] = p
        if not s["pageInfo"]["hasNextPage"]:
            return list(out.values())
        after = s["pageInfo"]["endCursor"]


def pages(path, key):
    return [x for page in api(["--paginate", "--slurp", path]) for x in page[key]]


def queue_runs(repo, since, until, listing="actions/runs?event=merge_group"):
    """The repository's merge_group runs (or listing's), halving the window past the API's 1000."""
    path = f"repos/{repo}/{listing}&created={stamp(since)}..{stamp(until)}&per_page=100"
    res = api(["--paginate", "--slurp", path])
    if res[0]["total_count"] >= 1000 and until - since > timedelta(minutes=1):
        mid = since + (until - since) / 2
        return list({r["id"]: r for r in queue_runs(repo, since, mid, listing) + queue_runs(repo, mid, until, listing)}.values())
    return [r for page in res for r in page["workflow_runs"]]


def minutes(repo, run):
    jobs = pages(f"repos/{repo}/actions/runs/{run['id']}/jobs?filter=all&per_page=100", "jobs")
    # A re-run of failed jobs lists the others again with their old times.
    spans = {(j["name"], j["started_at"], j["completed_at"]) for j in jobs
             if j["conclusion"] != "skipped" and j["started_at"] and j["completed_at"]
             # no runner and no steps: it never ran, and the span is its wait
             and (j["runner_id"] or j["steps"])}
    return sum(max((ts(end) - ts(start)).total_seconds(), 0) for _, start, end in spans) / 60


def changes(repo, base, head):
    """What head adds to base: per file, the added and removed lines."""
    c = api([f"repos/{repo}/compare/{base}...{head}"], missing_ok=True)
    if c is None:
        return None
    return {f["filename"]: (f["status"], [line for line in f["patch"].splitlines() if line[:1] in ("+", "-")]
                            if "patch" in f else f["sha"]) for f in c["files"]}


def base_merge_only(repo, base_ref, previous, head):
    commit = api([f"repos/{repo}/commits/{head}"], missing_ok=True)
    parents = [p["sha"] for p in commit["parents"]] if commit else []
    if len(parents) != 2 or parents[0] != previous:
        return False
    on_base = api([f"repos/{repo}/compare/{quote(base_ref)}...{parents[1]}"], missing_ok=True)
    if not on_base or on_base["status"] not in ("behind", "identical"):
        return False
    before = changes(repo, parents[1], previous)
    return before is not None and before == changes(repo, parents[1], head)


def pr_ci(repo, pr, queued):
    opened, merged = ts(pr["createdAt"]) - timedelta(minutes=1), ts(pr["mergedAt"]) + timedelta(minutes=1)
    head_repo = pr["headRepository"]["nameWithOwner"]
    runs = pages(f"repos/{repo}/actions/runs?branch={quote(pr['headRefName'], safe='')}"
                 f"&created={stamp(opened)}..{stamp(merged)}&per_page=100", "workflow_runs")
    runs = sorted((r for r in runs if r["event"] in CI_EVENTS and opened <= ts(r["created_at"]) <= merged
                   and (r["head_repository"] or {}).get("full_name") == head_repo),
                  key=lambda r: (ts(r["created_at"]), r["id"]))
    heads = {}
    for r in runs:
        heads[r["head_sha"]] = heads.get(r["head_sha"], 0) + minutes(repo, r)
    order = list(heads)
    stale = [h for previous, h in zip(order, order[1:]) if base_merge_only(repo, pr["baseRefName"], previous, h)]
    failed = {r["head_sha"] for r in runs if r.get("conclusion") == "failure"}
    after_failure = [i for i in range(1, len(order)) if order[i] in stale and order[i - 1] in failed]
    then_fix = sum(any(h not in stale for h in order[i + 1:]) for i in after_failure)
    queue = 0
    for r in queued:
        m = QUEUE_BRANCH.match(r["head_branch"])
        if m and m[1] == pr["baseRefName"] and int(m[2]) == pr["number"] and opened <= ts(r["created_at"]) <= merged:
            queue += minutes(repo, r)
    return {"heads": len(heads), "min": sum(heads.values()), "queue": queue,
            "stale": len(stale), "stale_min": sum(heads[h] for h in stale),
            "after_failure": len(after_failure), "then_fix": then_fix}


def ci_measure(since, until, sample, only=()):
    repos, only = {}, {r.lower() for r in only}
    for p in merged_prs(since, until):
        name = p["repository"]["nameWithOwner"]
        if not only or name.lower() in only:
            repos.setdefault(name, []).append(p)
    days = max((until - since).total_seconds() / 86400, 1e-9)
    res = {}
    for repo, merged in sorted(repos.items()):
        merged.sort(key=lambda p: (ts(p["mergedAt"]), p["number"]))
        # Runs are found by branch name: without the head repository, not by PR.
        known = [p for p in merged if p["headRepository"]]
        n = min(sample, len(known)) if sample else len(known)
        picked = [known[i * len(known) // n] for i in range(n)]
        queued = queue_runs(repo, min(ts(p["createdAt"]) for p in picked), until) if picked else []
        got = [pr_ci(repo, p, queued) for p in picked]
        total = {k: sum(g[k] for g in got) for k in
                 ("heads", "min", "queue", "stale", "stale_min", "after_failure", "then_fix")}

        def mean(key, digits):
            return round(total[key] / n, digits) if n else None

        res[repo] = {"merged": len(merged), "merged_per_day": round(len(merged) / days, 1), "sampled": n,
                     "no_ci": sum(not g["heads"] for g in got), "heads_per_pr": mean("heads", 2),
                     "runner_min_per_pr": mean("min", 1), "queue_min_per_pr": mean("queue", 1),
                     "stale_base_reruns": total["stale"] if n else None,
                     "stale_base_min": round(total["stale_min"], 1) if n else None,
                     "stale_after_failure": total["after_failure"] if n else None,
                     "stale_after_failure_then_fix": total["then_fix"] if n else None}
    return {"window": f"{since:%Y-%m-%dT%H:%MZ}..{until:%Y-%m-%dT%H:%MZ}", "days": round(days, 2), "repositories": res}


STAGES_Q = """query($q:String!,$after:String){search(query:$q,type:ISSUE,first:20,after:$after){
 issueCount pageInfo{hasNextPage endCursor}
 nodes{... on PullRequest{number createdAt mergedAt repository{nameWithOwner}
  reviews(first:100){nodes{state body submittedAt author{__typename} commit{oid}}}
  timelineItems(first:50,itemTypes:[ADDED_TO_MERGE_QUEUE_EVENT]){pageInfo{hasNextPage} nodes{... on AddedToMergeQueueEvent{createdAt}}}
  commits(last:1){nodes{commit{oid checkSuites(first:50){pageInfo{hasNextPage}
   nodes{createdAt status workflowRun{id} checkRuns(first:50,filterBy:{checkType:ALL}){pageInfo{hasNextPage}
    nodes{name startedAt completedAt conclusion}}}}}}}}}}}"""
STAGES = ("fix_rounds", "ci_queue", "ci_run", "review_after_ci", "ready_idle", "merge_queue")
# The first words of the reviews hive-lite posts (reviewer.go, quorum.go).
APPROVE_LINES = ("\u2705 **hive-lite review: APPROVE**", "\U0001f510 **hive-lite review quorum: APPROVE**")
# The security review's section, appended below an approving first review.
SECURITY_REJECTED = "\n\n---\n\U0001f501 **hive-lite workflow security review: REQUEST_CHANGES**"


def approves(review):
    if review["state"] == "APPROVED":
        return True
    body = review["body"]
    return ((review["author"] or {}).get("__typename") == "Bot" and body.startswith(APPROVE_LINES)
            and SECURITY_REJECTED not in body)


def check_runs(suites, merged):
    """The check runs that are the PR's CI: not skipped, and not a re-run after
    the merge of a check that had finished before it."""
    out = []
    for s in suites:
        runs = [r for r in s["checkRuns"]["nodes"] if r["conclusion"] != "SKIPPED"]
        # A re-run stays in its check suite, under the same name.
        finished = {r["name"] for r in runs if r["completedAt"] and ts(r["completedAt"]) <= merged}
        out += [r for r in runs
                if not (r["name"] in finished and r["startedAt"] and ts(r["startedAt"]) > merged)]
    return out


def stage_hours(pr):
    """Hours the merged PR spent in each stage; None where GitHub does not say."""
    opened, merged = ts(pr["createdAt"]), ts(pr["mergedAt"])
    head = pr["commits"]["nodes"][-1]["commit"]
    suites = head["checkSuites"]
    all_suites = suites is not None and not suites["pageInfo"]["hasNextPage"]
    suites = suites["nodes"] if suites else []
    pushed = min((ts(s["createdAt"]) for s in suites), default=None) if all_suites else None
    if pushed and pushed > merged:
        pushed = None
    start = done = None
    if pushed and all(s["checkRuns"] and not s["checkRuns"]["pageInfo"]["hasNextPage"] for s in suites):
        # A suite made after the merge (a workflow on the PR closing) is not its CI.
        before = [s for s in suites if ts(s["createdAt"]) <= merged]
        runs = check_runs(before, merged)
        start = min((ts(r["startedAt"]) for r in runs if r["startedAt"]), default=None)
        # A workflow with no check run yet has not finished. Other apps leave
        # empty suites queued for good, so only Actions workflows count.
        waiting = any(s["workflowRun"] and s["status"] != "COMPLETED" and not s["checkRuns"]["nodes"]
                      for s in before)
        if not waiting and all(r["completedAt"] for r in runs):
            done = max((ts(r["completedAt"]) for r in runs), default=None)
    approved = min((ts(r["submittedAt"]) for r in pr["reviews"]["nodes"]
                    if (r["commit"] or {}).get("oid") == head["oid"] and r["submittedAt"]
                    and ts(r["submittedAt"]) <= merged and approves(r)), default=None)
    ready = max(done, approved) if done and approved else None
    events = [t for t in (ts(e["createdAt"]) for e in pr["timelineItems"]["nodes"]) if t <= merged]
    # Without the final push's time an event may belong to an earlier head.
    queue_known = not pr["timelineItems"]["pageInfo"]["hasNextPage"] and bool(pushed or not events)
    queued = min((t for t in events if pushed and t >= pushed), default=None)
    end = queued or merged
    # Each boundary lies between the one before it and the queue (or merge).
    points, last = [opened], opened
    for t in (pushed, start, done, ready):
        if t:
            t = last = min(max(t, last), end)
        points.append(t)
    points.append(end)
    res = {name: (b - a).total_seconds() / 3600 if a and b else None
           for name, a, b in zip(STAGES, points, points[1:])}
    res["merge_queue"] = (merged - end).total_seconds() / 3600
    if not queue_known:
        res.update({name: None for name in STAGES if name != "fix_rounds"})
    return res


def long_pole(pr):
    """The check run on the final head that completed last, for a PR with a measurable ci_run; else None."""
    if stage_hours(pr)["ci_run"] is None:
        return None
    merged = ts(pr["mergedAt"])
    suites = pr["commits"]["nodes"][-1]["commit"]["checkSuites"]["nodes"]
    pushed = min(ts(s["createdAt"]) for s in suites)
    runs = check_runs([s for s in suites if ts(s["createdAt"]) <= merged], merged)
    start = min(ts(r["startedAt"]) for r in runs if r["startedAt"])
    last = max(runs, key=lambda r: ts(r["completedAt"]))
    started, completed = ts(last["startedAt"]), ts(last["completedAt"])
    queued = min((t for t in (ts(e["createdAt"]) for e in pr["timelineItems"]["nodes"])
                  if pushed <= t <= merged), default=merged)
    return {"name": last["name"],
            "late_start_h": (started - start).total_seconds() / 3600 if started else None,
            "duration_h": (completed - started).total_seconds() / 3600 if started else None,
            "after": completed > queued}


def long_poles(prs):
    """The 3 check names that most often completed last."""
    names = {}
    for pole in filter(None, map(long_pole, prs)):
        names.setdefault(pole["name"], []).append(pole)
    return [{"name": name, "last": len(poles),
             "late_start_h_median": median([p["late_start_h"] for p in poles if p["late_start_h"] is not None]),
             "duration_h_median": median([p["duration_h"] for p in poles if p["duration_h"] is not None]),
             "after_queue_or_merge": sum(p["after"] for p in poles)}
            for name, poles in sorted(names.items(), key=lambda kv: (-len(kv[1]), kv[0]))[:3]]


def stage_summary(prs):
    hours = [stage_hours(p) for p in prs]
    stages = {}
    for name in STAGES:
        known = [h[name] for h in hours if h[name] is not None]
        stages[name] = {"median_h": round(statistics.median(known), 2) if known else None,
                        "available": len(known), "unavailable": len(hours) - len(known)}
    seen = [n for n in STAGES if stages[n]["median_h"]]
    cycle = [(ts(p["mergedAt"]) - ts(p["createdAt"])).total_seconds() / 3600 for p in prs]
    return {"merged": len(prs), "cycle_h_median": round(statistics.median(cycle), 2) if cycle else None,
            "stages": stages, "largest": max(seen, key=lambda n: stages[n]["median_h"]) if seen else None,
            "long_poles": long_poles(prs)}


def stages_measure(since, until):
    merged = merged_prs(since, until, STAGES_Q)
    groups = {}
    for p in merged:
        year, week, _ = ts(p["mergedAt"]).astimezone(timezone.utc).isocalendar()
        groups.setdefault((p["repository"]["nameWithOwner"], f"{year}-W{week:02d}"), []).append(p)
    total = stage_summary(merged)
    return {"window": f"{since:%Y-%m-%dT%H:%MZ}..{until:%Y-%m-%dT%H:%MZ}",
            "rows": [{"repository": repo, "week": week, **stage_summary(prs)}
                     for (repo, week), prs in sorted(groups.items())],
            "largest": total["largest"], "long_poles": total["long_poles"]}


JOBS_REPO = "tuna-os/tuna-desktop"
JOB_NAMES = ("check", "check-scripts", "ci-gate")
# tuna-desktop's row of speed-baseline-2026-12-25.md.
W52 = {"ci_run": 0.24, "merge_queue": 0.27, "cycle_h": 1.25}


def span_min(start, end):
    return (ts(end) - ts(start)).total_seconds() / 60


def event_jobs(event, since, until, sample):
    """JOB_NAMES' timings and check's slowest steps over the event's successful CI runs."""
    listing = f"actions/workflows/ci.yml/runs?event={event}&status=success"
    # The created filter includes both ends; the period does not include its end.
    runs = sorted(queue_runs(JOBS_REPO, since, until - timedelta(seconds=1), listing),
                  key=lambda r: (r["run_started_at"], r["id"]))
    n = min(sample, len(runs)) if sample else len(runs)
    durations, delays, steps = {k: [] for k in JOB_NAMES}, {k: [] for k in JOB_NAMES}, {}
    for run in (runs[i * len(runs) // n] for i in range(n)):
        for j in pages(f"repos/{JOBS_REPO}/actions/runs/{run['id']}/jobs?filter=latest&per_page=100", "jobs"):
            if (j["name"] not in JOB_NAMES or j["conclusion"] != "success"
                    or ts(j["started_at"]) < ts(run["run_started_at"])):
                continue
            durations[j["name"]].append(span_min(j["started_at"], j["completed_at"]))
            delays[j["name"]].append(span_min(run["run_started_at"], j["started_at"]))
            if j["name"] == "check":
                for step in j["steps"]:
                    if step["conclusion"] != "skipped" and step["started_at"] and step["completed_at"]:
                        steps.setdefault(step["name"], []).append(span_min(step["started_at"], step["completed_at"]))
    slowest = sorted(steps.items(), key=lambda kv: (-statistics.median(kv[1]), kv[0]))[:5]
    return {"runs": len(runs), "sampled": n,
            "jobs": {k: {"measured": len(durations[k]), "duration_min_median": median(durations[k]),
                         "start_delay_min_median": median(delays[k])} for k in JOB_NAMES},
            "check_steps": [{"name": name, "measured": len(xs), "duration_min_median": median(xs)}
                            for name, xs in slowest]}


def jobs_measure(periods, sample):
    res = {"repository": JOBS_REPO, "w52": W52, "periods": {}}
    for label, (since, until) in periods.items():
        stages = stage_summary(merged_prs(since, until, STAGES_Q, "repo:" + JOBS_REPO))
        res["periods"][label] = {
            "window": f"{since:%Y-%m-%dT%H:%MZ}..{until:%Y-%m-%dT%H:%MZ}",
            "stages": {"merged": stages["merged"], "cycle_h_median": stages["cycle_h_median"],
                       **{k: {f: stages["stages"][k][f] for f in ("median_h", "available")}
                          for k in ("ci_run", "merge_queue")}},
            "events": {e: event_jobs(e, since, until, sample) for e in ("pull_request", "merge_group")}}
    return res


def print_jobs(res):
    def show(x):
        return "-" if x is None else str(x)

    periods = res["periods"]
    print(f"{res['repository']}")
    for label, p in periods.items():
        print(f"{label} {p['window']}, {p['stages']['merged']} PRs merged")
    print(f"\n{'median hours':<12} {'W52':>6} " + " ".join(f"{label + ' (PRs)':>14}" for label in periods))
    for name, w52 in res["w52"].items():
        cells = []
        for p in periods.values():
            s = p["stages"]
            value, n = ((s["cycle_h_median"], s["merged"]) if name == "cycle_h"
                        else (s[name]["median_h"], s[name]["available"]))
            cells.append(f"{show(value)} ({n})")
        print(f"{name:<12} {w52:>6} " + " ".join(f"{c:>14}" for c in cells))
    print("\nsuccessful ci.yml runs, median minutes")
    print(f"{'period':<7} {'event':<13} {'job':<14} {'measured':>8} {'duration':>9} {'start delay':>12}")
    for label, p in periods.items():
        for event, e in p["events"].items():
            for job, m in e["jobs"].items():
                print(f"{label:<7} {event:<13} {job:<14} {m['measured']:>8} {show(m['duration_min_median']):>9} "
                      f"{show(m['start_delay_min_median']):>12}")
    print("\nslowest steps of check, median minutes")
    for label, p in periods.items():
        for event, e in p["events"].items():
            print(f"{label} {event} ({e['sampled']} of {e['runs']} runs read)")
            for step in e["check_steps"]:
                print(f"  {step['duration_min_median']:>7}  {step['name']} ({step['measured']})")


def open_backlog(repo):
    endpoint = f"repos/{repo}/issues?state=open&per_page=100"
    items = [item for page in api(["--paginate", "--slurp", endpoint]) for item in page]
    return (
        sum("pull_request" not in item for item in items),
        sum("pull_request" in item for item in items),
    )


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    now = datetime.now(timezone.utc)
    ap.add_argument("--since")
    ap.add_argument("--until")
    ap.add_argument("--split")
    ap.add_argument("--jobs", action="store_true", help="tuna-desktop's check, check-scripts and ci-gate before and after --split")
    ap.add_argument("--json", action="store_true")
    ap.add_argument("--daily", action="store_true", help="one row per UTC day, per system: the trend (is quality improving?)")
    ap.add_argument("--weekly", action="store_true", help="like --daily, in rows of 7 days from --since")
    ap.add_argument("--backlog", action="store_true", help="open issue and PR counts for tunaOS and tuna-desktop")
    ap.add_argument("--ci", action="store_true", help="per repository: heads and runner-minutes per merged PR, stale-base reruns")
    ap.add_argument("--sample", type=int, default=0, help="with --ci: measure at most N PRs per repository; with --jobs: N runs per period and event")
    ap.add_argument("--repo", action="append", default=[], metavar="OWNER/NAME",
                    help="with --ci: measure only this repository (repeatable)")
    ap.add_argument("--stages", action="store_true", help="per repository and week: median hours in each stage of a PR's life")
    ap.add_argument("--json-out", metavar="FILE", help="also write what --json prints to FILE, from the same fetch")
    a = ap.parse_args()
    if a.json_out and (a.backlog or a.ci):
        ap.error("--json-out does not combine with --backlog or --ci")
    if a.jobs and (not a.split or a.daily or a.weekly or a.backlog or a.ci or a.stages):
        ap.error("--jobs needs --split and combines only with --since, --until, --sample, --json and --json-out")
    if a.stages and (a.split or a.daily or a.weekly or a.backlog or a.ci):
        ap.error("--stages combines only with --since, --until, --json and --json-out")
    if a.ci and (a.split or a.daily or a.weekly or a.backlog):
        ap.error("--ci combines only with --since, --until, --json, --sample and --repo")
    if a.sample < 0 or (a.sample and not (a.ci or a.jobs)):
        ap.error("--sample takes a positive number and needs --ci or --jobs")
    if a.repo and not a.ci:
        ap.error("--repo needs --ci")
    def moment(s):
        return ts(s if "T" in s else s + "T00:00:00Z")

    if a.jobs:
        first, _, last = a.split.partition("..")
        first, last = moment(first), moment(last or first)
        since = moment(a.since) if a.since else first - timedelta(days=7)
        until = moment(a.until) if a.until else min(now.replace(microsecond=0), last + timedelta(days=7))
        if not since < first <= last < until:
            ap.error("--jobs needs since < split < until")
        res = jobs_measure({"before": (since, first), "after": (last, until)}, a.sample)
        report = json.dumps(res, indent=1)
        if a.json_out:
            with open(a.json_out, "w") as f:
                print(report, file=f)
        if a.json:
            print(report)
        else:
            print_jobs(res)
        return
    since = moment(a.since or "2026-12-01")
    until = moment(a.until or now.strftime("%Y-%m-%dT%H:%M:%SZ"))
    if a.backlog:
        print(f"UTC date: {now:%Y-%m-%d}")
        print(f"{'repository':<20} {'open issues':<12} open PRs")
        for repo in ("tuna-os/tunaOS", "tuna-os/tuna-desktop"):
            issues, pull_requests = open_backlog(repo)
            print(f"{repo:<20} {issues:<12} {pull_requests}")
        return
    if a.stages:
        res = stages_measure(since, until)
        report = json.dumps(res, indent=1)
        if a.json_out:
            with open(a.json_out, "w") as f:
                print(report, file=f)
        if a.json:
            print(report)
            return
        print(f"window {res['window']}, median hours (PRs measured/merged)")
        width = max([len("repository"), *(len(r["repository"]) for r in res["rows"])])
        cols = ["merged", "cycle_h_median", *STAGES]
        print(f"{'repository':<{width}}  week      " + "  ".join(f"{c:>15}" for c in cols) + "  largest")
        for r in res["rows"]:
            cells = [r["merged"], r["cycle_h_median"]]
            cells += [f"{'-' if s['median_h'] is None else s['median_h']}({s['available']}/{r['merged']})"
                      for s in r["stages"].values()]
            print(f"{r['repository']:<{width}}  {r['week']}  " + "  ".join(f"{c!s:>15}" for c in cells)
                  + f"  {r['largest'] or '-'}")
        print("long poles (check runs that completed last on the final head), median hours")
        groups = [(f"{r['repository']} {r['week']}", r["long_poles"]) for r in res["rows"]]
        for group, poles in [*groups, ("all", res["long_poles"])]:
            for p in poles:
                late, run = ("-" if h is None else h for h in (p["late_start_h_median"], p["duration_h_median"]))
                print(f"  {group}: {p['name']}: last on {p['last']}, late start {late}, run {run}, "
                      f"after queue/merge {p['after_queue_or_merge']}")
        print(f"largest observed wait: {res['largest'] or '-'}")
        return
    if a.ci:
        res = ci_measure(since, until, a.sample, a.repo)
        if a.json:
            print(json.dumps(res, indent=1))
            return
        cols = ["merged", "merged_per_day", "sampled", "no_ci", "heads_per_pr", "runner_min_per_pr",
                "queue_min_per_pr", "stale_base_reruns", "stale_base_min", "stale_after_failure",
                "stale_after_failure_then_fix"]
        print(f"window {res['window']} ({res['days']} days)")
        width = max([len("repository"), *map(len, res["repositories"])])
        print(f"{'repository':<{width}}  " + "  ".join(cols))
        for repo, m in res["repositories"].items():
            print(f"{repo:<{width}}  " + "  ".join(f"{m[c]!s:>{len(c)}}" for c in cols))
        return
    rows, seen = [], set()
    for app in APPS:
        for p in prs(app, since, until):
            k = (p["repository"]["nameWithOwner"], p["number"])
            if k not in seen:
                seen.add(k)
                rows.append(p)
    add_reopens([p for p in rows if p["merged"] and since <= ts(p["mergedAt"]) < until])
    split = ts(a.split) if a.split else None
    res = {}
    for name in ("hive", "hive-lite"):
        mine = [p for p in rows if system(p) == name]
        lo, hi = since, until
        if split:
            lo, hi = (since, split) if name == "hive" else (split, until)
        res[name] = measure(mine, lo, hi)
    report = json.dumps(res, indent=1)
    if a.json_out:
        with open(a.json_out, "w") as f:
            print(report, file=f)
    if a.daily or a.weekly:
        cols = ["merged", "issues_closed", "reopened", "reopen_rate", "closed_unmerged", "human_touch", "cycle_h_median",
                "linked_rate", "closing_rate", "issue_to_merge_h_median"]
        print(f"{'week' if a.weekly else 'day':<10}  system     " + "  ".join(cols))
        step = timedelta(days=7 if a.weekly else 1)
        day = since
        while day < until:
            nxt = min(until, day + step)
            for name in ("hive", "hive-lite"):
                m = measure([p for p in rows if system(p) == name], day, nxt)
                if m["merged"] or m["closed_unmerged"]:
                    print(f"{day:%Y-%m-%d}  {name:<10} " + "  ".join(str(m[c]) for c in cols))
            day = nxt
        return
    if a.json:
        print(report)
        return
    cols = ["window", "days", "merged", "merged_per_day", "cycle_h_median", "cycle_h_p90", "pr_size_median", "closed_unmerged", "issues_closed", "issues_closed_per_day", "reopened", "reopen_rate", "human_touch",
            "linked_rate", "closing_rate", "issue_to_merge_h_median"]
    print("system     " + "  ".join(cols))
    for name, m in res.items():
        print(f"{name:<10} " + "  ".join(str(m[c]) for c in cols))


if __name__ == "__main__":
    main()
