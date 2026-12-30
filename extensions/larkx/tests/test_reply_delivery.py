"""Owner-only, per-request top-level delivery for ordinary group /agent answers."""
import os
import sys
import tempfile
import time
import unittest
from concurrent.futures import ThreadPoolExecutor
from unittest import mock

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "src"))
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

from test_agent import ChannelHub  # noqa: E402
from test_connector import ME, Backend, message  # noqa: E402

from larkx_persona.command_routes import normalize_command_threads  # noqa: E402
from larkx_persona.connector import AGENT_SUFFIX, Connector  # noqa: E402
from larkx_persona.agent_trusted import normalize_agent_trusted_rules  # noqa: E402
from larkx_persona.reply_delivery import (  # noqa: E402
    DELIVERY_CHAT, DELIVERY_THREAD, requests_chat_delivery, strip_leading_direct_marker,
)
from larkx_persona.store import Store  # noqa: E402
from larkx_persona.wire import RpcError  # noqa: E402


class ReplyDeliveryIntentTest(unittest.TestCase):
    def test_explicit_owner_phrases(self):
        phrases = (
            "直接回复", "请直接回复并总结", "直接发到群里", "直接发群里",
            "直接回复不要超过一百字",
            "把消息发到群里", "发到群里来", "发到主消息流", "发到主时间线", "发到群主时间线",
            "普通消息回复", "不要开话题", "请不要开话题", "别开话题", "不要新开话题", "不要用话题回复",
            "reply directly in chat", "Please respond directly in the chat.",
            "post directly in chat", "send it directly in chat", "top-level message",
            "reply in the main chat", "post to the main timeline", "regular chat reply",
            "not in a thread", "without a thread", "do not open a thread",
            "Instead of a thread, reply directly in chat",
        )
        for text in phrases:
            with self.subTest(text=text):
                self.assertTrue(requests_chat_delivery(text))

    def test_task_clauses_after_an_explicit_delivery_instruction_are_not_questions_about_it(self):
        phrases = (
            "请说明情况并直接回复",
            "请解释这个报错后直接回复",
            "请说明情况后直接回复",
            "解释后再直接回复",
            "直接回复：明天开会吗？",
            "帮我解释下这个报错，直接回复到群里",
            "直接回复，今天要开会吗？",
            "直接回复到群里，这个报错是什么意思？",
            "reply directly in the main chat: is the release ready?",
            "Reply directly in chat, then explain whether the build passed.",
        )
        for text in phrases:
            with self.subTest(text=text):
                self.assertTrue(requests_chat_delivery(text))

    def test_meta_questions_and_negations_stay_threaded_after_clause_boundaries(self):
        phrases = (
            "直接回复是什么意思？",
            "怎么才能直接回复？",
            "能直接回复吗？",
            "请说明直接回复后再处理",
            "能直接回复吗？另外，报错如下",
            "解释一下直接回复的规则",
            "直接回复功能怎么配置？",
            "直接回复：这个功能怎么用？",
            "直接回复：这个词是什么意思？",
            "直接回复：如何操作？",
            "直接回复：怎么操作？",
            "直接回复：怎么配置？",
            "直接回复：怎么触发？",
            "直接回复：原理是什么？",
            "直接回复：机制是什么？",
            "直接回复：可以吗？",
            "直接回复：是否支持？",
            "直接回复，是否可以？",
            "直接回复：what does it mean?",
            "直接回复：how does it work?",
            "reply directly in chat: is it allowed?",
            "reply directly in chat: can I use this?",
            "不要直接回复，先查证",
            "别直接回复",
            "不要发到群里",
            "how does reply in the main chat work?",
            "can you post directly in the main chat?",
            "What does reply directly in chat mean?",
            "Please do not reply directly in chat.",
        )
        for text in phrases:
            with self.subTest(text=text):
                self.assertFalse(requests_chat_delivery(text))

    def test_meta_words_without_question_context_do_not_block_delivery(self):
        phrases = (
            "直接回复，总结一下当前配置。",
            "直接回复：把规则发我。",
        )
        for text in phrases:
            with self.subTest(text=text):
                self.assertTrue(requests_chat_delivery(text))

    def test_terminal_question_mark_without_task_separator_is_detected(self):
        self.assertFalse(requests_chat_delivery("Is reply directly in chat allowed?"))
        self.assertTrue(requests_chat_delivery("Reply directly in chat."))

    def test_postposed_enablement_questions_stay_threaded(self):
        phrases = (
            "直接回复，如何开启？",
            "直接回复：怎么启用？",
            "reply directly in chat, how to enable?",
        )
        for text in phrases:
            with self.subTest(text=text):
                self.assertFalse(requests_chat_delivery(text))

    def test_broad_words_negations_questions_and_quoted_examples_stay_threaded(self):
        phrases = (
            "", "回复", "群里", "发到群里", "普通消息", "reply", "reply in chat", "post in the group",
            "do not reply", "not in the group", "请不要直接发到群里", "不要直接回复", "别直接发到群里",
            "避免直接回复", "我不想让你直接发到群里", "不要把消息发到群里",
            "不要直接回复，先查证", "不要直接回复，直接给出结论", "并非不要开话题",
            "Do not reply directly in chat", "Please don't post directly in chat",
            "Never use a top-level message", "avoid replying directly in chat",
            "如何开启直接回复", "直接回复功能怎么配置", "怎样才能普通消息回复",
            "如何不要开话题", "Do you know how to reply directly in chat?",
            "How do I post directly in chat?", "What is a top-level message?",
            "Can you explain what a top-level message is?",
            "What does top-level message mean?",
            "What does the phrase 'reply directly in chat' mean?",
            "我想知道直接回复怎么设置", "请问普通消息回复是什么意思",
            "解释一下直接回复", "说明普通消息回复怎么用",
            "Explain 'reply directly in chat', but only as an example",
            'Explain "post directly in chat" as an example',
            "他说'reply directly in chat'只是例子",
            "``reply directly in chat``",
            "解释一下「直接回复」这个说法",
            "```\n/agent --direct example\n```",
            "行内代码 `reply directly in chat` 是什么意思",
            "引用里说“直接回复”，但只是示例", '文档写了 "reply directly in chat"，解释一下',
            "代码 `--direct` 是什么意思", "/agent 总结一下",
        )
        for text in phrases:
            with self.subTest(text=text):
                self.assertFalse(requests_chat_delivery(text))

    def test_real_owner_short_commands_still_match(self):
        for text in ("直接回复", "欢迎下新同学，把消息发到群里来"):
            with self.subTest(text=text):
                self.assertTrue(requests_chat_delivery(text))
        for text in ("--direct 总结", "--direct welcome everyone"):
            cleaned, present = strip_leading_direct_marker(text)
            self.assertTrue(present)
            self.assertFalse(requests_chat_delivery(cleaned))

    def test_direct_marker_is_only_leading_and_is_removed_from_prompt(self):
        self.assertEqual(strip_leading_direct_marker(" --direct   总结"), ("总结", True))
        self.assertEqual(strip_leading_direct_marker("--direct\n总结"), ("总结", True))
        self.assertEqual(strip_leading_direct_marker("总结 --direct"), ("总结 --direct", False))
        self.assertEqual(strip_leading_direct_marker("--directly 总结"), ("--directly 总结", False))
        self.assertFalse(requests_chat_delivery("总结 --direct"))


class ReplyDeliveryRuntimeTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        self.db_path = os.path.join(self.dir.name, "x.db")
        self.backend = Backend()
        self.backend.is_thread_chat = lambda chat: False
        self.hub = ChannelHub()
        self.store = Store(self.db_path)
        self.c = Connector(self.backend, self.store, self.hub)
        self.c._ready.set()
        self.backend.poll = "done"
        self.assertTrue(self.c.login_step({"step": "scan"})["done"])
        self.addCleanup(self.c.close)
        self.counter = 0

    def receive(self, text, *, mid=None, chat="g1", position=1, kind="group", sender=ME, **kwargs):
        self.counter += 1
        mid = mid or ("req-%d" % self.counter)
        self.hub.got.clear()
        m = message(mid, chat, position, kind=kind, sender=sender, text=text, **kwargs)
        self.c._on_live(m)
        self.assertTrue(self.hub.got.wait(2), "nothing was handed to the hub")
        return mid, self.hub.received[-1]["message"]

    def answer(self, mid, *, ref=None, text="Done", **extra):
        params = {"ref": ref or ("answer-" + mid), "text": text, "kind": "answer", "reply_to": mid, **extra}
        return self.c.channel_send(params)

    def assert_top_level(self, mid, *, text=None):
        call = self.backend.sent_calls[-1]
        self.assertEqual(call["chat"], "g1")
        self.assertIsNone(call["root"])
        self.assertFalse(call["reply_in_thread"])
        self.assertFalse(call["at_all"])
        self.assertNotIn("plain_reply_to", call)
        if text is not None:
            self.assertEqual(call["text"], text)
        saved = self.store.agent_delivery_mode(mid)
        self.assertEqual(saved["delivery_mode"], DELIVERY_CHAT)
        self.assertEqual(saved["account"], ME)
        self.assertEqual(saved["chat"], "g1")
        self.assertEqual(saved["sender"], ME)

    def test_agent_and_buddy_direct_markers_are_stripped_and_send_unanchored_once(self):
        for prefix, command, mid in (("/agent", "/agent --direct summarize", "agent-direct"),
                                     ("/buddy", "/buddy --direct 总结", "buddy-direct")):
            with self.subTest(prefix=prefix):
                self.c.prefix = prefix
                _, handed = self.receive(command, mid=mid)
                expected = "summarize" if prefix == "/agent" else "总结"
                self.assertEqual(handed["text"], expected)
                with mock.patch.object(self.backend, "send", wraps=self.backend.send) as send:
                    self.answer(mid)
                    send.assert_called_once()
                    self.assertIsNone(send.call_args.args[2])
                    self.assertNotIn("plain_reply_to", send.call_args.kwargs)
                self.assert_top_level(mid, text="Done\n\n" + AGENT_SUFFIX)

                before = len(self.backend.sent)
                self.answer(mid)
                self.c.channel_reply({"ref": "answer-" + mid, "text": "Done", "kind": "answer", "reply_to": mid})
                self.assertEqual(len(self.backend.sent), before)

                self.c.channel_reply({"ref": "later-" + mid, "text": "Later", "kind": "answer", "reply_to": mid})
                later = self.backend.sent_calls[-1]
                self.assertEqual(later["root"], mid)
                self.assertTrue(later["reply_in_thread"])

    def test_default_and_model_supplied_delivery_fields_never_opt_in(self):
        mid, _ = self.receive("/agent ordinary question", mid="default")
        self.answer(mid, delivery_mode="chat", root=None, reply_in_thread=False)
        call = self.backend.sent_calls[-1]
        self.assertEqual(call["root"], "default")
        self.assertTrue(call["reply_in_thread"])

        marker_mid, handed = self.receive("/agent summarize --direct", mid="late-marker")
        self.assertEqual(handed["text"], "summarize --direct")
        self.answer(marker_mid)
        self.assertEqual(self.backend.sent_calls[-1]["root"], "late-marker")

    def test_quoted_message_and_history_cannot_opt_in(self):
        self.c.on_message(message("quoted-owner", "g1", 1, kind="group", sender=ME, text="直接发到群里"))
        self.c.on_message(message("history-owner", "g1", 2, kind="group", sender=ME, text="普通消息回复"))
        mid, handed = self.receive("/agent summarize current request", mid="quoted-current", position=3,
                                   parent="quoted-owner")
        self.assertIn("直接发到群里", handed["forward"])
        self.assertEqual(self.store.agent_delivery_mode(mid)["delivery_mode"], "thread")
        self.answer(mid)
        self.assertEqual(self.backend.sent_calls[-1]["root"], mid)
        self.assertTrue(self.backend.sent_calls[-1]["reply_in_thread"])

    def test_information_question_and_single_quote_example_stay_threaded_at_runtime(self):
        for index, text in enumerate((
            "/agent Can you explain what a top-level message is?",
            "/agent Explain 'reply directly in chat', but only as an example",
        )):
            with self.subTest(text=text):
                mid, _ = self.receive(text, mid="informational-%d" % index, position=index + 1)
                self.assertEqual(self.store.agent_delivery_mode(mid)["delivery_mode"], "thread")
                self.answer(mid, ref="informational-ref-%d" % index)
                call = self.backend.sent_calls[-1]
                self.assertEqual(call["root"], mid)
                self.assertTrue(call["reply_in_thread"])

    def test_render_preflight_identity_failure_releases_claim_and_same_ref_can_retry(self):
        mid, _ = self.receive("/agent --direct render", mid="render-identity")
        key = "channel:render-ref"
        original = self.store.agent_delivery_mode(mid)
        with self.store._lock:
            self.store._db.execute("UPDATE agent_delivery_modes SET account = 'other' WHERE request = ?", (mid,))
            self.store._db.commit()

        def render():
            return {"post": {"title": "Done", "content": []}}

        with mock.patch.object(self.c, "_send_rendered") as send_rendered:
            with self.assertRaises(RpcError):
                self.c._channel_out(
                    key, "g1", "**Done**", None, account=ME, render=render,
                    top_level=True, verify_top_level=lambda: self.c._verify_top_level_delivery(mid, "g1", ME),
                )
            send_rendered.assert_not_called()
        self.assertEqual(self.backend.sent, [])
        row = self.store._one("SELECT owner, result FROM sends WHERE key = ?", key)
        self.assertIsNone(row["owner"])
        self.assertIsNone(row["result"])

        with self.store._lock:
            self.store._db.execute("UPDATE agent_delivery_modes SET account = ? WHERE request = ?",
                                   (original["account"], mid))
            self.store._db.commit()
        with mock.patch.object(self.c, "_send_rendered", return_value="rendered-id") as send_rendered:
            out = self.c._channel_out(
                key, "g1", "**Done**", None, account=ME, render=render,
                top_level=True, verify_top_level=lambda: self.c._verify_top_level_delivery(mid, "g1", ME),
            )
        self.assertEqual(out, {"message_id": "rendered-id"})
        send_rendered.assert_called_once()
        self.assertEqual(self.store.send_result(key), "rendered-id")

    def test_render_unknown_result_keeps_the_claim(self):
        mid, _ = self.receive("/agent --direct render-unknown", mid="render-unknown")
        key = "channel:render-unknown-ref"

        def render():
            return {"post": {"title": "Done", "content": []}}

        with mock.patch.object(self.c, "_send_rendered", side_effect=RpcError("unknown")):
            with self.assertRaises(RpcError):
                self.c._channel_out(
                    key, "g1", "Done", None, account=ME, render=render,
                    top_level=True, verify_top_level=lambda: self.c._verify_top_level_delivery(mid, "g1", ME),
                )
        row = self.store._one("SELECT owner, result FROM sends WHERE key = ?", key)
        self.assertIsNotNone(row["owner"])
        self.assertIsNone(row["result"])

    def test_natural_language_and_existing_topic_or_quote(self):
        cases = (
            ("/agent 直接回复：结论已确认", "nl-direct", 1, "", False),
            ("/agent 不要开话题，发到群里", "no-topic", 2, "", False),
            ("/agent reply directly in chat", "en-direct", 3, "", False),
            ("/agent 直接发到群里", "inside-topic", -1, "topic-root", True),
        )
        for text, mid, position, root, in_topic in cases:
            with self.subTest(mid=mid):
                self.receive(text, mid=mid, position=position, root=root, in_topic=in_topic)
                self.answer(mid)
                self.assert_top_level(mid)

        quoted, _ = self.receive("/agent 普通消息回复", mid="quoted", position=4, root="other-root")
        self.assertFalse(self.store.message(quoted)["in_topic"])
        self.answer(quoted)
        self.assertIsNone(self.backend.sent_calls[-1]["root"])

    def test_explicit_turn_wins_over_global_and_command_thread_defaults(self):
        self.c.reply_in_thread = False
        self.c.command_threads = normalize_command_threads(
            ['{"command":"/work","reply_in_thread":true}'], "/agent",
        )
        mid, _ = self.receive("/work --direct plan", mid="command-on")
        self.answer(mid)
        self.assert_top_level(mid)
        saved = self.store.agent_delivery_mode(mid)
        self.assertIn("--direct", saved["source_text"])

        self.c.command_threads += normalize_command_threads(
            ['{"command":"/ops","reply_in_thread":false}'], "/agent",
        )
        mid, _ = self.receive("/ops 直接回复 plan", mid="command-off")
        self.answer(mid)
        self.assert_top_level(mid)

        default_mid, _ = self.receive("/work plan", mid="command-default")
        self.answer(default_mid)
        self.assertEqual(self.backend.sent_calls[-1]["root"], "command-default")
        self.assertTrue(self.backend.sent_calls[-1]["reply_in_thread"])

    def test_command_reset_flag_direct_is_not_a_top_level_delivery_marker(self):
        self.c.reply_in_thread = True
        self.c.command_threads = normalize_command_threads(
            ['{"command":"/work","mode":"per_chat_ttl","group":"projects","reset_flag":"--direct"}'],
            "/agent",
        )
        self.receive("/work plan", mid="direct-reset-old")
        second, handed = self.receive("/work --direct plan", mid="direct-reset-new", position=2)
        self.assertEqual(handed["text"], "plan")
        current_thread = self.store._one(
            "SELECT thread FROM command_threads WHERE command_group = ? AND chat = ?",
            "cmd:projects", "g1",
        )["thread"]
        self.assertEqual(current_thread, "cmd:projects:g1:direct-reset-new")
        self.assertEqual(self.store.agent_delivery_mode(second)["delivery_mode"], DELIVERY_THREAD)
        _, followup = self.receive("/work continue", mid="direct-reset-followup", position=3)
        self.assertEqual(followup["thread"], "cmd:projects:g1:direct-reset-new")
        self.answer(second)
        call = self.backend.sent_calls[-1]
        self.assertEqual(call["root"], second)
        self.assertTrue(call["reply_in_thread"])

    def test_command_reset_direct_does_not_block_natural_language_delivery(self):
        self.c.reply_in_thread = True
        self.c.command_threads = normalize_command_threads(
            ['{"command":"/work","mode":"per_chat_ttl","group":"projects","reset_flag":"--direct"}'],
            "/agent",
        )
        cases = (
            ("/work 请说明情况并直接回复", "explain-and-direct"),
            ("/work 直接回复：明天开会吗？", "direct-with-task-question"),
        )
        for text, mid in cases:
            with self.subTest(text=text):
                _, handed = self.receive(text, mid=mid, position=2)
                self.assertEqual(handed["text"], text[len("/work "):])
                self.answer(mid)
                self.assert_top_level(mid)

    def test_other_command_reset_flag_and_direct_marker_can_both_apply(self):
        self.c.reply_in_thread = True
        self.c.command_threads = normalize_command_threads(
            ['{"command":"/work","mode":"per_chat_ttl","group":"projects","reset_flag":"--new"}'],
            "/agent",
        )
        cases = (
            ("/work --new --direct plan", "direct-before-reset"),
            ("/work --direct --new plan", "direct-after-reset"),
        )
        for text, mid in cases:
            with self.subTest(text=text):
                _, handed = self.receive(text, mid=mid, position=2)
                self.assertEqual(handed["text"], "plan")
                self.answer(mid)
                self.assert_top_level(mid)

    def test_topic_group_and_dm_keep_their_original_placement(self):
        self.backend.is_thread_chat = lambda chat: chat == "g_topic"
        mid, _ = self.receive("/agent --direct post here", mid="topic-group", chat="g_topic")
        self.answer(mid)
        call = self.backend.sent_calls[-1]
        self.assertEqual(call["root"], "topic-group")
        self.assertTrue(call["reply_in_thread"])

        existing, _ = self.receive("/agent 直接回复", mid="topic-followup", chat="g_topic",
                                    position=8, root="topic-root")
        self.answer(existing)
        self.assertEqual(self.backend.sent_calls[-1]["root"], "topic-root")
        self.assertTrue(self.backend.sent_calls[-1]["reply_in_thread"])

        dm, _ = self.receive("/agent --direct private", mid="dm-direct", chat="c_dm", kind="dm")
        self.answer(dm)
        call = self.backend.sent_calls[-1]
        self.assertEqual(call["root"], "dm-direct")
        self.assertTrue(call["reply_in_thread"])

    def test_unknown_group_mode_fails_closed(self):
        mid, _ = self.receive("/agent --direct uncertain", mid="unknown-mode")
        with self.store._lock:
            self.store._db.execute("UPDATE chats SET kind = 'unknown' WHERE id = 'g1'")
            self.store._db.commit()
        self.answer(mid)
        self.assertEqual(self.backend.sent_calls[-1]["root"], "unknown-mode")
        self.assertTrue(self.backend.sent_calls[-1]["reply_in_thread"])

    def test_mentions_suffix_literal_at_all_and_idempotency_are_preserved(self):
        self.backend.members["g1"] = [{"id": "7001", "name": "小明", "real_name": "小明", "kind": "user"}]
        mid, _ = self.receive("/agent --direct 通知小明", mid="mentions")
        self.answer(mid, text="@小明 已完成；@所有人 仅为文字")
        call = self.backend.sent_calls[-1]
        self.assertIsNone(call["root"])
        self.assertFalse(call["reply_in_thread"])
        self.assertEqual(call["mentions"], [{"id": "7001", "name": "小明"}])
        self.assertFalse(call["at_all"])
        self.assertIn("@所有人 仅为文字", call["text"])
        self.assertTrue(call["text"].endswith(AGENT_SUFFIX))
        before = len(self.backend.sent_calls)
        self.answer(mid)
        self.assertEqual(len(self.backend.sent_calls), before)

        markdown_mid, _ = self.receive("/agent --direct markdown", mid="markdown-direct", position=2)
        markdown = "**结论**\n\n- 已完成\n- 无重复消息"
        self.answer(markdown_mid, text=markdown)
        self.assertIsNone(self.backend.sent_calls[-1]["root"])
        self.assertTrue(self.backend.sent_calls[-1]["text"].startswith(markdown + "\n\n"))

    def test_restart_and_message_edits_do_not_change_the_inbound_decision(self):
        direct, _ = self.receive("/agent --direct original", mid="edited-direct")
        ordinary, _ = self.receive("/agent ordinary", mid="edited-ordinary", position=2)
        self.store.update_message_text(direct, "/agent now ordinary")
        self.store.update_message_text(ordinary, "/agent 直接发到群里")

        self.c.close()
        reopened_store = Store(self.db_path)
        self.addCleanup(reopened_store.close)
        reopened = Connector(self.backend, reopened_store, self.hub)
        reopened._ready.set()
        self.assertTrue(reopened.login_step({"step": "scan"})["done"])
        self.addCleanup(reopened.close)

        reopened.channel_send({"ref": "restart-direct", "text": "Top", "kind": "answer", "reply_to": direct})
        self.assertIsNone(self.backend.sent_calls[-1]["root"])
        reopened.channel_send({"ref": "restart-ordinary", "text": "Thread", "kind": "answer", "reply_to": ordinary})
        self.assertEqual(self.backend.sent_calls[-1]["root"], ordinary)
        self.assertTrue(self.backend.sent_calls[-1]["reply_in_thread"])

    def test_concurrent_retries_with_the_same_ref_send_once(self):
        mid, _ = self.receive("/agent --direct concurrent", mid="concurrent")
        params = {"ref": "same-ref", "text": "Only once", "kind": "answer", "reply_to": mid}
        with ThreadPoolExecutor(max_workers=2) as pool:
            futures = [pool.submit(self.c.channel_send, dict(params)) for _ in range(2)]
            outcomes = []
            for future in futures:
                try:
                    outcomes.append(future.result(timeout=5))
                except RpcError as error:
                    self.assertIn("不要重发", str(error))
                    outcomes.append("in-flight")
        self.assertIn({"message_id": "m_new"}, outcomes)
        self.assertEqual(len(self.backend.sent), 1)
        self.assertIsNone(self.backend.sent_calls[0]["root"])
        self.assertEqual(self.answer(mid, ref="same-ref", text="Only once"), {"message_id": "m_new"})
        self.assertEqual(len(self.backend.sent), 1)

    def test_durable_identity_mismatches_and_signed_out_send_are_rejected(self):
        mid, _ = self.receive("/agent --direct verify", mid="identity")
        original = self.store.agent_delivery_mode(mid)
        for field, value in (("account", "other-account"), ("chat", "other-chat"), ("sender", "other-user")):
            with self.subTest(field=field):
                with self.store._lock:
                    self.store._db.execute(
                        "UPDATE agent_delivery_modes SET %s = ? WHERE request = ?" % (field,), (value, mid),
                    )
                    self.store._db.commit()
                with self.assertRaises(RpcError):
                    self.answer(mid, ref="bad-" + field)
                self.assertEqual(len(self.backend.sent), 0)
                with self.store._lock:
                    self.store._db.execute(
                        "UPDATE agent_delivery_modes SET %s = ? WHERE request = ?" % (field,),
                        (original[field], mid),
                    )
                    self.store._db.commit()

        with mock.patch.object(self.c, "_signed_in", False):
            with self.assertRaises(RpcError):
                self.answer(mid, ref="signed-out")
        self.assertEqual(self.backend.sent, [])

    def test_guest_path_ignores_an_injected_owner_delivery_record(self):
        guest = "u_guest"
        mid = "guest-request"
        self.c.on_message(message(mid, "g1", 8, kind="group", sender=guest, text="/agent --direct answer"))
        self.store.register_guest_request(mid, "g1", guest, time.time(), account=ME)
        # Even a malformed/forged durable row cannot route the guest through the owner branch.
        self.store.record_agent_delivery_mode(
            mid, account=ME, chat="g1", sender=guest, mode=DELIVERY_CHAT, source_text="/agent --direct answer",
        )
        self.answer(mid, ref="guest-answer")
        call = self.backend.sent_calls[-1]
        self.assertEqual(call["root"], mid)
        self.assertFalse(call["reply_in_thread"])
        self.assertEqual(self.store.agent_delivery_mode(mid)["sender"], guest)

    def test_trusted_non_owner_cannot_enable_top_level_delivery(self):
        trusted = "u_trusted_delivery"
        self.c.trusted_rules = normalize_agent_trusted_rules([
            {"sender_id": trusted, "scope": "group", "prefixes": "/agent"},
        ])
        mid, handed = self.receive("/agent --direct trusted request", mid="trusted-request", sender=trusted)
        self.assertEqual(handed["text"], "--direct trusted request")
        self.assertIsNone(self.store.agent_delivery_mode(mid))
        self.answer(mid)
        call = self.backend.sent_calls[-1]
        self.assertEqual(call["root"], mid)
        self.assertTrue(call["reply_in_thread"])

        # A forged row does not transfer owner privileges either.
        self.store.record_agent_delivery_mode(
            mid, account=ME, chat="g1", sender=ME, mode=DELIVERY_CHAT, source_text="/agent --direct trusted request",
        )
        before = len(self.backend.sent)
        self.answer(mid, ref="trusted-forged")
        self.assertEqual(len(self.backend.sent), before + 1)
        self.assertEqual(self.backend.sent_calls[-1]["root"], mid)
        self.assertTrue(self.backend.sent_calls[-1]["reply_in_thread"])


if __name__ == "__main__":
    unittest.main()
