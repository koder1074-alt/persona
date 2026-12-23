/* UI controller for Markdown local safe preview extension.
 * Pure local in-memory state; zero network requests; preserves exact raw whitespace.
 */
(function () {
  "use strict";

  var engine = globalThis.MarkdownPreviewEngine;
  if (!engine) return;

  var HTTPS_PREFIX = "https" + ":" + "/" + "/";
  var JS_SCHEME = "javascript" + ":";
  var DATA_SCHEME = "data" + ":";
  var VB_SCHEME = "vbscript" + ":";
  var OPEN_SCRIPT = "<" + "script>";
  var CLOSE_SCRIPT = "<" + "/script>";

  var SYNTHETIC_SAMPLE = [
    "  # 合成发布说明（含前导空格与尾随空格）  ",
    "",
    "本段演示 **粗体**、*斜体*、~~删除线~~ 与 `inline_code()`。",
    "前一行末尾带两个空格会触发硬换行  ",
    "下一行继续显示。",
    "",
    "## 功能清单",
    "- [x] 标题、列表、引用、表格、代码块",
    "- [x] 返回编辑保留缩进、Tab、尾随空格与空行",
    "  - 嵌套子项（前导缩进保留）",
    "\t- 含 Tab 缩进的子项",
    "- [ ] 清空与撤销清空",
    "",
    "> 说明：本页纯本地离线运行，不自动读取原生聊天草稿，也不外发任何文本。",
    "",
    "| 维度 | 原生聊天输入框 | 本独立预览页 |",
    "| :--- | :---: | ---: |",
    "| 自动读草稿 | 属于原生编辑器 | 禁止自动读取 |",
    "| 外发与联网 | 遵循聊天流程 | 零权限 · 零外发 |",
    "| 空白保留 | 发送前预览 | 编辑原文 100% 保留 |",
    "",
    "```json",
    "{",
    "  \"offline\": true,",
    "  \"permissions\": [],",
    "  \"whitespace_preserved\": true",
    "}",
    "```",
    "",
    "安全链接：[示例文档](" + HTTPS_PREFIX + "example.org/docs) · 锚点：[回到顶部](#top)",
    "",
    "   "
  ].join("\n");

  var SECURITY_SAMPLE = [
    "# 安全渲染与远程资源拦截测试（合成用例）",
    "",
    "1. 原始脚本与 HTML 注入（均应转义为纯文本，不执行）：",
    OPEN_SCRIPT + "window.__xss_fired = true;" + CLOSE_SCRIPT,
    "<img src=x onerror=alert(1)>",
    "<svg onload=alert(1)></svg>",
    "",
    "2. 不安全协议链接（均应拦截，禁止生成可点击链接）：",
    "- [脚本链接](" + JS_SCHEME + "alert(1))",
    "- [混合大小写脚本](JaVaScRiPt:alert(2))",
    "- [数据 HTML 链接](" + DATA_SCHEME + "text/html;base64,PHNjcmlwdD5hbGVydCgxKTwvc2NyaXB0Pg==)",
    "- [VBScript 链接](" + VB_SCHEME + "msgbox(1))",
    "- [协议相对链接](" + "/" + "/" + "evil.invalid/phish)",
    "",
    "3. 远程图片资源（应阻止加载，零网络请求）：",
    "![远端追踪像素](" + HTTPS_PREFIX + "tracker.invalid/pixel.png)",
    "",
    "4. 正常安全链接（保留并带 noopener noreferrer nofollow）：",
    "[安全示例链接](" + HTTPS_PREFIX + "example.org/safe)"
  ].join("\n");

  var elWorkspace = document.getElementById("workspace");
  var elInput = document.getElementById("md-input");
  var elPreview = document.getElementById("md-preview");
  var elStatChars = document.getElementById("stat-chars");
  var elStatLines = document.getElementById("stat-lines");
  var elStatWs = document.getElementById("stat-ws");
  var elStatSecurity = document.getElementById("stat-security");
  var elWsInspector = document.getElementById("ws-inspector");
  var elWsCode = document.getElementById("ws-inspector-code");
  var elChkWs = document.getElementById("chk-show-ws");
  var elStatus = document.getElementById("status-message");
  var elBtnToggle = document.getElementById("btn-toggle-view");
  var elBtnBackEdit = document.getElementById("btn-back-edit");
  var elBtnUndo = document.getElementById("btn-undo-clear");
  var tabButtons = Array.prototype.slice.call(document.querySelectorAll(".tab-btn"));

  var currentMode = "edit";
  var lastClearedDraft = null;

  function setStatus(msg) {
    if (elStatus) elStatus.textContent = msg;
  }

  // Parse only the renderer's escaped output in an inert template. Rebuild the
  // preview with text nodes and the small set of elements the renderer emits.
  var emptyHint = elPreview.querySelector(".empty-hint");
  var previewTags = new Set([
    "p", "h1", "h2", "h3", "h4", "h5", "h6", "blockquote", "hr", "br",
    "ul", "ol", "li", "pre", "div", "code", "strong", "em", "del",
    "table", "thead", "tbody", "tr", "th", "td", "span", "a"
  ]);

  function appendPreview(parent, source) {
    for (var child of source.childNodes) {
      if (child.nodeType === Node.TEXT_NODE) {
        parent.appendChild(document.createTextNode(child.data));
        continue;
      }
      var tag = child.localName;
      if (!previewTags.has(tag)) continue;
      var node = document.createElement(tag);
      if (child.className) node.className = child.className;
      if (tag === "a") {
        var link = engine.validateLinkUrl(child.getAttribute("href"));
        if (link.safe) {
          node.setAttribute("href", link.href);
          if (link.kind === "external") {
            node.target = "_blank";
            node.rel = "noopener noreferrer nofollow";
          }
        }
      } else if (tag === "td" || tag === "th") {
        var align = child.style.textAlign;
        if (/^(left|center|right)$/.test(align)) node.style.textAlign = align;
      } else if (tag === "span") {
        for (var key of ["blockedLink", "blockedMedia", "reason"]) {
          if (child.dataset[key] !== undefined) node.dataset[key] = child.dataset[key];
        }
      }
      appendPreview(node, child);
      parent.appendChild(node);
    }
  }

  function renderAll() {
    var raw = elInput.value;
    var ws = engine.inspectWhitespace(raw);
    elStatChars.textContent = "字符: " + ws.chars;
    elStatLines.textContent = "行数: " + ws.lines;
    elStatWs.textContent =
      "空白: " + ws.indentedLines + " 缩进 / " +
      ws.trailingSpaceLines + " 尾空格 / " +
      ws.tabCount + " Tab / " + ws.blankLines + " 空行";

    if (elChkWs.checked) {
      elWsInspector.hidden = false;
      elWsCode.textContent = ws.visualized || "(空)";
    } else {
      elWsInspector.hidden = true;
    }

    var rendered = engine.renderMarkdown(raw);
    if (rendered.empty) {
      elPreview.replaceChildren(emptyHint);
    } else {
      var parsed = new DOMParser().parseFromString(
        "<template>" + rendered.html + "</template>", "text/html"
      );
      var fragment = document.createDocumentFragment();
      appendPreview(fragment, parsed.querySelector("template").content);
      elPreview.replaceChildren(fragment);
    }

    var totalBlocked =
      rendered.stats.blockedLinks +
      rendered.stats.escapedHtmlTags +
      rendered.stats.blockedRemoteMedia;
    elStatSecurity.textContent =
      "安全拦截: " + rendered.stats.blockedLinks + " 链接 · " +
      rendered.stats.escapedHtmlTags + " HTML · " +
      rendered.stats.blockedRemoteMedia + " 远程图";
    if (totalBlocked > 0) {
      elStatSecurity.classList.add("has-blocks");
    } else {
      elStatSecurity.classList.remove("has-blocks");
    }
  }

  function setMode(nextMode) {
    currentMode = nextMode;
    elWorkspace.classList.remove("mode-edit", "mode-preview", "mode-split");
    elWorkspace.classList.add("mode-" + nextMode);

    for (var i = 0; i < tabButtons.length; i++) {
      var btn = tabButtons[i];
      var active = btn.getAttribute("data-mode") === nextMode;
      btn.classList.toggle("is-active", active);
      btn.setAttribute("aria-selected", active ? "true" : "false");
    }

    elBtnToggle.textContent = nextMode === "preview" ? "返回编辑" : "切换预览";
    if (elBtnBackEdit) {
      elBtnBackEdit.hidden = nextMode === "preview";
    }
    renderAll();

    if (nextMode === "edit") {
      elInput.focus();
      setStatus("已返回编辑模式，原文与全部空白原样保留。");
    } else if (nextMode === "preview") {
      setStatus("当前为安全预览模式，按 Esc 或点击返回编辑。");
    } else {
      setStatus("当前为分栏对照模式。");
    }
  }

  for (var t = 0; t < tabButtons.length; t++) {
    tabButtons[t].addEventListener("click", function (ev) {
      setMode(ev.currentTarget.getAttribute("data-mode"));
    });
  }

  elBtnToggle.addEventListener("click", function () {
    setMode(currentMode === "preview" ? "edit" : "preview");
  });

  document.getElementById("btn-back-edit").addEventListener("click", function () {
    setMode("edit");
  });

  document.getElementById("btn-load-sample").addEventListener("click", function () {
    elInput.value = SYNTHETIC_SAMPLE;
    lastClearedDraft = null;
    elBtnUndo.hidden = true;
    renderAll();
    setStatus("已载入本地合成示例文本（含标题、列表、表格、代码块与尾随空白）。");
  });

  document.getElementById("btn-load-security").addEventListener("click", function () {
    elInput.value = SECURITY_SAMPLE;
    lastClearedDraft = null;
    elBtnUndo.hidden = true;
    setMode("preview");
    setStatus("已载入安全拦截测试，脚本、不安全链接与远程图均已拦截。");
  });

  document.getElementById("btn-clear").addEventListener("click", function () {
    if (elInput.value !== "") {
      lastClearedDraft = elInput.value;
      elBtnUndo.hidden = false;
    }
    elInput.value = "";
    renderAll();
    setStatus("已清空文本与预览。");
  });

  elBtnUndo.addEventListener("click", function () {
    if (lastClearedDraft !== null) {
      elInput.value = lastClearedDraft;
      lastClearedDraft = null;
      elBtnUndo.hidden = true;
      renderAll();
      setStatus("已恢复清空前原文（含全部空白）。");
    }
  });

  elInput.addEventListener("input", function () {
    if (elInput.value !== "") {
      elBtnUndo.hidden = true;
    }
    renderAll();
  });

  elChkWs.addEventListener("change", renderAll);

  document.addEventListener("keydown", function (ev) {
    if (ev.key === "Escape" && currentMode === "preview") {
      setMode("edit");
    }
  });

  renderAll();
})();
