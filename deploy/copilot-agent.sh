#!/bin/sh
set -e
export HOME="$HIVE_LITE_HOME"
cat > "$HOME/task.md"
COPILOT_GITHUB_TOKEN=$(cat "$HOME/.copilot-token")
export COPILOT_GITHUB_TOKEN
ask="Your task is in the file $HOME/task.md. Read it and do exactly what it says; your final message must be only what it asks for."
if [ -n "$HIVE_LITE_SCHEMA" ] && [ -f "$HIVE_LITE_SCHEMA" ]; then
  ask="$ask Your final message must be one JSON object valid against the JSON Schema in $HIVE_LITE_SCHEMA: no prose, no code fences."
fi
exec copilot -p "$ask" --model "${COPILOT_MODEL:?COPILOT_MODEL is not set}" -s \
  --allow-all --no-ask-user --no-auto-update --disable-builtin-mcps \
  --secret-env-vars=COPILOT_GITHUB_TOKEN --log-dir "$HOME/.copilot-logs"
