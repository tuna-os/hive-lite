# Host scripts

Helpers that run beside the daemon on its host, as systemd user timers. Nobody
has to be at a desk or in a chat session for them to work.

- `watchdog.sh` (every 10 minutes): starts a stopped daemon, and sends one ntfy
  message when a problem lasts two checks (then one a day). `--print` shows the
  problems and changes nothing. The topic is `NTFY_TOPIC` in
  `~/.config/notify-failure.env`.
- `gh-obsolete-runs.sh` (every 20 minutes): cancels GitHub Actions runs that can
  no longer matter.

Install: copy the scripts to `~/.local/share/hive-lite/` and the units to
`~/.config/systemd/user/`, then
`systemctl --user enable --now hive-lite-watchdog.timer hive-lite-gh-obsolete.timer`.
