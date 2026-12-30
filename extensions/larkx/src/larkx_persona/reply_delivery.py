"""Deterministic per-request reply placement for owner ``/agent`` turns."""
from __future__ import annotations

import re
import unicodedata

DELIVERY_THREAD = "thread"
DELIVERY_CHAT = "chat"

_LEADING_MARKER = re.compile(r"^\s*--direct(?!\S)[ \t]*", re.IGNORECASE)
_CLAUSE_BREAKS = "。！？!?；;\n\r"
_PREFIX_BREAKS = _CLAUSE_BREAKS + "，,、：:"
_TASK_CONNECTORS = ("然后", "接着", "之后", "后", "再", "并")
_QUESTION_WORDS = (
    "什么", "怎么", "怎样", "如何", "哪", "哪些", "是否", "吗", "呢", "为什么",
    "what", "how", "why", "can", "could", "is", "are", "does", "do",
)

# Each expression describes an explicit delivery instruction, never a bare word such as
# "reply", "chat", or "group".
_CHINESE_PHRASES = (
    "直接回复",
    "直接发到群里",
    "直接发群里",
    "把消息发到群里",
    "发到群里来",
    "发到主消息流",
    "发到主时间线",
    "发到群主时间线",
    "普通消息回复",
    "不要开话题",
    "别开话题",
    "不开话题",
    "不要新开话题",
    "不要创建话题",
    "不要用话题回复",
    "不要话题回复",
    "不用开话题",
)

_ENGLISH_PHRASES = (
    r"\breply directly in (?:the )?chat\b",
    r"\brespond directly in (?:the )?chat\b",
    r"\bpost directly in (?:the )?chat\b",
    r"\bpost directly in (?:the )?main (?:chat|stream|timeline)\b",
    r"\breply directly in (?:the )?main (?:chat|stream|timeline)\b",
    r"\bsend (?:it|this|the (?:message|reply))?\s*directly (?:in|to) (?:the )?chat\b",
    r"\btop[- ]level (?:message|reply|response)\b",
    r"\breply (?:in|to) the main (?:chat|stream|timeline)\b",
    r"\bpost (?:in|to) the main (?:chat|stream|timeline)\b",
    r"\bregular (?:chat|main[- ]stream) (?:message|reply|response)\b",
    r"\bnot in a thread\b",
    r"\bwithout a thread\b",
    r"\bdo not (?:open|create|start|use) a thread\b",
    r"\bdon't (?:open|create|start|use) a thread\b",
)

_CHINESE_NEGATIONS = (
    "不要", "别", "不用", "请勿", "勿", "不想", "不是", "并非", "避免", "禁止", "不可以",
)
_ENGLISH_NEGATIONS = ("do not", "don't", "please don't", "never", "not", "avoid")

_CHINESE_QUESTION_PREFIXES = (
    "如何", "怎么", "怎样", "为什么", "我想知道", "想知道", "不知道", "什么意思", "哪些",
    "是否", "能不能", "可不可以", "告诉我一下", "请问", "解释", "说明",
)
_ENGLISH_QUESTION_PREFIXES = (
    "how to", "how do i", "how does", "how can i", "why should i", "what is", "what are", "what was",
    "what does", "what do", "what did", "can you explain", "could you explain",
    "can you", "could you", "would you explain", "please explain", "explain what", "explain how",
    "explain why",
    "i want to know", "i wonder", "do you know", "tell me about", "what's the meaning",
    "what is the meaning", "what does the phrase", "what does this phrase",
    "how to enable", "how do i enable", "how do i turn on", "how to turn on",
)

_QUOTE_CLOSE = {'"': '"', "‘": "’", "“": "”", "「": "」", "『": "』"}


def strip_leading_direct_marker(text):
    """Remove ``--direct`` only at the beginning of a command body.

    The marker is deliberately not searched for elsewhere: text in a code sample or a
    later sentence must not change delivery. Returns ``(cleaned_text, present)``.
    """
    raw = str(text or "")
    match = _LEADING_MARKER.match(raw)
    if match is None:
        return raw, False
    return raw[match.end():].strip(), True


def strip_direct_after_trigger(text, trigger):
    """Remove a marker after a preserved custom-command trigger."""
    raw = str(text or "")
    prefix = str(trigger or "").strip()
    if not prefix:
        return raw, False
    pattern = re.compile(
        r"^(\s*" + re.escape(prefix) + r"(?:[ \t]+|[:：][ \t]*))--direct(?!\S)[ \t]*",
        re.IGNORECASE,
    )
    cleaned, count = pattern.subn(r"\1", raw, count=1)
    return (cleaned.strip(), True) if count else (raw, False)


def _clause_start(text, start):
    positions = [text.rfind(mark, 0, start) for mark in _PREFIX_BREAKS]
    return max(positions) + 1 if positions else 0


def _clause_end(text, start):
    positions = [text.find(mark, start) for mark in _CLAUSE_BREAKS]
    positions = [pos for pos in positions if pos >= 0]
    return min(positions) if positions else len(text)


def _prefix_start(text, start):
    clause_start = _clause_start(text, start)
    prefix = text[clause_start:start]
    matches = [clause_start + prefix.rfind(connector) + len(connector)
               for connector in _TASK_CONNECTORS if connector in prefix]
    return max(matches) if matches else clause_start


def _has_question_context(task):
    normalized = task.casefold()
    compact = re.sub(r"[^0-9a-z\u4e00-\u9fff]+", "", normalized)
    if "？" in task or "?" in task:
        return True
    return any(word in normalized or word in compact for word in _QUESTION_WORDS)


def _negated(text, start, end, negations, *, after=False):
    clause_start = _clause_start(text, start)
    prefix = text[clause_start:start]
    if any(token in prefix for token in negations):
        return True
    if after:
        tail = text[end:end + 10]
        if any(token in tail for token in ("不要", "不行", "不可以", "不合适", "别这样")):
            return True
    return False


def _mask_quoted_and_code(text):
    """Blank examples and code with a linear scan, preserving line boundaries.

    ASCII apostrophes do not open a quote directly after an ASCII letter or digit, so
    contractions such as ``don't`` and ``it's`` remain ordinary text. Inline code uses
    the same backtick-run length for its opening and closing delimiters. Unterminated
    quote/code spans are conservatively masked to the end of the message.
    """
    chars = list(text)
    size = len(text)

    def blank(start, stop):
        chars[start:stop] = [char if char in "\r\n" else " " for char in text[start:stop]]

    index = 0
    while index < size:
        if text.startswith("```", index) or text.startswith("~~~", index):
            fence = text[index:index + 3]
            close = text.find(fence, index + 3)
            stop = size if close < 0 else close + 3
            blank(index, stop)
            index = stop
            continue
        char = text[index]
        if char == "'":
            previous = text[index - 1] if index else ""
            if previous and previous.isascii() and previous.isalnum():
                index += 1
                continue
            close = "'"
            close_length = 1
            inline_code = False
        elif char == "`":
            run = 1
            while index + run < size and text[index + run] == "`":
                run += 1
            close = "`" * run
            close_length = run
            inline_code = True
        elif char in _QUOTE_CLOSE:
            close = _QUOTE_CLOSE[char]
            close_length = 1
            inline_code = False
        else:
            index += 1
            continue
        cursor = index + close_length
        while cursor < size:
            if inline_code:
                if (text.startswith(close, cursor)
                        and (cursor == 0 or text[cursor - 1] != "`")
                        and (cursor + close_length >= size or text[cursor + close_length] != "`")):
                    cursor += close_length
                    break
            elif text[cursor] == close and text[cursor - 1] != "\\":
                if close != "'" or not (cursor + 1 < size and text[cursor + 1].isascii()
                                        and text[cursor + 1].isalnum()
                                        and text[cursor - 1].isascii() and text[cursor - 1].isalnum()):
                    cursor += 1
                    break
            if inline_code and text[cursor] in "\r\n":
                break
            cursor += 1
        blank(index, cursor)
        index = cursor
    return "".join(chars)


def _informational_question(text, start, end, prefixes, *, chinese=False):
    prefix = text[_prefix_start(text, start):start].strip()
    if any(token in prefix for token in prefixes):
        return True
    clause_end = _clause_end(text, end)
    # Keep the terminal delimiter when there is no task separator: a question mark is the
    # only signal in phrases such as "Is reply directly in chat allowed?".
    initial_tail_end = clause_end + 1 if clause_end < len(text) else clause_end
    tail = text[end:initial_tail_end].strip()
    task_start = min(
        (position for mark in ("：", ":", "，", ",", "、")
         if (position := text.find(mark, end, clause_end)) >= 0),
        default=-1,
    )
    if task_start >= 0:
        separator = text[task_start]
        task_end = _clause_end(text, task_start)
        task = re.sub(r"\s+", " ", text[task_start + 1:task_end]).strip()
        meta_words = (
            "功能", "规则", "设置", "配置", "怎么用", "如何使用", "怎么设置", "怎么配置",
            "怎么操作", "如何操作", "怎么触发", "什么意思", "原理", "机制",
            "what does it mean", "what is the meaning", "how does it work",
            "how to use", "how do i use", "meaning", "means",
            "whatdoesitmean", "whatisthemeaning", "howdoesitwork", "howtouse", "howdoiuse",
        )
        enablement_words = (
            "如何开启", "怎么开启", "如何打开", "怎么打开", "如何启用", "怎么启用",
            "how to enable", "how do i enable", "how to turn on", "how do i turn on",
        )
        feasibility_words = (
            "可以吗", "行吗", "能吗", "是否可以", "是否支持", "是否允许", "支不支持", "允不允许",
            "可以么", "行不行", "能不能", "可不可以",
            "is it allowed", "is this allowed", "is it supported", "is this supported",
            "can i use", "can we use", "can you do that", "could i use", "could we use",
            "is it possible", "is this possible",
            "isitallowed", "isthisallowed", "isitsupported", "isthissupported",
            "caniuse", "canweuse", "canyoudothat", "couldiuse", "couldweuse",
            "isitpossible", "isthispossible",
        )
        is_enablement_question = any(word in task for word in enablement_words)
        has_question_context = _has_question_context(task)
        compact_task = re.sub(r"\s+", "", task)
        is_enablement_question = is_enablement_question or any(
            word.replace(" ", "") in compact_task for word in enablement_words
        )
        is_feasibility_question = any(word in task for word in feasibility_words)
        is_meta_question = has_question_context and any(word in task for word in meta_words)
        if separator in ("：", ":"):
            if (is_enablement_question and has_question_context) or is_feasibility_question or is_meta_question:
                return True
        elif separator in ("，", ",", "、"):
            task_words = ("报错", "错误", "异常", "失败", "日志", "代码", "问题", "情况")
            if is_feasibility_question:
                return True
            if is_enablement_question and has_question_context and not any(
                word in task for word in ("报错", "错误", "异常", "失败", "日志", "代码", "问题", "情况")
            ):
                return True
            if any(word in task for word in task_words):
                tail = text[end:task_start].strip()
            elif is_meta_question:
                return True
        else:
            if (is_enablement_question and has_question_context) or is_feasibility_question or is_meta_question:
                return True
        tail = text[end:task_start].strip()
    if chinese:
        return any(token in tail for token in
                   ("吗", "呢", "如何", "怎么", "怎样", "什么", "哪些", "？", "?"))
    return "?" in tail or tail.startswith(("mean ", "means ", "meaning "))


def requests_chat_delivery(text):
    """Whether the current owner-authored command explicitly asks for main-chat delivery.

    Only narrow phrases are accepted. Negation is evaluated inside the same clause, so
    ``不要直接发到群里`` stays threaded while ``不要开话题，直接回复`` remains eligible.
    """
    normalized = unicodedata.normalize("NFKC", str(text or "")).casefold().replace("’", "'")
    # Quoted examples and documentation snippets are data, not the owner's instruction for this turn.
    normalized = _mask_quoted_and_code(normalized)
    chinese = re.sub(r"\s+", "", normalized)
    thread_rejecting = {
        "不要开话题", "别开话题", "不开话题", "不要新开话题", "不要创建话题",
        "不要用话题回复", "不要话题回复", "不用开话题", "not in a thread", "without a thread",
        "do not (?:open|create|start|use) a thread", "don't (?:open|create|start|use) a thread",
    }
    for phrase in _CHINESE_PHRASES:
        start = chinese.find(phrase)
        while start >= 0:
            end = start + len(phrase)
            negations = tuple(token for token in _CHINESE_NEGATIONS
                              if phrase not in thread_rejecting or token not in ("不要", "别", "不用"))
            if (not _informational_question(chinese, start, end, _CHINESE_QUESTION_PREFIXES, chinese=True)
                    and not _negated(chinese, start, end, negations)):
                return True
            start = chinese.find(phrase, start + len(phrase))

    english = re.sub(r"\s+", " ", normalized).strip()
    for pattern in _ENGLISH_PHRASES:
        for match in re.finditer(pattern, english, flags=re.IGNORECASE):
            negations = _ENGLISH_NEGATIONS
            if pattern in thread_rejecting:
                negations = tuple(token for token in negations if token not in ("do not", "don't"))
            if (not _informational_question(english, match.start(), match.end(), _ENGLISH_QUESTION_PREFIXES)
                    and not _negated(english, match.start(), match.end(), negations)):
                return True
    return False
