#!/bin/sh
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
