#!/bin/bash
# Cancel queued GitHub Actions runs that can no longer matter: the PR closed,
# a newer run of the same workflow/branch is queued, or the PR head moved.
# (James, 2026-12-19: "We still have an incredible amount of jobs queued on GitHub")
export PATH=/home/linuxbrew/.linuxbrew/bin:/usr/local/bin:/usr/bin:/bin
cd "$(dirname "$0")" && timeout 900 python3 gh-obsolete-runs.py --apply 2>&1 | tail -1 | sed "s/^/$(date -u +%FT%TZ) /" >> "$HOME/.local/state/hive-lite/gh-obsolete.log"
