import json, os, sys, unittest
sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))
os.environ["HIVE_SPOKES"] = "reef=wss://reef.example/api/contribute/ws,school=wss://school.example/api/contribute/ws"
import hive_direct, hive_mcp


class FakeSession:
    def __init__(self, spoke):
        self.spoke, self.task, self.task_token_file = spoke, None, None
        self.auth = {"type": "auth_ok", "contributor_id": "c-test",
                     "trust_tier": "merger", "protocol_version": "1.4",
                     "hive_name": spoke, "managed_repos": ["tuna-os/hive-lite"]}
        self.calls = []

    def connect(self):
        return self.auth

    def ready(self):
        self.task = {"type": "task_assign", "task_id": "hl_1",
                     "repo": "tuna-os/hive-lite", "number": 19,
                     "title": "t", "prompt": "do it"}
        return self.task

    def accept(self):
        self.calls.append("accept")

    def progress(self):
        self.calls.append("progress")

    def finish(self, kind, **kw):
        self.calls.append((kind, kw))
        self.task = None
        return None


class TestHiveMcp(unittest.TestCase):
    def setUp(self):
        self.m = hive_mcp.Manager(session_factory=FakeSession)

    def call(self, name, args=None):
        r = hive_mcp.handle({"jsonrpc": "2.0", "id": 1, "method": "tools/call",
                             "params": {"name": name, "arguments": args or {}}},
                            manager=self.m)
        return r["result"]

    def test_tools_list(self):
        r = hive_mcp.handle({"id": 1, "method": "tools/list"}, manager=self.m)
        names = [t["name"] for t in r["result"]["tools"]]
        self.assertEqual(names, ["hive_whoami", "hive_list_tasks", "hive_claim",
                                 "hive_progress", "hive_complete",
                                 "hive_release", "hive_status"])

    def test_claim_progress_complete(self):
        out = json.loads(self.call("hive_claim", {"spoke": "reef"})["content"][0]["text"])
        self.assertEqual(out["task_id"], "hl_1")
        self.assertIn("prompt", out)
        # second claim returns held task, no double-claim
        out2 = json.loads(self.call("hive_claim")["content"][0]["text"])
        self.assertIn("already_holding", out2)
        self.assertFalse(self.call("hive_progress").get("isError"))
        out3 = json.loads(self.call("hive_complete", {
            "pr_url": "https://github.com/tuna-os/hive-lite/pull/1",
            "summary": "done"})["content"][0]["text"])
        self.assertIsNone(out3["hub_refusal"])
        self.assertTrue(self.call("hive_progress").get("isError"))  # no task

    def test_release_and_validation(self):
        self.call("hive_claim", {"spoke": "school"})
        out = json.loads(self.call("hive_release", {"spoke": "school",
                           "reason": "busy"})["content"][0]["text"])
        self.assertFalse(out["failed"])
        self.call("hive_claim")
        bad = self.call("hive_complete", {"pr_url": "x", "verdict": "no_work_needed"})
        self.assertTrue(bad.get("isError"))
        self.assertTrue(self.call("hive_claim", {"spoke": "nope"}).get("isError"))



class Spokes(unittest.TestCase):
    """Spokes come from HIVE_SPOKES: the tool assumes no operator's hosts."""

    def test_parse(self):
        got = hive_direct.parse_spokes({"HIVE_SPOKES": "a=wss://a.example/ws, b-2=wss://b.example/ws",
                                        "HIVE_B_2_TOKEN_FILE": "/t/b.json"})
        self.assertEqual(list(got), ["a", "b-2"])
        self.assertEqual(got["a"][0], "wss://a.example/ws")
        self.assertTrue(got["a"][1].endswith("/.config/hive-lite/a-registration.json"))
        self.assertEqual(got["b-2"][1], "/t/b.json")

    def test_empty_and_bad(self):
        self.assertEqual(hive_direct.parse_spokes({}), {})
        with self.assertRaises(SystemExit):
            hive_direct.parse_spokes({"HIVE_SPOKES": "a=https://a.example"})

    def test_no_operator_hosts_in_code(self):
        for f in ("hive_direct.py", "hive_mcp.py"):
            src = open(os.path.join(os.path.dirname(__file__), "..", f)).read()
            self.assertNotIn("tunaos.org", src, f)


if __name__ == "__main__":
    unittest.main()


class HTTPAuth(unittest.TestCase):
    """hive-lite's sandboxes reach the host's loopback (podman's pasta
    --map-host-loopback), so an unauthenticated --http server on 127.0.0.1
    let a sandboxed agent claim and complete work as the operator. --http
    needs a token, compared in constant time."""

    def test_http_needs_a_token(self):
        with self.assertRaises(SystemExit):
            hive_mcp.http_token({})
        self.assertEqual(hive_mcp.http_token({"HIVE_MCP_TOKEN": "s3cret"}), "s3cret")

    def test_authorized(self):
        self.assertTrue(hive_mcp.authorized("Bearer s3cret", "s3cret"))
        self.assertFalse(hive_mcp.authorized("Bearer wrong", "s3cret"))
        self.assertFalse(hive_mcp.authorized("", "s3cret"))
        self.assertFalse(hive_mcp.authorized("Bearer ", ""))


if __name__ == "__main__":
    unittest.main()
