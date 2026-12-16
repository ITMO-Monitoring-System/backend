import contextlib
import importlib.util
import io
import json
import hashlib
import os
import shutil
import socket
import subprocess
import sys
import tempfile
import threading
import time
import unittest
import uuid
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timedelta, timezone
from types import SimpleNamespace
from pathlib import Path
from unittest.mock import patch


MODULE = Path(__file__).resolve().parents[1] / "lecture_logs.py"
spec = importlib.util.spec_from_file_location("lecture_logs", MODULE)
ll = importlib.util.module_from_spec(spec)
spec.loader.exec_module(ll)


class LectureLogsTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        root = Path(self.temp.name)
        self.cfg = {"root": root / "archives", "pre_roll_seconds": 120, "poll_seconds": 1,
                    "post_roll_seconds": 0, "min_free_bytes": 0, "require_service": False,
                    "require_containers": False}
        self.cfg["root"].mkdir()
        self.journal = root / "journal.json"
        self.fake = root / "journalctl"
        self.fake.write_text("""#!/usr/bin/env python3
import json, os, sys
from pathlib import Path
events = json.loads(Path(os.environ['TEST_JOURNAL']).read_text())
args = sys.argv[1:]
if '--cursor' not in args and os.getenv('TEST_JOURNAL_FAILURE'):
    sys.exit('temporary read failure')
if '--cursor' in args:
    cursor = args[args.index('--cursor') + 1]
    events = [e for e in events if e.get('__CURSOR') == cursor]
elif '--after-cursor' in args:
    cursor = args[args.index('--after-cursor') + 1]
    try:
        index = next(i for i, e in enumerate(events) if e.get('__CURSOR') == cursor)
        events = events[index + 1:]
    except StopIteration:
        events = []
if '--since' in args:
    start = int(args[args.index('--since') + 1][1:]) * 1000000
    events = [e for e in events if int(e['__REALTIME_TIMESTAMP']) >= start]
if '--until' in args:
    end = int(args[args.index('--until') + 1][1:]) * 1000000
    events = [e for e in events if int(e['__REALTIME_TIMESTAMP']) <= end]
if '-n' in args:
    limit = args[args.index('-n') + 1]
    events = events[:int(limit[1:])] if limit.startswith('+') else events[-int(limit):]
for event in events:
    print(json.dumps(event))
""")
        self.fake.chmod(0o700)
        docker = root / "docker"
        docker.write_text("#!/bin/sh\nexit 0\n")
        docker.chmod(0o700)
        self.env = patch.dict(os.environ, {"LECTURE_LOGS_JOURNALCTL": str(self.fake),
                                        "PATH": str(root) + os.pathsep + os.environ["PATH"],
                                        "TEST_JOURNAL": str(self.journal)})
        self.env.start()
        self.addCleanup(self.env.stop)
        now = time.time_ns() // 1000
        self.events = [
            self.entry("c1", now - 1000, "backend", json.dumps({"event": "visit_written", "lecture_id": 12,
                "request_id": "r1", "message": "amqp://user:secret@host"})),
            self.entry("c2", now, "face_tracking", '{"event":"crop_published","lecture_id":123,"request_id":"r2"}'),
            self.entry("c3", now, "frontend", "random 12 text"),
            {"__CURSOR": "c4", "__REALTIME_TIMESTAMP": str(now), "_SYSTEMD_UNIT": "docker.service",
             "MESSAGE": "Authorization: Bearer secret-token"},
            self.entry("c5", now, "backend", "password=foo\nrtsp://user:camera-pass@host/live\ntraceback line 2" + "x" * 50000),
            {"__CURSOR": "c6", "__REALTIME_TIMESTAMP": str(now), "CONTAINER_TAG": "unrelated/backend",
             "MESSAGE": "foreign"},
            self.entry("c7", now, "face_recognizing", json.dumps({"event": "unsafe_legacy", "lecture_id": 12,
                "image_b64": "somebase64", "Authorization": "Bearer secret-token"})),
            self.entry("c8", now, "frontend", 'upstream failed, request: "GET /api/users/123?token=private HTTP/1.1"'),
        ]
        self.journal.write_text(json.dumps(self.events))

    def request(self, action, lecture="12", run=None, **extra):
        return {"action": action, "version": 2, "lecture_id": lecture, "run_id": run or str(uuid.uuid4()),
                "expires_at": ll.stamp(datetime.now(timezone.utc) + timedelta(seconds=10)), **extra}

    def entry(self, cursor, ts, service, message):
        return {"__CURSOR": cursor, "__REALTIME_TIMESTAMP": str(ts), "_BOOT_ID": "boot-1",
                "CONTAINER_TAG": "itmo-monitoring/" + service, "CONTAINER_ID_FULL": cursor + "-container",
                "IMAGE_NAME": "example/" + service, "MESSAGE": message}

    def begin(self, lecture):
        with contextlib.redirect_stdout(io.StringIO()) as output:
            ll.start(self.cfg, str(lecture))
        result = json.loads(output.getvalue())
        return Path(result["path"]), result["session_id"]

    def test_export_exact_id_redaction_and_checksums(self):
        path, _ = self.begin(12)
        state = ll.read_state(path)
        ll.collect(path, state, self.cfg)
        ll.collect(path, ll.read_state(path), self.cfg)
        with contextlib.redirect_stdout(io.StringIO()):
            ll.stop(path, ll.read_state(path))
        ll.service_once(self.cfg)
        data = json.loads((path / "manifest.json").read_text())
        self.assertEqual(data["state"], "completed")
        self.assertEqual(data["record_counts"]["all"], 7)
        self.assertEqual(data["record_counts"]["lecture_only"], 2)
        self.assertEqual(len((path / "services/backend.log").read_text().splitlines()), 2)
        contents = (path / "all.log").read_text()
        self.assertNotIn("secret", contents)
        self.assertNotIn("password=foo", contents)
        self.assertNotIn("camera-pass", contents)
        self.assertNotIn("foreign", contents)
        self.assertNotIn("somebase64", contents)
        self.assertNotIn("private", contents)
        self.assertNotIn("/api/users/123", contents)
        self.assertIn("x" * 50000, contents)
        self.assertEqual(len(contents.splitlines()), 7)
        self.assertIn("c1-container", data["containers_seen"])
        self.assertIn("c5-container", data["containers_seen"])
        self.assertFalse((path / "events.sqlite3").exists())
        self.assertFalse((path / "state.json").exists())
        self.assertEqual(path.stat().st_mode & 0o777, 0o700)
        self.assertEqual((path / "all.log").stat().st_mode & 0o777, 0o600)
        with contextlib.redirect_stdout(io.StringIO()):
            ll.verify(path)
        (path / "state.done").write_text("pending cleanup")
        (path / "events.sqlite3").write_text("stale buffer")
        ll.service_once(self.cfg)
        self.assertFalse((path / "state.done").exists())
        self.assertEqual((path / "all.log").read_text(), contents)
        with (path / "all.log").open("a") as file:
            file.write("tampered")
        with self.assertRaisesRegex(RuntimeError, "checksum mismatch"):
            ll.verify(path)

    def test_parallel_sessions_and_missing_cursor(self):
        path1, _ = self.begin(12)
        path2, _ = self.begin(123)
        ll.collect(path1, ll.read_state(path1), self.cfg)
        ll.collect(path2, ll.read_state(path2), self.cfg)
        self.assertNotEqual(path1, path2)
        self.assertIn(ll.read_state(path1)["session_id"], ll.read_state(path2)["overlaps_with"])
        self.journal.write_text(json.dumps(self.events[2:5]))
        ll.collect(path1, ll.read_state(path1), self.cfg)
        self.assertTrue(ll.read_state(path1)["known_gaps"])
        with contextlib.redirect_stdout(io.StringIO()):
            ll.stop(path1, ll.read_state(path1))
        ll.service_once(self.cfg)
        self.assertEqual(ll.read_state(path1)["state"], "partial")
        self.assertEqual(ll.read_state(path2)["state"], "active")

    def test_deployment_and_new_lecture_cannot_start_together(self):
        root = self.cfg["root"]
        request = self.request("reserve")
        with ll.deployment_lock(root, exclusive=True):
            with self.assertRaisesRegex(ll.DeploymentDeferred, "deployment_in_progress"):
                ll.control(self.cfg, request)
            self.assertEqual(list(ll.sessions(root)), [])

        ll.control(self.cfg, request)
        other = self.request("reserve", "123")
        ll.control(self.cfg, other)
        ll.control(self.cfg, {**request, "action": "finish"})
        self.assertEqual(ll.active_lectures(root), ["123"])
        ll.control(self.cfg, {**other, "action": "finish"})
        self.assertEqual(ll.active_lectures(root), [])

    def test_recover_marks_interruption(self):
        path, _ = self.begin(12)
        with contextlib.redirect_stdout(io.StringIO()):
            ll.recover(path, ll.read_state(path))
        ll.service_once(self.cfg)
        self.assertEqual(ll.read_state(path)["state"], "partial")

    def test_low_space_is_visible(self):
        path, _ = self.begin(12)
        self.cfg["min_free_bytes"] = 1
        with patch.object(ll.shutil, "disk_usage", return_value=SimpleNamespace(free=0)):
            ll.service_once(self.cfg)
        state = ll.read_state(path)
        self.assertEqual(state["state"], "interrupted")
        self.assertIn("free space", state["known_gaps"][0]["reason"])

    def test_archive_resume_after_repeated_collection_failures_preserves_run_and_gaps(self):
        key = self.request("reserve")
        archive = ll.control(self.cfg, key)
        path = Path(archive["path"])
        ll.control(self.cfg, dict(key, action="activate", session_id=archive["session_id"]))
        self.assertTrue(ll.service_once(self.cfg))
        for index, fault in enumerate(("journal", "space", "journal")):
            with self.subTest(fault=fault, index=index):
                failure = (patch.dict(os.environ, TEST_JOURNAL_FAILURE="1")
                           if fault == "journal" else patch.dict(self.cfg, min_free_bytes=10**20))
                with failure, contextlib.redirect_stderr(io.StringIO()):
                    self.assertFalse(ll.service_once(self.cfg))
                interrupted = ll.read_state(path)
                self.assertEqual(interrupted["state"], "interrupted")
                self.assertTrue(interrupted["known_gaps"])
                self.events.append(self.entry(f"resume-{index}", time.time_ns() // 1000, "backend", "resumed"))
                self.journal.write_text(json.dumps(self.events))
                self.assertTrue(ll.service_once(self.cfg))
                state = ll.read_state(path)
                self.assertEqual(state["last_cursor"], f"resume-{index}")
                self.assertEqual(state["state"], "active")
                self.assertEqual(state["known_gaps"], interrupted["known_gaps"])
                self.assertEqual(state["warnings"], interrupted["warnings"])
                self.assertEqual(ll.control(self.cfg, dict(key, action="inspect"))["session_id"],
                                 archive["session_id"])
                self.assertEqual(state["run_id"], key["run_id"])
        self.assertEqual(list(ll.sessions(self.cfg["root"])), [path])
        ll.control(self.cfg, dict(key, action="finish"))
        self.assertTrue(ll.service_once(self.cfg))
        self.assertEqual(ll.check_archive(path)["state"], "partial")

    def test_archive_resume_on_successful_empty_poll_only_for_activated_open_run(self):
        key = self.request("reserve")
        archive = ll.control(self.cfg, key)
        path = Path(archive["path"])
        ll.control(self.cfg, dict(key, action="activate", session_id=archive["session_id"]))
        self.assertTrue(ll.service_once(self.cfg))
        with patch.dict(self.cfg, min_free_bytes=10**20), contextlib.redirect_stderr(io.StringIO()):
            self.assertFalse(ll.service_once(self.cfg))
        interrupted = ll.read_state(path)
        for change in ({"activated_at": None}, {"ended_at": ll.stamp()},
                       {"capture_to": ll.stamp(datetime.now(timezone.utc) + timedelta(seconds=60))},
                       {"export_started": ll.stamp()}, {"export_error": {"stage": "write"}}):
            with self.subTest(change=change):
                ll.save_state(path, {**interrupted, **change})
                ll.process_session(self.cfg, path, export=False)
                self.assertEqual(ll.read_state(path)["state"], "interrupted")
        interrupted.pop("ended_at")
        interrupted.pop("capture_to")
        ll.save_state(path, interrupted)
        ll.process_session(self.cfg, path, export=False)
        self.assertEqual(ll.control(self.cfg, dict(key, action="inspect"))["state"], "active")

    def test_command_interface_survives_process_restarts(self):
        installed_script = Path(self.temp.name) / "lecture_logs.py"
        shutil.copy2(MODULE, installed_script)
        config_path = installed_script.with_name("lecture-logs.json")
        config_path.write_text(json.dumps({**self.cfg, "root": str(self.cfg["root"])}))

        def command(*args):
            return subprocess.run([sys.executable, str(installed_script), *args],
                                  check=True, text=True, capture_output=True).stdout

        started = json.loads(command("start", "--lecture-id", "12"))
        self.assertEqual(json.loads(command("status"))[0]["state"], "active")
        command("serve", "--once")
        self.assertEqual(json.loads(command("status"))[0]["records"], 7)
        command("stop", "--session-id", started["session_id"])
        command("serve", "--once")
        self.assertEqual(json.loads(command("status"))[0]["state"], "completed")
        self.assertTrue(json.loads(command("verify", "--path", started["path"]))["verified"])

    def test_registration_deadline_checked_again_after_slow_preflight(self):
        request = self.request("reserve")
        request["expires_at"] = ll.stamp(datetime.now(timezone.utc) + timedelta(milliseconds=30))
        with patch.object(ll, "preflight", side_effect=lambda cfg: time.sleep(.06)):
            with self.assertRaisesRegex(RuntimeError, "archive_request_expired"):
                ll.control(self.cfg, request)
        self.assertEqual(list(ll.sessions(self.cfg["root"])), [])
        self.assertEqual(ll.active_lectures(self.cfg["root"]), [])

    def test_legacy_client_can_finish_an_existing_manual_session_only(self):
        path, session = self.begin(12)
        key = {"lecture_id": "12"}
        self.assertEqual(ll.control(self.cfg, dict(key, action="start"))["session_id"], session)
        with self.assertRaises(ValueError):
            ll.control(self.cfg, dict(key, action="stop"))
        ll.control(self.cfg, dict(key, action="stop", requested_at=ll.stamp()))
        self.assertEqual(ll.read_state(path)["state"], "finalizing")
        with self.assertRaisesRegex(RuntimeError, "archive_protocol_v2_required"):
            ll.control(self.cfg, dict(key, action="start"))

    def test_expired_reservation_does_not_fence_deployments_or_revive_after_restart(self):
        key = self.request("reserve")
        with patch.object(ll, "RESERVATION_SECONDS", 0):
            old = ll.control(self.cfg, key)
        cfg = self.cfg.copy()
        self.assertEqual(ll.active_lectures(cfg["root"]), [])
        with self.assertRaisesRegex(RuntimeError, "archive_request_expired"):
            ll.control(cfg, dict(key, action="activate", session_id=old["session_id"]))
        current = ll.control(cfg, self.request("reserve"))
        self.assertNotEqual(current["session_id"], old["session_id"])
        ll.service_once(cfg)
        with self.assertRaisesRegex(RuntimeError, "archive_run_closed"):
            ll.control(cfg, key)
        self.assertIsNotNone(ll.read_state(Path(old["path"]))["ended_at"])
        self.assertEqual(ll.read_state(Path(current["path"]))["state"], "reserved")

    def test_concurrent_reservations_duplicate_activation_and_timed_out_activation(self):
        key = self.request("reserve")
        both = threading.Barrier(2)
        with patch.object(ll, "preflight", side_effect=lambda cfg: both.wait(2)), ThreadPoolExecutor(2) as pool:
            results = list(pool.map(lambda _: ll.control(self.cfg, key), range(2)))
        self.assertEqual(results[0], results[1])
        self.assertEqual(len(list(ll.sessions(self.cfg["root"]))), 1)
        path = Path(results[0]["path"])
        activate = dict(key, action="activate", session_id=results[0]["session_id"])
        with self.assertRaisesRegex(RuntimeError, "archive_session_changed"):
            ll.control(self.cfg, dict(activate, session_id="not-the-same"))
        with ThreadPoolExecutor(2) as pool:
            with ll.session_lock(path):
                deadline = ll.stamp(datetime.now(timezone.utc) + timedelta(milliseconds=30))
                late = pool.submit(ll.control, self.cfg, dict(activate, expires_at=deadline))
                time.sleep(.06)
            with self.assertRaisesRegex(RuntimeError, "archive_request_expired"):
                late.result(timeout=2)
            self.assertEqual(ll.read_state(path)["state"], "reserved")
            activations = list(pool.map(lambda _: ll.control(self.cfg, activate), range(2)))
            self.assertEqual(activations[0], activations[1])
            self.assertEqual(activations[0]["state"], "active")
            with ll.deployment_lock(self.cfg["root"], exclusive=True):
                self.assertEqual(ll.active_lectures(self.cfg["root"]), ["12"])
            stops = list(pool.map(lambda _: ll.control(self.cfg, dict(key, action="finish")), range(2)))
            self.assertEqual(stops[0], stops[1])
        self.assertEqual(ll.active_lectures(self.cfg["root"]), [])
        with self.assertRaisesRegex(RuntimeError, "archive_run_closed"):
            ll.control(self.cfg, activate)

    def test_two_distinct_runs_cannot_both_claim_one_lecture(self):
        requests = [self.request("reserve") for _ in range(2)]
        both = threading.Barrier(2)
        with patch.object(ll, "preflight", side_effect=lambda cfg: both.wait(2)), ThreadPoolExecutor(2) as pool:
            tasks = [pool.submit(ll.control, self.cfg, request) for request in requests]
        self.assertEqual(len([task for task in tasks if not task.exception()]), 1)
        self.assertEqual([str(task.exception()) for task in tasks if task.exception()], ["another_archive_open"])
        winner = next(task.result() for task in tasks if not task.exception())
        loser = next(req for req in requests if req["run_id"] != winner["run_id"])
        with self.assertRaisesRegex(RuntimeError, "archive_run_not_found"):
            ll.control(self.cfg, dict(loser, action="finish"))
        self.assertEqual(ll.read_state(Path(winner["path"]))["state"], "reserved")
        self.assertEqual(len(list(ll.sessions(self.cfg["root"]))), 1)

    def test_export_exclusive_and_live_collection_continues_during_publish(self):
        self.cfg["post_roll_seconds"] = 60
        path, _ = self.begin(12)
        stopped = ll.stop_session(path, ll.read_state(path))
        self.assertEqual((ll.parse_stamp(stopped["capture_to"]) - ll.parse_stamp(stopped["ended_at"])).total_seconds(), 60)
        ll.service_once(self.cfg)
        state = ll.read_state(path)
        self.assertEqual(state["state"], "finalizing")
        state["capture_to"] = ll.stamp()  # Advance only the test's post-roll boundary.
        ll.save_state(path, state)
        entered, release = threading.Event(), threading.Event()
        real = ll.finalize

        def delayed(*args, **kwargs):
            entered.set()
            self.assertTrue(release.wait(5))
            real(*args, **kwargs)

        with patch.object(ll, "finalize", side_effect=delayed) as publish, ThreadPoolExecutor(1) as pool:
            pending = {}
            try:
                ll.service_once(self.cfg, executor=pool, pending=pending)
                self.assertTrue(entered.wait(2))
                other, _ = self.begin(12)
                ll.service_once(self.cfg, executor=pool, pending=pending)
                ll.service_once(self.cfg)  # Simulate another concurrent serve --once.
                self.assertEqual(publish.call_count, 1)
                self.assertEqual(ll.read_state(other)["last_cursor"], "c8")
                self.assertEqual(ll.read_state(path)["state"], "finalizing")
            finally:
                release.set()
        self.assertEqual(ll.read_state(path)["state"], "completed")
        self.assertEqual(ll.read_state(other)["state"], "active")
        with contextlib.redirect_stdout(io.StringIO()):
            ll.verify(path)

    def test_button_control_keeps_previous_archive(self):
        self.cfg["control_socket"] = Path(self.temp.name) / "control" / "collector.sock"
        server = ll.open_control_server(self.cfg)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        self.addCleanup(lambda: (server.shutdown(), server.server_close(), thread.join()))

        def command(action, **fields):
            with socket.socket(socket.AF_UNIX) as client:
                client.connect(str(self.cfg["control_socket"]))
                client.sendall((json.dumps({"action": action, "lecture_id": "12", **fields}) + "\n").encode())
                with client.makefile("r") as stream:
                    return json.loads(stream.readline())

        self.assertIn("v2_required", command("start")["error"])
        first_key, second_key = str(uuid.uuid4()), str(uuid.uuid4())

        def keyed(action, key, **extra):
            return command(**self.request(action, run=key, **extra))

        first = keyed("reserve", first_key)
        self.assertTrue(first["ok"])
        self.assertEqual(keyed("reserve", first_key)["session_id"], first["session_id"])
        self.assertEqual(keyed("activate", first_key, session_id=first["session_id"])["state"], "active")
        self.assertFalse(keyed("reserve", second_key)["ok"])
        self.assertFalse(command("stop", requested_at=ll.stamp())["ok"])
        first_path = Path(first["path"])
        ll.service_once(self.cfg)
        self.assertEqual(keyed("finish", first_key)["session_id"], first["session_id"])
        ll.service_once(self.cfg)
        with contextlib.redirect_stdout(io.StringIO()):
            ll.verify(first_path)
        first_hash = hashlib.sha256((first_path / "all.log").read_bytes()).hexdigest()

        second = keyed("reserve", second_key)
        self.assertTrue(second["ok"])
        self.assertEqual(keyed("activate", second_key, session_id=second["session_id"])["state"], "active")
        self.assertNotEqual(second["session_id"], first["session_id"])
        self.assertNotEqual(second["path"], first["path"])
        delayed = keyed("finish", first_key)
        self.assertTrue(delayed["ok"])
        self.assertEqual(delayed["session_id"], first["session_id"])
        self.assertFalse(command("stop", requested_at="2026-12-15T20:00:00")["ok"])
        self.assertEqual(ll.read_state(Path(second["path"]))["state"], "active")
        self.assertEqual(ll.active_lectures(self.cfg["root"]), ["12"])
        ll.service_once(self.cfg)
        self.assertEqual(keyed("finish", second_key)["session_id"], second["session_id"])
        ll.service_once(self.cfg)
        with contextlib.redirect_stdout(io.StringIO()):
            ll.verify(Path(second["path"]))
            ll.verify(first_path)
        self.assertEqual(hashlib.sha256((first_path / "all.log").read_bytes()).hexdigest(), first_hash)
        self.assertEqual(ll.read_state(first_path)["state"], "completed")


if __name__ == "__main__":
    unittest.main()
