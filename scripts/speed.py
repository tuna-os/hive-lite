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

Usage: speed.py [--since 2026-12-01] [--until 2026-12-19] [--split 2026-12-17T00:00Z] [--json] [--daily] [--backlog]
--daily prints one row per day and system: the trend. Reopens falling and
human touches staying near zero is hive-lite getting better.
--split compares the full hive before it with hive-lite after it, the fair
reading when one ran instead of the other. Without it, both systems are
counted over the whole window.
--backlog prints a UTC-dated snapshot of open issues and PRs in tunaOS and
tuna-desktop.
"""
import argparse, json, statistics, subprocess, sys
from datetime import datetime, timedelta, timezone

APPS = ["hanthor-hive-agent", "tuna-reef-hive"]
# Upper bounds, inclusive; 200 is the worker's split-or-justify limit.
BANDS = [("0-50", 50), ("51-200", 200), ("201-500", 500), ("501+", float("inf"))]
Q = """query($q:String!,$after:String){search(query:$q,type:ISSUE,first:50,after:$after){
 pageInfo{hasNextPage endCursor}
 nodes{... on PullRequest{number headRefName createdAt mergedAt closedAt merged additions deletions repository{nameWithOwner}
  commits(last:30){nodes{commit{author{user{login}} committer{user{login}}}}}
  closingIssuesReferences(first:10){nodes{number repository{nameWithOwner}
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
    closed = reopened = touched = 0
    for p in merged:
        logins = {c["commit"][k]["user"]["login"] for c in p["commits"]["nodes"] for k in ("author", "committer")
                  if c["commit"][k] and c["commit"][k]["user"]}
        if logins - {"web-flow"} - {a + "[bot]" for a in APPS} - set(APPS):
            touched += 1
        for i in p["closingIssuesReferences"]["nodes"]:
            closed += 1
            if any(ts(e["createdAt"]) > ts(p["mergedAt"]) for e in i["timelineItems"]["nodes"] if e):
                reopened += 1
    return {"window": f"{start:%Y-%m-%dT%H:%MZ}..{end:%Y-%m-%dT%H:%MZ}", "days": round(days, 2),
            "merged": len(merged), "merged_per_day": round(len(merged) / days, 1),
            "cycle_h_median": median(cycle), "cycle_h_p90": pct(cycle, 0.9),
            "pr_size_median": median([size(p) for p in merged]), "by_size": by_size,
            "closed_unmerged": len(unmerged), "issues_closed": closed, "issues_closed_per_day": round(closed / days, 1),
            "reopened": reopened, "reopen_rate": round(reopened / closed, 3) if closed else None, "human_touch": touched}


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
    ap = argparse.ArgumentParser()
    now = datetime.now(timezone.utc)
    ap.add_argument("--since", default="2026-12-01")
    ap.add_argument("--until", default=now.strftime("%Y-%m-%dT%H:%M:%SZ"))
    ap.add_argument("--split")
    ap.add_argument("--json", action="store_true")
    ap.add_argument("--daily", action="store_true", help="one row per UTC day, per system: the trend (is quality improving?)")
    ap.add_argument("--backlog", action="store_true", help="open issue and PR counts for tunaOS and tuna-desktop")
    a = ap.parse_args()
    since, until = ts(a.since if "T" in a.since else a.since + "T00:00:00Z"), ts(a.until if "T" in a.until else a.until + "T00:00:00Z")
    if a.backlog:
        print(f"UTC date: {now:%Y-%m-%d}")
        print(f"{'repository':<20} {'open issues':<12} open PRs")
        for repo in ("tuna-os/tunaOS", "tuna-os/tuna-desktop"):
            issues, pull_requests = open_backlog(repo)
            print(f"{repo:<20} {issues:<12} {pull_requests}")
        return
    rows, seen = [], set()
    for app in APPS:
        for field in ("created", "closed"):
            for p in prs(app, field, since, until):
                k = (p["repository"]["nameWithOwner"], p["number"])
                if k not in seen:
                    seen.add(k)
                    rows.append(p)
    if a.daily:
        cols = ["merged", "issues_closed", "reopened", "reopen_rate", "closed_unmerged", "human_touch", "cycle_h_median"]
        print("day         system     " + "  ".join(cols))
        day = since
        while day < until:
            nxt = min(until, day + timedelta(days=1))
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
    cols = ["window", "days", "merged", "merged_per_day", "cycle_h_median", "cycle_h_p90", "pr_size_median", "closed_unmerged", "issues_closed", "issues_closed_per_day", "reopened", "reopen_rate", "human_touch"]
    print("system     " + "  ".join(cols))
    for name, m in res.items():
        print(f"{name:<10} " + "  ".join(str(m[c]) for c in cols))


if __name__ == "__main__":
    main()
