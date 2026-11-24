# Ceraa on Railway

The complete recipe for the live Railway deployment. There is no custom
Dockerfile and no real build step: the service runs the stock
`debian:stable-slim` image (Railpack builder, effectively a no-op build) and
one start command that boots everything at deploy time.

Live at the time of writing: deployment a57b5b7e, 2026-11-23 22:41 GMT+1,
EU West (europe-west4), 1 replica, restart on failure with 10 max retries.

## How it boots

`start-command.sh` is the verbatim start command as deployed. Railway stores
it as a single line; keep it that way. What it does, in order:

1. Prepares `/tmp/ocellus-browser` (symlinked into the config dir) and `/tmp/www`.
2. Installs `ca-certificates`, `wget` and `busybox-static` (log: `/tmp/apt.log`).
3. Downloads the packed Ceraa binary from `$CERAA_BIN_URL` to `/tmp/ceraa`
   and makes it executable.
4. Exports the runtime paths pointing at the `/ceraa-data` volume:
   `HOME=/ceraa-data`, `CERAA_HOME=/ceraa-data/config/ceraa`,
   `CERAA_SESSION_FILE=/ceraa-data/sessions`, `CERAA_FILES_DIR=/ceraa-data/files`,
   `CERAA_WORKSPACE_ROOT=/ceraa-data/workspace`.
5. Runs `/tmp/ceraa start`, teeing output to `/tmp/bot.log`.
6. Serves `/tmp/www` with `busybox httpd` on `$PORT`: a page that re-renders
   every 15 s showing the last 3 KB of `bot.log`. This is what the public
   Railway domain shows.

Notes:

- The faze companion library (`libfaze_cdylib.so`) is not fetched by the start
  command; the binary brings it up itself during boot (the boot log prints
  `ceraa: faze-cdylib ready`).
- Everything after the closing quote in `start-command.sh` (the
  `ls /ceraa-data/config/ceraa/ ...` fragment) is legacy residue from earlier
  boots and is inert. It is kept verbatim so the file matches the deployed
  field byte for byte.
- `ps` is not installed in the container.

## Deploying from scratch

1. Railway: new service, deploy the Docker image `debian:stable-slim`.
2. Settings, Deploy, Start command: paste the line from `start-command.sh`.
3. Attach a volume and mount it at `/ceraa-data`.
4. Set the variables below.
5. Settings, Networking: generate a public domain.

## Variables

Values live on the service's Variables page in Railway; secrets are never
stored in this repository.

| Variable | Secret | Purpose |
| --- | --- | --- |
| `TELEGRAM_BOT_TOKEN` | yes | The Telegram bot token |
| `CERAA_BIN_URL` | no | URL of the packed binary. Live value: `https://gitlab.com/auxloxyz/ceraa/-/raw/dist-v1.3.2/dist/ceraa-linux-amd64.upx` |
| `CERAA_DATA_DIR` | no | Data root on the volume: `/ceraa-data` |
| `CERAA_SYNC_MINUTES` | no | Minutes between sync passes |
| `GOGC`, `GOMAXPROCS`, `GOMEMLIMIT` | no | Low-memory Go tuning (recipe in `AGENTS.md` at the repo root) |
| `HF_TOKEN` | yes | Only needed if `CERAA_BIN_URL` points at a private Hugging Face dataset |
| `PORT` | injected by Railway | Used by the status page's httpd; do not set |

## Shipping a new build

The boot re-downloads the binary on every deploy, so a ship is:

1. Build and pack the new binary (low-memory recipe in `AGENTS.md` at the
   repo root; MTProto credentials must be baked in, see `scripts/build.sh`).
2. Refresh `dist/` on the public `dist-vX.Y.Z` branch (auxloxyz/ceraa) with
   the new `.upx` and a refreshed `SHA256SUMS`.
3. Redeploy: Deployments tab, active deployment's actions menu, Redeploy.
4. Verify the boot: in the console, `md5sum /tmp/ceraa` must match the
   shipped build; the deploy log should show a single
   `telegram polling start offset=0`, sessions restored, and no
   dlopen/fazeffi errors.

The bot is down only for the minute or two a redeploy takes.
