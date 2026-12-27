#!/usr/bin/env python3
"""Create George's morning briefing and Bilibili harvest crons in Alma via HTTP with enabled=false.

Uses HTTP directly because `alma cron add` ignores --disabled. Does not touch QwenPaw's jobs.
"""
import argparse
import json
import sys
import urllib.request
import urllib.error

MORNING_NAME = "daily-morning-briefing"
BILI_NAME = "bilibili-agentresearch-harvest"


def call(base, method, path, body=None):
    data = json.dumps(body, ensure_ascii=False).encode("utf-8") if body is not None else None
    req = urllib.request.Request(base.rstrip("/") + path, data=data, method=method, headers={"Content-Type": "application/json"})
    with urllib.request.urlopen(req, timeout=30) as r:
        raw = r.read().decode("utf-8")
        return json.loads(raw) if raw.strip() else {}


def build_morning_prompt(src):
    lines = [ln for ln in src.split("\n") if "10-24 至 10-26" not in ln]
    text = "\n".join(lines)
    text = text.replace("web_fetch https://github.com/trending", "WebFetch https://github.com/trending")
    text = text.replace("web_search", "WebSearch").replace("web_fetch", "WebFetch")
    old_mem = "- **不要调用 memory_store / memory 相关工具**——本任务是纯抓取+汇总，存记忆会耗尽时间预算（10-24 的失败 run 就是这样被砍的）。"
    new_mem = "- **本轮严禁读写任何记忆工具、OpenViking 记忆或记忆文件目录**（禁止调用 `alma memory`、`alma people`、`alma user`，禁止读写 `MEMORY.md`、`memory/`、`people/`、`USER.md` 或 OpenViking 记忆）——本任务只做抓取与汇总。"
    if old_mem in text:
        text = text.replace(old_mem, new_mem)
    text = text.replace("- 直接 deliver（delivery=announce 会自动推 wecom）", "- 直接输出最终早报正文（由 cron 统一投递到目标渠道），不要自己调用发送命令重复发送")
    return text


def build_bili_prompt(src):
    text = src.replace("NO_REPLY", "(no output)")
    old = "（用 ov write 全量重写，或追加当月小节）"
    new = (
        "（沙箱内不要调用 ov Python CLI（--clearenv 后缺 openviking_cli 包）；改用 `INCREMENTAL-HARVEST.md` 第 4 节的 `.ovkey` HTTP 鉴权"
        "（`X-API-Key` 读 `~/.qwenpaw/workspaces/default/bilibili/agentresearch/.ovkey`，另加 `X-OpenViking-Account: default` 和 `X-OpenViking-User: george`）"
        "向 `http://127.0.0.1:1933` 的 `/api/v1/content/write` 写入 `viking://user/george/memories/entities/项目/jiangzishui_dynamics_archive.md`："
        "先 GET `/api/v1/content/read?uri=...` 读当前正文，合并新动态时间线后再全量覆盖写入）"
    )
    if old in text:
        text = text.replace(old, new)
    return text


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
    return jid


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--base-url", default="http://127.0.0.1:23011")
    ap.add_argument("--model-ref", required=True, help="providerId:modelId, e.g. magpie:group/openclaw-auto")
    ap.add_argument("--owner-chat", required=True, help="WeCom target userid/chatId for delivery")
    ap.add_argument("--source-prompts-json", required=True, help="JSON file with '<job-name>': {'prompt_text': ...}")
    args = ap.parse_args()

    src = json.load(open(args.source_prompts_json, encoding="utf-8"))
    out = {}
    for body in (
        job_payload(MORNING_NAME, "48 8 * * *", 600, build_morning_prompt(src[MORNING_NAME]["prompt_text"]), args.model_ref, args.owner_chat),
        job_payload(BILI_NAME, "0 6 * * *", 3600, build_bili_prompt(src[BILI_NAME]["prompt_text"]), args.model_ref, args.owner_chat),
    ):
        out[body["name"]] = {"id": upsert_disabled(args.base_url, body), "enabled": False}
    print(json.dumps(out, ensure_ascii=False, indent=2))


if __name__ == "__main__":
    sys.dont_write_bytecode = True
    main()
