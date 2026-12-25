# Ceraa on Railway

Run a Ceraa Telegram bot on Railway from scratch in about ten minutes. No
Dockerfile and no build step: the service runs the stock `debian:stable-slim`
image, and the start command installs a couple of small packages, downloads
the prebuilt Ceraa binary, and starts the bot. Your data persists on a
Railway volume and survives restarts and redeploys.

This is the same recipe the production Ceraa deployment on Railway runs.

## What you need

- A Railway account.
- A Telegram bot token. If you do not have one, message @BotFather on
  Telegram, send `/newbot`, and follow the prompts.
- Nothing else. The Ceraa binary is downloaded from Ceraa's public dist
  branch, so you do not build anything.

## Set it up

1. In Railway, create a new service and choose to deploy the Docker image
   `debian:stable-slim` (do not pick a repo or a template).
2. Generate the boot payload. In this folder run `./encode-start-command.sh`
   and copy the single line it prints. On the service's Variables page,
   create the variable `CERAA_START_B32` and paste that line. Do not type
   or edit the value by hand: it is the gzip+base32 encoding of
   `start-command.sh`, and one mistyped character breaks the boot with a
   shell parse error.
3. In the service's Settings, under Deploy, set the Start command to
   exactly the single line in `start-command-wrapper.txt`. The wrapper
   decodes `CERAA_START_B32` and runs the script, which keeps the Start
   command field short and identical across deployments.
4. Attach a volume to the service and mount it at `/ceraa-data`. This is
   where sessions, config and files live. Without it the bot loses all
   state on every restart.
5. Set the service variables (see the table below).
6. In Settings, under Networking, generate a public domain. The bot's
   status page will live there.
7. Deploy. The first boot takes about a minute: the start command installs
   `ca-certificates`, `wget`, `busybox-static` and `openssl` and downloads
   the binary before the bot itself starts.

## Variables

Secrets are set on the service's Variables page in Railway; never commit
them anywhere. Railway stores variable values byte for byte, so any value
that fails is one that was mistyped while being pasted, not one Railway
mangled.

| Variable | Secret | What it is |
| --- | --- | --- |
| `TELEGRAM_BOT_TOKEN` | yes | Your BotFather token. The bot cannot start without it. |
| `TELEGRAM_ALLOWED_USER_ID` | no | Your Telegram user ID. Recommended: with it set, the bot still knows who you are even if the state file below is ever lost. |
| `CERAA_START_B32` | yes | The encoded boot script from `./encode-start-command.sh`. Regenerate it whenever `start-command.sh` changes; never hand-edit it. |
| `CERAA_STATE_B64` | no | Optional. Base64 of a `bridge-state.json` (the bot's auth file: allowed user id and tool allowlist). Restored at boot when the file is missing on the volume. |
| `CERAA_BIN_URL` | no | Where the packed binary is downloaded from. Default: `https://github.com/EmperorMK/Ceraa-Dev/releases/download/v1.5.0/ceraa-linux-amd64.upx` (move the version tag up as releases do). |
| `CERAA_DATA_DIR` | no | Set to `/ceraa-data`, matching the volume mount and the start command. |
| `CERAA_SYNC_MINUTES` | no | How often, in minutes, Ceraa runs a sync pass. |
| `GOGC` | no | Go runtime memory tuning. `20` is the repo's low-memory starting point (see `AGENTS.md` at the repo root). |
| `GOMAXPROCS` | no | Go runtime memory tuning. `1` is the low-memory starting point. |
| `GOMEMLIMIT` | no | Go runtime memory ceiling. `1800MiB` is the low-memory starting point. |
| `SEED_URL` / `SEED_KEY` | yes | One-time, optional. Restore a full data snapshot on the first boot (see the next section). Delete both after the first successful boot. |
| `HF_TOKEN` | yes | Only needed if you point `CERAA_BIN_URL` at a private Hugging Face dataset. Leave it unset with the default. |
| `PORT` | injected by Railway | Used by the status page web server. Do not set it. |

## Seeding an existing deployment (optional)

If you are moving a bot that already has chats, secrets and files, the
first boot can restore a snapshot instead of starting empty.

1. On the old machine, stop the bot, then pack its data as a gzipped tar
   whose paths land where the bot looks under `/ceraa-data`: the config
   directory (`config/ceraa/`, holding `config.json`, `secret.key`,
   `bridge-state.json` and the faze store), `sessions/`, `files/`,
   `memory/`, `skills/` and `agent-notes/`.
2. Encrypt it: `tar -czf - <paths> | openssl enc -aes-256-cbc -pbkdf2
   -salt -pass pass:<your-key> -out seed.enc`.
3. Serve `seed.enc` from a short-lived HTTPS URL (a throwaway tunnel is
   fine), set `SEED_URL` to that URL and `SEED_KEY` to the key, and
   deploy. The boot fetches and decrypts the snapshot into `/ceraa-data`
   only when `/ceraa-data/config/ceraa/config.json` is missing, so later
   restarts never re-fetch it.
4. Delete `SEED_URL` and `SEED_KEY` from the service once the first boot
   has succeeded.

A fresh boot after a migration starts polling from offset 0, so it may
re-answer a few messages that were sent while it was down. It settles on
the next poll.

## Common boot failures

- Deploy logs show a shell parse error (`unexpected EOF`, `Unterminated
  quoted string`, `expecting fi`) and the container restart-loops: the
  `CERAA_START_B32` value was mistyped or clipped while being pasted.
  Re-run `./encode-start-command.sh` and replace the variable wholesale.
  Never patch the encoded value by hand.
- The bot answers every message with `Got Unauthorized.`:
  `bridge-state.json` is missing from the volume, so the bot resolved the
  allowed user to 0. Restore it by setting `CERAA_STATE_B64`, or set
  `TELEGRAM_ALLOWED_USER_ID` to your Telegram user ID as the fallback.
  Do not re-seed the whole volume for this.
- The status page shows 502 / Application failed to respond: the boot
  script died before the status web server started. Read the deploy logs
  for the first failing `[boot]-` marker (`[boot]-apt-rc`,
  `[boot]-wget-rc`, and so on); that line names the failed step.
- `mkdir: cannot create directory '/ceraa-data'`: the volume is not
  attached or is mounted somewhere else.

## Check it came up

Open the deployment's Deploy logs. A healthy boot prints `[boot]-apt-rc=0`
and `[boot]-wget-rc=0`, then a single `telegram polling start offset=0`
line, restores sessions, and shows no `dlopen` or `fazeffi` errors. Then
open your public domain: you should see a status page that re-renders every
15 s with the last few lines of the bot log. Finally, message the bot on
Telegram.

## Upgrading later

The start command re-downloads the binary on every deploy, so shipping a
new build needs no changes here:

1. Publish the new release on EmperorMK/Ceraa-Dev GitHub releases and
   move the version tag in `CERAA_BIN_URL` up to it.
2. On the Railway service, Deployments tab, click the active deployment's
   actions menu and choose Redeploy.

The bot is down only for the minute or two the redeploy takes. To verify
the new build actually landed, open the service console and run
`md5sum /tmp/ceraa`; it must match the build you shipped.

## How the boot works (reference)

The Start command is one short wrapper: it decodes the `CERAA_START_B32`
variable (base32, then gunzip) and evals the script, which in order:

- prepares a browser dir and a status page dir, including the `ocellus`
  browser-state symlink under `/ceraa-data/.config/ocellus/`;
- installs `ca-certificates`, `wget`, `busybox-static` and `openssl`
  (openssl is what the optional seed decryption needs);
- optionally fetches and decrypts a `SEED_URL` snapshot into
  `/ceraa-data` when the config is missing, and restores
  `bridge-state.json` from `CERAA_STATE_B64` when that file is missing;
- downloads the binary from `$CERAA_BIN_URL` to `/tmp/ceraa`;
- exports the runtime paths pointing at the `/ceraa-data` volume
  (`HOME`, `CERAA_HOME`, `CERAA_SESSION_FILE`, `CERAA_FILES_DIR`,
  `CERAA_WORKSPACE_ROOT`);
- runs `/tmp/ceraa start` with its output teed to `/tmp/bot.log`; and
- serves `/tmp/www` (a live tail of that log) with `busybox httpd` on
  `$PORT`.

Two things the start command deliberately does not do: the faze companion
library (`libfaze_cdylib.so`) is brought up by the binary itself during boot
(the boot log prints `ceraa: faze-cdylib ready`), and `ps` is not installed
in the container.
