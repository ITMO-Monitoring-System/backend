import contextlib
import errno
import importlib.util
import io
import json
import os
from pathlib import Path
import sqlite3
import subprocess
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch


MODULE = Path(__file__).resolve().parents[1] / "lecture_logs.py"
spec = importlib.util.spec_from_file_location("lecture_logs", MODULE)
ll = importlib.util.module_from_spec(spec)
spec.loader.exec_module(ll)


class ExportTest(unittest.TestCase):
    def setUp(self):
        area = tempfile.TemporaryDirectory()
        self.addCleanup(area.cleanup)
        env = patch.dict(os.environ)
        env.start()
        self.addCleanup(env.stop)
        self.root = Path(area.name).resolve()
        self.tmp = ll.prepare_sqlite(self.root)

    def session(self, name="run", *, legacy=False):
        path = self.root / name
        path.mkdir(mode=0o700)
        now = ll.stamp()
        state = dict(lecture_id="27", session_id="abcd1234abcd", state="finalizing",
                     source_check_enabled=False, known_gaps=[], warnings=[],
                     started_at=now, ended_at=now, capture_to=now)
        ll.save_state(path, state)
        with ll.db(path) as con:
            self.assertIn("USING INDEX events_ts_cursor", self.plan(con))
            if legacy:
                con.execute("DROP INDEX events_ts_cursor")
            for ts, cursor in [(3, "d"), (1, "b"), (1, "a"), (2, "c")]:
                con.execute("INSERT INTO events VALUES (?,?,?,?,?,?,?,?,?,?,?)",
                            (cursor, ts, "backend", "service", "", "", "", "", cursor,
                             "27" if cursor != "b" else None, None))
        return path

    def plan(self, con):
        return " ".join(row[-1] for row in con.execute("EXPLAIN QUERY PLAN " + ll.ORDERED_EVENTS))

    def finish(self, path, **kwargs):
        with contextlib.redirect_stderr(io.StringIO()):
            ll.finalize(path, ll.read_state(path), offline=True, **kwargs)

    def verify(self, path, status="completed"):
        with contextlib.redirect_stdout(io.StringIO()) as out:
            ll.verify(path)
        self.assertEqual(json.loads(out.getvalue())["state"], status)
        self.assertEqual([json.loads(r)["message"] for r in (path / "all.log").read_text().splitlines()],
                         list("abcd"))
        self.assertEqual([json.loads(r)["message"] for r in (path / "lecture-only.log").read_text().splitlines()],
                         list("acd"))
        self.assertFalse(ll.has_internal(path))
        for item in path.rglob("*"):
            self.assertEqual(item.stat().st_mode & 0o777, 0o700 if item.is_dir() else 0o600)

    def test_temp_is_private_and_not_a_session_or_export_file(self):
        self.tmp.chmod(0o755)
        self.assertEqual(ll.prepare_sqlite(self.root), self.tmp)
        self.assertEqual(self.tmp.stat().st_mode & 0o777, 0o700)
        self.assertEqual(Path(os.environ["SQLITE_TMPDIR"]), self.tmp)
        sentinel = self.tmp / "state.json"
        sentinel.write_text("unrelated")
        path = self.session()
        self.assertEqual(list(ll.sessions(self.root)), [path])
        self.finish(path)
        self.verify(path)
        self.assertEqual(sentinel.read_text(), "unrelated")
        self.assertNotIn(".sqlite-tmp", (path / "checksums.sha256").read_text())

    def test_existing_config_sets_custom_temp_before_sqlite_import(self):
        config = self.root / "lecture-logs.json"
        config.write_text(json.dumps(dict(root=str(self.root), pre_roll_seconds=1,
                                          post_roll_seconds=60, min_free_bytes=0, poll_seconds=1)))
        # A fresh interpreter is necessary: SQLite can cache the directory
        # at extension import, even before the first connect().
        result = subprocess.run([sys.executable, "-B", "-c", """
import os, sys
from pathlib import Path
import lecture_logs as ll
assert 'sqlite3' not in sys.modules
ll.main()
assert Path(os.environ['SQLITE_TMPDIR']) == Path(sys.argv[2]).parent / '.sqlite-tmp'
""", "--config", str(config), "status"], cwd=MODULE.parent, check=True, text=True,
                                capture_output=True, env=dict(os.environ, SQLITE_TMPDIR="/bad/path"))
        self.assertEqual(json.loads(result.stdout), [])

    def test_unavailable_temp_fails_before_migration(self):
        path = self.session(legacy=True)
        self.tmp.rmdir()
        self.tmp.symlink_to(path, target_is_directory=True)
        with self.assertRaises(RuntimeError):
            self.finish(path)
        self.assertEqual(ll.read_state(path)["export_error"]["stage"], "temporary_directory")
        self.assertTrue((path / "events.sqlite3").is_file())
        self.tmp.unlink()
        self.finish(path)
        self.verify(path)

    def test_legacy_migration_only_at_export_and_payloads_equal(self):
        new = self.session("new")
        legacy = self.session("legacy", legacy=True)
        previous = ll.read_state(legacy)
        previous["known_gaps"] = [{"reason": "known journal interruption"}]
        ll.save_state(legacy, previous)
        with ll.db(legacy) as con:
            self.assertIn("USE TEMP B-TREE", self.plan(con))
        self.finish(new)
        self.verify(new)
        with patch.object(ll, "format_event", side_effect=OSError(errno.EIO, "write interrupted")):
            with self.assertRaises(OSError):
                self.finish(legacy)
        state = ll.read_state(legacy)
        self.assertEqual(state["state"], "interrupted")
        self.assertEqual(state["export_error"]["stage"], "write")
        self.assertEqual(state["export_error"]["errno"], errno.EIO)
        self.assertEqual(state["known_gaps"], previous["known_gaps"])
        with ll.db(legacy) as con:
            self.assertIn("USING INDEX events_ts_cursor", self.plan(con))
            self.assertNotIn("TEMP B-TREE", self.plan(con))
            self.assertEqual(con.execute("SELECT COUNT(*) FROM events").fetchone()[0], 4)
        with self.assertRaises(RuntimeError):
            ll.verify(legacy)
        self.finish(legacy)
        self.verify(legacy, "partial")
        for file in new.rglob("*.log"):
            self.assertEqual(file.read_bytes(), (legacy / file.relative_to(new)).read_bytes())

    def test_insufficient_space_and_sqlite_error_preserve_live_wal(self):
        path = self.session(legacy=True)
        with ll.db(path) as other:
            ll.set_meta(other, "redacted_records", "1")
            other.commit()
            with self.assertRaises(OSError):
                self.finish(path, min_free_bytes=2**62)
            self.assertEqual(ll.read_state(path)["export_error"]["errno"], errno.ENOSPC)
            error = sqlite3.OperationalError("sensitive exception detail")
            error.sqlite_errorcode = 6410
            error.sqlite_errorname = "SQLITE_IOERR_GETTEMPPATH"
            with patch.object(ll, "ensure_event_index", side_effect=error):
                with self.assertRaises(sqlite3.Error):
                    self.finish(path)
            info = ll.read_state(path)["export_error"]
            self.assertEqual(info["stage"], "index")
            self.assertEqual(info["sqlite_errorcode"], 6410)
            self.assertEqual(info["sqlite_errorname"], error.sqlite_errorname)
            self.assertNotIn("sensitive", (path / "state.json").read_text())
            self.assertTrue((path / "events.sqlite3-wal").stat().st_size)
            self.assertTrue((path / "events.sqlite3-shm").exists())
        self.finish(path)
        self.verify(path)
        self.assertEqual(ll.read_state(path)["redaction"]["records_affected"], 1)

    def test_legacy_index_requires_space_above_reserve(self):
        path = self.session(legacy=True)
        with patch.object(ll.shutil, "disk_usage", return_value=SimpleNamespace(free=1001)):
            with self.assertRaises(OSError):
                self.finish(path, min_free_bytes=1000)
        info = ll.read_state(path)["export_error"]
        self.assertEqual((info["stage"], info["free_bytes"], info["errno"]), ("index", 1001, errno.ENOSPC))
        with ll.db(path, existing=True) as con:
            self.assertIn("USE TEMP B-TREE", self.plan(con))
        self.finish(path)
        self.verify(path)

    def test_service_retry_after_fsync_does_not_collect_again(self):
        path = self.session()
        fsync = os.fsync

        def fail_log_flush(fd):
            if (path / "all.log.tmp").exists():
                temp = (path / "all.log.tmp").stat()
                if os.fstat(fd).st_ino == temp.st_ino:
                    raise OSError(errno.ENOSPC, "test flush")
            fsync(fd)

        with patch.object(ll.os, "fsync", fail_log_flush):
            with self.assertRaises(OSError):
                self.finish(path)
        self.assertEqual(ll.read_state(path)["export_error"]["stage"], "fsync")
        with patch.object(ll, "collect") as collect, patch.object(ll, "container_snapshot", return_value={}), \
                patch.object(ll, "release", return_value=None):
            self.assertTrue(ll.service_once(dict(root=self.root, min_free_bytes=0)))
            collect.assert_not_called()
        self.verify(path)
        state = ll.read_state(path)
        self.assertEqual(state["known_gaps"], [])
        self.assertEqual(state["previous_export_error"]["stage"], "fsync")

    def test_retry_before_and_after_atomic_publication(self):
        replace = os.replace
        for target in ("all.log", "backend.log", "manifest.json", "checksums.sha256", "state.done"):
            for after in (False, True):
                with self.subTest(target=target, after=after):
                    path = self.session(target + str(after))

                    def interrupt(src, dst):
                        if dst.name == target:
                            if after:
                                replace(src, dst)
                            raise OSError(errno.EIO, "interrupted")
                        replace(src, dst)

                    with patch.object(ll.os, "replace", interrupt):
                        with self.assertRaises(OSError):
                            self.finish(path)
                    self.assertTrue((path / "events.sqlite3").is_file())
                    with self.assertRaises(RuntimeError):
                        ll.verify(path)
                    self.finish(path)
                    self.verify(path)
                    first = (path / "checksums.sha256").read_bytes()
                    self.finish(path)
                    self.verify(path)
                    self.assertEqual((path / "checksums.sha256").read_bytes(), first)

    def test_corrupt_published_output_cannot_trigger_cleanup(self):
        path = self.session()
        with patch.object(ll, "cleanup_internal", side_effect=OSError(errno.EIO, "stop")):
            with self.assertRaises(OSError):
                self.finish(path)
        self.assertTrue((path / "state.done").exists())
        (path / "all.log").write_bytes(b"")
        with self.assertRaisesRegex(RuntimeError, "checksum mismatch"):
            ll.cleanup_internal(path)
        self.assertTrue((path / "events.sqlite3").is_file())

    def test_no_replacement_database_if_source_lost(self):
        path = self.session()
        (path / "events.sqlite3").unlink()
        with self.assertRaisesRegex(RuntimeError, "missing event database"):
            self.finish(path)
        self.assertFalse((path / "events.sqlite3").exists())
        self.assertFalse((path / "manifest.json").exists())

    def test_unsolicited_file_is_not_blessed_with_a_checksum(self):
        path = self.session()
        extra = path / "unrelated"
        extra.write_text("extra")
        with self.assertRaisesRegex(RuntimeError, "file list"):
            self.finish(path)
        self.assertTrue((path / "events.sqlite3").is_file())
        self.assertNotIn("unrelated", (path / "checksums.sha256").read_text())
        extra.unlink()
        self.finish(path)
        self.verify(path)


if __name__ == "__main__":
    unittest.main()
