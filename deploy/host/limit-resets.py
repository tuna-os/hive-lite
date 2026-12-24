#!/usr/bin/env python3
"""Use a saved Codex limit reset when the fresh allowance would be used up
before the limit ends by itself.

Each run looks at every Codex login (~/.codex, ~/.codex-b) through
`codex app-server`, the documented interface:
  account/rateLimits/read                read only
  account/rateLimitResetCredit/consume   uses one saved reset (final)

The rule: the longest limit is used up, the account holds a saved reset, and
this allowance lasted no longer than what is left of the wait. At the same rate
the fresh one is then used up in time too. A reset that expires before the
limit ends is used in any case, because it would be lost.

It never buys anything: it only uses resets that the account already holds.
Claude has no such interface (/limit-reset needs an interactive session), so
this script leaves Claude alone.

hive-lite notices the fresh allowance with its hourly probe of cooling agents.
"""
import argparse
import json
import os
import subprocess
import sys
import threading
import time
import uuid

HOMES = ("~/.codex", "~/.codex-b")
STATE = "~/.local/state/hive-lite/limit-resets.json"


def longest_window(limits):
    """The window that runs longest, or None: a short one ends by itself soon."""
    ws = [w for w in (limits.get("primary"), limits.get("secondary"))
          if w and w.get("windowDurationMins") and w.get("resetsAt")]
    return max(ws, key=lambda w: w["windowDurationMins"], default=None)


def decide(result, hit_at, now):
    """(use, credit id or None, reason) for one account/rateLimits/read result.

    hit_at is when this script first saw the limit used up.
    """
    w = longest_window(result.get("rateLimits") or {})
    if not w:
        return False, None, "the account reports no limit"
    if w["usedPercent"] < 100:
        return False, None, f"{w['usedPercent']}% of the limit is used"
    left = w["resetsAt"] - now
    if left <= 0:
        return False, None, "the limit has ended"
    held = result.get("rateLimitResetCredits") or {}
    if not held.get("availableCount"):
        return False, None, f"the limit ends in {span(left)}; the account holds no reset"
    # The one that expires first goes first. Without details the server picks.
    credits = [c for c in held.get("credits") or []
               if c.get("status") == "available" and c.get("resetType") == "codexRateLimits"]
    if held.get("credits") and not credits:
        return False, None, "the account holds no reset of a kind this script knows"
    first = min(credits, key=lambda c: c.get("expiresAt") or float("inf"), default={})
    credit, expires = first.get("id"), first.get("expiresAt")
    if expires and expires < w["resetsAt"]:
        return True, credit, f"the reset expires in {span(expires - now)}, before the limit ends in {span(left)}"
    lasted = max(0, hit_at - (w["resetsAt"] - w["windowDurationMins"] * 60))
    if lasted <= left:
        return True, credit, f"this allowance lasted {span(lasted)} and the limit ends in {span(left)}"
    return False, None, f"this allowance lasted {span(lasted)}, longer than the {span(left)} left: the reset is kept"


def span(seconds):
    h = seconds / 3600
    return f"{h / 24:.1f} days" if h >= 48 else f"{h:.1f} hours"


class Codex:
    """One `codex app-server` for one login."""

    def __init__(self, home, timeout=40):
        self.p = subprocess.Popen(["codex", "app-server"], stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                  stderr=subprocess.DEVNULL, text=True, env=dict(os.environ, CODEX_HOME=home))
        self.timer = threading.Timer(timeout, self.p.kill)
        self.timer.start()
        self.n = 0
        self.call("initialize", {"clientInfo": {"name": "hive-lite", "version": "1"}})
        self.send({"method": "initialized"})

    def send(self, msg):
        self.p.stdin.write(json.dumps(msg) + "\n")
        self.p.stdin.flush()

    def call(self, method, params=None):
        self.n += 1
        self.send({"id": self.n, "method": method, "params": params})
        for line in self.p.stdout:
            try:
                m = json.loads(line)
            except ValueError:
                continue
            if m.get("id") == self.n and "method" not in m:
                if "result" not in m:
                    raise RuntimeError(f"{method}: {str((m.get('error') or {}).get('message'))[:200]}")
                return m["result"]
        raise RuntimeError(f"{method}: codex app-server gave no answer")

    def close(self):
        self.timer.cancel()
        self.p.kill()
        self.p.wait()


def step(name, codex, state, now, apply, save):
    """Looks at one login and uses a reset when the rule says so."""
    result = codex.call("account/rateLimits/read")
    w = longest_window(result.get("rateLimits") or {})
    st = state.setdefault(name, {})
    if not w or w["usedPercent"] < 100:
        # A key without an answer belongs to a reset that did go through.
        state[name] = {}
    elif abs(st.get("resetsAt", 0) - w["resetsAt"]) > 3600:  # the end can shift by seconds between reads
        state[name] = st = {"resetsAt": w["resetsAt"], "hit_at": now}
    use, credit, why = decide(result, state[name].get("hit_at", now), now)
    if not use:
        return f"{name}: {why}"
    if not apply:
        return f"{name}: would use a reset: {why}"
    # The key is saved before the call, so that a retry after a lost answer
    # repeats this attempt and cannot use a second reset.
    key = st.setdefault("key", str(uuid.uuid4()))
    save()
    params = {"idempotencyKey": key}
    if credit := st.setdefault("credit", credit):
        params["creditId"] = credit
    outcome = codex.call("account/rateLimitResetCredit/consume", params).get("outcome")
    return f"{name}: reset {outcome}: {why}"


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--apply", action="store_true", help="use resets; without it, only say what would happen")
    a = ap.parse_args()
    path = os.path.expanduser(STATE)
    try:
        with open(path) as f:
            state = json.load(f)
    except (OSError, ValueError):
        state = {}

    def save():
        if a.apply:
            os.makedirs(os.path.dirname(path), exist_ok=True)
            with open(path + ".new", "w") as f:
                json.dump(state, f)
            os.replace(path + ".new", path)

    rc = 0
    for h in HOMES:
        home = os.path.expanduser(h)
        if not os.path.exists(os.path.join(home, "auth.json")):
            continue
        codex = None
        try:
            codex = Codex(home)
            print(step(os.path.basename(home).lstrip("."), codex, state, int(time.time()), a.apply, save))
        except (OSError, RuntimeError, KeyError) as e:
            print(f"{h}: {type(e).__name__}: {e}")
            rc = 1
        finally:
            if codex:
                codex.close()
    save()
    return rc


if __name__ == "__main__":
    sys.exit(main())
