#!/bin/sh
# hive-lite process agent for the GitHub Copilot CLI (copied into each run's
# HOME via home_files, like codex-agent.sh). Prompt on stdin; final message on
# stdout. The model comes from the agent's env (COPILOT_MODEL).
# .copilot-token is a fine-grained PAT that holds only the "Copilot Requests"
# permission: crux never passes *TOKEN* env names into the sandbox, so the
# login travels as a home file and is exported here.
# The file stays in HOME for the length of the run: when an answer does not
# match the schema, the whole command is rerun in the same HOME and reads it
# again. Like any home_files login, the agent can read it (mode 0600), and it
# is deleted with HOME when the run ends.
#
#   [agents.copilot-luna]
#   backend    = "process"
#   cmd        = ["sh", "-c", "exec sh \"$HIVE_LITE_HOME/copilot-agent.sh\""]
#   env        = { COPILOT_MODEL = "gpt-6-luna" }
#   home_files = ["~/.config/hive-lite/copilot-token:.copilot-token",
#                 "~/.local/share/hive-lite/copilot-agent.sh:copilot-agent.sh"]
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
