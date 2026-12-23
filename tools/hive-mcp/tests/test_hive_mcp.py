import json, os, stat, subprocess, sys, tempfile, threading, unittest, urllib.request
from http.server import BaseHTTPRequestHandler, HTTPServer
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
        r = hive_mcp.handle({"jsonrpc": "2.0", "id": 1, "method": "tools/list"}, manager=self.m)
        names = [t["name"] for t in r["result"]["tools"]]
        self.assertEqual(names, ["hive_enroll", "hive_whoami", "hive_list_tasks", "hive_claim",
                                 "hive_progress", "hive_complete",
                                 "hive_release", "hive_status"])

    def test_claim_progress_complete(self):
        out = json.loads(self.call("hive_claim", {"spoke": "reef"})["content"][0]["text"])
        self.assertEqual(out["task_id"], "hl_1")
        self.assertIn("prompt", out)
        out2 = json.loads(self.call("hive_claim")["content"][0]["text"])
        self.assertIn("already_holding", out2)
        self.assertFalse(self.call("hive_progress").get("isError"))
        out3 = json.loads(self.call("hive_complete", {
            "pr_url": "https://github.com/tuna-os/hive-lite/pull/1",
            "summary": "done"})["content"][0]["text"])
        self.assertIsNone(out3["hub_refusal"])
        self.assertTrue(self.call("hive_progress").get("isError"))

    def test_release_and_validation(self):
        self.call("hive_claim", {"spoke": "school"})
        out = json.loads(self.call("hive_release", {"spoke": "school",
                           "reason": "busy"})["content"][0]["text"])
        self.assertFalse(out["failed"])
        self.call("hive_claim")
        bad = self.call("hive_complete", {"pr_url": "x", "verdict": "no_work_needed"})
        self.assertTrue(bad.get("isError"))
        self.assertTrue(self.call("hive_claim", {"spoke": "nope"}).get("isError"))


class Notifications(unittest.TestCase):
    """JSON-RPC forbids a reply to a notification (a method with no id).
    A reply with id null can make a strict client drop the server."""

    CANCELLED = {"jsonrpc": "2.0", "method": "notifications/cancelled",
                 "params": {"requestId": 1}}
    UNKNOWN = {"jsonrpc": "2.0", "id": 7, "method": "no/such"}

    def test_notification_gets_no_reply(self):
        m = hive_mcp.Manager(session_factory=FakeSession)
        for method in ("notifications/initialized", "notifications/cancelled",
                       "no/such", "ping"):
            self.assertIsNone(hive_mcp.handle({"jsonrpc": "2.0", "method": method},
                                              manager=m), method)

    def test_unknown_method_with_id_is_an_error(self):
        r = hive_mcp.handle(self.UNKNOWN)
        self.assertEqual((r["id"], r["error"]["code"]), (7, -32601))

    def test_malformed_message_is_an_invalid_request(self):
        """Only a well-formed notification is met with silence."""
        for msg, mid in (
                ({"jsonrpc": "2.0", "method": 123}, None),
                ({"jsonrpc": "2.0", "method": True}, None),
                ({"jsonrpc": "2.0", "method": ["ping"]}, None),
                ({"jsonrpc": "2.0", "method": {"a": 1}}, None),
                ({"jsonrpc": "2.0", "method": 0}, None),
                ({"jsonrpc": "2.0", "method": None}, None),
                ({"jsonrpc": "2.0"}, None),
                ({"jsonrpc": "2.0", "method": "ping", "params": "bar"}, None),
                ({"jsonrpc": "2.0", "id": 7, "method": 123}, 7),
                ({"jsonrpc": "2.0", "id": "a", "method": "ping", "params": 1}, "a"),
                ({"jsonrpc": "2.0", "id": {"a": 1}, "method": "ping"}, None),
                ({"jsonrpc": "2.0", "id": True, "method": "ping"}, None),
                ({"jsonrpc": "2.0", "method": "ping", "params": None}, None),
                ({"jsonrpc": "2.0", "id": 7, "method": "ping", "params": None}, 7),
                ({"method": "ping"}, None),
                ({"id": 7, "method": "ping"}, 7),
                ({"jsonrpc": "1.0", "id": 7, "method": "ping"}, 7),
                ({"jsonrpc": 2.0, "id": 7, "method": "ping"}, 7),
                ({"jsonrpc": None, "method": "ping"}, None),
                ([], None), (1, None), ("ping", None), (None, None)):
            with self.subTest(msg=msg):
                r = hive_mcp.handle(msg)
                self.assertIsNotNone(r)
                self.assertEqual((r["id"], r["error"]["code"]), (mid, -32600))

    def test_invalid_request_does_not_run_the_tool(self):
        m = hive_mcp.Manager(session_factory=FakeSession)
        r = hive_mcp.handle({"id": 1, "method": "tools/call", "params": {
            "name": "hive_claim", "arguments": {"spoke": "reef"}}}, manager=m)
        self.assertEqual(r["error"]["code"], -32600)
        self.assertEqual(m.sessions, {})

    def test_params_may_be_an_object_an_array_or_absent(self):
        for extra in ({}, {"params": {}}, {"params": []}):
            with self.subTest(extra=extra):
                msg = {"jsonrpc": "2.0", "method": "ping", **extra}
                self.assertIsNone(hive_mcp.handle(msg))
                self.assertEqual(hive_mcp.handle({**msg, "id": 7})["result"], {})

    def test_empty_method_is_still_a_notification(self):
        self.assertIsNone(hive_mcp.handle({"jsonrpc": "2.0", "method": ""}))

    # Text json.loads() accepts, or fails on with something other than a
    # ValueError, though it is no JSON this server can take or echo back.
    UNPARSABLE = (
        *(b'{"jsonrpc": "2.0", "id": %s, "method": "tools/call", '
          b'"params": {"name": "hive_status"}}' % n
          for n in (b"NaN", b"Infinity", b"-Infinity", b"1e999", b"-1e999")),
        b'{"jsonrpc": "2.0", "id": 1, "method": "ping", "params": {"a": [NaN]}}',
        b'{"jsonrpc": "2.0", "method": "ping", "params": [1e999]}',
        b"[" * 200000,
        b'"\xff"')

    def test_unparsable_text_is_a_parse_error(self):
        for text in self.UNPARSABLE:
            with self.subTest(text=text[:80]):
                r = hive_mcp.handle_text(text)
                self.assertEqual((r["id"], r["error"]["code"]), (None, -32700))

    def test_finite_numbers_still_parse(self):
        for mid in (0, -7, 1.5, 1e300):
            with self.subTest(mid=mid):
                r = hive_mcp.handle_text(json.dumps(
                    {"jsonrpc": "2.0", "id": mid, "method": "ping"}))
                self.assertEqual(r, {"jsonrpc": "2.0", "id": mid, "result": {}})

    def test_stdio_survives_unparsable_text(self):
        script = os.path.join(os.path.dirname(__file__), "..", "hive_mcp.py")
        lines = b"\n".join((*self.UNPARSABLE, json.dumps(self.UNKNOWN).encode(), b""))
        # Strict UTF-8 stdin, as under a UTF-8 locale; C/POSIX hides bad bytes.
        p = subprocess.run([sys.executable, script], input=lines, timeout=30,
                           capture_output=True,
                           env={**os.environ, "PYTHONIOENCODING": "utf-8:strict"})
        self.assertEqual(p.returncode, 0, p.stderr[-500:])
        replies = [json.loads(line) for line in p.stdout.splitlines()]
        self.assertEqual([(r["id"], r["error"]["code"]) for r in replies],
                         [(None, -32700)] * len(self.UNPARSABLE) + [(7, -32601)])

    def test_stdio(self):
        script = os.path.join(os.path.dirname(__file__), "..", "hive_mcp.py")
        lines = "{not json\n" + "".join(json.dumps(m) + "\n" for m in (
            self.CANCELLED, {"jsonrpc": "2.0", "method": 123}, self.UNKNOWN))
        out = subprocess.run([sys.executable, script], input=lines, text=True,
                             capture_output=True, timeout=30, check=True).stdout
        replies = [json.loads(line) for line in out.splitlines()]
        self.assertEqual([(r["id"], r["error"]["code"]) for r in replies],
                         [(None, -32700), (None, -32600), (7, -32601)])

    def test_http(self):
        class Handler(hive_mcp.Handler):
            token = "s3cret"
        srv = HTTPServer(("127.0.0.1", 0), Handler)
        self.addCleanup(srv.server_close)
        self.addCleanup(srv.shutdown)
        threading.Thread(target=srv.serve_forever, daemon=True).start()

        def post(body):
            req = urllib.request.Request(
                f"http://127.0.0.1:{srv.server_port}/", data=body,
                headers={"Authorization": "Bearer s3cret"})
            with urllib.request.urlopen(req, timeout=30) as resp:
                return resp.status, resp.read()

        self.assertEqual(post(json.dumps(self.CANCELLED).encode()), (202, b""))
        for body in (b"{not json", b'"\xff"'):
            with self.subTest(body=body):
                status, data = post(body)
                r = json.loads(data)
                self.assertEqual((status, r["id"], r["error"]["code"]), (200, None, -32700))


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


class FakeHub(BaseHTTPRequestHandler):
    seen = []

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        FakeHub.seen.append((self.path, body, self.headers.get("Authorization")))
        if self.path != "/api/contribute/register":
            code, out = 404, {"error": "nope"}
        elif body.get("invite") == "good":
            code, out = 200, {"contributor_id": "c_1", "registration_token": "hrt_secret",
                              "message": "Registered as contributor. Keep the token"}
        elif self.headers.get("Authorization") == "Bearer ghp_x":
            code, out = 200, {"contributor_id": "c_2", "registration_token": "hrt_b",
                              "message": "Registered as newcomer. Keep the token"}
        else:
            code, out = 403, {"error": "that invite is not valid"}
        data = json.dumps(out).encode()
        self.send_response(code)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def log_message(self, *a):
        pass


class Enroll(unittest.TestCase):
    def setUp(self):
        FakeHub.seen = []
        self.srv = HTTPServer(("127.0.0.1", 0), FakeHub)
        threading.Thread(target=self.srv.serve_forever, daemon=True).start()
        self.tmp = tempfile.TemporaryDirectory()
        self.path = os.path.join(self.tmp.name, "cfg", "fake-registration.json")
        self.saved = dict(hive_direct.SPOKES)
        hive_direct.SPOKES["fake"] = (
            f"ws://127.0.0.1:{self.srv.server_port}/api/contribute/ws", self.path)
        self.m = hive_mcp.Manager(session_factory=FileSession)
        self.env = {k: os.environ.pop(k, None) for k in ("GH_TOKEN", "GITHUB_TOKEN")}

    def tearDown(self):
        self.srv.shutdown()
        self.srv.server_close()
        self.tmp.cleanup()
        hive_direct.SPOKES.clear()
        hive_direct.SPOKES.update(self.saved)
        for k, v in self.env.items():
            if v is not None:
                os.environ[k] = v
            else:
                os.environ.pop(k, None)

    def test_register_url(self):
        self.assertEqual(hive_mcp.register_url("wss://h.example/api/contribute/ws"),
                         "https://h.example/api/contribute/register")
        self.assertEqual(hive_mcp.register_url("ws://127.0.0.1:8/x/api/contribute/ws"),
                         "http://127.0.0.1:8/x/api/contribute/register")
        with self.assertRaises(ValueError):
            hive_mcp.register_url("wss://h.example/other")

    def test_invite(self):
        out = self.m.enroll("fake", "alice", invite="good")
        self.assertEqual(out["tier"], "contributor")
        self.assertEqual(out["registration_file"], self.path)
        self.assertNotIn("hrt_secret", json.dumps(out))
        self.assertEqual(stat.S_IMODE(os.stat(self.path).st_mode), 0o600)
        self.assertEqual(stat.S_IMODE(os.stat(os.path.dirname(self.path)).st_mode), 0o700)
        self.assertEqual(json.load(open(self.path))["registration_token"], "hrt_secret")
        self.assertEqual(FakeHub.seen[0][1], {"github_username": "alice", "invite": "good"})
        self.assertIsNone(FakeHub.seen[0][2])

    def test_bearer(self):
        with self.assertRaises(ValueError):
            self.m.enroll("fake", "alice")
        os.environ["GITHUB_TOKEN"] = "ghp_x"
        out = self.m.enroll("fake", "alice")
        self.assertEqual(out["tier"], "newcomer")
        self.assertEqual(FakeHub.seen[0][2], "Bearer ghp_x")
        self.assertNotIn("invite", FakeHub.seen[0][1])

    def test_no_overwrite(self):
        self.m.enroll("fake", "alice", invite="good")
        n = len(FakeHub.seen)
        with self.assertRaises(ValueError):
            self.m.enroll("fake", "alice", invite="good")
        self.assertEqual(len(FakeHub.seen), n)
        self.m.enroll("fake", "alice", invite="good", overwrite=True)

    def test_hub_error(self):
        r = hive_mcp.handle({"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {
            "name": "hive_enroll", "arguments": {
                "spoke": "fake", "github_username": "a", "invite": "bad"}}},
            manager=self.m)["result"]
        self.assertTrue(r["isError"])
        self.assertIn("403", r["content"][0]["text"])
        self.assertIn("invite is not valid", r["content"][0]["text"])
        self.assertFalse(os.path.exists(self.path))

    def test_not_enrolled_then_e2e(self):
        def call(name, args):
            return hive_mcp.handle({"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {
                "name": name, "arguments": args}}, manager=self.m)["result"]
        r = call("hive_claim", {"spoke": "fake"})
        self.assertTrue(r["isError"])
        self.assertIn("hive_enroll", r["content"][0]["text"])
        self.assertFalse(call("hive_enroll", {"spoke": "fake", "github_username": "alice",
                                              "invite": "good"}).get("isError"))
        claim = json.loads(call("hive_claim", {"spoke": "fake"})["content"][0]["text"])
        self.assertEqual(claim["task_id"], "hl_1")
        self.assertEqual(self.m.sessions["fake"].token, "hrt_secret")
        self.assertFalse(call("hive_progress", {"spoke": "fake"}).get("isError"))
        done = call("hive_complete", {"spoke": "fake", "pr_url": "https://x/pull/1"})
        self.assertFalse(done.get("isError"))


class FileSession(FakeSession):
    """FakeSession that loads its token from the registration file, like Session."""

    def __init__(self, spoke):
        super().__init__(spoke)
        self.token = hive_direct.load_token(hive_direct.SPOKES[spoke][1])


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
