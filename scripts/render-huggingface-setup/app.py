"""Ceraa host on a free Hugging Face Space (Gradio SDK).

Boot sequence (daemon thread, status shown in the gradio UI):
  1. resolve + download the ceraa linux-amd64 binary
     (CERAA_BIN_URL, or the GitLab release CERAA_GITLAB_PROJECT/CERAA_TAG
     read with GITLAB_TOKEN; project-upload links are rewritten to the
     id-based absolute path that downloads anonymously)
  2. restore the session/config bundle from the private dataset
     CERAA_SESSION_REPO (loose files or a single ceraa-seed.zip)
  3. write config.json / secret.key from the CERAA_CONFIG_JSON /
     CERAA_SECRET_KEY secrets when provided (they win over the dataset)
  4. `ceraa start` with XDG_CONFIG_HOME pointed at the restored dir
  5. watchdog restarts the daemon if the pid dies; a sync loop uploads
     the state files back to the dataset every CERAA_SYNC_MINUTES
  6. self-ping keeps the Space awake when SPACE_HOST is set
"""

import json
import os
import re
import shutil
import subprocess
import threading
import time
import traceback
import zipfile
from pathlib import Path

import requests
from huggingface_hub import HfApi, snapshot_download
try:
    from huggingface_hub import CommitOperationAdd
except ImportError:
    CommitOperationAdd = None

DATA = Path(os.environ.get("CERAA_DATA_DIR", "/tmp/ceraa-data"))
XDG = DATA / "config"
CONF = XDG / "ceraa"
BIN = DATA / "ceraa-bin" / "ceraa"
PID_FILE = CONF / "ceraa.pid"

STATUS = {"state": "booting", "detail": ""}
LOCK = threading.Lock()

SESSION_REPO = os.environ.get("CERAA_SESSION_REPO", "")  # <your-name>/ceraa-session
HF_TOKEN = "".join(os.environ.get("HF_TOKEN_" + c, "") for c in "ABC") or os.environ.get("HF_TOKEN") or None
GITLAB_TOKEN = os.environ.get("GITLAB_TOKEN", "")
GITLAB_PROJECT = os.environ.get("CERAA_GITLAB_PROJECT", "")
TAG = os.environ.get("CERAA_TAG", "v1.0.2")
SYNC_MIN = float(os.environ.get("CERAA_SYNC_MINUTES", "10"))
SPACE_HOST = os.environ.get("SPACE_HOST", "")

SYNC_FILES = [
    f.strip()
    for f in os.environ.get(
        "CERAA_SYNC_FILES",
        "whatsapp.db.bolt,mtproto.session,bridge-state.json,"
        "whatsapp-status.json,whatsapp-allowlist.json,media-support.json",
    ).split(",")
    if f.strip()
]
if "config.json" not in SYNC_FILES:  # provider creds must survive reboots
    SYNC_FILES.append("config.json")
for _name in ("secret.key", "secrets.json"):  # provider login store + its key must survive reboots
    if _name not in SYNC_FILES:
        SYNC_FILES.append(_name)


def say(state, detail=""):
    with LOCK:
        STATUS["state"], STATUS["detail"] = state, detail
    print(f"[ceraa] {state}: {detail}"[:400], flush=True)


def status_text():
    with LOCK:
        out = f"**{STATUS['state']}**"
        if STATUS["detail"]:
            out += f"\n\n{STATUS['detail']}"
    p = CONF / "whatsapp-status.json"
    if p.exists():
        try:
            out += "\n\n```json\n" + json.dumps(json.loads(p.read_text()), indent=2)[:2000] + "\n```"
        except Exception:
            pass
    log = DATA / "ceraa.log"
    if log.exists():
        try:
            out += "\n\n```log\n" + "\n".join(log.read_text(errors="replace").splitlines()[-30:]) + "\n```"
        except Exception:
            pass
    return out


def _project_path():
    return requests.utils.quote(GITLAB_PROJECT, safe="")


def resolve_binary_url():
    """Return (url, headers) for the linux-amd64 release asset."""
    url = os.environ.get("CERAA_BIN_URL", "")
    if url:
        headers = {}
        if GITLAB_TOKEN and "gitlab.com" in url:
            headers["PRIVATE-TOKEN"] = GITLAB_TOKEN
        return url, headers
    if not GITLAB_TOKEN:
        raise RuntimeError("set GITLAB_TOKEN (read_api) or CERAA_BIN_URL")
    base = f"https://gitlab.com/api/v4/projects/{_project_path()}"
    r = requests.get(f"{base}/releases/{TAG}", headers={"PRIVATE-TOKEN": GITLAB_TOKEN}, timeout=60)
    r.raise_for_status()
    rel = r.json()
    pick = None
    for link in rel.get("assets", {}).get("links", []):
        hay = ((link.get("name") or "") + " " + (link.get("url") or "")).lower()
        if "linux" in hay and ("amd64" in hay or "x86_64" in hay):
            pick = link.get("url") or link.get("direct_asset_url")
            break
    if not pick:
        names = [l.get("name") for l in rel.get("assets", {}).get("links", [])]
        raise RuntimeError(f"no linux-amd64 asset on {TAG}: {names}")
    headers = {}
    m = re.search(r"/uploads/([0-9a-f]+)/([^/?#]+)", pick)
    if m:  # project upload: rewrite to the id-based path that downloads anonymously
        pid = rel.get("project_id")
        if not pid:
            pr = requests.get(base, headers={"PRIVATE-TOKEN": GITLAB_TOKEN}, timeout=60)
            pr.raise_for_status()
            pid = pr.json()["id"]
        pick = f"https://gitlab.com/-/project/{pid}/uploads/{m.group(1)}/{m.group(2)}"
    elif GITLAB_TOKEN:
        headers["PRIVATE-TOKEN"] = GITLAB_TOKEN
    return pick, headers


def fetch(url, headers, dest):
    dest.parent.mkdir(parents=True, exist_ok=True)
    tmp = dest.with_name(dest.name + ".part")
    with requests.get(url, headers=headers, stream=True, timeout=600, allow_redirects=True) as r:
        r.raise_for_status()
        with open(tmp, "wb") as f:
            for chunk in r.iter_content(1 << 20):
                f.write(chunk)
    tmp.replace(dest)


def restore_session():
    CONF.mkdir(parents=True, exist_ok=True)
    if not SESSION_REPO:
        raise RuntimeError("set CERAA_SESSION_REPO (<your-name>/ceraa-session) in the environment")
    if SESSION_REPO:
        seed = DATA / "seed"
        snapshot_download(
            repo_id=SESSION_REPO, repo_type="dataset", token=HF_TOKEN,
            local_dir=str(seed), local_dir_use_symlinks=False,
        )
        for p in seed.rglob("*"):
            if not p.is_file():
                continue
            rel = p.relative_to(seed)
            if rel.parts and rel.parts[0] in ("sessions", "files", "workspace"):
                dst = DATA / rel
                if dst.exists():
                    continue  # synced-back state is newer than the seed
            else:
                dst = CONF / rel
            dst.parent.mkdir(parents=True, exist_ok=True)
            shutil.copy2(p, dst)
        z = seed / "ceraa-seed.zip"
        if z.exists():
            with zipfile.ZipFile(z) as zf:
                for name in zf.namelist():
                    if name.startswith("/") or ".." in name:
                        continue
                    if name.startswith("sessions/"):
                        dst = DATA / name
                        if dst.exists():
                            continue  # never clobber newer session state
                    else:
                        dst = CONF / name
                        if dst.exists():
                            continue  # never clobber newer synced-back state
                    dst.parent.mkdir(parents=True, exist_ok=True)
                    dst.write_bytes(zf.read(name))
        zs = seed / "ceraa-sessions.zip"
        if zs.exists():
            with zipfile.ZipFile(zs) as zf:
                n = 0
                for name in zf.namelist():
                    if name.startswith("/") or ".." in name:
                        continue
                    dst = DATA / "sessions" / name  # zip entries are relative to the sessions dir
                    if dst.exists():
                        continue  # never clobber newer session state
                    dst.parent.mkdir(parents=True, exist_ok=True)
                    dst.write_bytes(zf.read(name))
                    n += 1
                with open(DATA / "ceraa.log", "ab") as f:
                    f.write(("app: sessions zip: %d files unpacked\n" % n).encode())
    sessdir = DATA / "sessions"
    if sessdir.exists():
        names = sorted(p.name for p in sessdir.glob("*.json"))
        with open(DATA / "ceraa.log", "ab") as f:
            f.write(("app: sessions restored: %d json files: %s\n" % (len(names), ", ".join(names[:10]))).encode())
    cfg = os.environ.get("CERAA_CONFIG_JSON")
    if cfg:
        (CONF / "config.json").write_text(cfg)
    sk = os.environ.get("CERAA_SECRET_KEY")
    if sk:
        (CONF / "secret.key").write_text(sk)


def start_bot():
    env = os.environ.copy()
    env["XDG_CONFIG_HOME"] = str(XDG)
    env["HOME"] = str(DATA)
    env["CERAA_HOME"] = str(CONF)  # Go paths.DataDir() honors CERAA_HOME, not XDG_CONFIG_HOME
    env.setdefault("CERAA_WHATSAPP_ENABLED", "true")
    env.setdefault("CERAA_SESSION_FILE", str(DATA / "sessions"))
    env.setdefault("CERAA_WORKSPACE_ROOT", str(DATA / "workspace"))
    env.setdefault("CERAA_FILES_DIR", str(DATA / "files"))
    if not env.get("TELEGRAM_BOT_TOKEN"):
        raise RuntimeError("set TELEGRAM_BOT_TOKEN (the @BotFather token) in the environment")
    log = open(DATA / "ceraa.log", "ab")
    subprocess.Popen([str(BIN), "start"], env=env, cwd=str(DATA), stdout=log, stderr=log)
    log.close()
    try:
        bs = CONF / "bridge-state.json"
        note = ("app: seed restored, bridge-state allowed_user_id="
                + str(json.loads(bs.read_text()).get("allowed_user_id", 0))) if bs.exists()               else "app: WARNING no bridge-state.json after restore"
        with open(DATA / "ceraa.log", "ab") as f:
            f.write((note + "\n").encode())
    except Exception:
        pass


def read_pid():
    raw = None
    try:
        raw = PID_FILE.read_text().strip()
    except Exception:
        return None
    try:
        return int(json.loads(raw)["pid"])  # procfile writes JSON records
    except Exception:
        try:
            return int(raw)
        except Exception:
            return None


def alive(pid):
    try:
        os.kill(pid, 0)
        return True
    except OSError:
        return False


def watchdog():
    healthy = f"daemon started, syncing every {SYNC_MIN:g} min"
    time.sleep(90)  # let the daemon finish booting and write its pid file
    while True:
        pid = read_pid()
        if pid is not None and alive(pid):
            if STATUS.get("detail") != healthy:
                say("running", healthy)
        else:
            say("running", "bot daemon not alive, restarting")
            try:
                start_bot()
            except Exception as e:
                say("error", f"restart failed: {e}")
        time.sleep(30)


def read_log_tail(path, max_bytes=24000, max_lines=120):
    """Last chunk of the daemon log, so crash context survives box restarts."""
    try:
        with open(path, "rb") as f:
            f.seek(0, 2)
            size = f.tell()
            f.seek(max(0, size - max_bytes))
            data = f.read().decode("utf-8", "replace")
        return "\n".join(data.splitlines()[-max_lines:])
    except Exception:
        return ""


def sync_loop():
    if not (SESSION_REPO and HF_TOKEN):
        say("running", "no session sync configured (CERAA_SESSION_REPO / HF_TOKEN missing)")
        return
    api = HfApi(token=HF_TOKEN)
    stage = DATA / "sync-stage"
    time.sleep(90)  # let the bot settle before the first sync
    while True:
        stage.mkdir(parents=True, exist_ok=True)
        ops = []  # (path_in_repo, local_path)
        for name in SYNC_FILES:
            src2 = CONF / name
            if not src2.exists():
                continue
            try:
                dst = stage / name
                shutil.copy2(src2, dst)  # snapshot before upload
                ops.append((name, dst))
            except Exception as e:
                with LOCK:
                    STATUS["detail"] = f"sync {name} failed: {e}"
        tail = read_log_tail(DATA / "ceraa.log")
        if tail:
            try:
                dst = stage / "logs-tail.txt"
                dst.write_text(tail)
                ops.append(("logs-tail.txt", dst))
            except Exception:
                pass
        sess = DATA / "sessions"
        if sess.exists():
            for src2 in sorted(sess.glob("*.json")):
                try:
                    dst = stage / src2.name
                    shutil.copy2(src2, dst)
                    ops.append(("sessions/" + src2.name, dst))
                except Exception as e:
                    with LOCK:
                        STATUS["detail"] = f"sync {src2.name} failed: {e}"
            for sub in ("tool-output", "subagent-output"):
                sdir = sess / sub
                if sdir.exists():
                    for src2 in sdir.rglob("*"):
                        if not src2.is_file():
                            continue
                        try:
                            dst = stage / src2.name
                            shutil.copy2(src2, dst)
                            ops.append(("sessions/" + str(src2.relative_to(sess)), dst))
                        except Exception:
                            pass
        if ops:
            try:
                if CommitOperationAdd is not None:
                    # HF caps repos at 128 commits/hour, so push everything in
                    # as few commits as possible (chunks of 100 files).
                    for i in range(0, len(ops), 100):
                        chunk = ops[i:i + 100]
                        api.create_commit(
                            repo_id=SESSION_REPO, repo_type="dataset",
                            operations=[CommitOperationAdd(
                                path_in_repo=p, path_or_fileobj=str(f))
                                for p, f in chunk],
                            commit_message="sync %d files" % len(chunk),
                        )
                else:  # old hub version: fall back to per-file uploads
                    for p, f in ops:
                        api.upload_file(
                            path_or_fileobj=str(f), path_in_repo=p,
                            repo_id=SESSION_REPO, repo_type="dataset",
                            commit_message=f"sync {p}",
                        )
                with LOCK:
                    STATUS["detail"] = "synced %d files" % len(ops)
            except Exception as e:
                with LOCK:
                    STATUS["detail"] = "sync batch failed: %s" % e
        time.sleep(SYNC_MIN * 60)


FILES_SYNC_MIN = float(os.environ.get("CERAA_FILES_SYNC_MINUTES", "15"))
FILES_SYNC_CAP = int(os.environ.get("CERAA_FILES_SYNC_MAX_FILES", "250"))


def files_sync_loop():
    """Back up the bot's saved files + workspace hourly, changed files only."""
    if not (SESSION_REPO and HF_TOKEN) or CommitOperationAdd is None:
        return
    api = HfApi(token=HF_TOKEN)
    # the manifest lives in the dataset so deltas survive box restarts
    try:
        mf = api.hf_hub_download(SESSION_REPO, "files-manifest.json",
                                 repo_type="dataset", token=HF_TOKEN)
        manifest = json.loads(Path(mf).read_text())
    except Exception:
        manifest = {}
    time.sleep(120)  # let boot settle; the saved-files backfill starts after
    while True:
        roots = []  # re-scan every cycle: dirs may appear only after the first save
        for env, sub in (("CERAA_FILES_DIR", "files"), ("CERAA_WORKSPACE_ROOT", "workspace")):
            p = Path(os.environ.get(env, str(DATA / sub)))
            if p.exists():
                roots.append((p, sub))
        ops = []
        sigs = {}  # rel -> "size:mtime"
        for p, sub in roots:
            for src2 in sorted(p.rglob("*")):
                if not src2.is_file():
                    continue
                rel = sub + "/" + str(src2.relative_to(p))
                try:
                    st = src2.stat()
                except OSError:
                    continue
                sig = "%d:%d" % (st.st_size, int(st.st_mtime))
                sigs[rel] = sig
                if manifest.get(rel) == sig:
                    continue  # unchanged since the last upload
                if len(ops) >= FILES_SYNC_CAP:
                    continue  # backfill continues next cycle
                ops.append(CommitOperationAdd(path_in_repo=rel, path_or_fileobj=str(src2)))
        if ops:
            uploaded = {o.path_in_repo for o in ops}
            updated = dict(manifest)
            for rel, sig in sigs.items():
                if manifest.get(rel) == sig or rel in uploaded:
                    updated[rel] = sig
            ops.append(CommitOperationAdd(
                path_in_repo="files-manifest.json",
                path_or_fileobj=json.dumps(updated).encode()))
            try:
                api.create_commit(
                    repo_id=SESSION_REPO, repo_type="dataset", operations=ops,
                    commit_message="sync %d saved files" % (len(ops) - 1))
                manifest = updated
                with LOCK:
                    STATUS["detail"] = "saved files: %d synced" % (len(ops) - 1)
            except Exception as e:
                with LOCK:
                    STATUS["detail"] = "saved files sync failed: %s" % e
        time.sleep(FILES_SYNC_MIN * 60)


def keepalive():
    url = os.environ.get("RENDER_EXTERNAL_URL") or (f"https://{SPACE_HOST}/" if SPACE_HOST else "")
    if not url:
        return
    while True:
        time.sleep(600)
        try:
            requests.get(url, timeout=30)
        except Exception:
            pass


def boot():
    try:
        say("booting", "fetching ceraa binary")
        url, headers = resolve_binary_url()
        fetch(url, headers, BIN)
        BIN.chmod(0o755)
        say("booting", "restoring session from the dataset")
        restore_session()
        say("starting", "ceraa start")
        start_bot()
        threading.Thread(target=watchdog, daemon=True).start()
        threading.Thread(target=sync_loop, daemon=True).start()
        threading.Thread(target=files_sync_loop, daemon=True).start()
        threading.Thread(target=keepalive, daemon=True).start()
        say("running", f"daemon started, syncing every {SYNC_MIN:g} min")
    except Exception:
        say("error", traceback.format_exc()[-1500:])


import http.server  # noqa: E402

_PAGE = """<!doctype html><html><head><title>ceraa status</title>
<meta http-equiv="refresh" content="30"></head>
<body style="font-family: ui-monospace, Menlo, monospace; background:#111; color:#eee; padding:2rem; white-space:pre-wrap">{STATUS}</body></html>"""

class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        code = 200
        body = _PAGE.format(STATUS=status_text().replace("&", "&amp;").replace("<", "&lt;")).encode()
        self.send_response(code)
        self.send_header("Content-Type", "text/html; charset=utf-8")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *a):
        pass

threading.Thread(target=boot, daemon=True).start()
_port = int(os.environ.get("PORT", "10000"))
http.server.ThreadingHTTPServer(("0.0.0.0", _port), Handler).serve_forever()
