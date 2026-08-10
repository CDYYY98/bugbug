#!/usr/bin/env python3
"""
SSO 认证协议抓包工具
打开 Chromium 浏览器，拦截 Auth0/WorkOS SAML SSO 认证全链路请求。
捕获：URL、方法、请求头、请求体、响应状态码、响应头、响应体。
"""
import json
import csv
import time
import hashlib
import base64
import secrets
import logging
import sys
from pathlib import Path
from urllib.parse import urlencode, urlparse, parse_qs

from playwright.sync_api import sync_playwright

sys.stdout.reconfigure(encoding="utf-8")
logging.basicConfig(level=logging.INFO, format="[%(asctime)s] %(message)s", datefmt="%H:%M:%S")
logger = logging.getLogger(__name__)

CODEX_CLIENT_ID = "app_EMoamEEZ73f0CkXaXp7hrann"
CODEX_REDIRECT = "http://localhost:1455/auth/callback"
CODEX_SCOPE = "openid email profile offline_access"

OUT_DIR = Path("runs/sso_capture")
OUT_DIR.mkdir(parents=True, exist_ok=True)

captured = []
capture_count = 0


def b64url_no_pad(raw: bytes) -> str:
    return base64.urlsafe_b64encode(raw).decode().rstrip("=")


def log_request_response(req, resp):
    global capture_count
    capture_count += 1
    url = req.url
    method = req.method

    # 请求头
    req_headers = dict(req.headers) if req.headers else {}

    # 请求体
    try:
        req_body = (req.post_data or "")
    except Exception:
        req_body = ""

    # 响应
    resp_status = resp.status if resp else 0
    resp_headers = dict(resp.headers) if resp and resp.headers else {}
    try:
        resp_body = resp.text()[:5000] if resp else ""
    except Exception:
        resp_body = f"[不可读: {resp.body()[:500] if resp and resp.body() else '无'}]"

    entry = {
        "seq": capture_count,
        "timestamp": time.strftime("%H:%M:%S.") + str(int(time.time() * 1000) % 1000).zfill(3),
        "url_full": url,
        "url_host": urlparse(url).hostname or "",
        "url_path": urlparse(url).path or "",
        "url_query": urlparse(url).query or "",
        "method": method,
        "req_headers": {k: str(v) for k, v in req_headers.items()},
        "req_body": req_body[:3000] if req_body else "",
        "resp_status": resp_status,
        "resp_headers": {k: str(v) for k, v in resp_headers.items()},
        "resp_body": resp_body if resp_body else "",
    }

    # 高亮关键请求
    is_key = False
    keywords = [
        "authorize", "continue", "password/verify", "token",
        "sso", "saml", "auth0", "workos", "callback",
        "acs", "login-actions", "oauth", "session",
        "csrf", "choose-an-account", "workspace/select",
        "session/select", "app_EMoamEEZ", "localhost:1455",
    ]
    if any(kw in url.lower() for kw in keywords):
        is_key = True

    entry["is_key"] = is_key
    captured.append(entry)

    # 打印关键请求
    if is_key:
        label = "★" * 3
        logger.info(f"[{capture_count}] {label} {method} {resp_status} {url[:120]}")
        if req_body:
            try:
                body_preview = json.dumps(json.loads(req_body) if req_body.startswith("{") else req_body, ensure_ascii=False)[:200]
            except Exception:
                body_preview = req_body[:200]
            logger.info(f"           Body: {body_preview}")


def save_capture():
    out_path = OUT_DIR / f"capture_{time.strftime('%H%M%S')}.json"
    out_path.write_text(json.dumps(captured, indent=2, ensure_ascii=False), encoding="utf-8")
    logger.info(f"\n抓包结果已保存: {out_path}")
    logger.info(f"总请求数: {len(captured)}")
    key_requests = [e for e in captured if e["is_key"]]
    logger.info(f"关键请求数: {len(key_requests)}")
    return out_path


def main():
    # 读取账号
    csv_path = Path("examples/accounts.example.csv")
    accounts = []
    with open(csv_path, encoding="utf-8") as f:
        for row in csv.reader(f):
            if len(row) >= 2 and row[0].strip() and not row[0].startswith("#"):
                accounts.append((row[0].strip(), row[1].strip()))

    if not accounts:
        logger.error("CSV 中无账号")
        return

    email, password = accounts[0]
    logger.info(f"账号: {email}")

    state = b64url_no_pad(secrets.token_bytes(24))
    verifier_bytes = secrets.token_bytes(64)
    verifier = b64url_no_pad(verifier_bytes)
    challenge = b64url_no_pad(hashlib.sha256(verifier_bytes).digest())

    auth_params = {
        "client_id": CODEX_CLIENT_ID,
        "response_type": "code",
        "redirect_uri": CODEX_REDIRECT,
        "scope": CODEX_SCOPE,
        "state": state,
        "code_challenge": challenge,
        "code_challenge_method": "S256",
        "id_token_add_organizations": "true",
        "codex_cli_simplified_flow": "true",
    }
    codex_auth_url = f"https://auth.openai.com/oauth/authorize?{urlencode(auth_params)}"

    logger.info(f"Codex OAuth URL: {codex_auth_url[:100]}...")

    proxy_url = "http://127.0.0.1:7897"
    logger.info(f"使用代理: {proxy_url}")

    with sync_playwright() as p:
        browser = p.chromium.launch(
            headless=False,
            proxy={
                "server": proxy_url,
            },
        )
        context = browser.new_context(
            viewport={"width": 1280, "height": 900},
            locale="zh-CN",
        )
        page = context.new_page()

        # 拦截所有网络请求
        page.on("response", lambda resp: log_request_response(resp.request, resp))

        # 拦截 localhost:1455 回调，防止报错
        callback_data = {"url": "", "code": ""}

        def handle_callback(route):
            r_url = route.request.url
            if "localhost:1455" in r_url:
                qs = parse_qs(urlparse(r_url).query)
                code = (qs.get("code", [""])[0] or "").strip()
                callback_data["url"] = r_url
                callback_data["code"] = code
                logger.info(f"★★★ 拦截到 Codex callback! code={code[:30] if code else '无'}...")
                log_request_response(route.request, None)
            try:
                route.fulfill(status=200, content_type="text/html", body="<html>OK</html>")
            except Exception:
                try:
                    route.abort()
                except Exception:
                    pass

        page.route("**/localhost:1455/**", handle_callback)
        page.route("http://localhost:1455/**", handle_callback)

        # 打开 Codex OAuth 页面
        logger.info("打开 Codex OAuth 授权页...")
        try:
            page.goto(codex_auth_url, wait_until="networkidle", timeout=30000)
        except Exception as e:
            logger.info(f"页面加载: {str(e)[:120]}")

        # 打开 devtools 控制台监听
        page.evaluate("""() => {
            const origFetch = window.fetch;
            window.fetch = async function(...args) {
                const start = Date.now();
                const resp = await origFetch.apply(this, args);
                console.log(`[FETCH] ${args[0]} -> ${resp.status}`);
                return resp;
            };
        }""")

        logger.info("=" * 60)
        logger.info("浏览器已打开，请手动完成 SSO 登录流程。")
        logger.info(f"邮箱: {email}")
        logger.info(f"密码: {password}")
        logger.info("完成后请回到终端按 Enter 保存抓包结果。")
        logger.info("=" * 60)

        input(">>> 按 Enter 保存抓包结果并退出...")

        # 打印最终回调信息
        if callback_data["code"]:
            logger.info(f"\n✓ 已捕获 Codex auth code: {callback_data['code'][:40]}...")
        elif callback_data["url"]:
            logger.info(f"\n回调 URL: {callback_data['url'][:120]}")

        # 获取当前 cookies
        cookies = context.cookies()
        cookie_summary = [{"name": c["name"], "domain": c["domain"], "value": c["value"][:30] + "..." if len(c["value"]) > 30 else c["value"]} for c in cookies]
        logger.info(f"Cookies 数量: {len(cookies)}")

        browser.close()

    # 保存结果
    out_path = save_capture()

    # 额外保存 cookies
    cookie_path = OUT_DIR / "cookies.json"
    cookie_path.write_text(json.dumps(cookie_summary, indent=2, ensure_ascii=False), encoding="utf-8")

    # 生成关键请求摘要
    key_requests = [e for e in captured if e["is_key"]]
    summary = []
    for e in key_requests:
        summary.append({
            "seq": e["seq"],
            "method": e["method"],
            "url": e["url_full"][:200],
            "status": e["resp_status"],
            "req_body_preview": e["req_body"][:150],
        })
    summary_path = OUT_DIR / "key_requests.json"
    summary_path.write_text(json.dumps(summary, indent=2, ensure_ascii=False), encoding="utf-8")
    logger.info(f"关键请求摘要: {summary_path}")


if __name__ == "__main__":
    main()