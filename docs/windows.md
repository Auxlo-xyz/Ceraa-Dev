# Running Ceraa on Windows

There is no native Windows build yet. The supported way to run Ceraa on
Windows is WSL2 with a Linux distribution, the same route the OpenCode docs
recommend for Windows users. Inside WSL the regular Linux binary runs
unchanged.

## Why not a native build

- The storage engine (`faze`, loaded through `libfaze_cdylib.so`) is written
  in Rust against POSIX file APIs: `preadv`, `fcntl` byte-range locks,
  `fdatasync`, raw file descriptors. Every session, secret and setting goes
  through it, so nothing else builds until the engine does.
- The daemon lifecycle assumes Unix semantics: `exec` for restart, `SIGUSR1`
  to wake the bot, `SIGTERM` to stop it, `/proc` for process identity, file
  locks, and a pid file. Windows would need a service supervisor and a
  different update path (a running .exe cannot be replaced in place).
- The agent's main tool is a POSIX shell. A native Windows build would have
  to decide what that tool means (PowerShell, Git Bash, or WSL).

Git Bash is not a supported route: the release ships a glibc `ceraa` binary
and an ELF `libfaze_cdylib.so`, which Git Bash cannot execute.

## Install in WSL2

From PowerShell (as administrator, once):

```powershell
wsl --install -d Ubuntu
```

Open the Ubuntu terminal and run the usual Linux install:

```bash
curl -fsSL https://raw.githubusercontent.com/EmperorMK/Ceraa-Dev/main/install.sh | sh
ceraa setup     # Telegram bot token, then provider/model in Telegram onboarding
ceraa doctor
ceraa start
```

Keep projects and the workspace inside the WSL filesystem (for example
`~/ceraa`), not on `/mnt/c/...`. File access across the Windows/Linux
boundary is slow and the agent reads a lot of files.

## Running it in the background

`ceraa start` daemonizes. To bring it back after a reboot, either enable
systemd in WSL (`/etc/wsl.conf`: `[boot]` / `systemd=true`, then
`wsl --shutdown` from PowerShell and reopen) and use the systemd unit, or run
the supervisor script (`scripts/ceraa-supervisor.sh`).

The Mini App is served on loopback. WSL2 forwards localhost to Windows, so
the Telegram desktop client on the same machine reaches it directly; for the
phone the bot exposes it through its tunnel, as on any Linux host.

## What a native port would take

For anyone picking this up later, in dependency order: a Windows build of the
faze engine (Rust, POSIX I/O replaced with Windows equivalents), a
`fazeffi` loader using `LoadLibrary`/`GetProcAddress` instead of
`dlopen`/`dlsym`, then platform files for file locks, process identity,
signals/restart, disk-free queries, the terminal UI, and a decision about the
shell tool.
