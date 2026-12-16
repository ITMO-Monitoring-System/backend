#!/usr/bin/env python3
"""Collect bounded lecture archives from Docker journald and selected system units."""

from __future__ import annotations

import argparse
import contextlib
import datetime as dt
import errno
import fcntl
import hashlib
import json
import os
import re
import shutil
import socket
import socketserver
import stat
import subprocess
import sys
import tempfile
import threading
import time
import uuid
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

UTC = dt.timezone.utc
SERVICES = ("frontend", "backend", "face_tracking", "face_recognizing", "db",
            "rabbitmq-crops", "rabbitmq-results", "redis", "migrate", "model-preload")
UNITS = {"docker.service": "docker", "containerd.service": "containerd",
         "itmo-update.service": "itmo-update", "itmo-backup.service": "itmo-backup",
         "itmo-lecture-logs.service": "collector", "systemd-journald.service": "journald"}
INSTALLED_CONFIG = Path(__file__).with_name("lecture-logs.json")
DEFAULT_CONFIG = INSTALLED_CONFIG if INSTALLED_CONFIG.exists() else Path(__file__).with_name("lecture-logs.example.json")


def stamp(value=None):
    return (value or dt.datetime.now(UTC)).isoformat(timespec="microseconds").replace("+00:00", "Z")


def parse_stamp(value):
    return dt.datetime.fromisoformat(value.replace("Z", "+00:00"))


def timestamp_us(entry):
    try:
        return int(entry.get("__REALTIME_TIMESTAMP", 0))
    except (TypeError, ValueError):
        return 0


def atomic_json(path, value, *, before_commit=None):
    temp = path.with_name(path.name + ".tmp")
    with temp.open("w", encoding="utf-8") as file:
        os.fchmod(file.fileno(), 0o600)
        json.dump(value, file, ensure_ascii=False, indent=2, sort_keys=True)
        file.write("\n")
        file.flush()
        os.fsync(file.fileno())
    if before_commit is not None:
        try:
            before_commit()
        except Exception:
            temp.unlink(missing_ok=True)
            raise
    os.replace(temp, path)
    sync_dir(path.parent)


def sync_dir(path):
    fd = os.open(path, os.O_RDONLY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def config(path):
    cfg = json.loads(Path(path).read_text(encoding="utf-8"))
    cfg["root"] = Path(cfg["root"])
    if "control_socket" in cfg:
        cfg["control_socket"] = Path(cfg["control_socket"])
    for key in ("pre_roll_seconds", "post_roll_seconds", "poll_seconds", "min_free_bytes"):
        if not isinstance(cfg.get(key), int) or cfg[key] < 0:
            raise ValueError(f"invalid {key} in collector configuration")
    if cfg["poll_seconds"] == 0:
        raise ValueError("poll_seconds must be positive")
    return cfg


def prepare_sqlite(root):
    """Run before the first SQLite connection and before starting worker threads."""
    directory = root.resolve() / ".sqlite-tmp"
    directory.mkdir(mode=0o700, parents=True, exist_ok=True)
    info = directory.lstat()
    if not stat.S_ISDIR(info.st_mode) or info.st_uid != os.geteuid():
        raise RuntimeError("SQLite temporary directory must be private and owned by the collector")
    if stat.S_IMODE(info.st_mode) != 0o700:
        directory.chmod(0o700)
    # access(W_OK) alone won't detect a full filesystem or a read-only mount.
    with tempfile.TemporaryFile(dir=directory) as probe:
        probe.write(b"1")
        probe.flush()
    if os.environ.get("SQLITE_TMPDIR") != str(directory):
        os.environ["SQLITE_TMPDIR"] = str(directory)
    return directory


@contextlib.contextmanager
def locked(root):
    root.mkdir(mode=0o700, parents=True, exist_ok=True)
    os.chmod(root, 0o700)
    with (root / ".collector.lock").open("a") as file:
        os.fchmod(file.fileno(), 0o600)
        fcntl.flock(file, fcntl.LOCK_EX)
        yield


class DeploymentDeferred(RuntimeError):
    pass


@contextlib.contextmanager
def deployment_lock(root, *, exclusive):
    # A start registers its archive under a shared lock. A deploy holds the
    # exclusive lock through all container changes, including health checks.
    with (root / ".deployment.lock").open("a") as file:
        os.fchmod(file.fileno(), 0o600)
        mode = fcntl.LOCK_EX if exclusive else fcntl.LOCK_SH
        try:
            fcntl.flock(file, mode | fcntl.LOCK_NB)
        except BlockingIOError as error:
            raise DeploymentDeferred("deployment_in_progress") from error
        yield


def sessions(root):
    for path in sorted(root.iterdir()):
        if path.name.startswith(".") or path.is_symlink():
            continue
        if path.is_dir() and ((path / "state.json").exists() or (path / "manifest.json").exists()):
            yield path


def read_state(path):
    # Publication renames state.json only after verifying the manifest.
    # Avoid checking exists() and then racing the rename.
    try:
        content = (path / "state.json").read_text(encoding="utf-8")
    except FileNotFoundError:
        content = (path / "manifest.json").read_text(encoding="utf-8")
    return json.loads(content)


def active_lectures(root):
    # Reservations fence deployment until activation, cancellation or expiry.
    # A confirmed run never expires merely because its sender disconnected.
    with locked(root):
        return sorted({str(state["lecture_id"]) for path in sessions(root)
                       if is_open(state := read_state(path))})


def save_state(path, state):
    atomic_json(path / "state.json", state)


def find_session(root, session_id):
    if not re.fullmatch(r"[0-9a-f]{12}", session_id):
        raise ValueError("invalid session ID")
    found = [p for p in sessions(root) if read_state(p)["session_id"] == session_id]
    if len(found) != 1:
        raise ValueError("session not found")
    return found[0]


def run(*args, timeout=30):
    return subprocess.run(args, text=True, capture_output=True, timeout=timeout, check=False)


def journal_cmd():
    return os.environ.get("LECTURE_LOGS_JOURNALCTL", "journalctl")


def preflight(cfg):
    result = run(journal_cmd(), "--no-pager", "--all", "-o", "json", "-n", "1")
    if result.returncode or not result.stdout.strip():
        raise RuntimeError("system journal is unavailable to this account")
    if shutil.disk_usage(cfg["root"]).free < cfg["min_free_bytes"]:
        raise RuntimeError("insufficient free space for a new archive")
    if cfg.get("require_service", True):
        result = run("systemctl", "is-active", "--quiet", "itmo-lecture-logs.service")
        if result.returncode:
            raise RuntimeError("itmo-lecture-logs.service is not active")
    if cfg.get("require_containers", True):
        snapshot = container_snapshot()
        if "error" in snapshot:
            raise RuntimeError(snapshot["error"])
        missing = [name for name in SERVICES[:8] if snapshot.get(name, {}).get("state") != "running"]
        if missing:
            raise RuntimeError("project containers not running: " + ", ".join(missing))


def release():
    path = Path("/opt/itmo-monitoring/deploy/current/release.json")
    try:
        data = json.loads(path.read_text())
        return {key: data[key] for key in ("backend", "frontend", "face_tracking", "face_recognizing") if key in data}
    except (OSError, ValueError):
        return None


def container_snapshot():
    result = run("docker", "ps", "-a", "--filter", "label=com.docker.compose.project=itmo-monitoring",
                 "--format", "{{json .}}")
    if result.returncode:
        return {"error": "Docker container status unavailable"}
    found = {}
    for line in result.stdout.splitlines():
        try:
            item = json.loads(line)
            name = item.get("Names", "")
            for service in SERVICES:
                if name == f"itmo-monitoring-{service}-1" or name == f"itmo-monitoring_{service}_1":
                    found[service] = {"id": item.get("ID"), "image": item.get("Image"), "state": item.get("State")}
        except ValueError:
            pass
    return found


ORDERED_EVENTS = "SELECT * FROM events ORDER BY ts, cursor"
EVENT_INDEX = "CREATE INDEX IF NOT EXISTS events_ts_cursor ON events(ts, cursor)"


@contextlib.contextmanager
def db(path, *, existing=False):
    # Some builds cache SQLITE_TMPDIR as soon as the extension is imported.
    # main() prepares the configured private directory before this point.
    import sqlite3

    file = path / "events.sqlite3"
    if existing and (not file.is_file() or file.stat().st_size == 0):
        raise RuntimeError("missing event database")
    with contextlib.closing(sqlite3.connect(file, timeout=10)) as conn:
        os.chmod(file, 0o600)
        conn.execute("PRAGMA journal_mode=WAL")
        conn.execute("PRAGMA synchronous=FULL")
        if not existing:
            conn.execute("CREATE TABLE IF NOT EXISTS events (cursor TEXT PRIMARY KEY, ts INTEGER NOT NULL, "
                         "source TEXT NOT NULL, kind TEXT NOT NULL, container_id TEXT, image TEXT, "
                         "boot_id TEXT, monotonic TEXT, message TEXT NOT NULL, lecture_id TEXT, request_id TEXT)")
            conn.execute("CREATE TABLE IF NOT EXISTS meta (key TEXT PRIMARY KEY, value TEXT NOT NULL)")
            # Never migrate a populated database during collection or status.
            if conn.execute("SELECT 1 FROM events LIMIT 1").fetchone() is None:
                conn.execute(EVENT_INDEX)
        with conn:
            yield conn


def meta(conn, key):
    row = conn.execute("SELECT value FROM meta WHERE key=?", (key,)).fetchone()
    return row[0] if row else None


def set_meta(conn, key, value):
    conn.execute("INSERT OR REPLACE INTO meta VALUES (?, ?)", (key, value))


SECRET_PATTERNS = (
    re.compile(r"(?i)\b(amqps?|postgres(?:ql)?|redis|rtsps?|https?)://([^\s/@:]+):([^\s/@]+)@"),
    re.compile(r"(?i)\b(authorization[\"']?\s*[:=]\s*[\"']?(?:bearer|basic)\s+)[^\s,;\"']+"),
    re.compile(r"(?i)\b((?:password|passwd|secret|token|jwt|api[_-]?key|image_b64)[\"']?\s*[:=]\s*[\"']?)[^\s,;\"']+"),
    re.compile(r"\beyJ[A-Za-z0-9_-]+\.eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\b"),
)
SENSITIVE_KEYS = {"authorization", "password", "passwd", "secret", "token", "jwt",
                  "access_token", "refresh_token", "api_key", "image_b64", "image",
                  "embedding", "embeddings", "face_image", "photo"}
HTTP_REQUEST_PATTERN = re.compile(r"(?i)\b(GET|POST|PUT|PATCH|DELETE|OPTIONS|HEAD)\s+/[^\s\"]+(?=\s+HTTP/\d)")


def scrub_json(value):
    if isinstance(value, dict):
        output, count = {}, 0
        for key, item in value.items():
            if str(key).lower() in SENSITIVE_KEYS:
                output[key] = "[REDACTED]"
                count += 1
            else:
                output[key], n = scrub_json(item)
                count += n
        return output, count
    if isinstance(value, list):
        output, count = [], 0
        for item in value:
            cleaned, n = scrub_json(item)
            output.append(cleaned)
            count += n
        return output, count
    return value, 0


def redact(value):
    text = str(value)
    text, request_count = HTTP_REQUEST_PATTERN.subn(lambda m: m.group(1) + " [REDACTED_PATH]", text)
    text, count = SECRET_PATTERNS[0].subn(lambda m: f"{m.group(1)}://[REDACTED]@", text)
    for pattern in SECRET_PATTERNS[1:3]:
        text, n = pattern.subn(lambda m: m.group(1) + "[REDACTED]", text)
        count += n
    text, n = SECRET_PATTERNS[3].subn("[REDACTED_JWT]", text)
    return text, count + n + request_count


def message_value(entry):
    message = entry.get("MESSAGE", "")
    if isinstance(message, list):
        message = bytes(message).decode("utf-8", "replace")
    count = 0
    if isinstance(message, str) and message.startswith("{"):
        try:
            cleaned, count = scrub_json(json.loads(message))
            if count:
                message = json.dumps(cleaned, ensure_ascii=False)
        except ValueError:
            pass
    message, n = redact(message)
    return message, count + n


def classify(entry):
    tag = str(entry.get("CONTAINER_TAG", ""))
    if tag.startswith("itmo-monitoring/"):
        service = tag.split("/", 1)[1]
        if service in SERVICES:
            return "service", service
    unit = entry.get("_SYSTEMD_UNIT")
    if unit in UNITS and "CONTAINER_ID_FULL" not in entry and "CONTAINER_ID" not in entry:
        return "system", UNITS[unit]
    if "CONTAINER_ID_FULL" not in entry and "CONTAINER_ID" not in entry and str(entry.get("SYSLOG_IDENTIFIER", "")) == "systemd-journald":
        return "system", "journald"
    return None, None


def event_ids(message):
    try:
        app = json.loads(message)
        if isinstance(app, dict):
            lecture = app.get("lecture_id")
            request = app.get("request_id")
            return (str(lecture) if lecture is not None else None,
                    str(request) if request is not None else None)
    except ValueError:
        pass
    match = re.search(r"(?<![\w])(?:lecture_id|lecture)=(\d+)(?!\d)", message)
    return (match.group(1) if match else None, None)


def cursor_available(cursor):
    result = run(journal_cmd(), "--no-pager", "--all", "-o", "json", "--cursor", cursor, "-n", "+1")
    if result.returncode:
        return False
    for line in result.stdout.splitlines():
        try:
            return json.loads(line).get("__CURSOR") == cursor
        except ValueError:
            pass
    return False


def mark_gap(path, state, reason):
    if state["known_gaps"] and state["known_gaps"][-1].get("reason") == reason and state["known_gaps"][-1].get("last_cursor") == state.get("last_cursor"):
        return
    gap = {"detected_at": stamp(), "reason": reason, "last_cursor": state.get("last_cursor"),
           "last_event_at": state.get("last_event_at"), "resumed_at": None}
    state["known_gaps"].append(gap)
    state["warnings"].append(reason)
    save_state(path, state)


def collect(path, state, cfg):
    if state["state"] not in ("active", "finalizing", "interrupted"):
        return
    with db(path, existing=True) as conn:
        cursor = meta(conn, "cursor")
        lost_cursor = bool(cursor and not cursor_available(cursor))
        if lost_cursor:
            mark_gap(path, state, "journal cursor no longer available; resumed from last event timestamp")
            cursor = None
            since = int(meta(conn, "last_timestamp") or int(parse_stamp(state["capture_from"]).timestamp() * 1_000_000)) // 1_000_000
        else:
            since = int(parse_stamp(state["capture_from"]).timestamp())
        cmd = [journal_cmd(), "--no-pager", "--all", "-o", "json"]
        cmd += ["--after-cursor", cursor] if cursor else ["--since", f"@{since}"]
        until = state.get("capture_to")
        if until:
            cmd += ["--until", f"@{int(parse_stamp(until).timestamp()) + 1}"]
        process = subprocess.Popen(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        last_cursor = cursor
        last_ts = None
        first_ts = None
        assert process.stdout is not None
        try:
            for line in process.stdout:
                try:
                    entry = json.loads(line)
                except ValueError:
                    continue
                event_cursor = entry.get("__CURSOR")
                event_ts = timestamp_us(entry)
                if not event_cursor:
                    continue
                if event_ts < int(parse_stamp(state["capture_from"]).timestamp() * 1_000_000):
                    continue
                if until and event_ts > int(parse_stamp(until).timestamp() * 1_000_000):
                    continue
                if first_ts is None:
                    first_ts = event_ts
                kind, source = classify(entry)
                if kind:
                    msg, masked = message_value(entry)
                    if source == "journald" and re.search(r"(?i)\b(suppressed|dropped)\s+\d+\s+messages?\b", msg):
                        mark_gap(path, state, "journald reported suppressed or dropped messages")
                    lecture, request = event_ids(msg)
                    inserted = conn.execute("INSERT OR IGNORE INTO events VALUES (?,?,?,?,?,?,?,?,?,?,?)",
                                 (event_cursor, event_ts, source, kind,
                                  str(entry.get("CONTAINER_ID_FULL") or entry.get("CONTAINER_ID") or ""),
                                  str(entry.get("IMAGE_NAME") or ""), str(entry.get("_BOOT_ID") or ""),
                                  str(entry.get("__MONOTONIC_TIMESTAMP") or ""), msg, lecture, request))
                    if masked and inserted.rowcount:
                        set_meta(conn, "redacted_records", str(int(meta(conn, "redacted_records") or 0) + 1))
                last_cursor, last_ts = event_cursor, event_ts
            stderr = process.stderr.read() if process.stderr else ""
            code = process.wait()
            if code:
                raise RuntimeError("journalctl failed: " + redact(stderr[:300])[0])
            if last_cursor and last_ts is not None:
                set_meta(conn, "cursor", last_cursor)
                set_meta(conn, "last_timestamp", str(last_ts))
        except Exception:
            process.kill()
            process.wait()
            raise
        finally:
            process.stdout.close()
            if process.stderr:
                process.stderr.close()
    if last_cursor and last_ts is not None:
        if lost_cursor and state["known_gaps"]:
            state["known_gaps"][-1]["resumed_at"] = stamp(dt.datetime.fromtimestamp(first_ts / 1_000_000, UTC))
        previous = state.get("last_event_at")
        if previous and last_ts < int(parse_stamp(previous).timestamp() * 1_000_000):
            state["warnings"].append("journal realtime moved backwards; check host clock synchronization")
        state["last_cursor"] = last_cursor
        state["last_event_at"] = stamp(dt.datetime.fromtimestamp(last_ts / 1_000_000, UTC))
        save_state(path, state)


def format_event(row):
    cursor, ts, source, kind, cid, image, boot, mono, message, lecture, request = row
    event = {"timestamp": stamp(dt.datetime.fromtimestamp(ts / 1_000_000, UTC)),
             "source": source, "kind": kind, "container_id": cid or None,
             "image": image or None, "boot_id": boot or None, "monotonic_timestamp": mono or None,
             "lecture_id": lecture, "request_id": request, "message": message}
    return json.dumps(event, ensure_ascii=False, separators=(",", ":")) + "\n"


def write_lines(path, lines):
    path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    temp = path.with_name(path.name + ".tmp")
    with temp.open("w", encoding="utf-8") as file:
        os.fchmod(file.fileno(), 0o600)
        file.writelines(lines)
        file.flush()
        os.fsync(file.fileno())
    os.replace(temp, path)
    sync_dir(path.parent)


def sha256_file(path, *, expected_lines=None):
    digest = hashlib.sha256()
    lines = 0
    with path.open("rb") as file:
        for chunk in iter(lambda: file.read(1024 * 1024), b""):
            digest.update(chunk)
            lines += chunk.count(b"\n")
    if expected_lines is not None and lines != expected_lines:
        raise RuntimeError(f"record count or checksum mismatch: {path.name}")
    return digest.hexdigest()


INTERNAL_FILES = ("events.sqlite3", "events.sqlite3-wal", "events.sqlite3-shm", "state.done")


def cleanup_internal(path, *, verified=False):
    if not verified:
        # A previous process may have crashed after publishing the manifest.
        check_archive(path, pending=True)
    for name in INTERNAL_FILES:
        (path / name).unlink(missing_ok=True)
    sync_dir(path)


def has_internal(path):
    return any((path / name).exists() for name in INTERNAL_FILES)


def require_space(directory, reserve, extra=0):
    if shutil.disk_usage(directory).free < reserve + extra:
        raise OSError(errno.ENOSPC, "insufficient free space for lecture export")


def ensure_event_index(conn, path, reserve):
    if conn.execute("SELECT 1 FROM sqlite_master WHERE type='index' AND name='events_ts_cursor'").fetchone():
        return
    # Legacy databases can spill index keys to disk while creating the index.
    # Allow for sorting, the new pages and the WAL. Recheck during export.
    keys = conn.execute("SELECT COALESCE(SUM(length(CAST(cursor AS BLOB)) + 32), 0) FROM events").fetchone()[0]
    require_space(path, reserve, 4 * keys)
    conn.execute(EVENT_INDEX)


def finalize(path, state, *, min_free_bytes=0, offline=False):
    """Caller owns the session lock. state.json is authoritative until verified publication."""
    if not (path / "state.json").exists():
        if has_internal(path):
            cleanup_internal(path)
        else:
            check_archive(path)
        return
    if not state.get("ended_at") or not state.get("capture_to"):
        raise RuntimeError("cannot export an active lecture")
    state["state"] = "finalizing"
    state.setdefault("export_started", stamp())
    state["export_attempts"] = state.get("export_attempts", 0) + 1
    progress = {"stage": "state"}
    try:
        save_state(path, state)
        progress["stage"] = "temporary_directory"
        prepare_sqlite(path.parent)
        progress["stage"] = "space"
        require_space(path, min_free_bytes)
        export_files(path, state.copy(), progress, min_free_bytes, offline)
        progress["stage"] = "verify"
        check_archive(path, pending=True)
        progress["stage"] = "commit"
        os.replace(path / "state.json", path / "state.done")
        sync_dir(path)
        progress["stage"] = "cleanup"
        cleanup_internal(path, verified=True)
    except Exception as error:
        # A failed export is retryable. It does not by itself imply a gap in
        # journald. Never log the exception text, paths or an event payload.
        directory = path.parent / ".sqlite-tmp"
        progress.update(at=stamp(), error=type(error).__name__, errno=getattr(error, "errno", None),
                        sqlite_errorcode=getattr(error, "sqlite_errorcode", None),
                        sqlite_errorname=getattr(error, "sqlite_errorname", None),
                        temp_writable=not directory.is_symlink() and directory.is_dir()
                        and os.access(directory, os.W_OK | os.X_OK), free_bytes=None)
        with contextlib.suppress(OSError):
            progress["free_bytes"] = shutil.disk_usage(path).free
        print("lecture export failed " + json.dumps(progress, sort_keys=True), file=sys.stderr)
        if (path / "state.json").exists():
            state.update(state="interrupted", export_error=progress)
            save_state(path, state)
        raise


def export_files(path, state, progress, min_free_bytes, offline):
    if "export_error" in state:
        state["previous_export_error"] = state.pop("export_error")
    state["known_gaps"] = list(state["known_gaps"])
    counts = {"all": 0, "services": {name: 0 for name in SERVICES},
              "system": {name: 0 for name in UNITS.values()}, "lecture_only": 0}
    containers = {}
    writers = {}

    def writer(relative):
        target = path / relative
        if target not in writers:
            target.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
            temporary = target.with_name(target.name + ".tmp")
            file = temporary.open("w", encoding="utf-8")
            writers[target] = (temporary, file)
            os.fchmod(file.fileno(), 0o600)
        return writers[target][1]

    try:
        progress["stage"] = "open"
        with db(path, existing=True) as conn:
            progress["stage"] = "index"
            ensure_event_index(conn, path, min_free_bytes)
            redacted_count = int(meta(conn, "redacted_records") or 0)
            expected = conn.execute("SELECT COUNT(*) FROM events").fetchone()[0]
            progress["stage"] = "open_logs"
            writer(Path("all.log"))
            writer(Path("lecture-only.log"))
            for name in SERVICES[:8]:
                writer(Path("services") / (name + ".log"))
            progress["stage"] = "select"
            for row in conn.execute(ORDERED_EVENTS):
                progress["stage"] = "write"
                if counts["all"] % 1024 == 0:
                    require_space(path, min_free_bytes)
                _, _, source, kind, cid, image, *_ = row
                group = "services" if kind == "service" else "system"
                if source not in counts[group]:
                    raise RuntimeError("unknown archived event source")
                line = format_event(row)
                writer(Path("all.log")).write(line)
                counts["all"] += 1
                writer(Path(group) / (source + ".log")).write(line)
                counts[group][source] += 1
                if row[-2] == str(state["lecture_id"]):
                    writer(Path("lecture-only.log")).write(line)
                    counts["lecture_only"] += 1
                if cid:
                    containers[cid] = {"service": source, "image": image}
                progress["stage"] = "select"
            if counts["all"] != expected:
                raise RuntimeError("incomplete export of SQLite records")
        for target, (temporary, file) in writers.items():
            progress["stage"] = "fsync"
            file.flush()
            os.fsync(file.fileno())
            file.close()
            progress["stage"] = "rename"
            os.replace(temporary, target)
            sync_dir(target.parent)
    finally:
        for _, file in writers.values():
            if not file.closed:
                file.close()
    progress["stage"] = "snapshot"
    at_start = state.get("containers_at_start") or {}
    at_end = (state.get("containers_at_end") or {}) if offline else container_snapshot()
    if state.get("source_check_enabled", True) and ("error" in at_end or not at_end):
        state["known_gaps"].append({"reason": "Docker container status unavailable at end",
                                    "detected_at": stamp()})
    source_status = {}
    for name in SERVICES[:8]:
        count = counts["services"][name]
        source_status[name] = {"records": count,
                               "start_state": at_start.get(name, {}).get("state"),
                               "end_state": at_end.get(name, {}).get("state")}
        if state.get("source_check_enabled", True) and count == 0 and at_start.get(name, {}).get("state") != "running" and at_end.get(name, {}).get("state") != "running":
            state["known_gaps"].append({"reason": f"{name} container was not observed during capture",
                                        "detected_at": stamp()})
    state.update(state="partial" if state["known_gaps"] else "completed", containers_seen=containers,
                 record_counts=counts, redaction={"applied": True, "records_affected": redacted_count},
                 release_at_end=state.get("release_at_end") if offline else release(),
                 containers_at_end=at_end, source_status=source_status,
                 sources={"services": list(SERVICES), "system_units": list(UNITS)})
    manifest = {key: value for key, value in state.items() if key != "last_cursor"}
    progress["stage"] = "manifest"
    require_space(path, min_free_bytes)
    atomic_json(path / "manifest.json", manifest)
    progress["stage"] = "checksums"
    files = sorted([*writers, path / "manifest.json"])
    checksum_lines = [f"{sha256_file(file)}  {file.relative_to(path)}\n" for file in files]
    write_lines(path / "checksums.sha256", checksum_lines)


RESERVATION_SECONDS = 60
MAX_REQUEST_SECONDS = 15


@contextlib.contextmanager
def session_lock(path, *, wait=True):
    """Lock the directory inode across threads and processes without adding archive files."""
    fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY)
    try:
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | (0 if wait else fcntl.LOCK_NB))
        except BlockingIOError:
            yield False
        else:
            yield True
    finally:
        os.close(fd)


def is_open(state):
    return state["ended_at"] is None and (
        state["state"] != "reserved" or parse_stamp(state["reserved_until"]) > dt.datetime.now(UTC)
    )


def ensure_current(deadline):
    if deadline is not None and dt.datetime.now(UTC) >= deadline:
        raise RuntimeError("archive_request_expired")


def session_info(path, state):
    return {"session_id": state["session_id"], "path": str(path), "state": state["state"],
            "capture_from": state["capture_from"], "capture_to": state.get("capture_to"),
            "lecture_id": state["lecture_id"], "run_id": state.get("run_id"),
            "ended_at": state["ended_at"], "reserved_until": state.get("reserved_until")}


def overlaps(root, state):
    # A new session never rewrites another one's state or published manifest.
    lower = parse_stamp(state.get("capture_from", state["started_at"]))
    upper = state.get("capture_to")
    found = []
    for path in sessions(root):
        other = read_state(path)
        if other["session_id"] == state["session_id"]:
            continue
        if other.get("capture_to") and parse_stamp(other["capture_to"]) < lower:
            continue
        if upper and parse_stamp(other.get("capture_from", other["started_at"])) > parse_stamp(upper):
            continue
        found.append(other["session_id"])
    return sorted(found)


def matching_sessions(root, lecture_id):
    return [(path, state) for path in sessions(root)
            if (state := read_state(path))["lecture_id"] == lecture_id]


def previous_registration(root, lecture_id, run_id):
    matching = matching_sessions(root, lecture_id)
    for path, state in matching:
        if run_id and state.get("run_id") == run_id:
            if not is_open(state) or state["state"] not in ("active", "reserved"):
                raise RuntimeError("archive_run_closed")
            return session_info(path, state)
    if any(is_open(state) for _, state in matching):
        raise RuntimeError("another_archive_open")
    return None


def create_session(cfg, lecture_id, *, run_id=None, deadline=None):
    if not re.fullmatch(r"[0-9]+", lecture_id):
        raise ValueError("lecture ID must be a nonnegative integer")
    root = cfg["root"]
    with deployment_lock(root, exclusive=False):
        with locked(root):
            ensure_current(deadline)
            existing = previous_registration(root, lecture_id, run_id)
            if existing:
                return existing
        # Container inspection, journal access and SQLite setup never block
        # another lecture's registry operations. Test again before publishing.
        preflight(cfg)
        snapshot = container_snapshot()
        sid = uuid.uuid4().hex[:12]
        with tempfile.TemporaryDirectory(prefix=".preparing-", dir=root) as staging:
            staging = Path(staging)
            with db(staging):
                pass
            with locked(root):
                ensure_current(deadline)
                existing = previous_registration(root, lecture_id, run_id)
                if existing:
                    return existing
                now = dt.datetime.now(UTC)
                path = root / (now.strftime("%Y-%m-%dT%H-%M-%SZ") + f"_lecture-{lecture_id}_run-{sid}")
                state = {"schema_version": 1, "session_id": sid, "lecture_id": lecture_id, "state": "active",
                         "started_at": stamp(now), "ended_at": None,
                         "capture_from": stamp(now - dt.timedelta(seconds=cfg["pre_roll_seconds"])), "capture_to": None,
                         "pre_roll_seconds": cfg["pre_roll_seconds"], "post_roll_seconds": cfg["post_roll_seconds"],
                         "release_at_start": release(), "release_at_end": None, "containers_at_start": snapshot,
                         "warnings": [], "known_gaps": [], "source_check_enabled": cfg.get("require_containers", True),
                         "browser_logs_collected": False, "external_proxy_logs_collected": False,
                         "limitations": ["browser and external proxy logs are not collected",
                                         "only application-emitted events can be archived"]}
                if run_id:
                    state.update(run_id=run_id, state="reserved",
                                 reserved_until=stamp(now + dt.timedelta(seconds=RESERVATION_SECONDS)))
                state["overlaps_with"] = overlaps(root, state)
                save_state(staging, state)
                ensure_current(deadline)
                os.rename(staging, path)
                sync_dir(root)
                return session_info(path, state)


def start(cfg, lecture_id):
    print(json.dumps(create_session(cfg, lecture_id)))


def stop_session(path, state):
    if state["ended_at"] is None:
        now = dt.datetime.now(UTC)
        state["ended_at"] = stamp(now)
        state["capture_to"] = stamp(now + dt.timedelta(seconds=state["post_roll_seconds"]))
        state["state"] = "finalizing"
        save_state(path, state)
    return session_info(path, state)


def stop(path, state):
    print(json.dumps(stop_session(path, state)))


def request_time(value):
    if not isinstance(value, str):
        raise ValueError("invalid control time")
    time_value = parse_stamp(value)
    if time_value.tzinfo is None:
        raise ValueError("invalid control time")
    return time_value


def control(cfg, request):
    root, action = cfg["root"], request.get("action")
    if action == "active_runs" and request.get("version") == 2:
        # Only the local tracker uses this for reconciliation after a crash.
        return {"runs": [{"lecture_id": state["lecture_id"], "run_id": state["run_id"]}
                         for path in sessions(root) if (state := read_state(path)).get("run_id")
                         and state["state"] != "reserved" and state["ended_at"] is None]}
    lecture_id = str(request.get("lecture_id", ""))
    if not re.fullmatch(r"[0-9]+", lecture_id):
        raise ValueError("invalid lecture ID")
    if action in ("start", "stop") and "version" not in request:
        # Legacy clients may only reattach to or close a pre-upgrade session.
        # They cannot provide an idempotency key or confirm a fresh registration.
        cutoff = request_time(request.get("requested_at")) if action == "stop" else None
        candidates = [(path, state) for path, state in matching_sessions(root, lecture_id)
                      if not state.get("run_id") and (cutoff is None or parse_stamp(state["started_at"]) <= cutoff)]
        if not candidates:
            raise RuntimeError("archive_protocol_v2_required")
        path, state = max(candidates, key=lambda pair: pair[1]["started_at"])
        if action == "start":
            if state["state"] != "active":
                raise RuntimeError("archive_protocol_v2_required")
            return session_info(path, state)
    else:
        if request.get("version") != 2 or action not in ("reserve", "activate", "inspect", "finish"):
            raise ValueError("invalid control action")
        run_id = request.get("run_id")
        if not isinstance(run_id, str) or str(uuid.UUID(run_id)) != run_id:
            raise ValueError("invalid archive run ID")
        if action in ("reserve", "activate"):
            deadline = request_time(request.get("expires_at"))
            if deadline > dt.datetime.now(UTC) + dt.timedelta(seconds=MAX_REQUEST_SECONDS):
                raise ValueError("invalid archive deadline")
            ensure_current(deadline)
            if action == "reserve":
                return create_session(cfg, lecture_id, run_id=run_id, deadline=deadline)
        matching = [(path, state) for path, state in matching_sessions(root, lecture_id)
                    if state.get("run_id") == run_id]
        if len(matching) != 1:
            raise RuntimeError("archive_run_not_found")
        path, state = matching[0]
        if (action == "activate" or "session_id" in request) and request.get("session_id") != state["session_id"]:
            raise RuntimeError("archive_session_changed")
        if action == "inspect":
            return session_info(path, state)
        if action == "activate":
            if state["ended_at"] is not None:
                raise RuntimeError("archive_run_closed")
            with deployment_lock(root, exclusive=False), session_lock(path), locked(root):
                state = read_state(path)
                ensure_current(deadline)
                if state["state"] == "reserved":
                    deadline = min(deadline, parse_stamp(state["reserved_until"]))
                    state.update(state="active", activated_at=stamp())
                    atomic_json(path / "state.json", state, before_commit=lambda: ensure_current(deadline))
                if state["state"] != "active":
                    raise RuntimeError("archive_run_closed")
                return session_info(path, state)
    if state["ended_at"] is not None:
        # Do not wait for a long export just to confirm an earlier stop.
        return session_info(path, state)
    with session_lock(path):
        return stop_session(path, read_state(path))


class ControlHandler(socketserver.StreamRequestHandler):
    timeout = MAX_REQUEST_SECONDS

    def handle(self):
        import sqlite3

        try:
            raw = self.rfile.readline(8193)
            if len(raw) > 8192 or not raw.endswith(b"\n"):
                raise ValueError("invalid control request")
            request = json.loads(raw)
            if not isinstance(request, dict):
                raise ValueError("invalid control request")
            result = {"ok": True, **control(self.server.cfg, request)}
        except (OSError, ValueError, RuntimeError, KeyError, sqlite3.Error) as error:
            result = {"ok": False, "error": redact(str(error))[0]}
        try:
            self.wfile.write((json.dumps(result) + "\n").encode())
        except (BrokenPipeError, ConnectionResetError, TimeoutError):
            # Do not undo a commit that a retry may already have observed.
            print("archive control reply lost; reconcile by run_id", file=sys.stderr)


class ControlServer(socketserver.ThreadingUnixStreamServer):
    daemon_threads = True


def open_control_server(cfg):
    path = cfg["control_socket"]
    path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    if path.exists():
        if not path.is_socket():
            raise RuntimeError("control socket path is occupied")
        try:
            with socket.socket(socket.AF_UNIX) as probe:
                probe.connect(str(path))
        except ConnectionRefusedError:
            path.unlink()
        else:
            raise RuntimeError("control socket is already serving")
    server = ControlServer(str(path), ControlHandler)
    server.cfg = cfg
    os.chmod(path, 0o600)
    return server


def recover(path, state):
    if state["state"] in ("completed", "partial"):
        stop(path, state)
        return
    if not state["ended_at"]:
        state["ended_at"] = stamp()
        state["capture_to"] = stamp()
        mark_gap(path, state, "operator recovered a session without a recorded stop time")
    state["state"] = "interrupted"
    save_state(path, state)
    print(json.dumps({"session_id": state["session_id"], "state": state["state"], "path": str(path)}))


def process_session(cfg, path, *, export):
    with session_lock(path, wait=False) as acquired:
        if not acquired:
            return
        state = read_state(path)
        if state["state"] in ("completed", "partial"):
            if has_internal(path):
                cleanup_internal(path)
            return
        if state["state"] == "reserved":
            if is_open(state):
                return
            # A client died before the backend confirmed the run. Never
            # promote its reservation, even if a stale activate arrives later.
            state["warnings"].append("archive reservation expired before activation")
            stop_session(path, state)
        if state["state"] not in ("active", "finalizing", "interrupted"):
            return
        # A collection that began before the cutoff cannot prove it read
        # through the end of post-roll, even if it finishes after the cutoff.
        ready = state.get("capture_to") and dt.datetime.now(UTC) >= parse_stamp(state["capture_to"])
        if ready and not export:
            return
        if not state.get("export_started"):
            try:
                if shutil.disk_usage(cfg["root"]).free < cfg["min_free_bytes"]:
                    raise RuntimeError("free space fell below collector reserve")
                collect(path, state, cfg)
                # A successful poll (even an empty one) confirms collection is
                # available again. Keep the recorded gaps for the final manifest.
                if (state["state"] == "interrupted" and state.get("activated_at")
                        and state.get("run_id") and state.get("session_id")
                        and state.get("ended_at") is None and state.get("capture_to") is None
                        and state.get("export_error") is None):
                    state.update(state="active", ended_at=None)
                    save_state(path, state)
            except Exception as error:
                state = read_state(path)
                warning = redact(str(error))[0]
                if warning not in state["warnings"]:
                    mark_gap(path, state, warning)
                    print(f"collector session {state['session_id']}: {warning}", file=sys.stderr)
                state["state"] = "interrupted"
                save_state(path, state)
                return False
        if ready:
            if not state.get("export_started"):
                state["overlaps_with"] = overlaps(cfg["root"], state)
            # Errors here are export failures, not evidence of a journal gap.
            finalize(path, state, min_free_bytes=cfg["min_free_bytes"])


def service_once(cfg, *, executor=None, pending=None):
    """The daemon processes closed sessions off the live collection path."""
    failed = False
    if pending is not None:
        for path, task in list(pending.items()):
            if task.done():
                task.result()
                del pending[path]
    for path in sessions(cfg["root"]):
        state = read_state(path)
        if state["state"] in ("completed", "partial") and not has_internal(path):
            continue
        if state.get("export_error"):
            # Avoid retrying heavy exports on every pass of the daemon.
            failed_at = parse_stamp(state["export_error"]["at"])
            if executor and dt.datetime.now(UTC) < failed_at + dt.timedelta(seconds=60):
                continue
        ready = state.get("capture_to") and dt.datetime.now(UTC) >= parse_stamp(state["capture_to"])
        if executor and ready:
            if path not in pending:
                pending[path] = executor.submit(service_session, cfg, path)
        else:
            if not service_session(cfg, path, export=executor is None):
                failed = True
    return not failed


def service_session(cfg, path, *, export=True):
    try:
        return process_session(cfg, path, export=export) is not False
    except Exception as error:
        # Keep collecting other sessions. finalize records detailed diagnostics.
        print(f"collector session {path.name}: {type(error).__name__}", file=sys.stderr)
        return False


def check_archive(path, *, pending=False):
    manifest = path / "manifest.json"
    checksums = path / "checksums.sha256"
    if not manifest.is_file() or not checksums.is_file() or manifest.is_symlink() or checksums.is_symlink():
        raise RuntimeError("archive is not finalized")
    data = json.loads(manifest.read_text())
    if data["state"] != ("partial" if data.get("known_gaps") else "completed"):
        raise RuntimeError("archive is not finalized")
    counts = data["record_counts"]
    expected_files = {"manifest.json": None, "all.log": counts["all"], "lecture-only.log": counts["lecture_only"]}
    for group in ("services", "system"):
        for source, count in counts[group].items():
            if count or (group == "services" and source in SERVICES[:8]):
                expected_files[f"{group}/{source}.log"] = count
    if (sum(counts["services"].values()) + sum(counts["system"].values()) != counts["all"]
            or not 0 <= counts["lecture_only"] <= counts["all"]):
        raise RuntimeError("inconsistent manifest counts")
    listed = set()
    for line in checksums.read_text().splitlines():
        expected, name = line.split("  ", 1)
        relative = Path(name)
        if relative.is_absolute() or ".." in relative.parts or name in listed or name not in expected_files:
            raise RuntimeError("invalid checksum path")
        listed.add(name)
        target = path / name
        if (target.is_symlink() or target.parent.is_symlink() or not target.is_file()
                or sha256_file(target, expected_lines=expected_files[name]) != expected):
            raise RuntimeError("checksum mismatch: " + name)
    actual = {str(file.relative_to(path)) for file in path.rglob("*") if file.is_file() or file.is_symlink()}
    actual.discard("checksums.sha256")
    if pending:
        actual.difference_update((*INTERNAL_FILES, "state.json"))
    if listed != actual or listed != set(expected_files):
        raise RuntimeError("checksum file list does not match archive contents")
    return data


def verify(path):
    data = check_archive(path)
    print(json.dumps({"verified": True, "state": data["state"], "path": str(path)}))


def main():
    os.umask(0o077)
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--config", default=os.environ.get("LECTURE_LOGS_CONFIG", str(DEFAULT_CONFIG)))
    sub = parser.add_subparsers(dest="command", required=True)
    sub.add_parser("start").add_argument("--lecture-id", required=True)
    sub.add_parser("status")
    for name in ("stop", "recover"):
        sub.add_parser(name).add_argument("--session-id", required=True)
    sub.add_parser("verify").add_argument("--path", required=True)
    sub.add_parser("serve").add_argument("--once", action="store_true")
    args = parser.parse_args()
    if args.command == "verify":
        verify(Path(args.path))
        return
    cfg = config(args.config)
    root = cfg["root"]
    prepare_sqlite(root)
    if args.command == "start":
        start(cfg, args.lecture_id)
    elif args.command == "status":
        result = []
        for path in sessions(root):
            with session_lock(path, wait=False) as acquired:
                state = read_state(path)
                count = size = None
                if state["state"] in ("completed", "partial"):
                    count = state["record_counts"]["all"]
                    size = (path / "all.log").stat().st_size
                elif acquired:
                    with db(path, existing=True) as conn:
                        count = conn.execute("SELECT count(*) FROM events").fetchone()[0]
                        size = conn.execute("SELECT coalesce(sum(length(cast(message AS blob))),0) FROM events").fetchone()[0]
                result.append({"session_id": state["session_id"], "lecture_id": state["lecture_id"],
                               "run_id": state.get("run_id"), "reserved_until": state.get("reserved_until"),
                               "state": "finalizing" if (path / "state.done").exists() else state["state"],
                               "path": str(path), "records": count, "busy": not acquired,
                               "message_bytes": size, "last_event_at": state.get("last_event_at"),
                               "known_gaps": len(state["known_gaps"]), "warnings": state["warnings"],
                               "export_error": state.get("export_error")})
        print(json.dumps(result, ensure_ascii=False, indent=2))
    elif args.command in ("stop", "recover"):
        path = find_session(root, args.session_id)
        with session_lock(path):
            (stop if args.command == "stop" else recover)(path, read_state(path))
    elif args.once:
        if not service_once(cfg):
            raise RuntimeError("archive processing failed; inspect status")
    else:
        if "control_socket" not in cfg:
            raise ValueError("control_socket is required for the collector service")
        # Serve immediately, including when a previous process crashed mid-export.
        server = open_control_server(cfg)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            with ThreadPoolExecutor(max_workers=1, thread_name_prefix="lecture-export") as executor:
                pending = {}
                while True:
                    service_once(cfg, executor=executor, pending=pending)
                    time.sleep(cfg.get("poll_seconds", 2))
        finally:
            server.shutdown()
            server.server_close()
            cfg["control_socket"].unlink(missing_ok=True)


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError, RuntimeError) as error:
        print(redact(str(error))[0], file=sys.stderr)
        sys.exit(1)
