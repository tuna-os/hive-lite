#!/bin/sh
# hive-lite process agent for Kiro's own CLI (copied into each run's HOME via
# home_files, like copilot-agent.sh). Prompt on stdin; final message on stdout.
# One lane per Kiro seat: each seat has its own API key file on the host.
# Setup, and why this and not pi-kiro-api: docs/kiro-seats.md.
#
# .kiro-seat is the seat's API key. crux never passes *KEY*/*TOKEN* env names
# into the sandbox, so the login travels as a home file and is exported here.
# It stays in HOME for the length of the run: when an answer does not match the
# schema, the whole command is rerun in the same HOME and reads it again. Like
# any home_files login, the agent can read it (mode 0600), and it is deleted
# with HOME when the run ends.
#
# kiro-cli prints its tool calls and a credits line around the answer, so the
# agent writes the answer to a file and only that file goes to stdout. With no
# such file the run failed: kiro-cli's output goes to stderr, where hive-lite
# reads usage limits.
set -e
export HOME="$HIVE_LITE_HOME"
answer="$HOME/kiro-answer"
log="$HOME/kiro-output.log"
rm -f "$answer"
cat > "$HOME/task.md"
KIRO_API_KEY=$(cat "$HOME/.kiro-seat")
export KIRO_API_KEY
ask="Your task is in the file $HOME/task.md. Read it and do exactly what it says. When you are done, write your final message, and nothing else, to the file $answer."
if [ -n "$HIVE_LITE_SCHEMA" ] && [ -f "$HIVE_LITE_SCHEMA" ]; then
  ask="$ask It must be one JSON object valid against the JSON Schema in $HIVE_LITE_SCHEMA: no prose, no code fences."
fi
code=0
kiro-cli chat --no-interactive --trust-all-tools \
  --model "${KIRO_MODEL:?KIRO_MODEL is not set}" "$ask" > "$log" 2>&1 < /dev/null || code=$?
if [ "$code" -ne 0 ] || [ ! -s "$answer" ]; then
  tail -c 8192 "$log" >&2
  [ "$code" -ne 0 ] || echo "kiro-cli ended without writing an answer" >&2
  [ "$code" -ne 0 ] || code=1
  exit "$code"
fi
cat "$answer"
