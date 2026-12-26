#!/usr/bin/env python3
"""Independent observer for the wecom package's live run (stdlib only).

It is the other end of the wire: a WeCom long-connection gateway (the
subscription, heartbeats, pushed messages, the answers to replies, sends
and uploads) and a /ws/threads stub, both on real loopback TCP sockets.
It never trusts the Go side's account of anything: it records every frame
it takes, checks them against the protocol and the files the Go test left
in the directory, and writes its own verdict.

usage: live_observer.py <dir> <bot_id> <secret>

  <dir>/endpoints.json  written  {"gateway": ws://…, "threads": ws://…}
  <dir>/alma.db         read     the Alma database the Go test made
  <dir>/expected.json   read     {"chat", "text", "caption"}
  <dir>/payload.bin     read     the file the Go test uploads
  <dir>/observer.log    written  every frame taken, JSON lines
  <dir>/verdict.json    written  {"ok": bool, "checks": [...], "summary": …}
"""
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


class WS:
    """One WebSocket connection, server side (RFC 6455)."""

    def __init__(self, sock):
        self.sock = sock
        self.buf = b""
        self.lock = threading.Lock()
        self.open = True
        self.closed_by_peer = False

    def handshake(self):
        data = b""
        while b"\r\n\r\n" not in data:
            chunk = self.sock.recv(4096)
            if not chunk:
                raise ConnectionError("closed during the handshake")
            data += chunk
        head, _, rest = data.partition(b"\r\n\r\n")
        self.buf = rest
        headers = {}
        for line in head.decode("latin-1").split("\r\n")[1:]:
            k, _, v = line.partition(":")
            headers[k.strip().lower()] = v.strip()
        key = headers.get("sec-websocket-key")
        if not key or "websocket" not in headers.get("upgrade", "").lower():
            raise ConnectionError("not a WebSocket handshake")
        accept = base64.b64encode(hashlib.sha1((key + GUID).encode()).digest()).decode()
        self.sock.sendall((
            "HTTP/1.1 101 Switching Protocols\r\n"
            "Upgrade: websocket\r\n"
            "Connection: Upgrade\r\n"
            "Sec-WebSocket-Accept: %s\r\n\r\n" % accept).encode())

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
        """("text", bytes) per message; None once the peer closed."""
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


class Server(threading.Thread):
    def __init__(self, name, on_connection):
        super().__init__(daemon=True)
        self.name = name
        self.on_connection = on_connection
        self.sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        self.sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        self.sock.bind(("127.0.0.1", 0))
        self.sock.listen(8)
        self.url = "ws://127.0.0.1:%d" % self.sock.getsockname()[1]
        self.connections = 0

    def run(self):
        while True:
            try:
                client, _ = self.sock.accept()
            except OSError:
                return
            self.connections += 1
            ws = WS(client)
            try:
                ws.handshake()
            except (ConnectionError, OSError):
                client.close()
                continue
            threading.Thread(target=self.on_connection, args=(ws,), daemon=True).start()


class Record:
    """Every frame taken, on either server, in order."""

    def __init__(self, path):
        self.lock = threading.Lock()
        self.frames = []
        self.path = path

    def add(self, side, frame):
        with self.lock:
            self.frames.append({"side": side, "at": time.time(), "frame": frame})
            with open(self.path, "a", encoding="utf-8") as f:
                f.write(json.dumps({"side": side, "at": time.time(), "frame": frame}, ensure_ascii=False) + "\n")

    def of(self, side, cmd=None):
        with self.lock:
            return [e["frame"] for e in self.frames if e["side"] == side and (cmd is None or e["frame"].get("cmd", "") == cmd)]


def main():
    d, bot_id, secret = sys.argv[1], sys.argv[2], sys.argv[3]
    for name in ("verdict.json", "observer.log", "endpoints.json"):
        try:
            os.remove(os.path.join(d, name))
        except FileNotFoundError:
            pass
    record = Record(os.path.join(d, "observer.log"))
    state = {"gateway": None, "uploads": {}, "media": {}, "closed": threading.Event(), "turn": None}
    db_path = os.path.join(d, "alma.db")

    def gateway(ws):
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
                threading.Thread(target=push_message, args=(ws,), daemon=True).start()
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

    def push_message(ws):
        time.sleep(0.3)
        state["callback_req"] = "callback-" + uuid.uuid4().hex[:8]
        ws.send_json({"cmd": "aibot_msg_callback", "headers": {"req_id": state["callback_req"]},
                      "body": {"msgid": "live-1", "aibotid": bot_id, "chattype": "single",
                               "from": {"userid": "A205820"}, "create_time": int(time.time()),
                               "msgtype": "text", "text": {"content": LIVE_MSG}}})

    def threads(ws):
        while True:
            m = ws.read_message()
            if m is None:
                return
            f = json.loads(m[1].decode("utf-8"))
            record.add("threads", f)
            if f.get("type") == "generate_response":
                data = f.get("data", {})
                thread = data.get("threadId", "")
                state["turn"] = data
                db = sqlite3.connect(db_path, timeout=10)
                now = time.strftime("%Y-%m-%dT%H:%M:%S", time.gmtime()) + ".000Z"
                message = json.dumps({"id": "live-a1", "role": "assistant",
                                      "parts": [{"type": "text", "text": ANSWER}]}, ensure_ascii=False)
                db.execute("INSERT INTO chat_messages (id, thread_id, message, timestamp, created_at, updated_at) "
                           "VALUES (?, ?, ?, ?, ?, ?)", ("live-a1", thread, message, now, now, now))
                db.commit()
                db.close()
                for piece in ("Hello ", "from ", "the Python ", "observer. 你好！"):
                    time.sleep(0.35)
                    ws.send_json({"type": "message_delta", "data": {"threadId": thread, "messageId": "live-a1",
                                                                    "deltas": [{"type": "text_append", "partType": "text", "text": piece}]}})
                ws.send_json({"type": "generation_completed", "data": {"threadId": thread, "assistantMessageId": "live-a1"}})

    gateway_srv = Server("gateway", gateway)
    threads_srv = Server("threads", threads)
    gateway_srv.start()
    threads_srv.start()
    with open(os.path.join(d, "endpoints.json"), "w") as f:
        json.dump({"gateway": gateway_srv.url, "threads": threads_srv.url}, f)

    state["closed"].wait(90)
    time.sleep(0.5)  # the last frames' answers land
    verdict = verify(d, record, gateway_srv, bot_id, secret, state)
    with open(os.path.join(d, "verdict.json"), "w") as f:
        json.dump(verdict, f, ensure_ascii=False, indent=1)
    for c in verdict["checks"]:
        print("%s  %s: %s" % ("PASS" if c["ok"] else "FAIL", c["name"], c["detail"]))
    print("verdict: %s — %s" % ("ok" if verdict["ok"] else "NOT OK", verdict["summary"]))
    sys.exit(0 if verdict["ok"] else 1)


def squash(s):
    """Text with the line breaks and spaces a cut point may trim."""
    return s.replace("\n", "").replace(" ", "")


def verify(d, record, gateway_srv, bot_id, secret, state):
    checks = []

    def check(name, ok, detail):
        checks.append({"name": name, "ok": bool(ok), "detail": detail})

    subs = record.of("gateway", "aibot_subscribe")
    check("subscription", len(subs) == 1 and subs[0].get("body", {}).get("bot_id") == bot_id
          and subs[0].get("body", {}).get("secret") == secret and str(subs[0]["headers"]["req_id"]).startswith("aibot_subscribe_"),
          "%d aibot_subscribe frames; body keys %s" % (len(subs), sorted((subs[0].get("body") or {}).keys()) if subs else []))
    check("one connection", gateway_srv.connections == 1, "%d connections on the gateway" % gateway_srv.connections)

    pings = record.of("gateway", "ping")
    check("heartbeats", len(pings) >= 3 and all(str(p["headers"]["req_id"]).startswith("ping_") and "body" not in p for p in pings),
          "%d ping frames, each answered errcode 0" % len(pings))

    turns = [f for f in record.of("threads") if f.get("type") == "generate_response"]
    data = turns[0].get("data", {}) if turns else {}
    parts = (data.get("userMessage") or {}).get("parts") or [{}]
    check("turn started on /ws/threads", len(turns) == 1 and data.get("source") == "wecom" and data.get("model") == "live-model"
          and parts[0].get("text") == LIVE_MSG and "wecom:A205820" in str(data.get("ephemeralContext")),
          "%d generate_response; source %s model %s first part %r" % (len(turns), data.get("source"), data.get("model"), parts[0].get("text")))

    req = state.get("callback_req")
    check("message pushed to the bot", bool(req), "callback req_id %s" % req)
    replies = [f for f in record.of("gateway", "aibot_respond_msg") if f["headers"]["req_id"] == req]
    streams = [(f.get("body") or {}).get("stream") or {} for f in replies]
    ids = sorted({s.get("id") for s in streams})
    finishes = [i for i, s in enumerate(streams) if s.get("finish") is True]
    check("stream id consistent", len(replies) >= 4 and len(ids) == 1 and str(ids[0]).startswith("stream_"),
          "%d aibot_respond_msg frames on the callback's req_id, stream ids %s" % (len(replies), ids))
    check("stream ends with finish:true", len(finishes) == 1 and finishes[0] == len(streams) - 1
          and streams[0].get("finish") is False and streams[-1].get("content") == ANSWER,
          "finish:true at frame %s of %d; last content %r" % (finishes, len(streams), streams[-1].get("content") if streams else None))

    expected = json.load(open(os.path.join(d, "expected.json"), encoding="utf-8"))
    payload = open(os.path.join(d, "payload.bin"), "rb").read()
    sends = record.of("gateway", "aibot_send_msg")
    frames_all = record.of("gateway")
    init_at = next((i for i, f in enumerate(frames_all) if f.get("cmd") == "aibot_upload_media_init"), len(frames_all))
    before_upload = [f for i, f in enumerate(frames_all) if f.get("cmd") == "aibot_send_msg" and i < init_at]
    report = [f for f in before_upload if ((f.get("body") or {}).get("markdown") or {}).get("content") != expected["caption"]]
    chunks = [((f.get("body") or {}).get("markdown") or {}).get("content") for f in report]
    joined = "".join(chunks)
    check("proactive text reaches the chat whole", len(chunks) >= 2 and squash(joined) == squash(expected["text"])
          and all((f.get("body") or {}).get("chatid") == expected["chat"] and (f.get("body") or {}).get("msgtype") == "markdown" for f in before_upload),
          "%d markdown messages before the upload (%d for the report), %d runes joined of %d; cut points trim line breaks only" % (
              len(before_upload), len(chunks), len(joined), len(expected["text"])))

    inits = record.of("gateway", "aibot_upload_media_init")
    init = (inits[0].get("body") or {}) if inits else {}
    check("upload init", init.get("total_size") == len(payload) and init.get("total_chunks") == 3 and init.get("md5") == hashlib.md5(payload).hexdigest()
          and init.get("filename") == "payload.bin",
          "type %s filename %s total_size %s total_chunks %s md5 %s" % (init.get("type"), init.get("filename"), init.get("total_size"), init.get("total_chunks"), init.get("md5")))
    ups = record.of("gateway", "aibot_upload_media_chunk")
    decoded = {}
    for f in ups:
        b = f.get("body") or {}
        decoded[b.get("chunk_index")] = base64.b64decode(b.get("base64_data", ""))
    joined = b"".join(decoded[k] for k in sorted(decoded))
    sha = hashlib.sha256(joined).hexdigest()
    check("uploaded chunks are the file", sorted(decoded) == [0, 1, 2] and all(len(v) <= 524288 for v in decoded.values()) and sha == hashlib.sha256(payload).hexdigest(),
          "chunk indexes %s, sizes %s, sha256 %s" % (sorted(decoded), [len(decoded[k]) for k in sorted(decoded)], sha))

    finishes_u = record.of("gateway", "aibot_upload_media_finish")
    up_id = ((finishes_u[0].get("body") or {}).get("upload_id") if finishes_u else None) or ""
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
