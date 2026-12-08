#!/usr/bin/env python3
"""SpendBox one-way Google Drive sync (runs as `spendbox` via spendbox-sync.service).

Why not `rclone bisync`: Drive's API only lets a file's *owner* delete or trash it. When you upload
statements from your personal account into a folder shared with a dedicated sync account, the sync
account can move and rename your files but cannot delete them, so bisync fails with 403
insufficientFilePermissions. This script never deletes anything on Drive:

  1. Pull  - copy new PDFs from <remote>Inbox/ into <sync>/Inbox/ (skips ones already ingested or pending).
  2. Scan  - ask spendbox.service to ingest them (POST /api/scan with the local internal token).
  3. File  - server-side move each processed original out of Inbox/ to where SpendBox filed it locally:
             Archive/<account>/<YYYY>/<YYYY-MM>_<account>.pdf or NeedsReview/<name>. Inbox/ ends up empty.
  4. Push  - copy local-only Archive/ and NeedsReview/ files to Drive (--ignore-existing, never deletes).

Files are matched by MD5 checksum, not by name. Holds state/sync.lock (flock) while touching the sync
folder so it never races SpendBox's Inbox scanner, and writes state/sync-status.json for the Web UI.
Logs counts only (no filenames, amounts, or account details).
"""

from __future__ import annotations

import fcntl
import hashlib
import json
import os
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request
from datetime import datetime, timezone

DATA_DIR = os.environ.get("SPENDBOX_DATA_DIR", "/data/finance")
SYNC_DIR = os.environ.get("SPENDBOX_SYNC_DIR", os.path.join(DATA_DIR, "sync"))
RCLONE_BIN = os.environ.get("SPENDBOX_RCLONE_BIN", "/usr/bin/rclone")
RCLONE_CONF = os.environ.get("SPENDBOX_RCLONE_CONF", "/var/lib/spendbox/rclone.conf")
REMOTE = os.environ.get("SPENDBOX_RCLONE_REMOTE", "gdrive:")
SCAN_URL = os.environ.get("SPENDBOX_INTERNAL_URL", "http://127.0.0.1:8766/api/scan")
INTERNAL_TOKEN = os.environ.get("SPENDBOX_INTERNAL_TOKEN", "").strip()
SCAN_TIMEOUT = int(os.environ.get("SPENDBOX_SCAN_TIMEOUT_SEC", "1800"))
SENTINEL = ".rclone-check"
MAX_PDF_BYTES = 25 * 1024 * 1024  # mirrors ingest.MaxPDFBytes

STATE_DIR = os.path.join(DATA_DIR, "state")
LOCK_FILE = os.path.join(STATE_DIR, "sync.lock")
STATUS_FILE = os.path.join(STATE_DIR, "sync-status.json")
CACHE_FILE = os.path.join(STATE_DIR, "drive-sync-cache.json")
LOCAL_INBOX = os.path.join(SYNC_DIR, "Inbox")


class SyncError(Exception):
    pass


def log(msg: str) -> None:
    print(msg, flush=True)


def atomic_write_json(path: str, obj, mode: int = 0o644) -> None:
    d = os.path.dirname(path)
    fd, tmp = tempfile.mkstemp(prefix=".tmp-", dir=d)
    try:
        with os.fdopen(fd, "w") as f:
            json.dump(obj, f, indent=2)
            f.write("\n")
        os.chmod(tmp, mode)
        os.replace(tmp, path)
    except BaseException:
        try:
            os.unlink(tmp)
        except FileNotFoundError:
            pass
        raise


def write_status(state: str, message: str) -> None:
    ts = datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    atomic_write_json(STATUS_FILE, {"state": state, "message": message[:300], "updated_at": ts})


def rpath(*parts: str) -> str:
    base = REMOTE
    if not base.endswith(":") and not base.endswith("/"):
        base += "/"
    return base + "/".join(p.strip("/") for p in parts if p)


def rclone(*args: str, timeout: int = 600) -> str:
    cmd = [RCLONE_BIN, *args, "--config", RCLONE_CONF]
    try:
        res = subprocess.run(cmd, capture_output=True, text=True, timeout=timeout)
    except subprocess.TimeoutExpired as e:
        raise SyncError(f"rclone {args[0]} timed out after {timeout}s") from e
    if res.returncode != 0:
        tail = " ".join((res.stderr or "").strip().splitlines()[-2:])
        raise SyncError(f"rclone {args[0]} failed (exit {res.returncode}): {tail[:200]}")
    return res.stdout


def is_dir_not_found(err: SyncError) -> bool:
    return "directory not found" in str(err).lower()


def list_remote(folder: str, missing_ok: bool) -> list[dict]:
    try:
        out = rclone("lsjson", "-R", "--files-only", "--hash", "--no-mimetype", rpath(folder))
    except SyncError as e:
        if missing_ok and is_dir_not_found(e):
            return []
        raise
    entries = json.loads(out or "[]")
    for e in entries:
        hashes = {k.lower(): v for k, v in (e.get("Hashes") or {}).items()}
        e["md5"] = (hashes.get("md5") or "").lower()
    return entries


def safe_rel(rel: str) -> str | None:
    """Return rel if it is a plain relative path with no traversal components, else None."""
    if not rel or rel.startswith("/") or "\\" in rel or "\x00" in rel:
        return None
    parts = rel.split("/")
    if any(p in ("", ".", "..") for p in parts):
        return None
    return rel


def within(base: str, path: str) -> bool:
    base_r = os.path.realpath(base)
    path_r = os.path.realpath(path)
    return path_r == base_r or path_r.startswith(base_r + os.sep)


def is_pdf(name: str) -> bool:
    return name.lower().endswith(".pdf")


def md5_file(path: str) -> str:
    h = hashlib.md5()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def load_json(path: str, default):
    try:
        with open(path) as f:
            return json.load(f)
    except FileNotFoundError:
        return default


class Lock:
    # SpendBox holds sync.lock while parsing, which can take minutes when the local LLM fallback runs.
    def __init__(self, path: str, wait_sec: int = 900):
        self.path = path
        self.wait_sec = wait_sec
        self.fd = None

    def __enter__(self):
        self.fd = os.open(self.path, os.O_CREAT | os.O_RDWR, 0o600)
        deadline = time.monotonic() + self.wait_sec
        while True:
            try:
                fcntl.flock(self.fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
                return self
            except BlockingIOError:
                if time.monotonic() >= deadline:
                    os.close(self.fd)
                    self.fd = None
                    raise SyncError(f"Could not acquire sync.lock within {self.wait_sec}s")
                time.sleep(0.5)

    def __exit__(self, *exc):
        if self.fd is not None:
            fcntl.flock(self.fd, fcntl.LOCK_UN)
            os.close(self.fd)
            self.fd = None


def raw_md5_to_sha() -> dict[str, str]:
    """Map MD5 -> SHA-256 for every PDF SpendBox has processed (data/raw/<sha256>.pdf), cached."""
    cache = load_json(CACHE_FILE, {})
    by_sha: dict[str, str] = cache.get("raw_md5", {}) if isinstance(cache, dict) else {}
    raw_dir = os.path.join(DATA_DIR, "raw")
    present = set()
    changed = False
    for name in os.listdir(raw_dir) if os.path.isdir(raw_dir) else []:
        if not name.endswith(".pdf"):
            continue
        sha = name[:-4]
        present.add(sha)
        if sha not in by_sha:
            by_sha[sha] = md5_file(os.path.join(raw_dir, name))
            changed = True
    for sha in list(by_sha):
        if sha not in present:
            del by_sha[sha]
            changed = True
    if changed:
        atomic_write_json(CACHE_FILE, {"raw_md5": by_sha}, mode=0o600)
    return {md5: sha for sha, md5 in by_sha.items()}


def local_inbox_md5s() -> set[str]:
    out = set()
    for root, _dirs, files in os.walk(LOCAL_INBOX):
        for name in files:
            if is_pdf(name) and not name.startswith("."):
                out.add(md5_file(os.path.join(root, name)))
    return out


def prune_empty_local_dirs(base: str) -> None:
    for root, dirs, files in os.walk(base, topdown=False):
        if root != base and not dirs and not files:
            try:
                os.rmdir(root)
            except OSError:
                pass


def check_sentinels() -> None:
    if not os.path.isfile(os.path.join(SYNC_DIR, SENTINEL)):
        raise SyncError(f"local sentinel {SENTINEL} missing in sync dir; refusing to sync")
    out = rclone("lsjson", "--files-only", "--no-mimetype", "--max-depth", "1", rpath(""))
    names = {e.get("Name") for e in json.loads(out or "[]")}
    if SENTINEL not in names:
        raise SyncError(f"remote sentinel {SENTINEL} missing; check remote/root_folder_id")


def pull(stats: dict) -> None:
    remote_inbox = list_remote("Inbox", missing_ok=False)
    processed = raw_md5_to_sha()
    pending = local_inbox_md5s()
    for e in remote_inbox:
        if not is_pdf(e.get("Name", "")):
            continue
        rel = safe_rel(e.get("Path", ""))
        md5 = e["md5"]
        if not rel or not md5:
            stats["skipped_unsafe"] += 1
            continue
        if md5 in processed or md5 in pending:
            continue
        if int(e.get("Size") or 0) > MAX_PDF_BYTES:
            continue  # file_processed() moves it to NeedsReview/oversize on Drive
        dst = os.path.join(LOCAL_INBOX, rel)
        if os.path.exists(dst):
            stem, ext = os.path.splitext(dst)
            dst = f"{stem}_{md5[:8]}{ext}"
        # rel has no traversal components; this also rejects symlinked parents escaping Inbox/.
        if not within(LOCAL_INBOX, dst):
            stats["skipped_unsafe"] += 1
            continue
        os.makedirs(os.path.dirname(dst), exist_ok=True)
        rclone("copyto", rpath("Inbox", rel), dst)
        if md5_file(dst) != md5:
            os.unlink(dst)
            raise SyncError("downloaded file failed MD5 verification")
        pending.add(md5)
        stats["pulled"] += 1


def file_processed(stats: dict) -> None:
    """Move processed originals out of remote Inbox/ to where SpendBox filed them locally."""
    remote_inbox = list_remote("Inbox", missing_ok=False)
    md5_to_sha = raw_md5_to_sha()
    ingested = load_json(os.path.join(STATE_DIR, "ingested.json"), {})
    if not isinstance(ingested, dict):
        raise SyncError("state/ingested.json has unexpected format")

    existing: dict[str, str] = {}
    for folder in ("Archive", "NeedsReview"):
        for e in list_remote(folder, missing_ok=True):
            existing[f"{folder}/{e.get('Path', '')}"] = e["md5"]

    stamp = datetime.now(timezone.utc).strftime("%Y%m%dT%H%M%SZ")
    sync_real = os.path.realpath(SYNC_DIR)
    for e in remote_inbox:
        name = e.get("Name", "")
        rel = safe_rel(e.get("Path", ""))
        md5 = e["md5"]
        if not rel or not md5:
            continue
        if is_pdf(name) and int(e.get("Size") or 0) > MAX_PDF_BYTES:
            stats["oversize"] += 1
            target = f"NeedsReview/oversize/{stamp}_{os.path.basename(rel)}"
        else:
            sha = md5_to_sha.get(md5)
            rec = ingested.get(sha) if sha else None
            if not rec:
                continue  # not processed yet (or deferred because the LLM is offline)
            final = os.path.realpath(rec.get("final_path") or "")
            if not final.startswith(sync_real + os.sep):
                continue
            target = os.path.relpath(final, sync_real).replace(os.sep, "/")
            if not safe_rel(target) or not (target.startswith("Archive/") or target.startswith("NeedsReview/")):
                continue  # e.g. auto_file disabled: SpendBox left it in Inbox
            if target in existing:
                if existing[target] == md5:
                    stats["duplicates"] += 1
                    target = f"NeedsReview/duplicates/{stamp}_{os.path.basename(target)}"
                else:
                    stats["conflicts"] += 1
                    target = f"NeedsReview/conflicts/{stamp}_{os.path.basename(target)}"
        rclone("moveto", rpath("Inbox", rel), rpath(target))
        existing[target] = md5
        if target.startswith("Archive/"):
            stats["filed_archive"] += 1
        else:
            stats["filed_review"] += 1


def push(stats: dict) -> None:
    """Copy local-only filed PDFs to Drive (never overwrites or deletes remote files)."""
    for folder in ("Archive", "NeedsReview"):
        local = os.path.join(SYNC_DIR, folder)
        if os.path.isdir(local):
            rclone("copy", local, rpath(folder), "--ignore-existing", timeout=1800)


def trigger_scan(stats: dict) -> None:
    if not INTERNAL_TOKEN:
        stats["notes"].append("SPENDBOX_INTERNAL_TOKEN unset; relying on periodic scan")
        return
    req = urllib.request.Request(SCAN_URL, method="POST", headers={"X-SpendBox-Internal-Token": INTERNAL_TOKEN})
    try:
        with urllib.request.urlopen(req, timeout=SCAN_TIMEOUT) as resp:
            summary = json.load(resp)
        stats["ingested"] += int(summary.get("ingested", 0))
        stats["needs_review"] += int(summary.get("needs_review", 0))
    except (urllib.error.URLError, TimeoutError, ValueError) as e:
        stats["notes"].append(f"scan trigger failed ({type(e).__name__}); files will be filed next run")


def main() -> int:
    os.makedirs(STATE_DIR, exist_ok=True)
    stats = {k: 0 for k in ("pulled", "ingested", "needs_review", "filed_archive", "filed_review",
                            "duplicates", "conflicts", "oversize", "skipped_unsafe")}
    stats["notes"] = []
    try:
        with Lock(LOCK_FILE):
            check_sentinels()
            file_processed(stats)  # tidy anything processed since the last run
            pull(stats)
        if stats["pulled"]:
            trigger_scan(stats)
        with Lock(LOCK_FILE):
            file_processed(stats)
            push(stats)
            prune_empty_local_dirs(LOCAL_INBOX)
    except SyncError as e:
        write_status("failed", str(e))
        log(f"sync failed: {e}")
        return 1
    except Exception as e:  # unexpected: report type only, never file contents
        write_status("failed", f"unexpected error: {type(e).__name__}: {str(e)[:150]}")
        log(f"sync failed unexpectedly: {type(e).__name__}")
        raise

    summary = (f"pulled {stats['pulled']}, ingested {stats['ingested']}, needs review {stats['needs_review']}, "
               f"filed on Drive {stats['filed_archive']} archive / {stats['filed_review']} review")
    warnings = []
    if stats["duplicates"]:
        warnings.append(f"{stats['duplicates']} duplicate upload(s) moved to NeedsReview/duplicates")
    if stats["conflicts"]:
        warnings.append(f"{stats['conflicts']} conflicting file(s) moved to NeedsReview/conflicts")
    if stats["oversize"]:
        warnings.append(f"{stats['oversize']} file(s) over 25 MB moved to NeedsReview/oversize")
    if stats["skipped_unsafe"]:
        warnings.append(f"{stats['skipped_unsafe']} file(s) with unsafe names skipped")
    warnings.extend(stats["notes"])
    if warnings:
        write_status("warning", f"Sync completed with warnings: {'; '.join(warnings)} ({summary})")
    else:
        write_status("ok", f"Sync completed cleanly ({summary})")
    log(f"sync ok: {summary}" + (f"; warnings: {'; '.join(warnings)}" if warnings else ""))
    return 0


if __name__ == "__main__":
    sys.exit(main())
