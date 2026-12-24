import importlib.util
import json
import pathlib
import tempfile
import unittest
from unittest.mock import Mock

location = (
    pathlib.Path(__file__).resolve().parents[2] / "internal/harness/opencode/bridge.py"
)
spec = importlib.util.spec_from_file_location("opencode_bridge", location)
bridge = importlib.util.module_from_spec(spec)
spec.loader.exec_module(bridge)


class Stub(bridge.Server):
    def __init__(self):
        self.run = "A"
        self.session = "ses_1"
        self.job_sessions = {self.session}
        self.stopping = False
        self.background = []
        self.delay_cancel = False
        self.active_sessions = {}
        self.latest = None
        self.path = "/api/session/ses_1"
        self.experimental = "/api/experimental/session/ses_1"
        self.fenced = False
        self.empty = True
        self.entries = []
        self.queue = {}
        self.messages = []
        self.active = False
        self.wakes = 0
        self.log = []

    def request(self, path, method="GET", body=None):
        self.log.append((path, method))
        if path == "/api/credential":
            if method == "GET":
                return self.entries
            entry = dict(body)
            entry["active"] = entry.pop("activate")
            self.entries.append(entry)
            return entry
        if path.startswith("/api/credential/") and method == "DELETE":
            self.entries.clear()
            return
        if path == "/api/experimental/job?sessionID=ses_1&descendants=true":
            return self.background.copy()
        if path.startswith("/api/experimental/job/") and method == "POST":
            if self.delay_cancel:
                return
            self.background = [
                j for j in self.background if j["id"] != path.split("/")[4]
            ]
            return
        if path == "/api/session/active":
            return self.active_sessions.copy()
        if path.endswith("/interrupt?resume=false"):
            return {
                "interrupted": self.active_sessions.pop(path.split("/")[3], None)
                is not None
            }
        if path.endswith("/message?order=desc&limit=1"):
            return [self.latest or self.messages[-1]]
        if path.endswith("/inbox"):
            return list(self.queue.values())
        if "/inbox/" in path and method == "DELETE":
            del self.queue[path.rsplit("/", 1)[1]]
            return
        if path.endswith(("/context", "/permission")):
            return []
        if path.endswith("/export"):
            return {"messages": self.messages.copy(), "info": {"tokens": {}}}
        if "/message/" in path:
            mid = path.rsplit("/", 1)[1]
            for m in self.messages:
                if m["id"] == mid:
                    return m
            raise bridge.Failure(404)
        if path.endswith("/prompt"):
            mid = body["id"]
            result = self.queue.setdefault(
                mid,
                {
                    "id": mid,
                    "type": "user",
                    "payload": {k: body[k] for k in ("text", "metadata")},
                },
            )
            self.wakes += int(body["resume"])
            return result
        raise AssertionError((method, path))

    def project(self):
        for row in self.queue.values():
            self.messages.append(
                dict(id=row["id"], type="user", time={"created": 10}, **row["payload"])
            )
        self.queue.clear()


class BridgeTest(unittest.TestCase):
    def idle(self):
        s = Stub()
        s.deliver(
            {"operation": "op", "inputs": [{"id": "u", "text": "start"}], "start": True}
        )
        s.project()
        s.messages.append({"type": "idle", "id": "idle1", "outcome": "succeeded"})
        return s

    def job(self, name="j", **values):
        return {
            "id": name,
            "kind": "shell",
            "sessionID": "ses_1",
            "status": "running",
            "time": {"started": 10},
        } | values

    def assert_waiting(self, s):
        snapshot = s.snapshot()
        self.assertFalse(snapshot["fenced"])
        self.assertNotIn("idle", [m["type"] for m in snapshot["messages"]])

    def test_wait_through_multiple_jobs_inbox_and_wake(self):
        s = self.idle()
        s.background = [
            self.job(),
            self.job("j2", kind="subagent", childSessionID="ses_2"),
        ]
        self.assert_waiting(s)
        s.deliver(
            {
                "operation": "steer",
                "inputs": [{"id": "v", "text": "csv"}],
                "start": False,
            }
        )
        s.background = [
            self.job("j2", kind="image", status="completed", sessionID="ses_2")
        ]
        self.assert_waiting(s)
        s.background.clear()
        s.queue["n"] = {"type": "synthetic", "id": "n", "time": {"created": 20}}
        self.assert_waiting(s)
        self.assertIn("msg_v", s.queue)
        s.queue.pop("n")
        s.active_sessions["ses_2"] = {}
        self.assert_waiting(s)
        s.active_sessions.clear()
        s.project()
        s.messages[-1]["time"]["created"] = 20
        s.messages.append({"id": "n", "type": "synthetic"})
        self.assert_waiting(s)
        s.messages.append({"id": "idle2", "type": "idle", "outcome": "succeeded"})
        s.background = [self.job("j3", kind="codemode", time={"started": 15})]
        self.assert_waiting(s)
        s.background.clear()
        s.messages.append({"id": "idle3", "type": "idle", "outcome": "failed"})
        snap = s.snapshot()
        self.assertTrue(snap["fenced"])
        self.assertEqual(
            [m["id"] for m in snap["messages"]], ["msg_u", "msg_v", "idle3"]
        )
        self.assertEqual(snap["messages"][-1]["outcome"], "failed")
        self.assertEqual(s.wakes, 1)

    def test_wake_finishes_during_snapshot(self):
        s = self.idle()
        s.latest = {"id": "idle2", "type": "idle", "outcome": "succeeded"}
        self.assert_waiting(s)
        s.messages.append(s.latest)
        self.assertTrue(s.snapshot()["fenced"])

    def test_unavailable_job_api_does_not_close_admission(self):
        s = self.idle()
        s.jobs = Mock(side_effect=bridge.Failure(503))
        with self.assertRaises(bridge.Failure):
            s.snapshot()
        self.assertFalse(s.fenced)

    def test_new_run_does_not_republish_cancelled_response_or_stale_notice(self):
        s = self.idle()
        s.run = "B"
        s.queue["n"] = {
            "type": "synthetic",
            "id": "n",
            "payload": {"metadata": {"jobID": "old"}},
        }
        s.clean_inbox(None)
        self.assertFalse(s.queue)
        snap = s.snapshot()
        self.assertEqual(snap["run"], "A")
        self.assertEqual(snap["messages"], [])
        self.assertFalse(snap["fenced"])

    def test_persistent_shell_is_stopped_and_older_jobs_are_untouched(self):
        s = self.idle()
        old = self.job("old", time={"started": 9})
        s.background = [old, self.job(persistent=True)]
        s.active_sessions["ses_unrelated"] = {}
        self.assert_waiting(s)
        self.assertTrue(s.snapshot()["fenced"])
        self.assertEqual(s.background, [old])
        self.assertIn(("/api/experimental/job/j/cancel?quiet=true", "POST"), s.log)

    def test_persistent_shutdown_is_confirmed_before_fencing(self):
        for cancel in (False, True):
            with self.subTest(cancel=cancel):
                s = self.idle()
                s.background = [self.job(persistent=True)]
                s.delay_cancel = True
                if cancel:
                    s.call("interrupt", {"run": "A"})
                self.assert_waiting(s)
                self.assertIn(
                    ("/api/experimental/job/j/cancel?quiet=true", "POST"), s.log
                )
                self.assert_waiting(s)
                s.background.clear()
                s.active_sessions["ses_1"] = {}
                self.assert_waiting(s)
                s.active_sessions.clear()
                snap = s.snapshot()
                self.assertTrue(snap["fenced"])
                self.assertEqual(
                    snap["messages"][-1]["outcome"],
                    "interrupted" if cancel else "succeeded",
                )

    def test_cancel_idle_with_work_and_racing_wake(self):
        s = self.idle()
        s.background = [self.job()]
        self.assertTrue(s.call("interrupt", {"run": "A"})["interrupted"])
        s.active_sessions["ses_1"] = {}
        self.assert_waiting(s)
        self.assertEqual(s.background, [])
        self.assertEqual(s.active_sessions, {})
        snap = s.snapshot()
        self.assertTrue(snap["fenced"])
        self.assertEqual(snap["messages"][-1]["outcome"], "interrupted")

    def test_recovery_fences_unfinished_work_without_claiming_success(self):
        s = self.idle()
        s.background = [self.job()]
        snap = s.snapshot(dead=True)
        self.assertTrue(snap["fenced"])
        self.assertEqual(s.background, [])
        self.assertEqual([m["type"] for m in snap["messages"]], ["user"])

    def test_open_selects_optional_model_variant(self):
        for variant in ("", "max"):
            with self.subTest(variant=variant):
                server = Stub()
                server.session = "ses_1"
                server.request = Mock()
                server.call(
                    "open",
                    {
                        "run": "A",
                        "existing": False,
                        "provider": "kimi-code-plan-global",
                        "model": "k3.1-pro",
                        "variant": variant,
                        "cwd": "/work",
                        "instructions": "",
                    },
                )
                model = {"providerID": "kimi-code-plan-global", "id": "k3.1-pro"}
                if variant:
                    model["variant"] = variant
                server.request.assert_called_once_with(
                    "/api/session",
                    "POST",
                    {
                        "id": "ses_1",
                        "model": model,
                        "location": {"directory": "/work"},
                        "agent": "build",
                    },
                )

    def test_lost_ack_partial_batch_and_late_input(self):
        s = Stub()
        p = {
            "operation": "op",
            "inputs": [{"id": "x", "text": "one"}, {"id": "y", "text": "one"}],
            "start": True,
        }
        s.deliver(dict(p, inputs=p["inputs"][:1], start=False))
        s.deliver(dict(p, replay=True))
        s.deliver(dict(p, replay=True))
        self.assertEqual(s.wakes, 1)
        s.project()
        s.deliver(dict(p, replay=True))
        self.assertEqual(s.wakes, 1)
        s.messages.append({"id": "idle", "type": "idle", "outcome": "succeeded"})
        late = dict(p, inputs=[{"id": "z", "text": "late"}], start=False)
        s.deliver(late)
        snapshot = s.snapshot()
        self.assertTrue(snapshot["fenced"])
        self.assertEqual(list(s.queue), [])
        with self.assertRaises(bridge.Failure):
            s.deliver(late)
        self.assertEqual(
            [m["id"] for m in snapshot["messages"]], ["msg_x", "msg_y", "idle"]
        )

    def test_reasoning_text_is_private_but_its_native_slot_is_preserved(self):
        server = Stub()
        server.messages = [
            {
                "id": "u",
                "type": "user",
                "text": "go",
                "metadata": {"orpheus_run_id": "A"},
            },
            {
                "id": "a",
                "type": "assistant",
                "content": [
                    {"type": "reasoning", "text": "private reasoning"},
                    {"type": "text", "text": "Checking the logs."},
                ],
            },
        ]
        snapshot = server.snapshot()
        self.assertNotIn("private reasoning", json.dumps(snapshot))
        self.assertEqual(
            snapshot["messages"][1]["content"],
            [{"type": "reasoning"}, {"type": "text", "text": "Checking the logs."}],
        )

    def test_conflicting_200_and_foreign_run(self):
        s = Stub()
        args = {
            "run": "A",
            "operation": "op",
            "inputs": [{"id": "one", "text": "first"}],
            "start": False,
        }
        s.call("deliver", args)
        with self.assertRaises(bridge.Failure):
            s.call("deliver", dict(args, inputs=[{"id": "one", "text": "changed"}]))
        with self.assertRaises(bridge.Failure):
            s.call("deliver", dict(args, run="B"))

    def test_permission_rejection_and_large_projection(self):
        s = Stub()
        original = s.request
        replies = []

        def request(path, method="GET", body=None):
            if path.endswith("/permission"):
                return [{"id": "ask"}]
            if path.endswith("/permission/ask/reply"):
                replies.append(body)
                return None
            return original(path, method, body)

        s.request = request
        with tempfile.TemporaryDirectory() as root:
            s.data = pathlib.Path(root)
            s.messages = [
                {
                    "id": "msg_input",
                    "type": "user",
                    "metadata": {"orpheus_run_id": "A"},
                    "text": "x" * (5 * 1024 * 1024),
                }
            ]
            frame = s.snapshot_frame()
            saved = json.loads((s.data / "projection.json").read_text())
            self.assertEqual(frame["ticket"], saved["ticket"])
            self.assertEqual(saved["snapshot"]["messages"], s.messages)
            self.assertEqual(replies[0]["decision"], "reject")

    def test_credential_replacement_requires_clean_baseline(self):
        s = Stub()
        first = {
            "id": "cred_a",
            "integrationID": "opencode",
            "label": "account",
            "active": True,
            "value": {"type": "oauth", "access": "original"},
        }
        newer = dict(first, value={"type": "oauth", "access": "updated"})
        s.seed(first, "")
        self.assertEqual(s.log, [("/api/credential", "POST")])
        s.seed(first, "")
        with self.assertRaises(bridge.Failure):
            s.seed(newer, "")
        self.assertEqual(s.entries, [first])
        replacement = dict(newer, id="cred_new")
        s.seed(replacement, first["id"])
        self.assertEqual(s.entries, [replacement])
