# Running Ceraa 24/7 on Render's free tier

Written 2026-10-31. This documents the full path that put the Ceraa Telegram bot on a free always-on host, why Hugging Face Spaces turned out to be a dead end, and the two Render traps that caused three failed deploys before the working recipe below. The live service is **UltraMar** at https://ultramar.onrender.com.

## Why Render and not Hugging Face Spaces

The first plan was a free Hugging Face Space. Two blockers killed it:

- Hugging Face requires a PRO subscription to run Gradio or Docker Spaces on free cpu-basic hardware, so nothing that runs a daemon fits the free tier. (A free account can still get a Space onto ZeroGPU hardware, but HF refuses to downgrade it to plain CPU without PRO; their API says so word for word.)
- Their published posts about running bots on free Spaces are outdated for anything that actually runs.

Render's free web service is the one no-card host left that runs a daemon: 750 instance-hours a month, 512 MB RAM, and it sleeps after 15 idle minutes. The sleep is handled by a keepalive thread in the app that pings the service's own public URL every 10 minutes.

## How it fits together

| Piece | Role |
| --- | --- |
| Render web service UltraMar | The host. Docker image `python:3.11-slim`, free plan, Frankfurt. |
| Docker Command | One `python3 -c` bootstrap program (below). No shell involved. |
| Private HF dataset `georgehorson2/ceraa-session` | Storage locker. Holds `app.py` and `ceraa-seed.zip`. |
| `HF_TOKEN` env var on Render | Read access to that private dataset. |
| GitLab release upload | The `ceraa-linux-amd64.upx` binary, downloadable anonymously via the id-based `/-/project/<id>/uploads/...` path. |

Boot sequence, in order:

1. The bootstrap binds the service `PORT` immediately with a small status server, so the container can never be flagged "exited early" while the real work runs. It also redirects stderr into stdout so every failure shows in the log.
2. It runs `pip install requests huggingface_hub` with visible output.
3. It downloads `app.py` from the private dataset using `HF_TOKEN` and execs it.
4. `app.py` downloads the ceraa binary from the GitLab release, restores the session bundle (`ceraa-seed.zip`: config, secret key, WhatsApp and MTProto session files) into a config dir, and starts the daemon with `XDG_CONFIG_HOME` pointed there.
5. A watchdog restarts the daemon if it dies, a sync loop uploads the state files back to the dataset every 10 minutes, and the keepalive thread pings the public URL so the instance never sleeps.

One-owner rule: only one instance may hold the session at a time. If a local copy of the bot is also running, stop it; two clients on one session fight each other.

## The working recipe, step by step

1. Hugging Face: create the private dataset `ceraa-session`, upload `app.py` and `ceraa-seed.zip`, and create an access token with read and write access to it.
2. Render: New Web Service, Existing Image, `docker.io/library/python:3.11-slim`, region Frankfurt, plan Free.
3. Environment: add `HF_TOKEN` with the token value.
4. Docker Command: paste the bootstrap below, then Save & Deploy.
5. Verify the log: `BOOT:bootstrap-running` first, then the pip output, then `BOOT:app.py-fetched-launching-bot`, then the app's own `[ceraa] booting:` lines and finally `[ceraa] running`. The public URL serves a live status page.

The Docker Command, exactly as deployed (the only spaces are between `python3`, `-c` and the program; the program itself has none, which is deliberate):

```text
python3 -c s=__import__('sys');o=__import__('os');t=__import__('threading');sk=__import__('socket');sb=__import__('subprocess');u=__import__('urllib.request',fromlist=['q']);o.dup2(1,2);print('BOOT:bootstrap-running',flush=True);p=int(o.environ.get('PORT','10000'));S=sk.socket();S.setsockopt(sk.SOL_SOCKET,sk.SO_REUSEADDR,1);S.bind(('0.0.0.0',p));S.listen(64);sb.run([s.executable,'-m','pip','install','--no-input','--progress-bar','off','requests','huggingface_hub'],check=True);h={'Authorization':'Bearer'+chr(32)+o.environ.get('HF_TOKEN','')};open('/tmp/app.py','wb').write(u.urlopen(u.Request('https://huggingface.co/datasets/georgehorson2/ceraa-session/resolve/main/app.py',headers=h),timeout=120).read());print('BOOT:app.py-fetched-launching-bot',flush=True)
```

## The two traps that caused three failed deploys

1. Render's Docker Command field runs the string in exec form, not through a shell. Shell syntax like `|` pipes is never interpreted; an `echo blob | base64 -d | bash` start command just echoes the whole line as text and exits 0, which Render reports as "Application exited early" with no error anywhere. The fix: express the whole bootstrap as one `python3 -c` program, written with zero spaces so argument splitting can never mangle it, with no pipes and no shell quoting to honor.
2. A container that does useful work before opening its port gets killed as "exited early" even when the work is fine. The bootstrap therefore opens `PORT` first and only then installs and fetches. Failures stay visible because stderr is redirected to stdout before anything can go wrong.

## Day to day

- Change `app.py` in the dataset, then hit Restart on the service in the Render dashboard. A fresh container pulls the new file on boot.
- State is safe across reboots: the sync loop pushes `whatsapp.db.bolt`, `mtproto.session`, `bridge-state.json` and friends to the dataset every 10 minutes, and a new container restores from there.
- If the status page goes stale or the service stops answering, open the deploy log and look for the `BOOT:` lines; whatever stopped is printed right after the last one.

## Troubleshooting

| Symptom | Meaning | Fix |
| --- | --- | --- |
| `Application exited early`, no output | The command never ran as intended (exec-form trap) or died before the port opened | Use the zero-space `python3 -c` bootstrap above |
| `BOOT:` lines then an `HTTP 401` traceback | `HF_TOKEN` missing or wrong on Render | Re-set the env var, redeploy |
| `[ceraa] running` then `bot daemon not alive, restarting` | The daemon itself crashes after start | Read `ceraa.log`; the status page shows its tail only while the app state is `error` |
| Dataset download 401 without a token | The dataset is private | Send `[REDACTED_TEST_SECRET]<token>` |
| Binary download fails | The GitLab upload URL must use the id-based anonymous path | `https://gitlab.com/-/project/<id>/uploads/<secret>/<file>` |
| No pip output in the log at all | The bootstrap never ran | Check the Docker Command field for stray spaces or shell syntax |
