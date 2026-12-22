import datetime, json, subprocess, sys
APPLY = "--apply" in sys.argv
def gh(*a):
    p = subprocess.run(["gh", *a], capture_output=True, text=True); return p.stdout
repos = [r.strip() for r in open("/home/james/.local/share/hive-lite/gh-repos.txt") if r.strip() and "ghsa" not in r]
total = 0
# Head commits the merge queue is waiting for, or None when they are unknown.
def queue_heads(repo):
    q = '{repository(owner:"tuna-os",name:"%s"){mergeQueue(branch:"main"){entries(first:100){nodes{headCommit{oid}}}}}}' % repo
    try:
        mq = json.loads(gh("api", "graphql", "-f", "query=" + q))["data"]["repository"]["mergeQueue"]
        return {n["headCommit"]["oid"] for n in mq["entries"]["nodes"] if n["headCommit"]}
    except (ValueError, KeyError, TypeError):
        return None
old = (datetime.datetime.now(datetime.timezone.utc) - datetime.timedelta(minutes=10)).strftime("%Y-%m-%dT%H:%M:%SZ")
for repo in repos:
    runs = []
    for st in ("queued", "pending", "waiting"):
        out = gh("api", "--paginate", f"repos/tuna-os/{repo}/actions/runs?status={st}&per_page=100", "--jq", ".workflow_runs[]|@json")
        runs += [json.loads(l) for l in out.splitlines() if l.strip()]
    # When the queue rebuilds a group, the old group's run goes on, holding
    # machines for a result that nothing reads (tunaOS, 2026-12-22).
    out = gh("api", f"repos/tuna-os/{repo}/actions/runs?status=in_progress&event=merge_group&per_page=100", "--jq", ".workflow_runs[]|@json")
    runs += [json.loads(l) for l in out.splitlines() if l.strip()]
    if not runs: continue
    heads = queue_heads(repo) if any(r["event"] == "merge_group" for r in runs) else None
    open_heads = {}
    out = gh("api", "--paginate", f"repos/tuna-os/{repo}/pulls?state=open&per_page=100", "--jq", '.[]|[.head.ref,.head.sha]|@tsv')
    for l in out.splitlines():
        ref, sha = l.split("\t"); open_heads[ref] = sha
    newest = {}
    for r in runs:
        k = (r["workflow_id"], r["head_branch"], r["event"])
        if k not in newest or r["created_at"] > newest[k]["created_at"]: newest[k] = r
    drop = []
    for r in runs:
        k = (r["workflow_id"], r["head_branch"], r["event"])
        why = None
        if r["event"] in ("pull_request", "pull_request_target"):
            if r["head_branch"] not in open_heads: why = "PR closed"
            elif open_heads[r["head_branch"]] != r["head_sha"]: why = "PR head moved"
        elif r["event"] == "merge_group":
            # A group that merged is on main, and its run is main's test result: keep it.
            if (heads is not None and r["head_sha"] not in heads and r["created_at"] < old
                    and gh("api", f"repos/tuna-os/{repo}/compare/main...{r['head_sha']}", "--jq", ".status").strip() in ("diverged", "ahead")):
                why = "merge group rebuilt"
        # Only a newer commit supersedes a run. A second run for the same commit
        # (a label or body edit) must finish: a cancelled copy of a required
        # check blocks the merge (escape-hatch#533, 2026-12-22). Manual runs may
        # differ in their inputs, so a newer one never replaces them.
        if (not why and newest[k]["head_sha"] != r["head_sha"]
                and r["event"] not in ("schedule", "workflow_dispatch", "repository_dispatch")): why = "superseded"
        if r["created_at"] < "2026-12-15" and not why: why = "stale (queued since %s)" % r["created_at"][:10]
        if why: drop.append((r, why))
    if drop:
        total += len(drop)
        reasons = {}
        for r, w in drop:
            if w == "merge group rebuilt": print("  ", r["id"], r["name"], r["head_branch"].split("/")[-1][:14], r["status"])
        for r, w in drop: reasons[w.split(" (")[0]] = reasons.get(w.split(" (")[0], 0) + 1
        print(f"{repo}: {len(drop)} of {len(runs)} queued -> {reasons}")
        if APPLY:
            for r, _ in drop: gh("api", "-X", "POST", f"repos/tuna-os/{repo}/actions/runs/{r['id']}/cancel")
print("total", total, "applied" if APPLY else "(dry run)")
