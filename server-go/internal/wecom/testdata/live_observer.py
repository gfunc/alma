#!/usr/bin/env python3
import base64
import hashlib
import json
import os
import socket
import sqlite3
import struct
import sys
import threading
import time
import uuid

GUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
ANSWER = "Hello from the Python observer. 你好！"
LIVE_MSG = "hello from the observer"
GROUP_CHAT = "wrLiveGroup"
GROUP_NR_TEXT = "quiet please"
GROUP_STREAM_TEXT = "group stream please"
GROUP_ANSWER = "Group answer from observer"
RECOVER_TEXT = "recover after drop"
RECOVER_ANSWER = "Recovered across bridge drop"
GROUP_NR_REQ = "cb-live-group-nr"
GROUP_STREAM_REQ = "cb-live-group-stream"
RECOVER_REQ = "cb-live-recover-dm"


class WS:
    def __init__(self, sock):
        self.sock = sock
        self.buf = b""
        self.lock = threading.Lock()
        self.open = True
        self.closed_by_peer = False
        self.http_path = ""

    def handshake(self):
        data = b""
        while b"\r\n\r\n" not in data:
            chunk = self.sock.recv(4096)
            if not chunk:
                raise ConnectionError("closed during the handshake")
            data += chunk
        head, _, rest = data.partition(b"\r\n\r\n")
        self.buf = rest
        lines = head.decode("latin-1").split("\r\n")
        parts = lines[0].split()
        self.http_path = parts[1] if len(parts) > 1 else ""
        headers = {}
        for line in lines[1:]:
            k, _, v = line.partition(":")
            headers[k.strip().lower()] = v.strip()
        key = headers.get("sec-websocket-key")
        if not key or "websocket" not in headers.get("upgrade", "").lower():
            return False
        accept = base64.b64encode(hashlib.sha1((key + GUID).encode()).digest()).decode()
        self.sock.sendall((
            "HTTP/1.1 101 Switching Protocols\r\n"
            "Upgrade: websocket\r\n"
            "Connection: Upgrade\r\n"
            "Sec-WebSocket-Accept: %s\r\n\r\n" % accept).encode())
        return True

    def _need(self, n):
        while len(self.buf) < n:
            chunk = self.sock.recv(1 << 16)
            if not chunk:
                raise ConnectionError("closed")
            self.buf += chunk

    def read_frame(self):
        self._need(2)
        b1, b2 = self.buf[0], self.buf[1]
        fin, opcode = b1 >> 7, b1 & 0x0F
        masked, length = b2 >> 7, b2 & 0x7F
        off = 2
        if length == 126:
            self._need(4)
            length = struct.unpack(">H", self.buf[2:4])[0]
            off = 4
        elif length == 127:
            self._need(10)
            length = struct.unpack(">Q", self.buf[2:10])[0]
            off = 10
        mask = b""
        if masked:
            self._need(off + 4)
            mask = self.buf[off:off + 4]
            off += 4
        self._need(off + length)
        payload = self.buf[off:off + length]
        self.buf = self.buf[off + length:]
        if masked and length:
            key = (mask * (length // 4 + 1))[:length]
            payload = (int.from_bytes(payload, "big") ^ int.from_bytes(key, "big")).to_bytes(length, "big")
        return fin, opcode, payload

    def read_message(self):
        opcode_of, parts = None, []
        while True:
            try:
                fin, opcode, payload = self.read_frame()
            except (ConnectionError, OSError):
                return None
            if opcode == 8:
                self.closed_by_peer = True
                self.send_frame(8, payload[:125])
                return None
            if opcode == 9:
                self.send_frame(10, payload)
                continue
            if opcode == 10:
                continue
            if opcode in (1, 2):
                opcode_of = opcode
            parts.append(payload)
            if fin:
                return ("text" if opcode_of == 1 else "binary", b"".join(parts))

    def send_frame(self, opcode, payload):
        n = len(payload)
        if n < 126:
            head = bytes([0x80 | opcode, n])
        elif n < 65536:
            head = bytes([0x80 | opcode, 126]) + struct.pack(">H", n)
        else:
            head = bytes([0x80 | opcode, 127]) + struct.pack(">Q", n)
        with self.lock:
            if not self.open:
                return
            try:
                self.sock.sendall(head + payload)
            except OSError:
                self.open = False

    def send_json(self, obj):
        self.send_frame(1, json.dumps(obj, ensure_ascii=False).encode("utf-8"))

    def send_http_json(self, obj, status=200):
        body = json.dumps(obj, ensure_ascii=False).encode("utf-8")
        reason = "OK" if status == 200 else "Not Found"
        head = ("HTTP/1.1 %d %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n"
                % (status, reason, len(body))).encode("latin-1")
        with self.lock:
            try:
                self.sock.sendall(head + body)
            except OSError:
                self.open = False
        try:
            self.sock.close()
        except OSError:
            pass


class Server(threading.Thread):
    def __init__(self, name, on_connection, on_http=None):
        super().__init__(daemon=True)
        self.name = name
        self.on_connection = on_connection
        self.on_http = on_http
        self.sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        self.sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        self.sock.bind(("127.0.0.1", 0))
        self.sock.listen(8)
        self.url = "ws://127.0.0.1:%d" % self.sock.getsockname()[1]
        self.http_url = "http://127.0.0.1:%d" % self.sock.getsockname()[1]
        self.connections = 0
        self.ws_connections = 0

    def run(self):
        while True:
            try:
                client, _ = self.sock.accept()
            except OSError:
                return
            self.connections += 1
            ws = WS(client)
            try:
                is_ws = ws.handshake()
            except (ConnectionError, OSError):
                try:
                    client.close()
                except OSError:
                    pass
                continue
            if not is_ws:
                if self.on_http is not None:
                    try:
                        self.on_http(ws, ws.http_path)
                    except Exception:
                        ws.send_http_json({"error": "http handler failed"}, 500)
                else:
                    try:
                        client.close()
                    except OSError:
                        pass
                continue
            self.ws_connections += 1
            threading.Thread(target=self.on_connection, args=(ws,), daemon=True).start()


class Record:
    def __init__(self, path):
        self.lock = threading.Lock()
        self.frames = []
        self.path = path

    def add(self, side, frame):
        line = json.dumps({"side": side, "at": time.time(), "frame": frame}, ensure_ascii=False)
        with self.lock:
            self.frames.append({"side": side, "at": time.time(), "frame": frame})
            with open(self.path, "a", encoding="utf-8") as f:
                f.write(line + "\n")

    def of(self, side, cmd=None):
        with self.lock:
            return [e["frame"] for e in self.frames if e["side"] == side and (cmd is None or e["frame"].get("cmd", "") == cmd)]


def squash(s):
    return s.replace("\n", "").replace(" ", "")


def write_atomic(path, obj):
    tmp = path + ".tmp-" + uuid.uuid4().hex[:6]
    with open(tmp, "w", encoding="utf-8") as f:
        json.dump(obj, f, ensure_ascii=False)
    os.replace(tmp, path)


def read_json(path):
    try:
        with open(path, encoding="utf-8") as f:
            return json.load(f)
    except (OSError, ValueError):
        return None


def wait_cond(cond, timeout_s, tick=0.02):
    deadline = time.monotonic() + timeout_s
    while True:
        if cond():
            return True
        if time.monotonic() >= deadline:
            return False
        time.sleep(tick)


def wait_step(d, n, timeout_s):
    return wait_cond(lambda: (read_json(os.path.join(d, "step.json")) or {}).get("step", 0) >= n, timeout_s)


def gateway_non_ping_count(record):
    return sum(1 for f in record.of("gateway") if f.get("cmd") != "ping")


def expect_no_new_non_ping_frames(record, count_at, window_s):
    deadline = time.monotonic() + window_s
    while time.monotonic() < deadline:
        now = gateway_non_ping_count(record)
        if now != count_at:
            return False, now - count_at
        time.sleep(0.02)
    return gateway_non_ping_count(record) == count_at, gateway_non_ping_count(record) - count_at


def group_stream_delivered(record):
    replies = [f for f in record.of("gateway", "aibot_respond_msg") if f["headers"]["req_id"] == GROUP_STREAM_REQ]
    streams = [(f.get("body") or {}).get("stream") or {} for f in replies]
    finishes = [i for i, s in enumerate(streams) if s.get("finish") is True]
    return (len(streams) >= 2 and len({s.get("id") for s in streams}) == 1 and len(finishes) == 1
            and finishes[0] == len(streams) - 1 and streams[-1].get("content") == GROUP_ANSWER)

def recovery_delivery_count(record):
    n = 0
    for f in record.of("gateway", "aibot_respond_msg"):
        s = (f.get("body") or {}).get("stream") or {}
        if s.get("finish") is True and s.get("content") == RECOVER_ANSWER:
            n += 1
    for f in record.of("gateway", "aibot_send_msg"):
        md = (f.get("body") or {}).get("markdown") or {}
        if md.get("content") == RECOVER_ANSWER:
            n += 1
    return n


def main():
    d, bot_id, secret = sys.argv[1], sys.argv[2], sys.argv[3]
    for name in ("verdict.json", "observer.log", "endpoints.json", "step.json", "nr-emitted.json",
                 "group-stream-done.json", "recovery-done.json", "recovery-db-ready.json"):
        try:
            os.remove(os.path.join(d, name))
        except FileNotFoundError:
            pass
    record = Record(os.path.join(d, "observer.log"))
    state = {"gateway": None, "uploads": {}, "media": {}, "closed": threading.Event(),
             "lock": threading.Lock(), "seq": 0, "errors": [], "group_nr_window_ok": False,
             "group_nr_window_delta": -1, "recovery_cb_req": RECOVER_REQ}
    db_path = os.path.join(d, "alma.db")

    def next_seq():
        with state["lock"]:
            state["seq"] += 1
            return state["seq"]

    def note_error(msg):
        with state["lock"]:
            state["errors"].append(msg)

    def db_exec(sql, args):
        db = sqlite3.connect(db_path, timeout=10)
        try:
            db.execute(sql, args)
            db.commit()
        finally:
            db.close()

    def insert_assistant(row_id, thread_id, text):
        seq = next_seq()
        message = json.dumps({"id": row_id, "role": "assistant",
                              "parts": [{"type": "text", "text": text}]}, ensure_ascii=False)
        stamp = time.strftime("%Y-%m-%dT%H:%M:%S", time.gmtime()) + (".%09dZ" % seq)
        db_exec("INSERT INTO chat_messages (id, thread_id, message, timestamp, created_at, updated_at) "
                "VALUES (?, ?, ?, ?, ?, ?)", (row_id, thread_id, message, stamp, stamp, stamp))

    def mark_idle(thread_id):
        db_exec("UPDATE chat_threads SET is_generating = 0 WHERE id = ?", (thread_id,))

    def send_delta(ws, thread, row_id, text):
        ws.send_json({"type": "message_delta", "data": {"threadId": thread, "messageId": row_id,
                     "deltas": [{"type": "text_append", "partType": "text", "text": text}]}})

    def handle_threads_http(ws, path):
        clean = path.split("?", 1)[0]
        prefix, suffix = "/api/threads/", "/run-status"
        if clean.startswith(prefix) and clean.endswith(suffix):
            tid = clean[len(prefix):-len(suffix)]
            db = sqlite3.connect(db_path, timeout=10)
            try:
                row = db.execute("SELECT is_generating FROM chat_threads WHERE id = ?", (tid,)).fetchone()
            finally:
                db.close()
            gen = bool(row[0]) if row else False
            ws.send_http_json({"id": tid, "busy": gen, "state": "running" if gen else "idle",
                              "activity": {"generating": gen}})
            return
        ws.send_http_json({"error": "not found"}, 404)

    def gateway(ws):
        try:
            with state["lock"]:
                state["gateway"] = ws
            while True:
                m = ws.read_message()
                if m is None:
                    state["closed"].set()
                    return
                f = json.loads(m[1].decode("utf-8"))
                record.add("gateway", f)
                cmd, req = f.get("cmd", ""), f.get("headers", {}).get("req_id", "")
                body = f.get("body") or {}
                if cmd == "aibot_subscribe":
                    ws.send_json({"headers": {"req_id": req}, "errcode": 0, "errmsg": "ok"})
                    if not state.get("pushed_initial"):
                        state["pushed_initial"] = True
                        state["callback_req"] = "callback-" + uuid.uuid4().hex[:8]
                        ws.send_json({"cmd": "aibot_msg_callback", "headers": {"req_id": state["callback_req"]},
                                      "body": {"msgid": "live-1", "aibotid": bot_id, "chattype": "single",
                                               "from": {"userid": "A205820"}, "create_time": int(time.time()),
                                               "msgtype": "text", "text": {"content": LIVE_MSG}}})
                elif cmd == "ping":
                    ws.send_json({"headers": {"req_id": req}, "errcode": 0, "errmsg": "ok"})
                elif cmd == "aibot_upload_media_init":
                    up = "upload-" + uuid.uuid4().hex[:8]
                    state["uploads"][req] = up
                    ws.send_json({"headers": {"req_id": req}, "errcode": 0, "errmsg": "ok", "body": {"upload_id": up}})
                elif cmd == "aibot_upload_media_finish":
                    up = body.get("upload_id", "")
                    media = "media-" + up
                    state["media"][up] = media
                    ws.send_json({"headers": {"req_id": req}, "errcode": 0, "errmsg": "ok",
                                  "body": {"media_id": media, "type": "file", "created_at": "2026-12-27T00:00:00Z"}})
                elif cmd in ("aibot_respond_msg", "aibot_send_msg", "aibot_upload_media_chunk"):
                    ws.send_json({"headers": {"req_id": req}, "errcode": 0, "errmsg": "ok"})
        except Exception as e:
            note_error("gateway handler: %r" % e)
            state["closed"].set()

    def threads(ws):
        try:
            while True:
                m = ws.read_message()
                if m is None:
                    return
                f = json.loads(m[1].decode("utf-8"))
                record.add("threads", f)
                if f.get("type") != "generate_response":
                    continue
                data = f.get("data") or {}
                thread = data.get("threadId") or ""
                parts = ((data.get("userMessage") or {}).get("parts")) or []
                utext = " ".join(p.get("text", "") for p in parts if isinstance(p, dict))
                um_meta = data.get("userMessageMetadata") or {}
                opt = um_meta.get("optimisticId") or ""
                if opt:
                    db = sqlite3.connect(db_path, timeout=10)
                    try:
                        prev = db.execute("SELECT id, message, metadata FROM chat_messages WHERE thread_id = ? "
                                          "AND json_extract(metadata, '$.optimisticId') = ? LIMIT 1", (thread, opt)).fetchone()
                    finally:
                        db.close()
                    if prev:
                        prev_msg = json.loads(prev[1])
                        prev_meta = json.loads(prev[2]) if prev[2] else {}
                        ws.send_json({"type": "message_added", "data": {
                            "id": prev[0], "threadId": thread, "message": prev_msg, "metadata": prev_meta}})
                        continue
                    user_row_id = "live-user-" + uuid.uuid4().hex[:10]
                    user_msg = {"id": user_row_id, "role": "user", "parts": data.get("userMessage", {}).get("parts") or []}
                    meta = dict(um_meta)
                    meta["optimisticId"] = opt
                    seq = next_seq()
                    msg_b = json.dumps(user_msg, ensure_ascii=False)
                    meta_b = json.dumps(meta, ensure_ascii=False)
                    stamp = time.strftime("%Y-%m-%dT%H:%M:%S", time.gmtime()) + (".%09dZ" % seq)
                    db_exec("INSERT INTO chat_messages (id, thread_id, message, timestamp, metadata, created_at, updated_at) "
                            "VALUES (?, ?, ?, ?, ?, ?, ?)", (user_row_id, thread, msg_b, stamp, meta_b, stamp, stamp))
                    ws.send_json({"type": "message_added", "data": {
                        "id": user_row_id, "threadId": thread, "message": user_msg, "metadata": meta}})

                db_exec("UPDATE chat_threads SET is_generating = 1 WHERE id = ?", (thread,))

                if LIVE_MSG in utext:
                    row_id = "live-a1"
                    insert_assistant(row_id, thread, ANSWER)
                    for piece in ("Hello ", "from ", "the Python ", "observer. 你好！"):
                        time.sleep(0.2)
                        send_delta(ws, thread, row_id, piece)
                    mark_idle(thread)
                    ws.send_json({"type": "generation_completed", "data": {
                        "threadId": thread, "assistantMessageId": row_id, "source": "wecom"}})
                elif GROUP_NR_TEXT in utext:
                    row_id = "live-group-nr-a"
                    insert_assistant(row_id, thread, "NO_REPLY")
                    mark_idle(thread)
                    ws.send_json({"type": "generation_completed", "data": {
                        "threadId": thread, "assistantMessageId": row_id, "source": "wecom"}})
                    write_atomic(os.path.join(d, "nr-emitted.json"),
                                 {"threadId": thread, "assistantMessageId": row_id})
                elif GROUP_STREAM_TEXT in utext:
                    row_id = "live-group-stream-a"
                    insert_assistant(row_id, thread, GROUP_ANSWER)
                    for piece in ("Group ", "answer from ", "observer"):
                        time.sleep(0.15)
                        send_delta(ws, thread, row_id, piece)
                    mark_idle(thread)
                    ws.send_json({"type": "generation_completed", "data": {
                        "threadId": thread, "assistantMessageId": row_id, "source": "wecom"}})
                elif RECOVER_TEXT in utext:
                    row_id = "live-recover-a"
                    try:
                        ws.send_frame(8, b"bridge drop for recovery test")
                    except OSError:
                        pass
                    try:
                        ws.sock.close()
                    except OSError:
                        pass
                    insert_assistant(row_id, thread, RECOVER_ANSWER)
                    mark_idle(thread)
                    write_atomic(os.path.join(d, "recovery-db-ready.json"),
                                 {"threadId": thread, "assistantMessageId": row_id})
                    return
        except Exception as e:
            note_error("threads handler: %r" % e)

    def push_group_cb(gw, msgid, req_id, text):
        gw.send_json({"cmd": "aibot_msg_callback", "headers": {"req_id": req_id},
                      "body": {"msgid": msgid, "aibotid": bot_id, "chatid": GROUP_CHAT, "chattype": "group",
                               "from": {"userid": "A205820"}, "create_time": int(time.time()),
                               "msgtype": "text", "text": {"content": text}}})

    def push_dm_cb(gw, msgid, req_id, text):
        gw.send_json({"cmd": "aibot_msg_callback", "headers": {"req_id": req_id},
                      "body": {"msgid": msgid, "aibotid": bot_id, "chattype": "single",
                               "from": {"userid": "A205820"}, "create_time": int(time.time()),
                               "msgtype": "text", "text": {"content": text}}})

    def orchestrator():
        try:
            if not wait_cond(lambda: state.get("gateway") is not None, 20):
                note_error("no gateway connection for scenario")
                return
            gw = state["gateway"]
            if not wait_step(d, 1, 45):
                note_error("timeout waiting for step 1")
                return
            push_group_cb(gw, "live-grp-nr-1", GROUP_NR_REQ, GROUP_NR_TEXT)
            if not wait_cond(lambda: os.path.exists(os.path.join(d, "nr-emitted.json")), 15):
                note_error("NO_REPLY turn not emitted by threads stub")
                return
            if not wait_step(d, 2, 30):
                note_error("timeout waiting for step 2")
                return
            base_count = gateway_non_ping_count(record)
            ok, delta = expect_no_new_non_ping_frames(record, base_count, 0.3)
            state["group_nr_window_ok"] = ok
            state["group_nr_window_delta"] = delta

            push_group_cb(gw, "live-grp-stream-1", GROUP_STREAM_REQ, GROUP_STREAM_TEXT)
            gs_ok = wait_cond(lambda: group_stream_delivered(record), 10)
            write_atomic(os.path.join(d, "group-stream-done.json"), {"ok": gs_ok, "windowDelta": delta})

            if not wait_step(d, 3, 30):
                note_error("timeout waiting for step 3")
                return
            push_dm_cb(gw, "live-rec-dm-1", RECOVER_REQ, RECOVER_TEXT)
            rec_ok = wait_cond(lambda: recovery_delivery_count(record) >= 1, 20)
            rec_n = recovery_delivery_count(record)
            write_atomic(os.path.join(d, "recovery-done.json"), {"ok": rec_ok and rec_n == 1, "count": rec_n})
        except Exception as e:
            note_error("orchestrator: %r" % e)

    threads_srv = Server("threads", threads, on_http=handle_threads_http)
    gateway_srv = Server("gateway", gateway)
    gateway_srv.start()
    threads_srv.start()
    with open(os.path.join(d, "endpoints.json"), "w") as f:
        json.dump({"gateway": gateway_srv.url, "threads": threads_srv.url}, f)

    threading.Thread(target=orchestrator, daemon=True).start()
    state["closed"].wait(90)
    verdict = verify(d, record, gateway_srv, threads_srv, bot_id, secret, state)
    write_atomic(os.path.join(d, "verdict.json"), verdict)
    for c in verdict["checks"]:
        print("%s  %s: %s" % ("PASS" if c["ok"] else "FAIL", c["name"], c["detail"]))
    print("verdict: %s — %s" % ("ok" if verdict["ok"] else "NOT OK", verdict["summary"]))
    sys.exit(0 if verdict["ok"] else 1)


def verify(d, record, gateway_srv, threads_srv, bot_id, secret, state):
    checks = []

    def check(name, ok, detail):
        checks.append({"name": name, "ok": bool(ok), "detail": detail})

    check("no observer stub errors", not state["errors"], repr(state["errors"]))

    subs = record.of("gateway", "aibot_subscribe")
    check("subscription", len(subs) == 1 and subs[0].get("body", {}).get("bot_id") == bot_id
          and subs[0].get("body", {}).get("secret") == secret and str(subs[0]["headers"]["req_id"]).startswith("aibot_subscribe_"),
          "%d aibot_subscribe frames; body keys %s" % (len(subs), sorted((subs[0].get("body") or {}).keys()) if subs else []))
    check("one gateway connection", gateway_srv.connections == 1, "%d connections on the gateway" % gateway_srv.connections)

    pings = record.of("gateway", "ping")
    check("heartbeats", len(pings) >= 3 and all(str(p["headers"]["req_id"]).startswith("ping_") and "body" not in p for p in pings),
          "%d ping frames" % len(pings))

    turns = [f for f in record.of("threads") if f.get("type") == "generate_response"]
    dm_turns = []
    for f in turns:
        parts = ((f.get("data") or {}).get("userMessage") or {}).get("parts") or []
        if parts and parts[0].get("text") == LIVE_MSG:
            dm_turns.append(f)
    data = dm_turns[0].get("data", {}) if dm_turns else {}
    parts = (data.get("userMessage") or {}).get("parts") or [{}]
    check("turn started on /ws/threads", len(dm_turns) == 1 and data.get("source") == "wecom" and data.get("model") == "live-model"
          and parts[0].get("text") == LIVE_MSG and "wecom:A205820" in str(data.get("ephemeralContext")),
          "%d DM generate_response of %d total; source %s model %s first part %r" % (
              len(dm_turns), len(turns), data.get("source"), data.get("model"), parts[0].get("text")))

    req = state.get("callback_req")
    check("message pushed to the bot", bool(req), "callback req_id %s" % req)
    replies = [f for f in record.of("gateway", "aibot_respond_msg") if f["headers"]["req_id"] == req]
    streams = [(f.get("body") or {}).get("stream") or {} for f in replies]
    ids = sorted({s.get("id") for s in streams})
    finishes = [i for i, s in enumerate(streams) if s.get("finish") is True]
    check("stream id consistent", len(replies) >= 3 and len(ids) == 1 and str(ids[0]).startswith("stream_"),
          "%d aibot_respond_msg frames on the callback's req_id, stream ids %s" % (len(replies), ids))
    check("stream ends with finish:true", len(finishes) == 1 and finishes[0] == len(streams) - 1
          and streams and streams[0].get("finish") is False and streams[-1].get("content") == ANSWER,
          "finish:true at frame %s of %d" % (finishes, len(streams)))

    nr_req_replies = [f for f in record.of("gateway", "aibot_respond_msg") if f["headers"]["req_id"] == GROUP_NR_REQ]
    any_no_reply_text = [f for f in record.of("gateway")
                         if f.get("cmd") in ("aibot_respond_msg", "aibot_send_msg")
                         and "NO_REPLY" in json.dumps(f.get("body") or {}, ensure_ascii=False)]
    nr_detail = ("req replies %d, NO_REPLY frames %d, 0.3s post-completion non-ping window delta %s (window_ok %s)" % (
        len(nr_req_replies), len(any_no_reply_text), state["group_nr_window_delta"], state["group_nr_window_ok"]))
    check("group NO_REPLY is zero gateway frames", state["group_nr_window_ok"] and len(nr_req_replies) == 0 and not any_no_reply_text,
          nr_detail)

    check("group normal answer streams and finishes whole", group_stream_delivered(record) and os.path.exists(os.path.join(d, "group-stream-done.json")),
          "group stream replies on %s verified finish:true with %r" % (GROUP_STREAM_REQ, GROUP_ANSWER))

    rec_n = recovery_delivery_count(record)
    check("delayed /ws/threads drop recovery delivered once",
          os.path.exists(os.path.join(d, "recovery-done.json")) and rec_n == 1 and threads_srv.ws_connections >= 2,
          "%d deliveries of recovered answer; /ws/threads connections %d (gateway connections %d)" % (
              rec_n, threads_srv.ws_connections, gateway_srv.connections))

    expected = json.load(open(os.path.join(d, "expected.json"), encoding="utf-8"))
    payload = open(os.path.join(d, "payload.bin"), "rb").read()
    sends = record.of("gateway", "aibot_send_msg")
    frames_all = record.of("gateway")
    init_at = next((i for i, f in enumerate(frames_all) if f.get("cmd") == "aibot_upload_media_init"), len(frames_all))
    before_upload = [f for i, f in enumerate(frames_all) if f.get("cmd") == "aibot_send_msg" and i < init_at]
    report = [f for f in before_upload
              if ((f.get("body") or {}).get("markdown") or {}).get("content") not in (expected["caption"], RECOVER_ANSWER)]
    chunks = [((f.get("body") or {}).get("markdown") or {}).get("content") for f in report]
    joined = "".join(chunks)
    check("proactive text reaches the chat whole", len(chunks) >= 2 and squash(joined) == squash(expected["text"])
          and all((f.get("body") or {}).get("chatid") == expected["chat"] and (f.get("body") or {}).get("msgtype") == "markdown" for f in report),
          "%d markdown messages for report (%d before upload excluding caption); cut points trim line breaks only" % (
              len(chunks), len(report)))

    inits = record.of("gateway", "aibot_upload_media_init")
    init = (inits[0].get("body") or {}) if inits else {}
    init_req = (inits[0].get("headers") or {}).get("req_id", "") if inits else ""
    check("upload init", len(inits) == 1 and init.get("total_size") == len(payload) and init.get("total_chunks") == 3
          and init.get("md5") == hashlib.md5(payload).hexdigest() and init.get("filename") == "payload.bin",
          "type %s filename %s total_size %s total_chunks %s" % (init.get("type"), init.get("filename"), init.get("total_size"), init.get("total_chunks")))

    expected_up = state["uploads"].get(init_req, "")
    ups = record.of("gateway", "aibot_upload_media_chunk")
    arrival = []
    for f in ups:
        b = f.get("body") or {}
        try:
            raw_part = base64.b64decode(b.get("base64_data", ""))
        except Exception:
            raw_part = b""
        arrival.append((b.get("chunk_index"), raw_part, b.get("upload_id")))
    idxs = [c[0] for c in arrival]
    n_expected = init.get("total_chunks")
    count_order_ok = (isinstance(n_expected, int) and n_expected == 3
                      and len(arrival) == n_expected
                      and len(set(idxs)) == len(idxs)
                      and idxs == list(range(n_expected)))
    check("upload chunk count, no duplicates, sequential 0..N-1 in arrival order", count_order_ok,
          "expected count %s, got %d chunks, arrival indices %s" % (n_expected, len(arrival), idxs))

    finishes_u = record.of("gateway", "aibot_upload_media_finish")
    up_id = ((finishes_u[0].get("body") or {}).get("upload_id") if finishes_u else None) or ""
    all_chunk_up_ok = all(c[2] == expected_up and expected_up != "" for c in arrival) and up_id == expected_up and len(finishes_u) == 1
    joined_ordered = b"".join(c[1] for c in arrival)
    sha = hashlib.sha256(joined_ordered).hexdigest()
    sizes_ok = all(len(c[1]) <= 524288 for c in arrival)
    check("upload chunk upload_id matches init and ordered sha256 matches file",
          all_chunk_up_ok and sizes_ok and sha == hashlib.sha256(payload).hexdigest(),
          "expected upload_id %s, finish upload_id %s, chunk upload_ids ok %s, sha256 %s" % (
              expected_up, up_id, all_chunk_up_ok, sha))

    media_frames = [f for f in sends if (f.get("body") or {}).get("msgtype") == "file"]
    check("media message carries the media_id", len(media_frames) == 1 and (media_frames[0]["body"].get("file") or {}).get("media_id") == state["media"].get(up_id)
          and media_frames[0]["body"].get("chatid") == expected["chat"],
          "%d file messages; media_id %s for upload %s" % (len(media_frames), (media_frames[0]["body"].get("file") or {}).get("media_id") if media_frames else None, up_id))
    captions = [f for f in sends if ((f.get("body") or {}).get("markdown") or {}).get("content") == expected["caption"]]
    check("caption precedes the file", len(captions) == 1 and frames_all.index(captions[0]) < init_at,
          "%d caption messages" % len(captions))
    gw = state["gateway"]
    check("clean close", bool(gw and gw.closed_by_peer), "a WebSocket close frame from the bot: %s" % bool(gw and gw.closed_by_peer))

    failed = [c["name"] for c in checks if not c["ok"]]
    frames_n = len(record.of("gateway")) + len(record.of("threads"))
    return {"ok": not failed, "checks": checks, "frames": frames_n,
            "summary": "%d frames observed (%d gateway, %d threads); %d checks, %d failed%s" % (
                frames_n, len(record.of("gateway")), len(record.of("threads")), len(checks), len(failed), (" — " + ", ".join(failed)) if failed else "")}


if __name__ == "__main__":
    main()
