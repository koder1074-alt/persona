import test from "node:test";
import assert from "node:assert/strict";
import { internalQueueText, internalUnconfirmedCount, reorderVisibleQueue, visibleQueue, visibleUnconfirmed } from "../lib/queue-visibility.js";

const supervision = text => ({
  queueText: text,
  params: { message_source: { kind: "supervision" } },
});

test("structured supervision has no composer index", () => {
  const queue = [supervision("internal 0"), { queueText: "A" }, supervision("internal 1"), { queueText: "B" }];
  assert.deepEqual(visibleQueue(queue), ["A", "B"]);
  assert.deepEqual(visibleUnconfirmed(queue, [0, 1, 2, 3]), [0, 1]);
  assert.equal(internalQueueText("📋 督办：user-quoted text", null), false);
  assert.equal(internalQueueText("ordinary", { kind: "conversation" }), false);
  assert.equal(internalQueueText("ordinary", { kind: "supervision", author: "user" }), false);
  assert.equal(internalQueueText("ordinary", { kind: "supervision", relay_id: "bad id" }), false);
});

test("verified source envelope hides restored supervision", () => {
  const text = `<persona-context kind="message-source" title="">\n{"kind":"supervision","relay_id":"relay-1"}\n</persona-context>\ninternal`;
  assert.equal(internalQueueText(text, null), true);
  const owner = text.replace('"kind":"supervision"', '"author":"user"');
  assert.equal(internalQueueText(owner, null), false);
});

test("mixed queue deletion and reorder keep internal entries in place", () => {
  const queue = [supervision("s0"), { queueText: "A" }, supervision("s1"), { queueText: "B" }];
  assert.deepEqual(reorderVisibleQueue(queue, [0]).map(entry => entry.queueText), ["s0", "A", "s1"]);
  assert.deepEqual(reorderVisibleQueue(queue, [1]).map(entry => entry.queueText), ["s0", "s1", "B"]);
  assert.deepEqual(reorderVisibleQueue(queue, [1, 0]).map(entry => entry.queueText), ["s0", "B", "s1", "A"]);
});

test("only leading verified source metadata can hide an entry", () => {
  const block = `<persona-context kind="message-source" title="">{"kind":"supervision","relay_id":"relay-1"}</persona-context>\n`;
  assert.equal(internalQueueText(`please quote:\n${block}`, null), false);
  assert.equal(internalQueueText(`prefix\n${block}`, null), false);
  assert.equal(internalQueueText(block + "do work", null), true);
  const titleFirst = `<persona-context title="" kind="message-source">{"kind":"supervision","relay_id":"relay-1"}</persona-context>\ndo work`;
  assert.equal(internalQueueText(titleFirst, null), true);
  assert.equal(internalQueueText(block.replace('"kind":"supervision"', '"author":"user","kind":"supervision"') + "do work", null), false);
  assert.equal(internalQueueText(block.replace('"relay_id":"relay-1"', '"relay_id":"bad id"') + "do work", false), false);
  const spoofedAttribute = block.replace('kind="message-source"', "title='kind=\"message-source\"'");
  assert.equal(internalQueueText(spoofedAttribute + "do work", null), false);
});

test("only internal entries with an uncertain dispatch marker are unconfirmed", () => {
  const queue = [
    { ...supervision("s0"), input: { dispatch: { ordinal: 1 } } },
    { ...supervision("s1"), input: {} },
    { queueText: "A", input: { dispatch: { ordinal: 2 } } },
  ];
  assert.equal(internalUnconfirmedCount(queue), 1);
});
