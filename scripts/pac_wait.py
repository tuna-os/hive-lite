#!/usr/bin/env python3
"""How long Pipelines-as-Code runs wait to start, per repository.

Usage: kubectl get pipelineruns -n pac-tuna-os -o json | pac_wait.py [--threshold-minutes 15] [--json]
       pac_wait.py runs.json --now 2026-12-24T12:00:00Z

The wait is metadata.creationTimestamp to status.startTime. A run with no
startTime and no verdict is pending, and its age is counted up to --now
(default: the current time; for a saved file, give the time it was saved).
The window is the oldest to the newest creation time among the runs still in
the cluster: pruned runs are not seen.

Exit status: 0 all clear, 1 a repository's p90 wait or oldest pending run is
over the threshold, 2 nothing to measure (no runs, unreadable input, or a bad
argument).
"""
import argparse, json, math, statistics, sys
from datetime import datetime, timezone

from speed import pct, ts

LABEL = "pipelinesascode.tekton.dev/url-"


def minutes(start, end):
    return (end - start).total_seconds() / 60


def zoned_time(value):
    try:
        t = ts(value)
    except ValueError:
        t = None
    if t is None or t.tzinfo is None:
        raise argparse.ArgumentTypeError(f"not a time with a zone, like 2026-12-24T12:00:00Z: {value!r}")
    return t


def threshold_minutes(value):
    try:
        n = float(value)
    except ValueError:
        n = math.nan
    if not (math.isfinite(n) and n >= 0):
        raise argparse.ArgumentTypeError(f"not a number of minutes, 0 or more: {value!r}")
    return n


def window(times):
    return f"{min(times):%Y-%m-%dT%H:%MZ}..{max(times):%Y-%m-%dT%H:%MZ}"


def measure(runs, now, threshold):
    waits, pending, created = [], [], []
    for r in runs:
        meta, status = r["metadata"], r.get("status") or {}
        born = ts(meta["creationTimestamp"])
        created.append(born)
        done = any(c.get("type") == "Succeeded" and c.get("status") in ("True", "False")
                   for c in status.get("conditions") or [])
        if status.get("startTime"):
            waits.append(minutes(born, ts(status["startTime"])))
        elif not done:
            pending.append({"name": meta["name"], "age_min": round(minutes(born, now), 2)})
    pending.sort(key=lambda p: -p["age_min"])
    p90 = pct(waits, 0.9)
    return {"runs": len(runs), "started": len(waits),
            "wait_min_median": round(statistics.median(waits), 2) if waits else None,
            "wait_min_p90": p90, "wait_min_max": round(max(waits), 2) if waits else None,
            "pending": pending, "window": window(created),
            "over": (p90 is not None and p90 > threshold) or any(p["age_min"] > threshold for p in pending)}


def report(items, now, threshold):
    repos = {}
    for r in items:
        labels = r["metadata"].get("labels") or {}
        repo = f"{labels.get(LABEL + 'org', '?')}/{labels.get(LABEL + 'repository', '?')}"
        repos.setdefault(repo, []).append(r)
    return {"window": window([ts(r["metadata"]["creationTimestamp"]) for r in items]),
            "threshold_min": threshold,
            "repos": {name: measure(runs, now, threshold) for name, runs in sorted(repos.items())}}


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("file", nargs="?", help="kubectl's JSON output; stdin when left out")
    ap.add_argument("--threshold-minutes", type=threshold_minutes, default=15)
    ap.add_argument("--now", type=zoned_time, help="the time pending runs are aged to, e.g. 2026-12-24T12:00:00Z")
    ap.add_argument("--json", action="store_true")
    a = ap.parse_args(argv)
    now = a.now or datetime.now(timezone.utc)
    try:
        if a.file:
            with open(a.file) as f:
                items = json.load(f)["items"]
        else:
            items = json.load(sys.stdin)["items"]
        if not items:
            print("pac_wait: no PipelineRuns, nothing measured", file=sys.stderr)
            return 2
        if a.now and any(ts(r["metadata"]["creationTimestamp"]) > a.now for r in items):
            print("pac_wait: --now is before a run was created; give the time the file was saved", file=sys.stderr)
            return 2
        res = report(items, now, a.threshold_minutes)
    except (OSError, ValueError, KeyError, TypeError, AttributeError) as e:
        print(f"pac_wait: cannot read PipelineRuns: {e!r}", file=sys.stderr)
        return 2
    over = any(m["over"] for m in res["repos"].values())
    if a.json:
        print(json.dumps(res, indent=1))
        return int(over)
    print(f"window {res['window']}, threshold {a.threshold_minutes:g} min, waits in minutes")
    cols = ["runs", "started", "wait_min_median", "wait_min_p90", "wait_min_max"]
    print("repository  " + "  ".join(cols) + "  pending  window")
    for name, m in res["repos"].items():
        print(f"{name}  " + "  ".join("-" if m[c] is None else str(m[c]) for c in cols)
              + f"  {len(m['pending'])}  {m['window']}" + ("  OVER" if m["over"] else ""))
        for p in m["pending"]:
            print(f"  pending {p['name']} {p['age_min']} min")
    return int(over)


if __name__ == "__main__":
    sys.exit(main())
