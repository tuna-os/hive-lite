#!/bin/bash
# hive-lite watchdog: nobody has to look at the pipeline for it to keep going.
# (James, 2026-12-22: "Ensure that the automation doesn't depend on you".)
# Every 10 minutes it checks that the pipeline works, restarts a stopped
# daemon, and sends one ntfy message when a problem has lasted two checks, one
# a day while it lasts, and one when it is over. It never pauses anything.
#   watchdog.sh --print   show the problems, change and send nothing
export PATH=/home/linuxbrew/.linuxbrew/bin:/usr/local/bin:/usr/bin:/bin
set -u
S=$HOME/.local/state/hive-lite; D=$S/watchdog; mkdir -p "$D"
print=0; [ "${1:-}" = --print ] && print=1
now=$(date +%s)
declare -A bad
age() { echo $(( now - $(stat -c %Y "$1" 2>/dev/null || echo 0) )); }

if ! systemctl --user -q is-active hive-lite@school; then
	bad[school]="hive-lite@school is not running"
	[ $print = 1 ] || { systemctl --user reset-failed hive-lite@school; systemctl --user start --no-block hive-lite@school; }
elif [ "$(age "$S/school.log")" -gt 1800 ]; then
	bad[school-quiet]="hive-lite@school has logged nothing for 30 minutes"
fi
if [ "$(timeout 15 kubectl get --raw /readyz 2>/dev/null)" != ok ]; then
	bad[cluster]="the cluster API on karnataka does not answer"
elif [ "$(timeout 15 kubectl -n hive-lite get deploy hive-lite-reef -o jsonpath='{.status.readyReplicas}' 2>/dev/null)" != 1 ]; then
	bad[reef]="hive-lite-reef is not ready"
fi
ok=$(timeout 10 sqlite3 -readonly "$HOME/.local/share/hive-lite/school/hive.db" "SELECT count(*) FROM runs WHERE status = 'succeeded' AND finished_at > $((now - 7200))" 2>/dev/null)
[ "$ok" = 0 ] && bad[agents]="no agent run has succeeded for 2 hours (usage limits or logins?)"
if [ "$(age "$S/pr-per-hour.log")" -gt 7800 ]; then
	bad[merge-count]="the merge counter has stopped"
elif [ "$(tail -4 "$S/pr-per-hour.log" | grep -c 'merged=0 ')" = 4 ]; then
	bad[merges]="no PR has merged for 4 hours"
fi
var=$(df -BG --output=avail /var | awk 'NR==2{gsub("G","");print $1}')
[ "${var:-999}" -lt 80 ] && bad[disk]="karnataka /var has only $var GB free (limit 80)"
io=$(timeout 15 ssh -o BatchMode=yes -o ConnectTimeout=8 bihar cat /proc/pressure/io 2>/dev/null | sed -n 's/^some.*avg300=\([0-9]*\).*/\1/p')
if [ -z "$io" ]; then bad[bihar]="bihar does not answer over ssh"
elif [ "$io" -gt 30 ]; then bad[bihar-io]="bihar's disks are overloaded (IO pressure $io% over 5 minutes, limit 30%)"; fi
failed=$(systemctl --user list-units --failed --plain --no-legend 'hive-lite*' | awk '{print $1}' | grep -v '^hive-lite@school' | paste -sd' ')
[ -n "$failed" ] && bad[units]="failed: $failed"

if [ $print = 1 ]; then
	for k in "${!bad[@]}"; do echo "$k: ${bad[$k]}"; done
	echo "checked: runs-ok-2h=$ok var=${var}G bihar-io=$io%"; exit 0
fi
[ -f "$HOME/.config/notify-failure.env" ] && . "$HOME/.config/notify-failure.env"
send() {
	echo "$(date -u +%FT%TZ) $1: $2" >> "$S/watchdog.log"
	[ -n "${NTFY_TOPIC:-}" ] && curl -fsS -m 15 -H "Title: $1" -d "$2" "${NTFY_SERVER:-https://ntfy.sh}/$NTFY_TOPIC" >/dev/null
}
# one file per problem: "<checks in a row> <last message>"
for k in "${!bad[@]}"; do
	read -r n sent < <(cat "$D/$k" 2>/dev/null || echo "0 0"); n=$((n + 1))
	if [ $n -ge 2 ] && [ $((now - sent)) -ge 86400 ]; then send "hive-lite problem" "${bad[$k]}" && sent=$now; fi
	echo "$n $sent" > "$D/$k"
done
for f in "$D"/*; do
	[ -e "$f" ] || continue; k=${f##*/}
	[ -n "${bad[$k]:-}" ] && continue
	read -r n sent < "$f"; rm -f "$f"
	[ "$sent" -gt 0 ] && send "hive-lite recovered" "over: $k"
done
exit 0
