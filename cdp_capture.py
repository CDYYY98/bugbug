#!/usr/bin/env python3
"""
CDP 网络抓包脚本 — 连接已运行 Chrome（端口 9223），
拦截 Auth0 / WorkOS / SAML SSO 认证全链路请求。
边抓边写入文件（streaming），不需要等到按 Enter。
"""
import json
import time
import asyncio
import sys
import os
from pathlib import Path
from urllib.parse import urlparse

sys.stdout.reconfigure(encoding="utf-8")

OUT_DIR = Path("runs/sso_capture")
OUT_DIR.mkdir(parents=True, exist_ok=True)

# 流式输出文件
TIMESTAMP = time.strftime("%H%M%S")
STREAM_PATH = OUT_DIR / f"cdp_stream_{TIMESTAMP}.jsonl"

captured = []
capture_count = [0]


def key_route(url: str) -> bool:
    keywords = [
        "authorize", "continue", "password/verify", "token",
        "sso", "saml", "auth0", "workos", "callback",
        "acs", "login-actions", "oauth", "session",
        "csrf", "choose-an-account", "workspace/select",
        "session/select", "app_EMoamEEZ", "localhost:1455",
        "us.auth0.com", "external.auth.openai.com",
        "signin", "select-organization", "verify",
    ]
    return any(kw in url.lower() for kw in keywords)


def log_and_flush(msg: str):
    """写入终端并 flush"""
    print(msg, flush=True)


def append_stream_line(entry: dict):
    """追加一行到 streaming JSONL 文件"""
    with open(STREAM_PATH, "a", encoding="utf-8") as f:
        f.write(json.dumps(entry, ensure_ascii=False) + "\n")


async def capture():
    async with async_playwright() as p:
        browser = await p.chromium.connect_over_cdp("http://127.0.0.1:9223")
        pages = browser.contexts[0].pages if browser.contexts else []
        if not pages:
            log_and_flush("未找到已打开的页面")
            return
        page = pages[0]
        log_and_flush(f"已连接: {await page.title()}")
        log_and_flush(f"流式输出: {STREAM_PATH}")

        async def on_response(response):
            capture_count[0] += 1
            req = response.request
            url = req.url
            method = req.method
            is_key = key_route(url)

            entry = {
                "seq": capture_count[0],
                "timestamp": time.strftime("%H:%M:%S"),
                "url_full": url,
                "url_host": urlparse(url).hostname or "",
                "url_path": urlparse(url).path or "",
                "url_query": urlparse(url).query or "",
                "method": method,
                "req_headers": dict(req.headers) if req.headers else {},
                "resp_status": response.status,
                "resp_headers": dict(response.headers) if response.headers else {},
                "is_key": is_key,
            }

            # 请求体
            try:
                entry["req_body"] = (req.post_data or "")[:5000]
            except Exception:
                entry["req_body"] = ""

            # 响应体（只对关键请求保存）
            if is_key:
                try:
                    entry["resp_body"] = (await response.text())[:5000]
                except Exception:
                    entry["resp_body"] = ""

            captured.append(entry)
            # 立即追加到流式文件
            append_stream_line(entry)

            # 关键请求打印到终端
            if is_key:
                label = "★" * 3
                log_and_flush(f"[{capture_count[0]}] {label} {method} {response.status} {url[:130]}")
                if entry.get("req_body"):
                    try:
                        body_preview = json.dumps(
                            json.loads(entry["req_body"]) if entry["req_body"].startswith("{") else entry["req_body"],
                            ensure_ascii=False
                        )[:300]
                    except Exception:
                        body_preview = entry["req_body"][:300]
                    if body_preview:
                        log_and_flush(f"           Body: {body_preview}")
                if entry.get("resp_body"):
                    log_and_flush(f"           Resp: {entry['resp_body'][:300]}")

        page.on("response", on_response)

        log_and_flush("=" * 60)
        log_and_flush("抓包已启动。请在 Chrome 中完成 SSO 登录流程。")
        log_and_flush("完成后回到终端按 Enter 保存最终摘要。")
        log_and_flush("(请求已实时写入流式文件)")
        log_and_flush("=" * 60)

        # 等待用户信号
        await asyncio.to_thread(input, ">>> 按 Enter 保存最终摘要并退出...")

        # 保存最终摘要
        key_reqs = [e for e in captured if e["is_key"]]
        log_and_flush(f"\n总请求: {len(captured)}, 关键请求: {len(key_reqs)}")

        summary = []
        for e in key_reqs:
            summary.append({
                "seq": e["seq"],
                "method": e["method"],
                "url": e["url_full"][:300],
                "status": e["resp_status"],
                "req_body": e.get("req_body", "")[:300],
            })
        summary_path = OUT_DIR / f"cdp_summary_{TIMESTAMP}.json"
        summary_path.write_text(json.dumps(summary, indent=2, ensure_ascii=False), encoding="utf-8")
        log_and_flush(f"摘要: {summary_path}")

        # 完整 JSON
        full_path = OUT_DIR / f"cdp_full_{TIMESTAMP}.json"
        full_path.write_text(json.dumps(captured, indent=2, ensure_ascii=False), encoding="utf-8")
        log_and_flush(f"完整: {full_path}")

        await browser.close()


from playwright.async_api import async_playwright
asyncio.run(capture())