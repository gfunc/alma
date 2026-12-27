#!/usr/bin/env python3
"""Idempotently upsert two Alma cron jobs with enabled=false via HTTP and verify read-back."""
import argparse
import json
import sys
import urllib.request

MORNING_NAME = "daily-morning-briefing"
BILI_NAME = "bilibili-agentresearch-harvest"


def call(base, method, path, body=None):
    data = json.dumps(body, ensure_ascii=False).encode("utf-8") if body is not None else None
    req = urllib.request.Request(base.rstrip("/") + path, data=data, method=method, headers={"Content-Type": "application/json"})
    with urllib.request.urlopen(req, timeout=30) as r:
        raw = r.read().decode("utf-8")
        return json.loads(raw) if raw.strip() else {}


def job_payload(name, schedule, timeout_s, agent_turn, model_ref, owner_chat):
    return {
        "name": name,
        "scheduleType": "cron",
        "schedule": schedule,
        "executionMode": "isolated",
        "enabled": False,
        "payload": {
            "agentTurn": agent_turn,
            "deliveryPlatform": "wecom",
            "deliverTo": owner_chat,
            "model": model_ref,
            "reasoningEffort": "max",
            "timeoutSeconds": timeout_s,
            "timezone": "Asia/Shanghai",
        },
    }


def upsert_disabled(base, body):
    jobs = call(base, "GET", "/api/cron/jobs")
    items = jobs if isinstance(jobs, list) else jobs.get("jobs", [])
    jid = next((j["id"] for j in items if isinstance(j, dict) and j.get("name") == body["name"]), None)
    if jid:
        call(base, "PUT", f"/api/cron/jobs/{jid}", body)
    else:
        res = call(base, "POST", "/api/cron/jobs", body)
        jid = res["id"]
    chk = call(base, "GET", f"/api/cron/jobs/{jid}")
    if chk.get("enabled") is not False:
        raise RuntimeError(f"job {body['name']} not disabled after write: {chk.get('enabled')}")
    if (chk.get("payload") or {}).get("deliverTo") != body["payload"]["deliverTo"]:
        raise RuntimeError(f"job {body['name']} deliverTo mismatch after write")
    return jid


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--base-url", default="http://127.0.0.1:23011")
    ap.add_argument("--model-ref", required=True, help="providerId:modelId, e.g. magpie:group/openclaw-auto")
    ap.add_argument("--owner-chat", required=True, help="WeCom target userid/chatId for delivery")
    ap.add_argument("--morning-prompt-file", required=True)
    ap.add_argument("--bili-prompt-file", required=True)
    args = ap.parse_args()

    health = call(args.base_url, "GET", "/api/health")
    if health.get("status") != "ok":
        raise RuntimeError(f"target Alma instance failed health check: {health}")

    m_prompt = open(args.morning_prompt_file, encoding="utf-8").read()
    b_prompt = open(args.bili_prompt_file, encoding="utf-8").read()
    out = {}
    for body in (
        job_payload(MORNING_NAME, "48 8 * * *", 600, m_prompt, args.model_ref, args.owner_chat),
        job_payload(BILI_NAME, "0 6 * * *", 3600, b_prompt, args.model_ref, args.owner_chat),
    ):
        out[body["name"]] = {"id": upsert_disabled(args.base_url, body), "enabled": False}
    print(json.dumps(out, ensure_ascii=False, indent=2))


if __name__ == "__main__":
    sys.dont_write_bytecode = True
    main()
