#!/usr/bin/env python3
"""Hive-lite contributor MCP server — no relay container.

Any MCP client (Muse, Claude, other agent assistants) works hive-lite
tasks directly: this stdlib-only server holds one contributor-protocol
1.4 websocket session per spoke (HIVE_SPOKES, see hive_direct.py) and
exposes it as MCP tools over stdio (default) or streamable HTTP
(--http, bearer-token gated when HIVE_MCP_TOKEN is set).

Tools: hive_enroll, hive_whoami, hive_list_tasks, hive_claim, hive_progress,
hive_complete, hive_release, hive_status.

Registration tokens are read from 0600 JSON files, never argv/logged:
  HIVE_<NAME>_TOKEN_FILE (default ~/.config/hive-lite/<name>-registration.json)
  HIVE_AGENT_BACKEND     muse|claude|kiro|opencode|agy|... (default muse)
  HIVE_AGENT_MODEL       optional model name reported to the hub
One identity, one client: do not run the relay container (or a second
copy of this server) with the same registration token at the same time.
"""
import hmac, json, math, os, re, sys, threading, urllib.error, urllib.parse, urllib.request
from http.server import BaseHTTPRequestHandler, HTTPServer

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from hive_direct import SPOKES, Session, redact, spoke_or_default, summary  # noqa: E402


class Manager:
    """One lazily-connected Session per spoke + 5-min auto-progress."""

    def __init__(self, session_factory=Session):
        self.factory = session_factory
        self.sessions = {}
        self.lock = threading.Lock()
        self._stop = threading.Event()
        threading.Thread(target=self._heartbeat, daemon=True).start()

    def _heartbeat(self):
        while not self._stop.wait(300):
            for s in list(self.sessions.values()):
                if getattr(s, "task", None):
                    try:
                        s.progress()
                    except Exception:
                        pass

    def session(self, spoke):
        spoke = spoke_or_default(spoke)
        with self.lock:
            s = self.sessions.get(spoke)
            if s is None:
                try:
                    s = self.factory(spoke)
                except FileNotFoundError:
                    raise ValueError(f"not enrolled on {spoke}: call hive_enroll")
                s.connect()
                self.sessions[spoke] = s
            return s

    def enroll(self, spoke=None, github_username=None, invite=None, tier=None,
               overwrite=False):
        """Register on a spoke and save the registration token 0600. The
        token is never returned. `tier` is informational: the hub takes the
        tier from the invite (or newcomer without one)."""
        spoke = spoke_or_default(spoke)
        if not github_username:
            raise ValueError("github_username is required")
        path = SPOKES[spoke][1]
        if os.path.exists(path) and not overwrite:
            raise ValueError(f"already enrolled on {spoke}: {path} exists; "
                             "pass overwrite=true to replace it")
        headers = {"Content-Type": "application/json", "User-Agent": "hive-mcp/0.1"}
        body = {"github_username": github_username}
        if invite:
            body["invite"] = invite
        else:
            tok = os.environ.get("GH_TOKEN") or os.environ.get("GITHUB_TOKEN")
            if not tok:
                raise ValueError("give an invite, or set GH_TOKEN/GITHUB_TOKEN "
                                 "so the hub can verify the login is yours")
            headers["Authorization"] = f"Bearer {tok}"
        req = urllib.request.Request(register_url(SPOKES[spoke][0]), method="POST",
                                     data=json.dumps(body).encode(), headers=headers)
        try:
            with urllib.request.urlopen(req, timeout=30) as r:
                reg = json.load(r)
        except urllib.error.HTTPError as e:
            try:
                detail = json.loads(e.read(4096)).get("error", "")
            except Exception:
                detail = ""
            raise ValueError(f"hub refused enrollment (HTTP {e.code}): {detail}")
        except urllib.error.URLError as e:
            raise ValueError(f"cannot reach {spoke}: {e.reason}")
        if not reg.get("registration_token"):
            raise ValueError("hub response has no registration_token")
        os.makedirs(os.path.dirname(path) or ".", mode=0o700, exist_ok=True)
        tmp = f"{path}.tmp{os.getpid()}"
        fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
        with os.fdopen(fd, "w") as f:
            json.dump(reg, f)
        os.replace(tmp, path)
        os.chmod(path, 0o600)
        with self.lock:
            old = self.sessions.pop(spoke, None)
        if old and hasattr(old, "close"):
            try:
                old.close()
            except Exception:
                pass
        m = re.match(r"Registered as (\w+)", reg.get("message", ""))
        return {"spoke": spoke, "login": github_username,
                "tier": m.group(1) if m else tier or "newcomer",
                "contributor_id": reg.get("contributor_id"),
                "registration_file": path}

    def whoami(self, spoke=None):
        spokes = [spoke] if spoke else sorted(SPOKES)
        out = {}
        for sp in spokes:
            try:
                s = self.session(sp)
                out[sp] = {**summary(s.auth),
                           "managed_repos": s.auth.get("managed_repos") or [],
                           "current_task": summary(s.task) if s.task else None}
            except Exception as e:
                out[sp] = {"error": str(e)}
        return out

    def list_tasks(self, spoke=None, limit=20):
        """Preview actionable work (GitHub search). Claiming is hub-assigned:
        hive_claim asks the spoke for the next task; you cannot pick one."""
        s = self.session(spoke)
        repos = s.auth.get("managed_repos") or []
        q = 'label:"hive-lite/actionable" is:issue is:open'
        if repos:
            q += " " + " ".join(f"repo:{r}" for r in repos[:20])
        url = ("https://api.github.com/search/issues?per_page="
               f"{min(max(limit, 1), 50)}&q=" + urllib.parse.quote(q))
        req = urllib.request.Request(url, headers={
            "Accept": "application/vnd.github+json",
            "User-Agent": "hive-mcp/0.1"})
        tok = os.environ.get("GITHUB_TOKEN") or os.environ.get("GH_TOKEN")
        if tok:
            req.add_header("Authorization", f"Bearer {tok}")
        with urllib.request.urlopen(req, timeout=30) as r:
            data = json.load(r)
        return {"spoke": s.spoke, "note": "preview only; hive_claim is hub-assigned",
                "tasks": [{"repo": i["repository_url"].split("/repos/")[-1],
                           "number": i["number"], "title": i["title"],
                           "url": i["html_url"],
                           "labels": [l["name"] for l in i.get("labels", [])]}
                          for i in data.get("items", [])]}

    def claim(self, spoke=None):
        s = self.session(spoke)
        if s.task:
            return {"spoke": s.spoke, "already_holding": summary(s.task),
                    "prompt": s.task.get("prompt", "")}
        msg = s.ready()
        if msg.get("type") != "task_assign":
            return {"spoke": s.spoke, **summary(msg)}
        s.accept()
        s.progress()
        return {"spoke": s.spoke, **summary(msg), "prompt": msg.get("prompt", ""),
                "task_token_file": s.task_token_file}

    def progress(self, spoke=None):
        s = self.session(spoke)
        if not s.task:
            raise ValueError(f"no task held on {spoke}; hive_claim first")
        s.progress()
        return {"spoke": s.spoke, "progress_sent": True, "task": summary(s.task)}

    def complete(self, spoke=None, pr_url=None, summary_text="",
                 verdict=None, verdict_reason=None):
        s = self.session(spoke)
        if not s.task:
            raise ValueError(f"no task held on {spoke}")
        if bool(pr_url) == bool(verdict):
            raise ValueError("give exactly one of pr_url or verdict")
        kw = ({"pr_url": pr_url, "summary": summary_text} if pr_url
              else {"verdict": verdict, "verdict_reason": verdict_reason or ""})
        task = summary(s.task)
        refusal = s.finish("task_complete", **kw)
        return {"spoke": s.spoke, "completed": task,
                "hub_refusal": redact(refusal) if refusal else None}

    def release(self, spoke=None, reason="", failed=False):
        s = self.session(spoke)
        if not s.task:
            raise ValueError(f"no task held on {spoke}")
        task = summary(s.task)
        if failed:
            s.finish("task_failed", failure_reason=reason or "agent failed task")
        else:
            s.finish("task_declined", reason=reason or "released by agent")
        return {"spoke": s.spoke, "released": task, "failed": failed}

    def status(self):
        return {sp: {"connected": True,
                     "current_task": summary(s.task) if s.task else None}
                for sp, s in self.sessions.items()} or {"connected": []}


def register_url(ws_url):
    """wss://h/api/contribute/ws -> https://h/api/contribute/register"""
    u = urllib.parse.urlsplit(ws_url)
    scheme = {"wss": "https", "ws": "http"}[u.scheme]
    if not u.path.endswith("/api/contribute/ws"):
        raise ValueError(f"spoke URL {ws_url!r} must end in /api/contribute/ws")
    path = u.path[:-len("ws")] + "register"
    return urllib.parse.urlunsplit((scheme, u.netloc, path, "", ""))


MANAGER = Manager()
_SPOKE = {"spoke": {"type": "string", "enum": sorted(SPOKES),
                    "description": "spoke name from HIVE_SPOKES (default: the first)"}}
TOOLS = [
    {"name": n, "description": d,
     "inputSchema": {"type": "object", "properties": p, "required": r}}
    for n, d, p, r in [
        ("hive_enroll", "Register on a spoke (invite, or GH_TOKEN) and save the token file; "
         "tier comes from the invite",
         {**_SPOKE, "github_username": {"type": "string"},
          "invite": {"type": "string"}, "tier": {"type": "string"},
          "overwrite": {"type": "boolean"}}, ["github_username"]),
        ("hive_whoami", "Contributor identity, tier, managed repos per spoke",
         dict(_SPOKE), []),
        ("hive_list_tasks", "Preview actionable issues on a spoke (claim is hub-assigned)",
         {**_SPOKE, "limit": {"type": "integer"}}, []),
        ("hive_claim", "Ask spoke for next task, accept it, start lease; returns prompt",
         dict(_SPOKE), []),
        ("hive_progress", "Heartbeat: extend the 30-min task lease",
         dict(_SPOKE), []),
        ("hive_complete", "Submit PR (Closes #N if complete, else Refs #N) or no-work verdict",
         {**_SPOKE, "pr_url": {"type": "string"},
          "summary": {"type": "string"},
          "verdict": {"type": "string", "enum": ["no_work_needed"]},
          "verdict_reason": {"type": "string"}}, []),
        ("hive_release", "Decline/release held task (failed=true applies cooldown)",
         {**_SPOKE, "reason": {"type": "string"},
          "failed": {"type": "boolean"}}, []),
        ("hive_status", "Connected spokes and held tasks", {}, []),
    ]]


def call_tool(name, a, manager=MANAGER):
    a = a or {}
    spoke = a.get("spoke")
    if name == "hive_enroll":
        return manager.enroll(spoke, a.get("github_username"), a.get("invite"),
                              a.get("tier"), a.get("overwrite", False))
    if name == "hive_whoami":
        return manager.whoami(a.get("spoke"))
    if name == "hive_list_tasks":
        return manager.list_tasks(spoke, a.get("limit", 20))
    if name == "hive_claim":
        return manager.claim(spoke)
    if name == "hive_progress":
        return manager.progress(spoke)
    if name == "hive_complete":
        return manager.complete(spoke, a.get("pr_url"), a.get("summary", ""),
                                a.get("verdict"), a.get("verdict_reason"))
    if name == "hive_release":
        return manager.release(spoke, a.get("reason", ""), a.get("failed", False))
    if name == "hive_status":
        return manager.status()
    raise ValueError(f"unknown tool {name}")


def invalid_request(msg):
    """The JSON-RPC reply to a message that is neither a well-formed request
    nor a well-formed notification, or None when it is one of those."""
    mid = msg.get("id") if isinstance(msg, dict) else None
    id_ok = mid is None or (isinstance(mid, (str, int, float))
                            and not isinstance(mid, bool))
    if (isinstance(msg, dict) and id_ok and msg.get("jsonrpc") == "2.0"
            and isinstance(msg.get("method"), str)
            and isinstance(msg.get("params", {}), (dict, list))):
        return None
    return {"jsonrpc": "2.0", "id": mid if id_ok else None,
            "error": {"code": -32600, "message": "invalid request"}}


def handle(msg, manager=MANAGER):
    bad = invalid_request(msg)
    if bad:
        return bad
    method, mid = msg["method"], msg.get("id")
    if "id" not in msg:
        return None  # a notification: JSON-RPC forbids any reply
    if method == "initialize":
        return {"jsonrpc": "2.0", "id": mid, "result": {
            "protocolVersion": "2025-03-26", "capabilities": {"tools": {}},
            "serverInfo": {"name": "hive-lite-contributor", "version": "0.1.0"}}}
    if method == "ping":
        return {"jsonrpc": "2.0", "id": mid, "result": {}}
    if method == "tools/list":
        return {"jsonrpc": "2.0", "id": mid, "result": {"tools": TOOLS}}
    if method == "tools/call":
        p = msg.get("params") or {}
        try:
            out = call_tool(p.get("name"), p.get("arguments"), manager)
            return {"jsonrpc": "2.0", "id": mid, "result": {
                "content": [{"type": "text", "text": json.dumps(out)}],
                "structuredContent": out}}
        except Exception as e:
            return {"jsonrpc": "2.0", "id": mid, "result": {"isError": True,
                    "content": [{"type": "text", "text": str(e)}]}}
    return {"jsonrpc": "2.0", "id": mid,
            "error": {"code": -32601, "message": "method not found"}}


def finite(literal):
    """The float for a JSON number. Refuses NaN and Infinity, which are not
    JSON, and numbers such as 1e999 that a float can only hold as Infinity."""
    n = float(literal)
    if not math.isfinite(n):
        raise ValueError(f"{literal} is not a finite number")
    return n


def handle_text(text):
    """handle() for one undecoded message; text that is not JSON, or nests too
    deeply to parse, gets the JSON-RPC parse error, so it cannot stop the
    server."""
    try:
        msg = json.loads(text, parse_float=finite, parse_constant=finite)
    except (ValueError, RecursionError):
        return {"jsonrpc": "2.0", "id": None,
                "error": {"code": -32700, "message": "parse error"}}
    return handle(msg)


MAX_BODY = 1 << 20


def http_token(env):
    """The bearer token --http requires. hive-lite's sandboxes reach the
    host's loopback (podman pasta --map-host-loopback), so a server without
    one would let a sandboxed agent claim and complete work as the operator."""
    token = env.get("HIVE_MCP_TOKEN", "")
    if not token:
        raise SystemExit("hive-mcp: --http needs HIVE_MCP_TOKEN (a long random secret); "
                         "loopback is reachable from hive-lite's sandboxes")
    return token


def authorized(header, token):
    """Constant-time check of an Authorization header against the token."""
    if not token:
        return False
    return hmac.compare_digest(header.encode(), f"Bearer {token}".encode())


class Handler(BaseHTTPRequestHandler):
    token = ""

    def do_POST(self):
        if not authorized(self.headers.get("Authorization", ""), self.token):
            self.send_response(401); self.end_headers()
            self.wfile.write(b'{"error":"unauthorized"}'); return
        try:
            n = int(self.headers.get("Content-Length", 0))
        except ValueError:
            n = -1
        if n < 0 or n > MAX_BODY:
            self.send_response(413); self.end_headers(); return
        body = self.rfile.read(n)
        resp = handle_text(body)
        data = json.dumps(resp).encode() if resp else b""
        self.send_response(200 if resp else 202)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers(); self.wfile.write(data)

    def log_message(self, *a):
        pass


if __name__ == "__main__":
    if "--http" in sys.argv:
        Handler.token = http_token(os.environ)
        HTTPServer((os.environ.get("BIND", "127.0.0.1"),
                    int(os.environ.get("PORT", "8793"))), Handler).serve_forever()
    for line in sys.stdin.buffer:  # bytes: bad UTF-8 is a parse error, not a crash
        if line.strip():
            resp = handle_text(line)
            if resp:
                print(json.dumps(resp), flush=True)
