#!/bin/sh
# Deploys whatever is on hive-lite's branch: the plumber's merged fixes and
# anyone's pushes. Builds from its own clone (never a person's worktree),
# restarts every spoke, and rolls back if a spoke does not stay up.
set -eu
REPO=${HIVE_LITE_REPO:-https://github.com/tuna-os/hive-lite}
BRANCH=${HIVE_LITE_BRANCH:-main}
SPOKES=${HIVE_LITE_SPOKES:-"school reef"}
D=$HOME/.local/share/hive-lite/deploy
BIN=$HOME/.local/bin/hive-lite
mkdir -p "$D"
SRC=$D/src-hive-lite # the repo root is hive-lite (tuna-os/hive-lite since 2026-12-19)
[ -d "$SRC/.git" ] || git clone -q --branch "$BRANCH" "$REPO" "$SRC"
git -C "$SRC" fetch -q origin "$BRANCH"
new=$(git -C "$SRC" rev-parse "origin/$BRANCH")
cur=$(cat "$D/deployed" 2>/dev/null || true)
[ "$new" = "$cur" ] && exit 0
git -C "$SRC" checkout -q --detach "$new"
# docs, scripts and tests do not change the binary: no restart, so no
# in-flight agent run is cancelled for them
if [ -n "$cur" ] && git -C "$SRC" cat-file -e "$cur" 2>/dev/null && git -C "$SRC" diff --quiet "$cur" "$new" -- . ':!*.md' ':!scripts' ':!*_test.go' ':!deploy' ':!.github'; then
	echo "$new" > "$D/deployed"
	echo "deployed $new (no code change, no restart)"
	exit 0
fi
mkdir -p "$HOME/.cache/gotmp"
(cd "$SRC" && GOTMPDIR=$HOME/.cache/gotmp GOWORK=off go build -o "$BIN.new" .)
cp -p "$BIN" "$BIN.prev" 2>/dev/null || true
mv "$BIN.new" "$BIN"
units=$(for s in $SPOKES; do printf 'hive-lite@%s ' "$s"; done)
systemctl --user restart $units
sleep 60
if ! systemctl --user is-active --quiet $units; then
	echo "deploy $new: a spoke did not stay up; rolling back" >&2
	mv "$BIN.prev" "$BIN"
	systemctl --user restart $units
	echo "$new" > "$D/refused" # not retried until the branch moves again
	echo "$new" > "$D/deployed"
	exit 1
fi
echo "$new" > "$D/deployed"
echo "deployed $new"
