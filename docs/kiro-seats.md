# Kiro seats for hive-lite

Two paid Kiro seats give hive-lite two more agents, `kiro-seat-1` and
`kiro-seat-2`. Each is a lane that runs Kiro's own CLI in the sandbox with that
seat's API key. Nothing here is on until the keys exist and the lanes are
uncommented.

## Why Kiro's own CLI

The first Kiro lanes (`kiro-sonnet`, `kiro-ergo`, `kiro-opus`) run `pi` with
`pi-kiro-api`, which calls Kiro's service directly.
[Kiro's FAQ](https://kiro.dev/faq/) allows a subscription to be used with Kiro
CLI and for automation in software development, and does not permit
third-party harnesses that route requests outside Kiro's native interfaces. The
`pi` lanes do the second. `kiro-cli chat --no-interactive` with an API key is
Kiro's documented [headless mode](https://kiro.dev/docs/cli/headless/), so the
seat lanes use that. Turn the `pi` lanes off when the seat lanes go live.

## What a seat holds

| | Kiro Power, per seat | Two seats |
|---|---|---|
| Price a month | $200 | $400 |
| Included credits a month | 10,000 | 20,000 |
| Extra credits | $0.04 each, off unless an admin turns overages on | the same |

Leave overages off. A seat then stops when its credits run out and hive-lite
rests that lane, so a busy week cannot add to the bill.

On 2026-12-18 the first Kiro lanes went live at about 02:30 UTC and that
account's monthly quota was gone by about 15:30. Expect hive-lite to use
whatever it is given: `max_parallel = 1` per seat is the first brake, and
taking the lanes out of `reviewer` is the second.

## Buying seats through AWS

1. In the AWS account that holds the credits, open the Kiro console in the
   Region of the Kiro profile. Check that the console shows a
   **Subscriptions** tab.
   - With the tab, the profile can still assign Power to a user.
   - Without it, the profile sells only pooled seats: $20 a seat with 500
     credits, and $0.04 for each credit after that. $400 then buys about 10,000
     credits, half of what two Power seats include. Stop and decide again.
2. In Billing, open **Credits** and check that the applicable products include
   Kiro. Otherwise the seats are charged to the payment card.
3. In IAM Identity Center, have one user per seat, with multi-factor sign-in.
4. In the Kiro console, open **Users & Groups**, choose **Add user**, pick
   **Power** and assign each user.
5. In **Settings**, open **Kiro settings** and turn on **Enable users to generate
   API keys**. It is off by default. On an Enterprise Management profile a
   policy rule (`apikey_create`) does this instead.
6. A day later, check that the charge under **Charges by service** is offset by
   the credits.

A subscription bought on kiro.dev with a personal login is charged to a card,
and AWS credits do not pay for it.

## Turning the lanes on

1. For each seat, sign in at app.kiro.dev with **Your organization**, open
   **API Keys** and create a key.
2. On karnataka, save each key in its own file, without printing it:

   ```sh
   umask 077
   cat > ~/.config/hive-lite/kiro-seat-1   # paste, Enter, Ctrl-D
   cat > ~/.config/hive-lite/kiro-seat-2
   ```

   Never paste a key into a chat, an issue or a commit. reef runs in
   Kubernetes: add both files to its `hive-lite-reef-files` Secret too.
3. Copy the script: `install -m 0644 deploy/kiro-agent.sh ~/.local/share/hive-lite/`.
4. Move `[sandbox] image` to a runner digest that has `kiro-cli`
   (`deploy/IMAGES.md`).
5. In one spoke's live `hive.toml`, uncomment the two lanes, add them to
   `worker` and `reviewer`, and take out the old `kiro-*` lanes. Confirm the
   model name with `kiro-cli chat --list-models`: an unknown one only warns and
   runs on the default model.
6. Restart that spoke, check that `hive-lite status` lists both lanes as ready,
   and compare the credits used after a day before turning on the other spoke.

To go back, take the lanes out of `[roles]` and restart. To cut a seat off at
once, revoke its key in the Kiro portal.

## Limits

- The agent can read its seat's key during a run, as with every `home_files`
  login. The key opens Kiro only; revoke it if a run looks wrong.
- Both seats run Claude models here, so they count as one family in the review
  quorum.
