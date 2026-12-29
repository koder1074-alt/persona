"""Explicit group @all sends and edits: validation, preview and confirmation."""
import os
import sys
import tempfile
import unittest

TESTS = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, TESTS)
sys.path.insert(0, os.path.join(TESTS, "..", "src"))

from test_connector import Backend, Hub, ME, message  # noqa: E402
from larkx_persona.connector import ACTIONS, SEND_SCHEMA, Connector  # noqa: E402
from larkx_persona.store import Store  # noqa: E402
from larkx_persona.wire import RpcError  # noqa: E402


class AtAllConnectorTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        self.backend = Backend()
        self.c = Connector(self.backend, Store(os.path.join(self.dir.name, "x.db")), Hub())
        self.addCleanup(self.c.close)
        self.c._ready.set()
        self.c._signed_in = True
        self.c._account_id = ME
        self.backend.chats = {"g1": {"kind": "group", "type": 2}, "c1": {"kind": "dm", "type": 1}}
        self.c.on_message(message("g0", "g1", 1, sender=ME, text="old", kind="group"))
        self.c.on_message(message("d0", "c1", 1, text="hi", kind="dm"))

    def describe(self, name, args):
        return self.c.actions_describe({"name": name, "args": args})

    def do(self, name, args, request_id="r1"):
        return self.c.actions_do({"name": name, "args": args, "request_id": request_id})

    def test_send_and_edit_declare_an_explicit_boolean(self):
        self.assertIn("at_all", SEND_SCHEMA["properties"])
        self.assertEqual(SEND_SCHEMA["properties"]["at_all"]["type"], "boolean")
        actions = {a["name"]: a for a in ACTIONS}
        self.assertIn("at_all", actions["larkx_send"]["input_schema"]["properties"])
        self.assertIn("at_all", actions["larkx_edit"]["input_schema"]["properties"])
        self.assertNotIn("at_all", actions["larkx_send_dm"]["input_schema"]["properties"])

    def test_group_send_preview_and_execution_show_one_at_all_prefix(self):
        args = {"chat": "g1", "text": "周五维护"}
        card = self.describe("larkx_send", dict(args, at_all=True))
        self.assertIn("@所有人", card["summary"])
        self.assertIn("全体成员", card["summary"])
        self.assertIn("Notify everyone", card["summary"])
        self.assertIn("全員に通知", card["summary"])
        self.assertEqual(card["preview"]["body"], "@所有人 周五维护")
        self.assertIn("所有人", card["preview"]["mentions"])

        self.do("larkx_send", dict(args, at_all=True))
        sent = self.backend.sent_calls[-1]
        self.assertEqual(sent["text"], "@所有人 周五维护")
        self.assertTrue(sent["at_all"])

    def test_existing_localized_at_all_is_reused_not_duplicated(self):
        for written in ("@All 请注意", "@所有人 请注意"):
            with self.subTest(written=written):
                card = self.describe("larkx_send", {"chat": "g1", "text": written, "at_all": True})
                self.assertEqual(card["preview"]["body"], "@所有人 请注意")
                self.assertEqual(card["summary"].count("📣"), 1)
                self.assertIn("全体成员", card["summary"])

    def test_at_all_and_named_mentions_coexist(self):
        mentions = [{"id": "7001", "name": "小明"}]
        args = {"chat": "g1", "text": "@小明 请看", "mentions": mentions, "at_all": True}
        card = self.describe("larkx_send", args)
        self.assertEqual(card["preview"]["body"], "@所有人 @小明 请看")
        self.do("larkx_send", args)
        sent = self.backend.sent_calls[-1]
        self.assertEqual(sent["text"], "@所有人 @小明 请看")
        self.assertEqual(sent["mentions"], mentions)
        self.assertTrue(sent["at_all"])

    def test_plain_at_all_text_without_the_flag_is_unchanged_and_inert(self):
        self.do("larkx_send", {"chat": "g1", "text": "@所有人 请注意"})
        sent = self.backend.sent_calls[-1]
        self.assertEqual(sent["text"], "@所有人 请注意")
        self.assertFalse(sent["at_all"])

    def test_dm_and_send_dm_refuse_before_any_send(self):
        for name, args in (
            ("larkx_send", {"chat": "c1", "text": "hi", "at_all": True}),
            ("larkx_send_dm", {"user": "u_b", "text": "hi", "at_all": True}),
        ):
            with self.subTest(name=name):
                with self.assertRaisesRegex(RpcError, "群"):
                    self.describe(name, args)
                with self.assertRaisesRegex(RpcError, "群"):
                    self.do(name, args)
        self.assertEqual(self.backend.sent, [])

    def test_unknown_chat_and_non_boolean_values_fail_closed(self):
        with self.assertRaisesRegex(RpcError, "确认.*群|group"):
            self.describe("larkx_send", {"chat": "unknown", "text": "hi", "at_all": True})
        with self.assertRaisesRegex(RpcError, "布尔"):
            self.describe("larkx_send", {"chat": "g1", "text": "hi", "at_all": "yes"})
        with self.assertRaises(RpcError):
            self.do("larkx_send", {"chat": "g1", "text": "hi", "at_all": "yes"})
        self.assertEqual(self.backend.sent, [])

    def test_chat_lookup_failure_refuses_without_card_or_send(self):
        def fail(_chat):
            raise TimeoutError("lookup failed")
        self.backend.chat_info = fail
        with self.assertRaisesRegex(RpcError, "无法确认这是群聊"):
            self.describe("larkx_send", {"chat": "g1", "text": "hi", "at_all": True})
        with self.assertRaisesRegex(RpcError, "无法确认这是群聊"):
            self.do("larkx_send", {"chat": "g1", "text": "hi", "at_all": True})
        self.assertEqual(self.backend.sent, [])

    def test_group_edit_preview_and_execution_keep_the_confirmation_gate(self):
        args = {"chat": "g1", "message_id": "g0", "text": "更新后的公告", "at_all": True}
        card = self.describe("larkx_edit", args)
        self.assertIn("@所有人", card["summary"])
        self.assertEqual(card["preview"]["body"], "@所有人 更新后的公告")
        self.assertIn("所有人", card["preview"]["mentions"])
        result = self.do("larkx_edit", args)
        self.assertIn("已编辑", result["text"])
        self.assertEqual(self.backend.edits[-1]["text"], "@所有人 更新后的公告")
        self.assertTrue(self.backend.edits[-1]["at_all"])
        self.assertEqual(self.c.store.message("g0")["text"], "@所有人 更新后的公告")

    def test_dm_edit_refuses_at_all(self):
        self.c.on_message(message("d1", "c1", 2, sender=ME, text="old", kind="dm"))
        with self.assertRaisesRegex(RpcError, "群"):
            self.describe("larkx_edit", {"chat": "c1", "message_id": "d1", "text": "new", "at_all": True})
        self.assertFalse(hasattr(self.backend, "edits"))

    def test_reserved_all_named_mention_is_invalid_before_send_claim(self):
        args = {"chat": "g1", "text": "请看", "at_all": True,
                "mentions": [{"id": "7001", "name": "所有人"}]}
        with self.assertRaisesRegex(RpcError, "reserved|保留|at-all"):
            self.do("larkx_send", args, request_id="reserved-send")
        self.assertFalse(self.c.store.claimed("action:reserved-send"))
        self.assertEqual(self.backend.sent, [])

    def test_reserved_all_named_mention_is_invalid_before_edit_claim(self):
        args = {"chat": "g1", "message_id": "g0", "text": "请看", "at_all": True,
                "mentions": [{"id": "7001", "name": "所有人"}]}
        with self.assertRaisesRegex(RpcError, "reserved|保留|at-all"):
            self.do("larkx_edit", args, request_id="reserved-edit")
        self.assertFalse(self.c.store.claimed("action:reserved-edit"))
        self.assertFalse(hasattr(self.backend, "edits"))

    def test_completed_requests_replay_before_live_group_lookup(self):
        for name, args, request_id, result_text in (
            ("larkx_send", {"chat": "g1", "text": "重试", "at_all": True},
             "replay-send", "已发出（m_old）。"),
            ("larkx_edit", {"chat": "g1", "message_id": "g0", "text": "重试", "at_all": True},
             "replay-edit", "已编辑（g0）。"),
        ):
            with self.subTest(name=name):
                key = "action:" + request_id
                self.assertTrue(self.c.store.claim_send(key)[0])
                self.c.store.finish_send(key, result_text)

                def fail_lookup(_chat):
                    raise TimeoutError("temporary lookup failure")
                self.backend.chat_info = fail_lookup
                result = self.do(name, args, request_id=request_id)
                self.assertIn("g0" if name == "larkx_edit" else "m_old",
                              result.get("message_ref") or result["text"])
        self.assertEqual(self.backend.sent, [])
        self.assertFalse(hasattr(self.backend, "edits"))


if __name__ == "__main__":
    unittest.main()
