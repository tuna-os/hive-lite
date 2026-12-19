#!/usr/bin/env python3
"""Direct hive-lite contributor client — no relay container.

Speaks contributor protocol 1.4 (hive-lite contribute_ws.go) directly
to each spoke in HIVE_SPOKES, using only the Python standard library:

  HIVE_SPOKES="name=wss://host/api/contribute/ws[,name2=wss://...]"

The first spoke is the default. Each spoke's registration is read from
HIVE_<NAME>_TOKEN_FILE (default ~/.config/hive-lite/<name>-registration.json).

Registration tokens are read from 0600 JSON files (never argv, never
logged): {"contributor_id": ..., "registration_token": ...}

Modes:
  auth-check            auth both spokes, print auth_ok summary, exit
  claim [--spoke X]     ready -> task_assign -> task_accepted ->
                        task_progress, print task, then task_declined
                        (proof / peek; decline carries no cooldown)
  run [--spoke X]       long-running JSON-lines session on stdin/stdout:
                        commands {"cmd":"ready"|"progress"|"complete"|
                        "failed"|"declined"|"status"|"quit", ...}
                        events are printed as JSON lines. Progress is
                        auto-sent every 5 min while a task is held
                        (lease dies after 30 min without progress).
"""
import argparse, base64, hashlib, json, os, socket, ssl, struct, sys, threading, time
from urllib.parse import urlparse

def parse_spokes(env):
    """Spokes from HIVE_SPOKES: name -> (websocket URL, registration file)."""
    out = {}
    for part in env.get("HIVE_SPOKES", "").split(","):
        part = part.strip()
        if not part:
            continue
        name, _, url = part.partition("=")
        name, url = name.strip(), url.strip()
        if not name or not url.startswith(("wss://", "ws://")):
            raise SystemExit(f"hive-mcp: bad HIVE_SPOKES entry {part!r}; want name=wss://host/api/contribute/ws")
        key = "HIVE_" + name.upper().replace("-", "_") + "_TOKEN_FILE"
        out[name] = (url, env.get(key, os.path.expanduser(f"~/.config/hive-lite/{name}-registration.json")))
    return out


SPOKES = parse_spokes(os.environ)
DEFAULT_SPOKE = next(iter(SPOKES), None)


def spoke_or_default(spoke):
    spoke = spoke or DEFAULT_SPOKE
    if not SPOKES:
        raise ValueError("no spokes: set HIVE_SPOKES=name=wss://host/api/contribute/ws,...")
    if spoke not in SPOKES:
        raise ValueError(f"unknown spoke {spoke!r}; use one of {sorted(SPOKES)}")
    return spoke


REDACT = {"registration_token", "github_token"}


def load_token(path):
    st = os.stat(path)
    if st.st_mode & 0o077:
        print(f"warning: {path} is not 0600", file=sys.stderr)
    with open(path) as f:
        return json.load(f)["registration_token"]


def redact(msg):
    return {k: ("<redacted>" if k in REDACT and v else v) for k, v in msg.items()}


class WS:
    """Minimal RFC6455 client: text frames, ping/pong, fragmentation."""

    def __init__(self, url, timeout=30):
        u = urlparse(url)
        self.host, self.port = u.hostname, u.port or (443 if u.scheme == "wss" else 80)
        raw = self._connect(timeout)
        if u.scheme == "wss":
            raw = ssl.create_default_context().wrap_socket(raw, server_hostname=self.host)
        self.sock = raw
        self.buf = b""
        key = base64.b64encode(os.urandom(16)).decode()
        path = u.path + (("?" + u.query) if u.query else "")
        req = (f"GET {path} HTTP/1.1\r\nHost: {self.host}\r\n"
               "Upgrade: websocket\r\nConnection: Upgrade\r\n"
               f"Sec-WebSocket-Key: {key}\r\nSec-WebSocket-Version: 13\r\n"
               "User-Agent: hive-direct/1.0 (muse; protocol 1.4)\r\n\r\n")
        self.sock.sendall(req.encode())
        resp = b""
        while b"\r\n\r\n" not in resp:
            chunk = self.sock.recv(4096)
            if not chunk:
                raise ConnectionError("closed during handshake")
            resp += chunk
        head, _, rest = resp.partition(b"\r\n\r\n")
        status = head.split(b"\r\n", 1)[0].decode(errors="replace")
        if " 101" not in status:
            raise ConnectionError(f"handshake failed: {status}")
        accept = base64.b64encode(hashlib.sha1(
            (key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11").encode()).digest()).decode()
        if accept.encode() not in head:
            raise ConnectionError("bad Sec-WebSocket-Accept")
        self.buf = rest
        self.seq = 0
        self.lock = threading.Lock()

    def _connect(self, timeout):
        """Direct, or via HTTP CONNECT when https_proxy is set (this VM)."""
        proxy = os.environ.get("https_proxy") or os.environ.get("HTTPS_PROXY")
        if not proxy:
            return socket.create_connection((self.host, self.port), timeout=timeout)
        p = urlparse(proxy)
        raw = socket.create_connection((p.hostname, p.port or 3128), timeout=timeout)
        auth = ""
        if p.username:
            cred = base64.b64encode(
                f"{p.username}:{p.password or ''}".encode()).decode()
            auth = f"Proxy-Authorization: Basic {cred}\r\n"
        raw.sendall((f"CONNECT {self.host}:{self.port} HTTP/1.1\r\n"
                     f"Host: {self.host}:{self.port}\r\n{auth}\r\n").encode())
        resp = b""
        while b"\r\n\r\n" not in resp:
            chunk = raw.recv(4096)
            if not chunk:
                raise ConnectionError("proxy closed during CONNECT")
            resp += chunk
        status = resp.split(b"\r\n", 1)[0].decode(errors="replace")
        if " 200" not in status:
            raise ConnectionError(f"proxy CONNECT failed: {status}")
        return raw

    def _read(self, n):
        while len(self.buf) < n:
            chunk = self.sock.recv(65536)
            if not chunk:
                raise ConnectionError("closed")
            self.buf += chunk
        out, self.buf = self.buf[:n], self.buf[n:]
        return out

    def send_frame(self, opcode, payload=b""):
        if isinstance(payload, str):
            payload = payload.encode()
        mask = os.urandom(4)
        ln = len(payload)
        hdr = bytes([0x80 | opcode])
        if ln < 126:
            hdr += bytes([0x80 | ln])
        elif ln < 65536:
            hdr += bytes([0x80 | 126]) + struct.pack(">H", ln)
        else:
            hdr += bytes([0x80 | 127]) + struct.pack(">Q", ln)
        masked = bytes(b ^ mask[i % 4] for i, b in enumerate(payload))
        with self.lock:
            self.sock.sendall(hdr + mask + masked)

    def send(self, msg):
        self.seq += 1
        msg.setdefault("seq", self.seq)
        self.send_frame(0x1, json.dumps(msg))

    def recv(self, timeout=None):
        self.sock.settimeout(timeout)
        payload, opcode = b"", None
        while True:
            b0, b1 = self._read(2)
            fin, op = b0 & 0x80, b0 & 0x0F
            ln = b1 & 0x7F
            if ln == 126:
                ln = struct.unpack(">H", self._read(2))[0]
            elif ln == 127:
                ln = struct.unpack(">Q", self._read(8))[0]
            mask = self._read(4) if b1 & 0x80 else None
            data = self._read(ln) if ln else b""
            if mask:
                data = bytes(c ^ mask[i % 4] for i, c in enumerate(data))
            if op == 0x9:      # ping -> pong
                self.send_frame(0xA, data); continue
            if op == 0xA:      # pong
                continue
            if op == 0x8:
                raise ConnectionError("server closed")
            if opcode is None:
                opcode = op
            payload += data
            if fin:
                return json.loads(payload.decode()) if payload else {}

    def close(self):
        try:
            self.send_frame(0x8)
        except Exception:
            pass
        self.sock.close()


class Session:
    def __init__(self, spoke, token_file=None, backend=None, model=None):
        spoke = spoke_or_default(spoke)
        url, default_file = SPOKES[spoke]
        self.spoke, self.url = spoke, url
        self.token = load_token(token_file or default_file)
        self.backend = backend or os.environ.get("HIVE_AGENT_BACKEND","muse"); self.model = model or os.environ.get("HIVE_AGENT_MODEL","")
        self.ws = None
        self.auth = None
        self.task = None
        self.task_token_file = None

    def connect(self):
        self.ws = WS(self.url)
        challenge = self.ws.recv(timeout=30)
        assert challenge.get("type") == "auth_challenge", challenge
        self.ws.send({"type": "auth_response",
                      "registration_token": self.token,
                      "cli_backend": self.backend, "model": self.model})
        msg = self.ws.recv(timeout=30)
        if msg.get("type") != "auth_ok":
            raise ConnectionError(f"auth failed: {redact(msg)}")
        self.auth = msg
        return msg

    def _await(self, types, timeout=60):
        """Read until a frame of a wanted type; answer pings, stash tokens."""
        deadline = time.time() + timeout
        while time.time() < deadline:
            msg = self.ws.recv(timeout=max(1, deadline - time.time()))
            t = msg.get("type")
            if t == "ping":
                self.ws.send({"type": "pong"}); continue
            if t == "token_refresh":
                self._save_task_token(msg); continue
            if t in types:
                return msg
            print(json.dumps({"event": "unsolicited", "spoke": self.spoke,
                              "msg": redact(msg)}), flush=True)
        raise TimeoutError(f"no {types} within {timeout}s")

    def _save_task_token(self, msg):
        path = os.path.expanduser(os.environ.get("HIVE_TASK_TOKEN_DIR","~/.config/hive-lite")) + f"/task-token-{self.spoke}.json"; os.makedirs(os.path.dirname(path), exist_ok=True)
        fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
        with os.fdopen(fd, "w") as f:
            json.dump({"github_token": msg.get("github_token"),
                       "expires_at": msg.get("token_expires_at")}, f)
        self.task_token_file = path

    def ready(self):
        self.ws.send({"type": "ready"})
        msg = self._await({"task_assign", "task_unavailable"})
        if msg["type"] == "task_assign":
            self.task = msg
        return msg

    def accept(self):
        assert self.task, "no task to accept"
        self.ws.send({"type": "task_accepted", "task_id": self.task["task_id"]})
        # credential arrives as token_refresh (handled in _await); give it a moment
        try:
            self._await({"__never__"}, timeout=3)
        except TimeoutError:
            pass

    def progress(self):
        assert self.task
        self.ws.send({"type": "task_progress", "task_id": self.task["task_id"]})

    def finish(self, kind, **kw):
        assert self.task
        msg = {"type": kind, "task_id": self.task["task_id"], **kw}
        self.ws.send(msg)
        # surface a refusal verdict if the hub sends one promptly
        verdict = None
        try:
            verdict = self._await({"task_revoke"}, timeout=5)
        except TimeoutError:
            pass
        self.task = None
        return verdict

    def close(self):
        if self.ws:
            self.ws.close()


def summary(msg):
    keys = ("type", "contributor_id", "trust_tier", "protocol_version",
            "hive_name", "connection_id", "reason", "task_id", "kind",
            "repo", "number", "title", "url", "labels")
    return {k: msg[k] for k in keys if k in msg}


def cmd_auth_check(args):
    ok = True
    for spoke in SPOKES:
        try:
            s = Session(spoke)
            print(json.dumps({"spoke": spoke, **summary(s.connect()),
                              "managed_repos": len(s.auth.get("managed_repos") or [])}))
            s.close()
        except Exception as e:
            ok = False
            print(json.dumps({"spoke": spoke, "error": str(e)}))
    return 0 if ok else 1


def cmd_claim(args):
    s = Session(args.spoke)
    print(json.dumps({"spoke": args.spoke, **summary(s.connect())}), flush=True)
    msg = s.ready()
    print(json.dumps({"spoke": args.spoke, **summary(msg),
                      "prompt": msg.get("prompt", "")[:2000]}), flush=True)
    if msg["type"] != "task_assign":
        s.close(); return 2
    s.accept()
    s.progress()
    print(json.dumps({"event": "accepted+progress", "task_id": msg["task_id"],
                      "task_token_file": s.task_token_file}), flush=True)
    if args.hold_seconds:
        time.sleep(args.hold_seconds)
        s.progress()
    if not args.keep:
        verdict = s.finish("task_declined", reason="direct-client proof claim; released")
        print(json.dumps({"event": "declined", "verdict": verdict}), flush=True)
    s.close()
    return 0


def cmd_run(args):
    s = Session(args.spoke)
    print(json.dumps({"event": "auth_ok", "spoke": args.spoke, **summary(s.connect())}), flush=True)
    stop = threading.Event()

    def heartbeat():
        while not stop.wait(300):
            if s.task:
                try:
                    s.progress()
                    print(json.dumps({"event": "auto_progress",
                                      "task_id": s.task["task_id"]}), flush=True)
                except Exception as e:
                    print(json.dumps({"event": "progress_error", "error": str(e)}), flush=True)
    threading.Thread(target=heartbeat, daemon=True).start()
    # reader thread: server frames (ping/token_refresh/revoke/fix assign)
    def reader():
        while not stop.is_set():
            try:
                msg = s.ws.recv(timeout=95)
            except Exception as e:
                if not stop.is_set():
                    print(json.dumps({"event": "connection_lost", "error": str(e)}), flush=True)
                return
            t = msg.get("type")
            if t == "ping":
                s.ws.send({"type": "pong"})
            elif t == "token_refresh":
                s._save_task_token(msg)
                print(json.dumps({"event": "token_refresh",
                                  "expires_at": msg.get("token_expires_at")}), flush=True)
            else:
                if t == "task_assign":
                    s.task = msg
                if t == "task_revoke":
                    s.task = None
                print(json.dumps({"event": t, "msg": redact(msg)}), flush=True)
    threading.Thread(target=reader, daemon=True).start()
    for line in sys.stdin:
        line = line.strip()
        if not line:
            continue
        cmd = json.loads(line)
        c = cmd.pop("cmd")
        try:
            if c == "ready":
                s.ws.send({"type": "ready"})  # assign/unavailable via reader
            elif c == "accept":
                s.ws.send({"type": "task_accepted", "task_id": s.task["task_id"]})
            elif c == "progress":
                s.progress()
            elif c == "complete":   # {pr_url, summary} or {verdict:"no_work_needed", verdict_reason}
                s.ws.send({"type": "task_complete", "task_id": s.task["task_id"], **cmd})
                s.task = None
            elif c in ("failed", "declined"):  # failed: {failure_reason}; declined: {reason}
                s.ws.send({"type": "task_" + c, "task_id": s.task["task_id"], **cmd})
                s.task = None
            elif c == "status":
                print(json.dumps({"event": "status", "spoke": args.spoke,
                                  "task": summary(s.task) if s.task else None}), flush=True)
            elif c == "quit":
                break
            else:
                print(json.dumps({"event": "error", "error": f"unknown cmd {c}"}), flush=True)
        except Exception as e:
            print(json.dumps({"event": "error", "cmd": c, "error": str(e)}), flush=True)
    stop.set(); s.close()
    return 0


if __name__ == "__main__":
    p = argparse.ArgumentParser(description=__doc__)
    sub = p.add_subparsers(dest="mode", required=True)
    sub.add_parser("auth-check")
    for name in ("claim", "run"):
        sp = sub.add_parser(name)
        sp.add_argument("--spoke", choices=list(SPOKES), default=DEFAULT_SPOKE)
        if name == "claim":
            sp.add_argument("--hold-seconds", type=int, default=0)
            sp.add_argument("--keep", action="store_true",
                            help="do not decline (lease expires in 30m w/o progress)")
    args = p.parse_args()
    sys.exit({"auth-check": cmd_auth_check, "claim": cmd_claim,
              "run": cmd_run}[args.mode](args))
