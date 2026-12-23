/* Pure local safe Markdown renderer for Persona static web_bundle.
 * Zero network requests, zero raw HTML passthrough, strict URL scheme allowlist.
 */
(function (root, factory) {
  var api = factory();
  if (typeof module !== "undefined" && module.exports) {
    module.exports = api;
  } else {
    root.MarkdownPreviewEngine = api;
  }
})(typeof globalThis !== "undefined" ? globalThis : this, function () {
  "use strict";

  var SAFE_SCHEMES = {
    "http:": true,
    "https:": true,
    "mailto:": true
  };

  function escapeHtml(text) {
    return String(text)
      .replace(/&/g, "&amp;")
      .replace(/</g, "&lt;")
      .replace(/>/g, "&gt;")
      .replace(/"/g, "&quot;")
      .replace(/'/g, "&#39;");
  }

  function decodeNumericEntitiesForCheck(raw) {
    return raw
      .replace(/&#x([0-9a-f]+);?/gi, function (_, hex) {
        var cp = parseInt(hex, 16);
        return cp >= 0 && cp <= 0x10ffff ? String.fromCodePoint(cp) : "";
      })
      .replace(/&#([0-9]+);?/g, function (_, dec) {
        var cp = parseInt(dec, 10);
        return cp >= 0 && cp <= 0x10ffff ? String.fromCodePoint(cp) : "";
      });
  }

  function stripControlAndSpace(raw) {
    var out = "";
    for (var i = 0; i < raw.length; i++) {
      var code = raw.charCodeAt(i);
      if (code <= 0x20 || code === 0x7f) continue;
      out += raw.charAt(i);
    }
    return out;
  }

  /* Classify URL strictly: only allow safe schemes (http:, https:, mailto:) or #anchor.
   * Reject protocol-relative URLs and all other schemes, including script and data URLs.
   */
  function validateLinkUrl(rawUrl) {
    var trimmed = String(rawUrl || "").trim();
    if (!trimmed) {
      return { safe: false, reason: "empty_url" };
    }
    if (trimmed.charAt(0) === "<" && trimmed.charAt(trimmed.length - 1) === ">") {
      trimmed = trimmed.slice(1, -1).trim();
    }
    var decoded = decodeNumericEntitiesForCheck(trimmed);
    var compact = stripControlAndSpace(decoded);
    var lower = compact.toLowerCase();

    if (compact.charAt(0) === "#") {
      return { safe: true, href: trimmed, kind: "anchor" };
    }
    /* Reject protocol-relative references */
    if (lower.slice(0, 2) === "/" + "/" || lower.slice(0, 2) === "\\\\") {
      return { safe: false, reason: "protocol_relative" };
    }
    var colonIdx = lower.indexOf(":");
    if (colonIdx === -1) {
      return { safe: false, reason: "relative_blocked" };
    }
    var scheme = lower.slice(0, colonIdx + 1);
    if (!SAFE_SCHEMES[scheme]) {
      return { safe: false, reason: "unsafe_scheme:" + scheme };
    }
    if (scheme === "http:" || scheme === "https:") {
      var afterScheme = compact.slice(colonIdx + 1);
      if (afterScheme.slice(0, 2) !== "/" + "/" || afterScheme.length < 4) {
        return { safe: false, reason: "malformed_http_url" };
      }
      var hostPart = afterScheme.slice(2).split(/[/?#]/)[0];
      if (!hostPart || hostPart.indexOf("@") !== -1) {
        return { safe: false, reason: "invalid_host" };
      }
    }
    return { safe: true, href: trimmed, kind: "external" };
  }

  function countRawHtmlLike(text) {
    var matches = String(text).match(/<\/?[a-zA-Z][a-zA-Z0-9-]*(?:\s[^<>]*?)?\/?>|<!--[\s\S]*?-->/g);
    return matches ? matches.length : 0;
  }

  function renderInline(rawText, stats) {
    var text = String(rawText);
    var tokens = [];

    function stash(htmlFragment) {
      var id = "\u0000TOK" + tokens.length + "\u0000";
      tokens.push(htmlFragment);
      return id;
    }

    /* 1. Extract inline code spans first so content inside backticks is literal text */
    text = text.replace(/`([^`\n]+)`/g, function (_, codeText) {
      return stash("<code>" + escapeHtml(codeText) + "</code>");
    });

    /* Count raw HTML-like tags outside inline code for security telemetry */
    stats.escapedHtmlTags += countRawHtmlLike(text);

    /* 2. Markdown images ![alt](url): ALWAYS block remote/resource loading */
    text = text.replace(/!\[([^\]]*)\]\(([^)\n]+)\)/g, function (_, altText, target) {
      stats.blockedRemoteMedia += 1;
      var safeAlt = escapeHtml(altText || "未命名图片");
      var safeTarget = escapeHtml(String(target).trim());
      return stash(
        '<span class="md-blocked-media" data-blocked-media="true">' +
          "[已阻止远程图片加载 · alt: " + safeAlt + " · 目标: " + safeTarget + "]" +
        "</span>"
      );
    });

    /* 3. Markdown links [label](url) with strict allowlist */
    text = text.replace(/\[([^\]\n]+)\]\(([^)\n]+)\)/g, function (_, label, rawTarget) {
      var target = String(rawTarget).trim();
      var titleMatch = target.match(/^(\S+)\s+["']([^"']*)["']$/);
      if (titleMatch) {
        target = titleMatch[1];
      }
      var check = validateLinkUrl(target);
      var safeLabel = escapeHtml(label);
      if (!check.safe) {
        stats.blockedLinks += 1;
        return stash(
          '<span class="md-blocked-link" data-blocked-link="true" data-reason="' +
            escapeHtml(check.reason) +
            '">[已拦截不安全链接: ' + safeLabel + "]</span>"
        );
      }
      var safeHref = escapeHtml(check.href);
      if (check.kind === "anchor") {
        return stash('<a class="md-safe-link" href="' + safeHref + '">' + safeLabel + "</a>");
      }
      return stash(
        '<a class="md-safe-link" href="' + safeHref + '" target="_blank" rel="noopener noreferrer nofollow">' +
          safeLabel +
        "</a>"
      );
    });

    /* 4. Escape all remaining raw HTML characters before inline emphasis */
    text = escapeHtml(text);

    /* 5. Emphasis & strikethrough on already-escaped text */
    text = text.replace(/\*\*([^*\n]+)\*\*/g, "<strong>$1</strong>");
    text = text.replace(/__([^_\n]+)__/g, "<strong>$1</strong>");
    text = text.replace(/~~([^~\n]+)~~/g, "<del>$1</del>");
    text = text.replace(/(^|[^*])\*([^*\n]+)\*(?!\*)/g, "$1<em>$2</em>");
    text = text.replace(/(^|[^_\w])_([^_\n]+)_(?![_\w])/g, "$1<em>$2</em>");

    /* 6. Two trailing spaces produce hard line break */
    text = text.replace(/ {2,}\n/g, "<br>\n");

    /* 7. Restore stashed safe fragments */
    text = text.replace(/\u0000TOK(\d+)\u0000/g, function (_, idx) {
      return tokens[Number(idx)] || "";
    });

    return text;
  }

  function splitTableRow(line) {
    var trimmed = line.trim();
    if (trimmed.charAt(0) === "|") trimmed = trimmed.slice(1);
    if (trimmed.charAt(trimmed.length - 1) === "|") trimmed = trimmed.slice(0, -1);
    return trimmed.split("|").map(function (cell) {
      return cell.trim();
    });
  }

  function parseTableAlignment(separatorLine) {
    var cells = splitTableRow(separatorLine);
    if (cells.length === 0) return null;
    var aligns = [];
    for (var i = 0; i < cells.length; i++) {
      var c = cells[i];
      if (!/^:?-{3,}:?$/.test(c)) return null;
      var left = c.charAt(0) === ":";
      var right = c.charAt(c.length - 1) === ":";
      if (left && right) aligns.push("center");
      else if (right) aligns.push("right");
      else if (left) aligns.push("left");
      else aligns.push("");
    }
    return aligns;
  }

  function isBlockStarter(lines, idx) {
    var line = lines[idx];
    if (!line || /^\s*$/.test(line)) return true;
    if (/^\s*```/.test(line)) return true;
    if (/^\s*#{1,6}\s+/.test(line)) return true;
    if (/^\s*([-*_])\s*\1\s*\1[\s\-*_]*$/.test(line)) return true;
    if (/^\s*>\s?/.test(line)) return true;
    if (/^\s*[-*+]\s+/.test(line)) return true;
    if (/^\s*\d+\.\s+/.test(line)) return true;
    if (line.indexOf("|") !== -1 && idx + 1 < lines.length && parseTableAlignment(lines[idx + 1])) {
      return true;
    }
    return false;
  }

  function renderMarkdown(source) {
    var raw = String(source == null ? "" : source);
    var normalized = raw.replace(/\r\n/g, "\n").replace(/\r/g, "\n");
    var stats = {
      blockedLinks: 0,
      escapedHtmlTags: 0,
      blockedRemoteMedia: 0
    };

    if (normalized.trim() === "") {
      return { html: "", stats: stats, empty: true };
    }

    var lines = normalized.split("\n");
    var out = [];
    var i = 0;

    while (i < lines.length) {
      var line = lines[i];

      /* Blank line */
      if (/^\s*$/.test(line)) {
        i++;
        continue;
      }

      /* Fenced code block ```lang */
      var fenceMatch = line.match(/^\s*(`{3,})([a-zA-Z0-9_+-]*)\s*$/);
      if (fenceMatch) {
        var fenceLen = fenceMatch[1].length;
        var lang = fenceMatch[2] || "";
        var codeLines = [];
        i++;
        while (i < lines.length) {
          var closeMatch = lines[i].match(/^\s*(`{3,})\s*$/);
          if (closeMatch && closeMatch[1].length >= fenceLen) {
            i++;
            break;
          }
          codeLines.push(lines[i]);
          i++;
        }
        var langHtml = lang ? '<div class="code-lang-tag">' + escapeHtml(lang) + "</div>\n" : "";
        out.push('<pre class="md-code-block">' + langHtml + "<code>" + escapeHtml(codeLines.join("\n")) + "</code></pre>");
        continue;
      }

      /* Headings # .. ###### */
      var headingMatch = line.match(/^\s*(#{1,6})\s+(.*)$/);
      if (headingMatch) {
        var level = headingMatch[1].length;
        var hContent = headingMatch[2].replace(/\s+#+\s*$/, "");
        out.push("<h" + level + ">" + renderInline(hContent, stats) + "</h" + level + ">");
        i++;
        continue;
      }

      /* Horizontal rule */
      if (/^\s*([-*_])\s*\1\s*\1[\s\-*_]*$/.test(line)) {
        out.push("<hr>");
        i++;
        continue;
      }

      /* Blockquote */
      if (/^\s*>\s?/.test(line)) {
        var quoteLines = [];
        while (i < lines.length && /^\s*>\s?/.test(lines[i])) {
          quoteLines.push(lines[i].replace(/^\s*>\s?/, ""));
          i++;
        }
        var inner = renderMarkdown(quoteLines.join("\n"));
        stats.blockedLinks += inner.stats.blockedLinks;
        stats.escapedHtmlTags += inner.stats.escapedHtmlTags;
        stats.blockedRemoteMedia += inner.stats.blockedRemoteMedia;
        out.push("<blockquote>" + inner.html + "</blockquote>");
        continue;
      }

      /* GFM Table */
      if (line.indexOf("|") !== -1 && i + 1 < lines.length) {
        var aligns = parseTableAlignment(lines[i + 1]);
        if (aligns) {
          var headers = splitTableRow(line);
          i += 2;
          var bodyRows = [];
          while (i < lines.length && lines[i].indexOf("|") !== -1 && !/^\s*$/.test(lines[i])) {
            bodyRows.push(splitTableRow(lines[i]));
            i++;
          }
          var colCount = Math.max(headers.length, aligns.length);
          var thead = "<thead><tr>";
          for (var c = 0; c < colCount; c++) {
            var alignAttr = aligns[c] ? ' style="text-align:' + aligns[c] + '"' : "";
            thead += "<th" + alignAttr + ">" + renderInline(headers[c] || "", stats) + "</th>";
          }
          thead += "</tr></thead>";
          var tbody = "<tbody>";
          for (var r = 0; r < bodyRows.length; r++) {
            tbody += "<tr>";
            for (var bc = 0; bc < colCount; bc++) {
              var bAlign = aligns[bc] ? ' style="text-align:' + aligns[bc] + '"' : "";
              tbody += "<td" + bAlign + ">" + renderInline(bodyRows[r][bc] || "", stats) + "</td>";
            }
            tbody += "</tr>";
          }
          tbody += "</tbody>";
          out.push("<table>" + thead + tbody + "</table>");
          continue;
        }
      }

      /* Lists (unordered, ordered, task list) with simple nested indentation support */
      var ulMatch = line.match(/^(\s*)[-*+]\s+(.*)$/);
      var olMatch = line.match(/^(\s*)\d+\.\s+(.*)$/);
      if (ulMatch || olMatch) {
        var listTag = ulMatch ? "ul" : "ol";
        var baseIndent = (ulMatch ? ulMatch[1] : olMatch[1]).replace(/\t/g, "  ").length;
        var itemsHtml = [];

        while (i < lines.length) {
          var cur = lines[i];
          var curUl = cur.match(/^(\s*)[-*+]\s+(.*)$/);
          var curOl = cur.match(/^(\s*)\d+\.\s+(.*)$/);
          var curMatch = listTag === "ul" ? curUl : curOl;
          if (!curMatch) break;
          var curIndent = curMatch[1].replace(/\t/g, "  ").length;
          if (curIndent < baseIndent) break;

          if (curIndent > baseIndent && itemsHtml.length > 0) {
            /* Collect nested sub-list lines */
            var nestedLines = [];
            while (i < lines.length) {
              var nCur = lines[i];
              var nUl = nCur.match(/^(\s*)[-*+]\s+(.*)$/);
              var nOl = nCur.match(/^(\s*)\d+\.\s+(.*)$/);
              var nAny = nUl || nOl;
              if (!nAny) break;
              var nIndent = nAny[1].replace(/\t/g, "  ").length;
              if (nIndent <= baseIndent) break;
              nestedLines.push(nCur.slice(Math.min(curMatch[1].length, nCur.length)));
              i++;
            }
            var nestedResult = renderMarkdown(nestedLines.join("\n"));
            stats.blockedLinks += nestedResult.stats.blockedLinks;
            stats.escapedHtmlTags += nestedResult.stats.escapedHtmlTags;
            stats.blockedRemoteMedia += nestedResult.stats.blockedRemoteMedia;
            itemsHtml[itemsHtml.length - 1] = itemsHtml[itemsHtml.length - 1].replace(
              /<\/li>$/,
              nestedResult.html + "</li>"
            );
            continue;
          }

          var itemBody = curMatch[2];
          var taskMatch = listTag === "ul" ? itemBody.match(/^\[([ xX])\]\s+(.*)$/) : null;
          if (taskMatch) {
            var checked = taskMatch[1].toLowerCase() === "x";
            itemsHtml.push(
              '<li class="task-item"><span class="task-box">' +
                (checked ? "[x]" : "[ ]") +
                "</span>" +
                renderInline(taskMatch[2], stats) +
                "</li>"
            );
          } else {
            itemsHtml.push("<li>" + renderInline(itemBody, stats) + "</li>");
          }
          i++;
        }
        out.push("<" + listTag + ">" + itemsHtml.join("") + "</" + listTag + ">");
        continue;
      }

      /* Paragraph */
      var paraLines = [line];
      i++;
      while (i < lines.length && !isBlockStarter(lines, i)) {
        paraLines.push(lines[i]);
        i++;
      }
      out.push("<p>" + renderInline(paraLines.join("\n"), stats) + "</p>");
    }

    return {
      html: out.join("\n"),
      stats: stats,
      empty: false
    };
  }

  function inspectWhitespace(source) {
    var raw = String(source == null ? "" : source);
    var lines = raw.split("\n");
    var indentedLines = 0;
    var trailingSpaceLines = 0;
    var blankLines = 0;
    var tabCount = 0;

    for (var i = 0; i < lines.length; i++) {
      var l = lines[i];
      if (l === "") blankLines++;
      if (/^[ \t]+/.test(l)) indentedLines++;
      if (/[ \t]+$/.test(l)) trailingSpaceLines++;
      for (var j = 0; j < l.length; j++) {
        if (l.charAt(j) === "\t") tabCount++;
      }
    }

    var visualized = raw
      .replace(/ /g, "·")
      .replace(/\t/g, "→\t")
      .replace(/\r/g, "␍")
      .replace(/\n/g, "↵\n");

    return {
      chars: raw.length,
      lines: lines.length,
      indentedLines: indentedLines,
      trailingSpaceLines: trailingSpaceLines,
      blankLines: blankLines,
      tabCount: tabCount,
      visualized: visualized
    };
  }

  return {
    escapeHtml: escapeHtml,
    validateLinkUrl: validateLinkUrl,
    renderMarkdown: renderMarkdown,
    inspectWhitespace: inspectWhitespace
  };
});
