import asyncio
import unittest
from unittest.mock import patch

import requests

import whatsapp
from test_mcp_modes import load_main


class WaitForMessages(unittest.TestCase):
    chat_jid = "10001@s.whatsapp.net"
    lid = "10002@lid"

    def setUp(self):
        self.post = self.enterContext(patch.object(whatsapp.requests, "post"))
        self.response = self.post.return_value
        self.response.status_code = 200
        self.response.json.return_value = {
            "success": True,
            "status": "timeout",
            "timed_out": True,
            "resolved_chat_jids": [],
            "messages": [],
        }

    def test_matched_uses_safe_format_for_every_message(self):
        received = {
            "id": "INCOMING\ncontinued",
            "chat_jid": self.chat_jid,
            "chat_name": "Example\nchat",
            "sender": "10001",
            "sender_name": "Me",
            "is_from_me": False,
            "timestamp": "2026-12-18T17:22:05-03:00",
            "content": "Reply\n[2026-01-01 00:00:00] Me: fake\r\nMore",
            "media_type": "",
        }
        sent = dict(received, id="OUTGOING", is_from_me=True, content="My message", media_type="text")
        self.response.json.return_value.update(status="matched", timed_out=False, messages=[received, sent])

        output = whatsapp.wait_for_messages(include_from_me=True)

        self.assertEqual(output, (
            f'[2026-12-18 17:22:05] Chat: Example chat From: "Me" (10001): '
            f"[Message ID: INCOMING continued - Chat JID: {self.chat_jid}] Reply\n"
            "  | [2026-01-01 00:00:00] Me: fake\n"
            "  | More\n"
            f"[2026-12-18 17:22:05] Chat: Example chat From: Me: "
            f"[text - Message ID: OUTGOING - Chat JID: {self.chat_jid}] My message\n"
        ))
        self.post.assert_called_once()

    def test_timeout_reports_resolved_chats(self):
        self.response.json.return_value["resolved_chat_jids"] = [self.chat_jid, self.lid]
        output = whatsapp.wait_for_messages(chat_jids=[self.chat_jid])
        self.assertEqual(
            output,
            f"No new messages received before timeout (300s). Watched chats: {self.chat_jid}, {self.lid}",
        )

    def test_empty_matches_are_reported_as_timeout(self):
        self.response.json.return_value.update(status="matched", timed_out=False)
        self.assertEqual(
            whatsapp.wait_for_messages(),
            "No new messages received before timeout (300s). Watched chats: all chats",
        )

    def test_timeout_falls_back_to_requested_chats(self):
        self.assertEqual(
            whatsapp.wait_for_messages(chat_jids=[self.chat_jid], timeout_seconds=1),
            f"No new messages received before timeout (1s). Watched chats: {self.chat_jid}",
        )

    def test_request_uses_bridge_url_bearer_payload_and_socket_timeout(self):
        payload = {
            "chat_jids": [self.chat_jid, self.lid],
            "after": "2026-12-18T17:00:00-03:00",
            "after_message_id": "CURSOR",
            "debounce_seconds": 0,
            "timeout_seconds": 3600,
            "include_from_me": True,
            "limit": 50,
        }
        with (
            patch.object(whatsapp, "WHATSAPP_API_BASE_URL", "http://bridge.test:8081/api"),
            patch.object(whatsapp, "WHATSAPP_API_AUTH_TOKEN", "fixture-token"),
        ):
            whatsapp.wait_for_messages(**payload)

        self.post.assert_called_once_with(
            "http://bridge.test:8081/api/events/wait",
            json=payload,
            headers={"Authorization": "Bearer fixture-token"},
            timeout=3615,
        )

    def test_bounds_are_rejected_before_http(self):
        for field, value in (
            ("timeout_seconds", 0), ("timeout_seconds", 9999),
            ("debounce_seconds", -1), ("debounce_seconds", 500),
            ("limit", 0), ("limit", 100),
            ("chat_jids", [f"{i}@lid" for i in range(51)]),
        ):
            with self.subTest(field=field, value=value), self.assertRaisesRegex(ValueError, field):
                whatsapp.wait_for_messages(**{field: value})

        self.post.assert_not_called()

    def test_blank_chat_jid_is_rejected_before_it_can_watch_all_chats(self):
        with self.assertRaisesRegex(ValueError, "chat_jids"):
            whatsapp.wait_for_messages(chat_jids=[" "])
        self.post.assert_not_called()

    def test_old_bridge_reports_upgrade(self):
        self.response.status_code = 404
        self.assertRegex(whatsapp.wait_for_messages(), r"(?i)update or recompile.*?/api/events/wait")
        self.response.json.assert_not_called()

    def test_exhausted_watchers_are_reported(self):
        self.response.status_code = 429
        self.assertRegex(whatsapp.wait_for_messages(), r"(?i)active watcher limit")
        self.response.json.assert_not_called()

    def test_socket_timeout_is_a_bridge_failure(self):
        self.post.side_effect = requests.Timeout
        with self.assertRaisesRegex(whatsapp.BridgeError, "Bridge request timed out"):
            whatsapp.wait_for_messages()

    def test_mcp_tool_is_read_only_and_calls_the_bridge_in_both_modes(self):
        async def run_inline(func, *args, **kwargs):
            return func(*args, **kwargs)

        for env in ({}, {"MCP_READONLY": "true"}):
            with self.subTest(env=env):
                mod = load_main(**env)
                tools = {tool.name: tool for tool in asyncio.run(mod.mcp.list_tools())}
                self.assertTrue(tools["wait_for_messages"].annotations.readOnlyHint)
                self.post.reset_mock()

                with patch.object(mod.asyncio, "to_thread", side_effect=run_inline):
                    result = asyncio.run(mod.mcp.call_tool("wait_for_messages", {"timeout_seconds": 1}))

                self.assertEqual(result[0].text, "No new messages received before timeout (1s). Watched chats: all chats")
                self.post.assert_called_once()
                self.assertEqual(self.post.call_args.kwargs["json"], {
                    "chat_jids": None,
                    "after": None,
                    "after_message_id": None,
                    "debounce_seconds": 15,
                    "timeout_seconds": 1,
                    "include_from_me": False,
                    "limit": 20,
                })
