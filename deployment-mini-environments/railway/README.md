# Ceraa on Railway

Run a Ceraa Telegram bot on Railway from scratch in about ten minutes. No
Dockerfile and no build step: the service runs the stock `debian:stable-slim`
image, and one start command installs a couple of small packages, downloads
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
2. In the service's Settings, under Deploy, set the Start command to the
   single line in `start-command.sh` in this folder. Paste it as one line.
3. Attach a volume to the service and mount it at `/ceraa-data`. This is
   where sessions, config and files live. Without it the bot loses all
   state on every restart.
4. Set the service variables (see the table below).
5. In Settings, under Networking, generate a public domain. The bot's
   status page will live there.
6. Deploy. The first boot takes about a minute: the start command installs
   `ca-certificates`, `wget` and `busybox-static` and downloads the binary
   before the bot itself starts.

## Variables

Secrets are set on the service's Variables page in Railway; never commit
them anywhere.

| Variable | Secret | What it is |
| --- | --- | --- |
| `TELEGRAM_BOT_TOKEN` | yes | Your BotFather token. The bot cannot start without it. |
| `CERAA_BIN_URL` | no | Where the packed binary is downloaded from. Default: `https://gitlab.com/auxloxyz/ceraa/-/raw/dist-v1.3.2/dist/ceraa-linux-amd64.upx` (move the version tag up as releases do). |
| `CERAA_DATA_DIR` | no | Set to `/ceraa-data`, matching the volume mount and the start command. |
| `CERAA_SYNC_MINUTES` | no | How often, in minutes, Ceraa runs a sync pass. |
| `GOGC` | no | Go runtime memory tuning. `20` is the repo's low-memory starting point (see `AGENTS.md` at the repo root). |
| `GOMAXPROCS` | no | Go runtime memory tuning. `1` is the low-memory starting point. |
| `GOMEMLIMIT` | no | Go runtime memory ceiling. `1800MiB` is the low-memory starting point. |
| `HF_TOKEN` | yes | Only needed if you point `CERAA_BIN_URL` at a private Hugging Face dataset. Leave it unset with the default. |
| `PORT` | injected by Railway | Used by the status page web server. Do not set it. |

## Check it came up

Open the deployment's Deploy logs. A healthy boot prints a single
`telegram polling start offset=0` line, restores sessions, and shows no
`dlopen` or `fazeffi` errors. Then open your public domain: you should see
a status page that re-renders every 15 s with the last few lines of the bot
log. Finally, message the bot on Telegram.

## Upgrading later

The start command re-downloads the binary on every deploy, so shipping a
new build needs no changes here:

1. Refresh the `.upx` (and `SHA256SUMS`) under `dist/` on the public
   `dist-vX.Y.Z` branch.
2. On the Railway service, Deployments tab, click the active deployment's
   actions menu and choose Redeploy.

The bot is down only for the minute or two the redeploy takes. To verify
the new build actually landed, open the service console and run
`md5sum /tmp/ceraa`; it must match the build you shipped.

## How the boot works (reference)

The start command, in order: prepares a browser dir and a status page dir,
installs the three apt packages, downloads the binary from `$CERAA_BIN_URL`
to `/tmp/ceraa`, exports the runtime paths pointing at the `/ceraa-data`
volume, runs `/tmp/ceraa start` with its output teed to `/tmp/bot.log`, and
serves `/tmp/www` (a live tail of that log) with `busybox httpd` on
`$PORT`.

Two things the start command deliberately does not do: the faze companion
library (`libfaze_cdylib.so`) is brought up by the binary itself during boot
(the boot log prints `ceraa: faze-cdylib ready`), and `ps` is not installed
in the container.
