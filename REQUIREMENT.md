# Ceraa — Hosting Requirements

What a machine needs to run Ceraa, and why each number is what it is.

Figures were **measured on the development host** on 2026-09-28 and
**re-measured in a production deployment** (a Railway container capped at
1 GiB) on 2026-12-12, not estimated. The method is recorded at the bottom so
anyone can reproduce them rather than take them on trust.

---

## Short answer

**A $3/month VPS is enough to run Ceraa.** 1 GB of RAM runs it without the
browser tool: the production deployment runs in a 1 GiB container and peaked
at 0.96 GiB there. The one thing to know in advance is that Ceraa's **browser
tool** needs Google Chrome, and Chrome alone accounts for most of the memory,
so with the browser tool budget 2 GB.

| | Minimum | Recommended |
| --- | --- | --- |
| RAM | 1 GB | 2 GB |
| Disk | 20 GB | 40 GB |
| vCPU | 1 | 2 |
| Bandwidth | 100 GB/mo | 500 GB/mo |
| OS | Ubuntu 24.04 LTS, glibc | Ubuntu 24.04 LTS, glibc |

If you deploy the **prebuilt binary**, 20 GB of disk and no Go toolchain are
enough, and the whole install is about 50 MB. If you build from source, budget
another ~500 MB for Chrome and ~1.5 GB transient for the build.

---

## Measured footprint

| Component | Memory | Disk |
| --- | --- | --- |
| Ceraa (running, production, 2026-12-12) | **145 MB** RSS | 20 MB binary |
| Ceraa (running, fresh dev host, 2026-09-28) | 18 MB RSS | 29 MB binary |
| cloudflared companion (Mini App tunnel) | 30 MB | 40 MB |
| Google Chrome, headless, blank page | **793 MB** across 21 processes | 435 MB |
| Cold `go build`, peak | 651 MB | — |
| Warm `go build`, peak | 299 MB | — |
| Config, secrets, skills | — | ~1 MB |
| Session history | — | 8 MB over 4 days (83 MB in production) |

The 1 GiB production container peaked at **0.96 GiB** of its limit (page cache
and the rest of the container included), which is why 1 GB is the floor and
not a comfortable size.

The headline number is the contrast: **Ceraa is at most 145 MB, and Chrome is
793 MB.** Ceraa is not the thing that needs a big server. The browser is.

---

## Memory budget

A realistic picture with the browser tool in play:

| | |
| --- | --- |
| OS and base packages | ~300 MB |
| Ceraa | 145 MB |
| cloudflared (if the Mini App tunnel runs) | 30 MB |
| Chrome headless, idle | 793 MB |
| **Total** | **~1.3 GB of 2 GB** |

This fits in 2 GB, and the remaining headroom absorbs a real page loading,
which uses more than the blank page that was measured. The browser tool is
`Sequential()`, so only one Chrome runs at a time, which is what keeps this
from multiplying. On a 1 GB box Chrome does not fit: the browser tool is what
forces 2 GB.

**What tightens it:** leaving a browser session open while compiling, or
running anything else on the box. The Linux OOM killer will take the largest
process, which under those conditions may be Chrome mid-navigation rather than
Ceraa itself.

**Without the browser tool**, 1 GB is enough: Ceraa and its companion
processes stay under 200 MB, and the production deployment runs in exactly
that, peaking at 0.96 GiB of its 1 GiB limit.

---

## Disk

Ceraa's own footprint is about 200 MB: a 29 MB binary, ~1 MB of config, and
Chrome at 435 MB if you want the browser tool. 20 GB is comfortable. The
production Railway volume is far smaller - 434 MB total, 154 MB used on
2026-12-12 (66 MB config, 83 MB sessions) - and still has room, but that is
not a size to plan a long-lived deployment around.

Two things grow over time and are worth knowing about:

- **Session history has no automatic pruning.** It reached 8 MB over four days
  of use, so months of use lands somewhere in the low hundreds of MB. Not urgent,
  but there is no built-in retention policy — nothing deletes old sessions for
  you.
- **Browser screenshots** accumulate in the data directory when the browser tool
  is used. Small individually, unbounded in aggregate.

---

## Network

Ceraa talks to Telegram by **long polling**, which is an outbound HTTPS
connection. There is no webhook and therefore:

- **No inbound ports need to be open.** A VPS with a closed firewall works.
- Outbound HTTPS to `api.telegram.org` and to your chosen model provider.
- Bandwidth use is dominated by model traffic, which is proxied text. 100 GB/month
  is far more than typical use; the browser tool is the only component that
  moves meaningful data, and even that is a small fraction of 1 TB.

---

## Operating system

Ceraa is a single Go binary, which removes almost all OS concerns. One real
constraint:

> **The binary is dynamically linked against glibc** (`libc.so.6` → Go's cgo
> resolver). It therefore needs a glibc-based distribution.
> **Alpine will not run it as-is** — musl is a different libc. Rebuilding with
> `CGO_ENABLED=0` produces a fully static binary that would, but that is a change
> to make deliberately rather than discover on the box.

Between glibc distributions the binary is portable in both directions, since
glibc is backward compatible.

**Prefer Ubuntu 24.04 LTS over 26.04.** 26.04 is not yet a widely deployed LTS and
is thinly documented for debugging. For a box you will SSH into when something
breaks, the older LTS is the lower-risk default. Ceraa needs nothing beyond
`glibc` and a CA bundle, so either works.

Nothing else is required: no Node, no Bun, no Python, no database server. Session
state is files.

---

## Deployment

### Recommended: ship the prebuilt binary

Upload `bin/ceraa` (29 MB), create a systemd unit, done.

- No Go toolchain on the VPS
- No build step, so no 651 MB transient memory spike
- Reproducible, and the version is exactly what was tested

### Alternative: build from source

Install Go 1.27.0, then `go build -o bin/ceraa .`. Needs ~1.5 GB transiently and
network access to fetch modules. Choose this if you intend to change the code on
the box.

### Supervisor

Run it under systemd with `Restart=always` so it comes back after a reboot or a
crash. It runs as a single long-lived process holding one Telegram polling
connection — there is nothing to supervise in a process tree.

A minimal unit:

```ini
[Unit]
Description=Ceraa
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
Environment=CERAA_HOME=/var/lib/ceraa
# Set the workspace explicitly. See "Where the workspace lands" below — the
# default depends on where the binary is, and /usr/local/bin is a bad answer.
Environment=CERAA_WORKSPACE_ROOT=/srv/ceraa/workspace
ExecStart=/usr/local/bin/ceraa start
Restart=always
RestartSec=5
User=ceraa

[Install]
WantedBy=multi-user.target
```

`CERAA_HOME` pins the data directory. Ceraa resolves `~/.config/ceraa` otherwise,
which is why the launcher script sets it explicitly — a daemon's `HOME` is not
something to rely on.

### Where the workspace lands

This is the one setting people get wrong, so set it explicitly rather than
relying on the default.

With no configuration, Ceraa derives the workspace from the location of its own
binary, treating a `bin` directory as "inside an install tree":

| binary at | workspace becomes |
| --- | --- |
| `/opt/ceraa/bin/ceraa` | `/opt/ceraa/workspace` |
| `/home/dev/myagent/ceraa` | `/home/dev/myagent/workspace` |
| `/usr/local/bin/ceraa` | **`/usr/local/workspace`** |
| `/root/ceraa` | **`/root/workspace`** |

The last two are traps, and `/usr/local/bin` is exactly where a systemd unit
usually installs to. Both are awkward places for someone's project files, and
neither is writable by a non-root user — Ceraa creates the workspace at startup,
so the symptom is a bot that refuses to start.

Two options, both fine:

- **Set `CERAA_WORKSPACE_ROOT`** to somewhere sensible, as the unit above does.
  This is the recommendation.
- **Install into a directory of its own**, such as `/opt/ceraa/bin/ceraa`, and
  accept the derived `/opt/ceraa/workspace`.

Either way, run as a dedicated unprivileged user, and make sure the workspace is
writable by it.

### Google Chrome, only if you want the browser tool

Not installed by Ceraa; it is required only by the `browser` tool. Install
Google Chrome stable. Everything else — filesystem, shell, web, Telegram — works
without it.

---

## Verifying a deployment

Once running:

- The log records `Recorded daemon pid <n>` on start
- A request shows `agent run: provider=<id> model=<id> host=<host>` — that host
  is the endpoint actually being used, which is worth checking when a provider
  misbehaves
- `workspace_root` in `config.json` must be a real directory. Ceraa will happily
  run in a path that does not exist and report an empty workspace, so confirm it
  once at setup rather than debugging it later

---

## How these numbers were obtained

```sh
# Ceraa's own memory
ps -o rss= -p "$(pgrep -f 'ceraa start')" | awk '{printf "%.1f MB\n", $1/1024}'

# Chrome headless, blank page — the number that decides the server size
google-chrome-stable --headless=new --no-sandbox --disable-gpu \
  --user-data-dir=/tmp/chromeprobe about:blank &
sleep 8
ps -eo rss,comm | grep -i chrome | awk '{s+=$1; n++} END {printf "%d procs, %.0f MB\n", n, s/1024}'

# Build cost
go clean -cache && go build -o /tmp/probe .   # cold: 651 MB peak
go build -o /tmp/probe .                     # warm: 299 MB peak

# Binary linkage, which decides whether Alpine works
ldd bin/ceraa

# Production container (2026-12-12, Railway, capped at 1 GiB)
cat /sys/fs/cgroup/memory.max    # 999997440  (~1 GiB)
cat /sys/fs/cgroup/memory.peak   # 1005113344 (0.96 GiB peak)
rg '^VmRSS' /proc/<ceraa pid>/status   # 145 MB for the daemon
df -h /ceraa-data               # 434 MB volume, 154 MB used
```

Measured on a 4 vCPU host. The Chrome figure is the one most likely to vary by
machine and by page; treat 793 MB as a floor for a blank page rather than a
ceiling for a real one.
