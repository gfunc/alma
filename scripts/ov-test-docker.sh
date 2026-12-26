#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="/home/georgefu/Projects/alma/.scratch/alma-ov-wecom/ov-test-instances"
PROD_CONF="/home/georgefu/.openviking/ov.conf"
IMAGE="ghcr.io/volcengine/openviking:v0.5.10"
LABEL="alma.ov.test=1"
TEST_ACCOUNT="alma-test"
TEST_USER="alma-test-user"

die() {
  printf 'ov-test-docker: %s\n' "$1" >&2
  exit 1
}

validate_name() {
  local name="${1:-}"
  [[ "$name" =~ ^[a-z0-9-]{1,40}$ ]] || die "invalid name '$name' (must match ^[a-z0-9-]{1,40}\$)"
}

instance_dir() {
  printf '%s/%s' "$ROOT_DIR" "$1"
}

container_name() {
  printf 'alma-ov-test-%s' "$1"
}

verify_test_container_label() {
  local cname="$1"
  local label
  label="$(docker inspect -f '{{ index .Config.Labels "alma.ov.test" }}' "$cname" 2>/dev/null)" || return 1
  [[ "$label" == "1" ]]
}

port_in_use() {
  local port="$1"
  /usr/bin/python3 - "$port" <<'PY'
import socket, sys
port = int(sys.argv[1])
s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
s.settimeout(0.5)
try:
    rc = s.connect_ex(("127.0.0.1", port))
finally:
    s.close()
sys.exit(0 if rc == 0 else 1)
PY
}

pick_port() {
  if ! port_in_use 19331; then
    printf '19331'
    return 0
  fi
  /usr/bin/python3 - <<'PY'
import socket
s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
s.bind(("127.0.0.1", 0))
print(s.getsockname()[1])
s.close()
PY
}

write_ov_conf() {
  local inst="$1" port="$2"
  INST_DIR="$inst" OV_PORT="$port" PROD_CONF="$PROD_CONF" /usr/bin/python3 - <<'PY'
import copy, json, os, secrets, tempfile

inst = os.environ["INST_DIR"]
port = int(os.environ["OV_PORT"])
with open(os.environ["PROD_CONF"], "r", encoding="utf-8") as f:
    prod = json.load(f)

storage = copy.deepcopy(prod.get("storage", {}))
storage["workspace"] = "/testov/data"
storage.setdefault("agfs", {})["backend"] = "local"
storage.setdefault("vectordb", {})["backend"] = "local"

out = {
    "server": {
        "host": "127.0.0.1",
        "port": port,
        "root_api_key": secrets.token_hex(32),
    },
    "storage": storage,
    "embedding": copy.deepcopy(prod["embedding"]),
    "vlm": copy.deepcopy(prod["vlm"]),
    "memory": {"session_auto_commit": {"enabled": True}},
}

fd, tmp = tempfile.mkstemp(dir=inst, prefix=".ov.conf.", text=True)
try:
    with os.fdopen(fd, "w", encoding="utf-8") as f:
        json.dump(out, f, indent=2)
        f.write("\n")
    os.chmod(tmp, 0o600)
    os.replace(tmp, os.path.join(inst, "ov.conf"))
finally:
    if os.path.exists(tmp):
        os.unlink(tmp)
PY
}

wait_ready() {
  local port="$1" cname="$2" timeout_s="${3:-180}"
  local deadline=$((SECONDS + timeout_s))
  while (( SECONDS < deadline )); do
    local running
    running="$(docker inspect -f '{{.State.Running}}' "$cname" 2>/dev/null || true)"
    if [[ "$running" != "true" ]]; then
      return 1
    fi
    if /usr/bin/python3 - "$port" <<'PY'
import sys, urllib.request
port = sys.argv[1]
try:
    with urllib.request.urlopen(f"http://127.0.0.1:{port}/ready", timeout=3) as r:
        sys.exit(0 if r.status == 200 else 1)
except Exception:
    sys.exit(1)
PY
    then
      return 0
    fi
    sleep 1
  done
  return 1
}

provision_and_verify() {
  local inst="$1" port="$2"
  INST_DIR="$inst" OV_PORT="$port" TEST_ACCOUNT="$TEST_ACCOUNT" TEST_USER="$TEST_USER" /usr/bin/python3 - <<'PY'
import json, os, secrets, tempfile, time, urllib.error, urllib.parse, urllib.request

inst = os.environ["INST_DIR"]
port = int(os.environ["OV_PORT"])
account = os.environ["TEST_ACCOUNT"]
user = os.environ["TEST_USER"]
base = f"http://127.0.0.1:{port}"

with open(os.path.join(inst, "ov.conf"), "r", encoding="utf-8") as f:
    conf = json.load(f)
root_key = conf["server"]["root_api_key"]

secrets_to_redact = [root_key]

def redact(text):
    for s in secrets_to_redact:
        if s:
            text = text.replace(s, "<redacted>")
    return text

def req(method, path, key=None, body=None, query=None):
    url = base + path
    if query:
        url += "?" + urllib.parse.urlencode(query)
    data = None
    headers = {}
    if body is not None:
        data = json.dumps(body).encode("utf-8")
        headers["Content-Type"] = "application/json"
    if key:
        headers["X-API-Key"] = key
    r = urllib.request.Request(url, data=data, headers=headers, method=method)
    try:
        with urllib.request.urlopen(r, timeout=30) as resp:
            raw = resp.read().decode("utf-8", "replace")
            status = resp.status
    except urllib.error.HTTPError as e:
        raw = e.read().decode("utf-8", "replace")
        status = e.code
    try:
        parsed = json.loads(raw) if raw else {}
    except json.JSONDecodeError:
        parsed = {}
    return status, parsed

def must_ok(method, path, key=None, body=None, query=None):
    st, body_json = req(method, path, key=key, body=body, query=query)
    if st != 200 or body_json.get("status") != "ok":
        raise SystemExit(redact(f"{method} {path} failed: HTTP {st} {body_json}"))
    return body_json

st, health = req("GET", "/health")
if st != 200 or health.get("status") != "ok":
    raise SystemExit(f"unauthenticated /health failed: HTTP {st}")

def verify_smoke(key):
    suffix = secrets.token_hex(6)
    root_uri = f"viking://user/{user}/resources/alma-smoke-{suffix}"
    uri = f"{root_uri}/probe.md"
    token = "smoketoken" + secrets.token_hex(8)
    try:
        must_ok("POST", "/api/v1/content/write", key=key, body={
            "uri": uri,
            "content": f"smoke {token}\n",
            "mode": "replace",
            "processing_mode": "vectors_only",
            "tags": ["source=alma-ov-smoke"],
        })
        found = False
        deadline = time.monotonic() + 15.0
        while time.monotonic() < deadline:
            st, sr = req("POST", "/api/v1/search/search", key=key, body={
                "query": token,
                "mode": "list",
                "target_uri": root_uri,
                "level": [2],
                "limit": 10,
            })
            if st == 200 and sr.get("status") == "ok":
                res = sr.get("result") or {}
                rows = []
                for k in ("memories", "resources", "skills", "entries"):
                    v = res.get(k)
                    if isinstance(v, list):
                        rows.extend(v)
                if any(isinstance(row, dict) and row.get("uri") == uri for row in rows):
                    found = True
                    break
            time.sleep(0.2)
        if not found:
            raise SystemExit("smoke vector search did not find written probe within 15s")
        must_ok("DELETE", "/api/v1/fs", key=key, query={"uri": root_uri, "recursive": "true", "wait": "true"})
        st, _ = req("GET", "/api/v1/content/read", key=key, query={"uri": uri})
        if st != 404:
            raise SystemExit(f"smoke probe still readable after delete: HTTP {st}")
    finally:
        req("DELETE", "/api/v1/fs", key=key, query={"uri": root_uri, "recursive": "true", "wait": "true"})

def write_client_env(key):
    content = (
        f"ALMA_TEST_OV_URL={base}\n"
        f"ALMA_TEST_OV_API_KEY={key}\n"
        f"ALMA_TEST_OV_ACCOUNT={account}\n"
        f"ALMA_TEST_OV_USER={user}\n"
    )
    fd, tmp = tempfile.mkstemp(dir=inst, prefix=".client.env.", text=True)
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as f:
            f.write(content)
        os.chmod(tmp, 0o600)
        os.replace(tmp, os.path.join(inst, "client.env"))
    finally:
        if os.path.exists(tmp):
            os.unlink(tmp)


if os.path.exists(os.path.join(inst, "client.env")):
    env_kv = {}
    with open(os.path.join(inst, "client.env"), "r", encoding="utf-8") as f:
        for line in f:
            if "=" in line:
                k, v = line.rstrip("\n").split("=", 1)
                env_kv[k] = v
    user_key = env_kv.get("ALMA_TEST_OV_API_KEY", "")
    if user_key:
        st, h = req("GET", "/health", key=user_key)
        if st == 200 and h.get("account_id") == account and h.get("user_id") == user:
            verify_smoke(user_key)
            write_client_env(user_key)
            raise SystemExit(0)

st, created = req("POST", "/api/v1/admin/accounts", key=root_key, body={
    "account_id": account,
    "admin_user_id": user,
})
if st != 200 or created.get("status") != "ok":
    raise SystemExit(redact(f"create account failed: HTTP {st} {created}"))
user_key = created["result"].get("user_key")
if not isinstance(user_key, str) or not user_key:
    raise SystemExit("create account did not return user_key")
secrets_to_redact.append(user_key)

st, h = req("GET", "/health", key=user_key)
if st != 200 or h.get("account_id") != account or h.get("user_id") != user:
    raise SystemExit(redact(f"user key /health identity mismatch: HTTP {st} {h}"))

verify_smoke(user_key)
write_client_env(user_key)
PY
}

sanitized_log_tail() {
  local inst="$1" cname="$2"
  INST_DIR="$inst" /usr/bin/python3 - "$cname" <<'PY'
import json, os, subprocess, sys

inst = os.environ["INST_DIR"]
secrets_list = []
try:
    with open(os.path.join(inst, "ov.conf")) as f:
        conf = json.load(f)
    def walk(o):
        if isinstance(o, dict):
            for k, v in o.items():
                if any(t in k.lower() for t in ("api_key", "token", "secret", "password")) and isinstance(v, str):
                    secrets_list.append(v)
                else:
                    walk(v)
        elif isinstance(o, list):
            for v in o:
                walk(v)
    walk(conf)
except Exception:
    pass
try:
    with open(os.path.join(inst, "client.env")) as f:
        for line in f:
            if line.startswith("ALMA_TEST_OV_API_KEY="):
                secrets_list.append(line.split("=", 1)[1].strip())
except Exception:
    pass

p = subprocess.run(["docker", "logs", "--tail", "60", sys.argv[1]], capture_output=True, text=True)
text = (p.stdout or "") + (p.stderr or "")
for s in secrets_list:
    if s:
        text = text.replace(s, "<redacted>")
sys.stderr.write(text)
PY
}

cmd_start() {
  local name="$1"
  validate_name "$name"
  local cname inst port
  cname="$(container_name "$name")"
  inst="$(instance_dir "$name")"

  if docker inspect "$cname" >/dev/null 2>&1; then
    verify_test_container_label "$cname" || die "container $cname exists without label alma.ov.test=1; refusing to touch"
    local running
    running="$(docker inspect -f '{{.State.Running}}' "$cname")"
    if [[ "$running" == "true" && -f "$inst/client.env" && -f "$inst/ov.conf" ]]; then
      port="$(/usr/bin/python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["server"]["port"])' "$inst/ov.conf")"
      if [[ "$port" != "1933" ]] && wait_ready "$port" "$cname" 5; then
        if provision_and_verify "$inst" "$port"; then
          printf 'URL=http://127.0.0.1:%s\nPORT=%s\nCLIENT_ENV=%s/client.env\nREADY=ok\n' "$port" "$port" "$inst"
          return 0
        fi
      fi
    fi
    cmd_clean "$name"
  fi

  mkdir -p "$ROOT_DIR"
  chmod 0700 "$ROOT_DIR"
  mkdir -p "$inst"
  chmod 0700 "$inst"
  mkdir -p "$inst/data"
  chmod 0700 "$inst/data"

  port="$(pick_port)"
  [[ "$port" != "1933" ]] || die "refusing production port 1933"
  write_ov_conf "$inst" "$port"

  if ! docker run -d \
      --name "$cname" \
      --label "$LABEL" \
      --network host \
      -v "$inst:/testov" \
      --entrypoint /app/.venv/bin/openviking-server \
      "$IMAGE" \
      --host 127.0.0.1 --port "$port" --config /testov/ov.conf >/dev/null; then
    die "docker run failed for $cname"
  fi

  if ! wait_ready "$port" "$cname" 180; then
    sanitized_log_tail "$inst" "$cname" || true
    die "container $cname did not become ready within timeout"
  fi

  if ! provision_and_verify "$inst" "$port"; then
    die "provisioning or smoke verification failed for $cname"
  fi

  printf 'URL=http://127.0.0.1:%s\nPORT=%s\nCLIENT_ENV=%s/client.env\nREADY=ok\n' "$port" "$port" "$inst"
}

cmd_status() {
  local name="$1"
  validate_name "$name"
  local cname inst
  cname="$(container_name "$name")"
  inst="$(instance_dir "$name")"
  if ! docker inspect "$cname" >/dev/null 2>&1; then
    printf 'NAME=%s\nRUNNING=false\nREADY=false\n' "$name"
    return 1
  fi
  verify_test_container_label "$cname" || die "container $cname lacks label alma.ov.test=1"
  local running="false" ready="false" port=""
  [[ "$(docker inspect -f '{{.State.Running}}' "$cname")" == "true" ]] && running="true"
  if [[ -f "$inst/ov.conf" ]]; then
    port="$(/usr/bin/python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["server"]["port"])' "$inst/ov.conf")"
    if [[ "$running" == "true" ]] && wait_ready "$port" "$cname" 5; then
      ready="true"
    fi
  fi
  if [[ -n "$port" ]]; then
    printf 'URL=http://127.0.0.1:%s\nPORT=%s\n' "$port" "$port"
  fi
  printf 'NAME=%s\nRUNNING=%s\nREADY=%s\nCLIENT_ENV=%s/client.env\n' "$name" "$running" "$ready" "$inst"
  [[ "$running" == "true" && "$ready" == "true" ]]
}

cmd_stop() {
  local name="$1"
  validate_name "$name"
  local cname
  cname="$(container_name "$name")"
  if docker inspect "$cname" >/dev/null 2>&1; then
    verify_test_container_label "$cname" || die "container $cname lacks label alma.ov.test=1; refusing to stop"
    docker stop "$cname" >/dev/null
  fi
  printf 'STOPPED=%s\n' "$cname"
}

cmd_clean() {
  local name="$1"
  validate_name "$name"
  local cname inst expected_root resolved
  cname="$(container_name "$name")"
  inst="$(instance_dir "$name")"
  expected_root="/home/georgefu/Projects/alma/.scratch/alma-ov-wecom/ov-test-instances"

  if docker inspect "$cname" >/dev/null 2>&1; then
    verify_test_container_label "$cname" || die "container $cname lacks label alma.ov.test=1; refusing to remove"
    docker rm -f "$cname" >/dev/null
  fi

  [[ "$inst" == "$expected_root/"* && "$inst" != "$expected_root" && "$inst" != "$expected_root/" ]] || die "unsafe instance path"
  if [[ -e "$inst" || -L "$inst" ]]; then
    [[ ! -L "$inst" ]] || die "refusing symlink instance dir $inst"
    resolved="$(realpath -m -- "$inst")"
    [[ "$resolved" == "$expected_root/$name" ]] || die "resolved path $resolved outside expected root"
    if [[ -d "$resolved/data" ]]; then
      docker run --rm --network none --label alma.ov.test.helper=1 \
        -v "$resolved:/testov" --entrypoint /bin/sh "$IMAGE" \
        -c 'rm -rf /testov/data' >/dev/null
    fi
    rm -rf -- "$resolved"
  fi
  printf 'CLEANED=%s\n' "$cname"
}

cmd_clean_all_test() {
  local ids
  ids="$(docker ps -aq --filter "label=$LABEL")"
  local id cname name
  for id in $ids; do
    verify_test_container_label "$id" || continue
    cname="$(docker inspect -f '{{.Name}}' "$id")"
    cname="${cname#/}"
    if [[ "$cname" =~ ^alma-ov-test-([a-z0-9-]{1,40})$ ]]; then
      name="${BASH_REMATCH[1]}"
      cmd_clean "$name"
    else
      printf 'ov-test-docker: skipping container %s with non-matching name\n' "$cname" >&2
    fi
  done
}

main() {
  local cmd="${1:-}"
  shift || true
  case "$cmd" in
    start)
      [[ $# -eq 1 ]] || die "usage: $0 start <name>"
      cmd_start "$1"
      ;;
    status)
      [[ $# -eq 1 ]] || die "usage: $0 status <name>"
      cmd_status "$1"
      ;;
    stop)
      [[ $# -eq 1 ]] || die "usage: $0 stop <name>"
      cmd_stop "$1"
      ;;
    clean)
      [[ $# -eq 1 ]] || die "usage: $0 clean <name>"
      cmd_clean "$1"
      ;;
    clean-all-test)
      [[ $# -eq 0 ]] || die "usage: $0 clean-all-test"
      cmd_clean_all_test
      ;;
    *)
      die "usage: $0 {start|status|stop|clean} <name> | clean-all-test"
      ;;
  esac
}

main "$@"
