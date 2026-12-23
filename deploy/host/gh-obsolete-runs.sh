#!/bin/bash
export PATH=/home/linuxbrew/.linuxbrew/bin:/usr/local/bin:/usr/bin:/bin
cd "$(dirname "$0")" && timeout 900 python3 gh-obsolete-runs.py --apply 2>&1 | tail -1 | sed "s/^/$(date -u +%FT%TZ) /" >> "$HOME/.local/state/hive-lite/gh-obsolete.log"
