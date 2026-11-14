# Hosting the Ceraa Telegram bot 24/7, from zero

Updated 2026-10-31. A click-by-click path for one human at a fresh machine: no accounts exist yet, no files exist yet. This is the recipe that put a real bot on Render's free tier (service UltraMar, https://ultramar.onrender.com). The two deploy files it references live in this repo and contain no credentials and no personal data:

- `scripts/render-huggingface-setup/app.py` - the host program you upload to Hugging Face
- `scripts/render-huggingface-setup/render-command.txt` - the one-line start command you paste into Render

Placeholders you fill in as you go: `<your-name>` (your Hugging Face username), `<bot-token>` (from @BotFather), `<tg-user-id>` (your Telegram numeric id), `<binary-url>` or `<gitlab-token>` (how the binary gets fetched).

## The three pieces

| Piece | What it is | Where it lives |
| --- | --- | --- |
| The bot daemon | ceraa itself, downloaded at boot from a GitLab release | A Render container |
| The host program | `app.py`: downloads the binary, restores your data, starts the daemon, restarts it if it dies, syncs state back every 10 minutes, pings the service so it never sleeps | A private Hugging Face dataset |
| Your data | config, secret key, session files | The same dataset (a seed zip, plus the 10-minute sync) |

Why this shape: the Render container starts with an empty disk every restart, so anything that must survive lives in the dataset, and `app.py` puts it back on each boot.

## Why Render and not Hugging Face Spaces

The first plan was a free Hugging Face Space. Two blockers killed it:

- Hugging Face requires a PRO subscription to run Gradio or Docker Spaces on free cpu-basic hardware, so nothing that runs a daemon fits the free tier. (A free account can still get a Space onto ZeroGPU hardware, but HF refuses to downgrade it to plain CPU without PRO; their API says so word for word.)
- Their published posts about running bots on free Spaces are outdated for anything that actually runs.

Render's free web service is the one no-card host left that runs a daemon: 750 instance-hours a month, 512 MB RAM, and it sleeps after 15 idle minutes. The sleep is handled by a keepalive thread in `app.py` that pings the service's own public URL every 10 minutes.

## Part 1: Hugging Face (the storage locker)

1. Account: sign up at https://huggingface.co/join. Free, email only.
2. Access token: open https://huggingface.co/settings/tokens, Create new token, name it `ceraa-render`, type **Read and Write** (write is needed because the host pushes state back every 10 minutes), create, and copy the `hf_...` value now - it is shown once.
3. Dataset: open https://huggingface.co/new-dataset, name it `ceraa-session`, visibility **Private**, create. A public dataset would expose your session state; private is mandatory.
4. Upload `scripts/render-huggingface-setup/app.py` from this repo to the dataset root. On the dataset page: Add file, Upload file, commit. Or from a terminal:

```
pip install -U "huggingface_hub[cli]"
hf auth login                                          # paste the hf_... token
hf upload <your-name>/ceraa-session app.py app.py --repo-type dataset
```

5. Build the seed zip. Make a folder, put the files from the table below in it, then zip the folder's contents so the files sit at the zip root, not inside a subfolder. `app.py` unpacks it into the daemon's config dir.

| File | Required | What it is |
| --- | --- | --- |
| config.json | yes | ceraa's config. From an existing install: `config.json` in its config dir. |
| secret.key | yes | The encrypted secret store, same dir. |
| bridge-state.json | yes | Telegram bridge state. A fresh minimal file is `{"allowed_user_id": <tg-user-id>}` (your numeric id - message @userinfobot to get it). An existing install's file also carries active_sessions and the always-allow list; keep those. |
| mtproto.session | optional | Telegram user (MTProto) session for large sends, from an existing install. |
| whatsapp.db.bolt | optional | WhatsApp link state. Skip on a fresh install; the bot links from its mini app. |
| whatsapp-status.json, whatsapp-allowlist.json, media-support.json | optional | WhatsApp helpers, same note. |

```
cd seeddir
zip -r ../ceraa-seed.zip .
hf upload <your-name>/ceraa-session ceraa-seed.zip ceraa-seed.zip --repo-type dataset
```

Nothing in these files should be a password or an API token. The Telegram bot token, the Hugging Face token and the GitLab token all live as Render environment variables, never in the dataset.

Optional, existing sessions: an existing install's conversations live in its sessions folder (files named like `tg-<id>.json`, plus `tool-output/` and `subagent-output/`). Pack them into a second zip with entries relative to the sessions folder, and `app.py` unpacks it into the sessions folder at boot:

```
cd /path/to/existing/ceraa/sessions
zip -r ../ceraa-sessions.zip . -x "*.lock" -x ".*"
hf upload <your-name>/ceraa-session ceraa-sessions.zip ceraa-sessions.zip --repo-type dataset
```

Restore order is dataset-first: synced-back files land before the zips unpack, and the zips only fill gaps, so a newer synced file is never overwritten by an older seed.

## Part 2: Render (the host)

1. Sign up at https://dashboard.render.com. The free plan needs no card.
2. New + , Web Service.
3. Source: **Existing Image**, Image URL `docker.io/library/python:3.11-slim`.
4. Name: anything. Region: any (Frankfurt used here). Instance Type: **Free**.
5. Environment variables (Add for each):

| Key | Value |
| --- | --- |
| HF_TOKEN | the `hf_...` token from Part 1 |
| TELEGRAM_BOT_TOKEN | the token @BotFather gave you (new bot: `/newbot`; existing: `/mybots`) |
| CERAA_SESSION_REPO | `<your-name>/ceraa-session` |
| CERAA_BIN_URL | `<binary-url>` - see the binary note below, OR use the two keys under it instead |
| CERAA_SYNC_MINUTES | optional, default 10 |

Binary note: `app.py` fetches the `ceraa-linux-amd64` binary from a GitLab release asset. Project uploads download anonymously only through the id-based path `https://gitlab.com/-/project/<project-id>/uploads/<secret>/<file>`; the namespace-path form redirects anonymous visitors to a sign-in page. If you would rather keep the release fully private, skip `CERAA_BIN_URL` and set `CERAA_GITLAB_PROJECT = <owner>/<project>` plus `GITLAB_TOKEN = <token with read_api>`; the app resolves the release by tag (`CERAA_TAG`, default `v1.0.2`) and rewrites the link itself.

6. Advanced, Docker Command: paste the single line from `scripts/render-huggingface-setup/render-command.txt` after replacing `<your-name>` in the dataset URL. It must stay one line.
7. Create Web Service. Nothing builds (the image is pulled as is), then the container boots.

## Part 3: first boot and verification

Watch the deploy log. In order: `BOOT:bootstrap-running`, the pip install lines, `BOOT:app.py-fetched-launching-bot`, then `app.py`'s own lines: `booting: fetching ceraa binary`, `restoring session from the dataset`, `sessions restored: N json files`, `starting`, `running`. The service's public URL then serves a status page with the daemon state, the WhatsApp link state and the log tail.

Message your bot on Telegram. It answers only the Telegram id in `bridge-state.json`; everyone else gets "unauthorized".

## Day to day

- Update the host program: upload the new `app.py` to the dataset, then Restart the service in the Render dashboard. A fresh container pulls the new file on boot.
- State survives restarts: the sync loop pushes the WhatsApp and Telegram state files, plus everything under `sessions/` (conversation files and tool output), to the dataset every 10 minutes.
- The free plan sleeps a service after 15 idle minutes; the keepalive thread pings the service's own URL every 10 minutes so the daemon stays up. 750 free instance-hours cover a full month.
- One-owner rule: only one instance may hold the session. Stop any local copy of the bot before the Render one takes over, and vice versa.

## The two traps that caused three failed deploys

1. Render's Docker Command field runs the string in exec form, not through a shell. Shell syntax like `|` pipes is never interpreted; an `echo blob | base64 -d | bash` start command just echoes the whole line as text and exits 0, which Render reports as "Application exited early" with no error anywhere. The fix: express the whole bootstrap as one `python3 -c` program, written with zero spaces inside so argument splitting can never mangle it, no pipes, no shell quoting.
2. A container that does useful work before opening its port gets killed as "exited early" even when the work is fine. The bootstrap therefore binds `PORT` first and only then installs and fetches. Failures stay visible because stderr is redirected to stdout before anything can go wrong.

## Troubleshooting

| Symptom | Meaning | Fix |
| --- | --- | --- |
| `Application exited early`, no output | The command never ran as intended (exec-form trap) or died before the port opened | Use the zero-space `python3 -c` bootstrap in `scripts/render-huggingface-setup/render-command.txt` |
| `BOOT:` lines then an `HTTP 401` traceback | `HF_TOKEN` missing or wrong on Render | Re-set the env var, redeploy |
| Dataset download 401 without a token | The dataset is private | The bootstrap already sends `[REDACTED_TEST_SECRET]$HF_TOKEN`; check the token type is Read and Write |
| Bot answers everyone "unauthorized" | The seed had no usable `bridge-state.json` | Re-zip the seed with `{"allowed_user_id": <tg-user-id>}` and restart |
| Bot answers but the old session is empty | The session files never reached the dataset | Pack the sessions folder (Part 1, optional step), upload `ceraa-sessions.zip`, restart |
| Binary download fails | Wrong GitLab URL shape or a private release without a token | Use the id-based `/-/project/<id>/uploads/<secret>/<file>` path, or `CERAA_GITLAB_PROJECT` + `GITLAB_TOKEN` |
| `[ceraa] running` then `bot daemon not alive, restarting` | The daemon crashes after start | Read `ceraa.log`; the status page shows its tail |
| No pip output in the log at all | The bootstrap never ran | Check the Docker Command field for stray spaces or shell syntax |
