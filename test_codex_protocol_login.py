import base64
import json
import tempfile
import time
import unittest
from datetime import datetime, timezone
from pathlib import Path
from unittest.mock import patch

from codex_protocol_login import (
    auth_data_to_sub2_account,
    find_openai_otp,
    parse_mail_credentials,
    wait_for_outlook_otp,
)


def fake_jwt(payload):
    encoded = base64.urlsafe_b64encode(json.dumps(payload).encode()).decode().rstrip("=")
    return f"header.{encoded}.signature"


class FakeResponse:
    def __init__(self, payload, ok=True, status_code=200):
        self.payload = payload
        self.ok = ok
        self.status_code = status_code
        self.text = json.dumps(payload)

    def json(self):
        return self.payload


class CodexProtocolLoginTest(unittest.TestCase):
    def test_parse_mail_credentials_matches_case_insensitively(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "mail.txt"
            path.write_text(
                "User@example.com----password----client-id----refresh----token\n",
                encoding="utf-8",
            )
            result = parse_mail_credentials(path)
        self.assertEqual(result["user@example.com"]["email"], "User@example.com")
        self.assertEqual(result["user@example.com"]["refresh_token"], "refresh----token")

    def test_auth_data_to_sub2_account(self):
        access = fake_jwt({
            "exp": 1900000000,
            "https://api.openai.com/auth": {
                "user_id": "user-test",
                "poid": "workspace-team",
                "chatgpt_plan_type": "team",
            },
            "https://api.openai.com/profile": {"email": "user@example.com"},
        })
        result = auth_data_to_sub2_account({
            "tokens": {
                "access_token": access,
                "id_token": fake_jwt({"email": "user@example.com"}),
                "refresh_token": "rt-test",
                "account_id": "workspace-team",
            }
        })
        self.assertEqual(result["name"], "user@example.com")
        self.assertEqual(result["credentials"]["organization_id"], "workspace-team")
        self.assertEqual(result["credentials"]["plan_type"], "team")
        self.assertEqual(result["credentials"]["expires_at"], 1900000000)

    def test_find_openai_otp_supports_graph_and_outlook_fields(self):
        now = datetime.now(timezone.utc).isoformat()
        messages = [
            {
                "subject": "Your ChatGPT code is 123456",
                "from": {"emailAddress": {"address": "noreply@openai.com"}},
                "bodyPreview": "Use 123456 to finish signing in.",
                "receivedDateTime": now,
            },
            {
                "Subject": "OpenAI verification code 654321",
                "From": {"EmailAddress": {"Address": "noreply@openai.com"}},
                "BodyPreview": "Code is 654321",
                "ReceivedDateTime": now,
            },
        ]
        self.assertEqual(find_openai_otp(messages, time.time() - 10), "123456")

    @patch("codex_protocol_login.wait_for_outlook_otp_imap")
    @patch("codex_protocol_login.requests.get")
    @patch("codex_protocol_login.requests.post")
    def test_outlook_otp_prefers_graph_without_imap(self, mock_post, mock_get, mock_imap):
        mock_post.return_value = FakeResponse({"access_token": "mail-access-token"})

        def get_messages(url, **_kwargs):
            if "/inbox/" in url:
                return FakeResponse({
                    "value": [{
                        "subject": "Your OpenAI verification code is 246810",
                        "from": {"emailAddress": {"address": "noreply@openai.com"}},
                        "bodyPreview": "Enter 246810 to continue.",
                        "receivedDateTime": datetime.now(timezone.utc).isoformat(),
                    }]
                })
            return FakeResponse({"value": []})

        mock_get.side_effect = get_messages
        credential = {
            "email": "user@outlook.com",
            "client_id": "client-id",
            "refresh_token": "mail-refresh-token",
        }
        result = wait_for_outlook_otp(credential, time.time() - 5, timeout=1)
        self.assertEqual(result, "246810")
        mock_imap.assert_not_called()


if __name__ == "__main__":
    unittest.main()
