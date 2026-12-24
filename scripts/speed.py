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

Usage: speed.py [--since 2026-12-01] [--until 2026-12-19] [--split 2026-12-17T00:00Z] [--json] [--daily] [--weekly] [--backlog] [--ci [--sample N]]
--daily prints one row per day and system: the trend. Reopens falling and
human touches staying near zero is hive-lite getting better.
--weekly is the same in rows of 7 days counted from --since; the last row may
be shorter.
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
"""
import argparse, json, re, statistics, subprocess, sys
from datetime import datetime, timedelta, timezone
from urllib.parse import quote

APPS = ["hanthor-hive-agent", "tuna-reef-hive"]
# Upper bounds, inclusive; 200 is the worker's split-or-justify limit.
BANDS = [("0-50", 50), ("51-200", 200), ("201-500", 500), ("501+", float("inf"))]
Q = """query($q:String!,$after:String){search(query:$q,type:ISSUE,first:50,after:$after){
 pageInfo{hasNextPage endCursor}
 nodes{... on PullRequest{number headRefName body createdAt mergedAt closedAt merged additions deletions repository{nameWithOwner}
  commits(last:30){nodes{commit{author{user{login}} committer{user{login}}}}}
  closingIssuesReferences(first:10){nodes{number createdAt repository{nameWithOwner}
   timelineItems(last:20,itemTypes:[REOPENED_EVENT]){nodes{... on ReopenedEvent{createdAt}}}}}}}}}"""


def gql(q, after=None):
    args = ["gh", "api", "graphql", "-f", "query=" + Q, "-f", "q=" + q]
    if after:
        args += ["-f", "after=" + after]
    for _ in range(3):
        r = subprocess.run(args, capture_output=True, text=True)
        if r.returncode == 0:
            return json.loads(r.stdout)["data"]["search"]
    sys.exit("gh api graphql failed: " + r.stderr[:300])


def prs(app, field, since, until):
    """Every PR the App authored with `field` (created|closed) in the window.
    Search returns at most 1000 per query, so the window is cut by day."""
    out, day = [], since
    while day < until:
        nxt = min(until, day + timedelta(days=1))
        q = f"org:tuna-os is:pr author:app/{app} {field}:{day:%Y-%m-%dT%H:%M:%SZ}..{nxt:%Y-%m-%dT%H:%M:%SZ}"
        after = None
        while True:
            s = gql(q, after)
            out += [n for n in s["nodes"] if n]
            if not s["pageInfo"]["hasNextPage"]:
                break
            after = s["pageInfo"]["endCursor"]
        day = nxt
    return out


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


def api(args, missing_ok=False):
    """`gh api` output as JSON; None for a 404 or 422 when missing_ok."""
    for _ in range(3):
        r = subprocess.run(["gh", "api", *args], capture_output=True, text=True)
        if r.returncode == 0:
            return json.loads(r.stdout)
        if missing_ok and ("HTTP 404" in r.stderr or "HTTP 422" in r.stderr):
            return None
    sys.exit("gh api failed: " + r.stderr[:300])


def merged_prs(since, until):
    """Every PR merged in [since, until), halving the window past search's 1000."""
    query = f"org:tuna-os is:pr is:merged merged:{stamp(since)}..{stamp(until)}"
    out, after = {}, None
    while True:
        args = ["graphql", "-f", "query=" + MERGED_Q, "-f", "q=" + query]
        if after:
            args += ["-f", "after=" + after]
        s = api(args)["data"]["search"]
        if s["issueCount"] > 1000 and until - since > timedelta(minutes=1):
            mid = since + (until - since) / 2
            return list({(p["repository"]["nameWithOwner"], p["number"]): p
                         for p in merged_prs(since, mid) + merged_prs(mid, until)}.values())
        for p in s["nodes"]:
            if p and since <= ts(p["mergedAt"]) < until:
                out[(p["repository"]["nameWithOwner"], p["number"])] = p
        if not s["pageInfo"]["hasNextPage"]:
            return list(out.values())
        after = s["pageInfo"]["endCursor"]


def pages(path, key):
    return [x for page in api(["--paginate", "--slurp", path]) for x in page[key]]


def queue_runs(repo, since, until):
    """The repository's merge_group runs, halving the window past the API's 1000."""
    path = f"repos/{repo}/actions/runs?event=merge_group&created={stamp(since)}..{stamp(until)}&per_page=100"
    res = api(["--paginate", "--slurp", path])
    if res[0]["total_count"] >= 1000 and until - since > timedelta(minutes=1):
        mid = since + (until - since) / 2
        return list({r["id"]: r for r in queue_runs(repo, since, mid) + queue_runs(repo, mid, until)}.values())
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
    queue = 0
    for r in queued:
        m = QUEUE_BRANCH.match(r["head_branch"])
        if m and m[1] == pr["baseRefName"] and int(m[2]) == pr["number"] and opened <= ts(r["created_at"]) <= merged:
            queue += minutes(repo, r)
    return {"heads": len(heads), "min": sum(heads.values()), "queue": queue,
            "stale": len(stale), "stale_min": sum(heads[h] for h in stale)}


def ci_measure(since, until, sample):
    repos = {}
    for p in merged_prs(since, until):
        repos.setdefault(p["repository"]["nameWithOwner"], []).append(p)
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
        total = {k: sum(g[k] for g in got) for k in ("heads", "min", "queue", "stale", "stale_min")}

        def mean(key, digits):
            return round(total[key] / n, digits) if n else None

        res[repo] = {"merged": len(merged), "merged_per_day": round(len(merged) / days, 1), "sampled": n,
                     "no_ci": sum(not g["heads"] for g in got), "heads_per_pr": mean("heads", 2),
                     "runner_min_per_pr": mean("min", 1), "queue_min_per_pr": mean("queue", 1),
                     "stale_base_reruns": total["stale"] if n else None,
                     "stale_base_min": round(total["stale_min"], 1) if n else None}
    return {"window": f"{since:%Y-%m-%dT%H:%MZ}..{until:%Y-%m-%dT%H:%MZ}", "days": round(days, 2), "repositories": res}


def open_backlog(repo):
    endpoint = f"repos/{repo}/issues?state=open&per_page=100"
    r = subprocess.run(
        ["gh", "api", "--paginate", "--slurp", endpoint],
        capture_output=True, text=True,
    )
    if r.returncode != 0:
        sys.exit("gh api failed: " + r.stderr[:300])
    pages = json.loads(r.stdout)
    items = [item for page in pages for item in page]
    return (
        sum("pull_request" not in item for item in items),
        sum("pull_request" in item for item in items),
    )


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    now = datetime.now(timezone.utc)
    ap.add_argument("--since", default="2026-12-01")
    ap.add_argument("--until", default=now.strftime("%Y-%m-%dT%H:%M:%SZ"))
    ap.add_argument("--split")
    ap.add_argument("--json", action="store_true")
    ap.add_argument("--daily", action="store_true", help="one row per UTC day, per system: the trend (is quality improving?)")
    ap.add_argument("--weekly", action="store_true", help="like --daily, in rows of 7 days from --since")
    ap.add_argument("--backlog", action="store_true", help="open issue and PR counts for tunaOS and tuna-desktop")
    ap.add_argument("--ci", action="store_true", help="per repository: heads and runner-minutes per merged PR, stale-base reruns")
    ap.add_argument("--sample", type=int, default=0, help="with --ci: measure at most N PRs per repository")
    a = ap.parse_args()
    if a.ci and (a.split or a.daily or a.weekly or a.backlog):
        ap.error("--ci combines only with --since, --until, --json and --sample")
    if a.sample < 0 or (a.sample and not a.ci):
        ap.error("--sample takes a positive number and needs --ci")
    since, until = ts(a.since if "T" in a.since else a.since + "T00:00:00Z"), ts(a.until if "T" in a.until else a.until + "T00:00:00Z")
    if a.backlog:
        print(f"UTC date: {now:%Y-%m-%d}")
        print(f"{'repository':<20} {'open issues':<12} open PRs")
        for repo in ("tuna-os/tunaOS", "tuna-os/tuna-desktop"):
            issues, pull_requests = open_backlog(repo)
            print(f"{repo:<20} {issues:<12} {pull_requests}")
        return
    if a.ci:
        res = ci_measure(since, until, a.sample)
        if a.json:
            print(json.dumps(res, indent=1))
            return
        cols = ["merged", "merged_per_day", "sampled", "no_ci", "heads_per_pr", "runner_min_per_pr",
                "queue_min_per_pr", "stale_base_reruns", "stale_base_min"]
        print(f"window {res['window']} ({res['days']} days)")
        width = max([len("repository"), *map(len, res["repositories"])])
        print(f"{'repository':<{width}}  " + "  ".join(cols))
        for repo, m in res["repositories"].items():
            print(f"{repo:<{width}}  " + "  ".join(f"{m[c]!s:>{len(c)}}" for c in cols))
        return
    rows, seen = [], set()
    for app in APPS:
        for field in ("created", "closed"):
            for p in prs(app, field, since, until):
                k = (p["repository"]["nameWithOwner"], p["number"])
                if k not in seen:
                    seen.add(k)
                    rows.append(p)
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
    split = ts(a.split) if a.split else None
    res = {}
    for name in ("hive", "hive-lite"):
        mine = [p for p in rows if system(p) == name]
        lo, hi = since, until
        if split:
            lo, hi = (since, split) if name == "hive" else (split, until)
        res[name] = measure(mine, lo, hi)
    if a.json:
        print(json.dumps(res, indent=1))
        return
    cols = ["window", "days", "merged", "merged_per_day", "cycle_h_median", "cycle_h_p90", "pr_size_median", "closed_unmerged", "issues_closed", "issues_closed_per_day", "reopened", "reopen_rate", "human_touch",
            "linked_rate", "closing_rate", "issue_to_merge_h_median"]
    print("system     " + "  ".join(cols))
    for name, m in res.items():
        print(f"{name:<10} " + "  ".join(str(m[c]) for c in cols))


if __name__ == "__main__":
    main()
