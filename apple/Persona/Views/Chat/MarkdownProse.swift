import Foundation
import MarkdownUI
import PersonaKit
import SwiftUI

/// Wide-screen reading measure and size-tuned letter spacing for the chat Markdown theme (Issue #41211).
enum MarkdownProse {
    /// Comfortable line measure in points for a wide iPad/macOS column. This matches Android `ProseMaxWidth`
    /// (680 dp) and Harmony's `Tokens.readingMax`; a narrow phone or split-view column already offers less, so the
    /// cap is a no-op there.
    static let measure: CGFloat = 680

    /// Whether a block drawn through the paragraph/heading theme should wrap at `measure`.
    ///
    /// Plain prose, headings and lists/quotes cap. Fenced code and GFM tables are separate full-width block styles,
    /// and the classifier fails closed for them if their text is ever passed here. A paragraph carrying a real image
    /// (standalone, inline, link-wrapped or reference-style) stays full width. Inline formulas are `persona-math:`
    /// images produced by `MathMarkdown` and render at body size, so they count as prose (the Android #43111 boundary).
    static func capsMeasure(_ markdown: String) -> Bool {
        // Structural blocks are read from the raw text first: stripping inline code would eat a fence's backticks.
        if hasFence(markdown) || hasTableDelimiter(markdown) || hasRawHTMLImage(markdown) { return false }
        return !containsContentImage(stripInlineCode(markdown))
    }

    /// Remove inline code spans so an example like `` `![diagram](x.png)` `` does not look like an image block.
    private static func stripInlineCode(_ markdown: String) -> String {
        guard let re = try? NSRegularExpression(pattern: "`[^`\\n]*`") else { return markdown }
        let range = NSRange(markdown.startIndex..., in: markdown)
        return re.stringByReplacingMatches(in: markdown, range: range, withTemplate: "")
    }

    private static func hasFence(_ markdown: String) -> Bool {
        matches(markdown, pattern: "(?m)^[ \\t]{0,3}(`{3,}|~{3,})")
    }

    /// A GFM delimiter row (`| --- | --- |`). A bare `---` thematic break is not a table.
    private static func hasTableDelimiter(_ markdown: String) -> Bool {
        guard markdown.contains("|") else { return false }
        return matches(markdown, pattern: "(?m)^[ \\t]*\\|?[ \\t]*:?-{2,}:?[ \\t]*(\\|[ \\t]*:?-{2,}:?[ \\t]*)*\\|?[ \\t]*$")
    }

    private static func hasRawHTMLImage(_ markdown: String) -> Bool {
        matches(markdown, pattern: "<img\\b")
    }

    /// Every Markdown image in the text; a single non-formula image makes the block full-width.
    private static func containsContentImage(_ markdown: String) -> Bool {
        guard let re = try? NSRegularExpression(
            pattern: #"!\[[^\]]*\](?:[ \t]*\((?<inline>[^)]*)\)|[ \t]*\[(?<reference>[^\]]*)\])?"#
        ) else { return true }
        let ns = markdown as NSString
        let range = NSRange(location: 0, length: ns.length)
        for match in re.matches(in: markdown, range: range) {
            if let inline = group("inline", in: match, ns: ns) {
                // A real destination is a content image unless it is an inline formula (`persona-math:`).
                if !isInlineFormula(inline) { return true }
                continue
            }
            // A reference/shortcut image (`![alt][ref]` or `![alt]`) has no inline destination: fail closed as content.
            return true
        }
        return false
    }

    private static func group(_ name: String, in match: NSTextCheckingResult, ns: NSString) -> String? {
        let r = match.range(withName: name)
        guard r.location != NSNotFound, r.length > 0 else { return nil }
        return ns.substring(with: r)
    }

    private static func isInlineFormula(_ destination: String) -> Bool {
        var d = destination.trimmingCharacters(in: .whitespacesAndNewlines)
        if d.hasPrefix("<"), d.hasSuffix(">"), d.count >= 2 {
            d = String(d.dropFirst().dropLast())
        }
        // An optional title follows the destination: `![x](url "title")`.
        if let firstSpace = d.range(of: " ") { d = String(d[..<firstSpace.lowerBound]) }
        if let url = URL(string: d), MathMarkdown.tex(url) != nil { return true }
        // `renderMarkdown()` may hand back the TeX unescaped, which strict URL parsing rejects; recognize the scheme
        // directly and require non-empty decoded TeX (same `persona-math:` contract as `MathMarkdown.tex`).
        guard d.hasPrefix(MathMarkdown.scheme + ":") else { return false }
        let suffix = String(d.dropFirst(MathMarkdown.scheme.count + 1))
        let tex = suffix.removingPercentEncoding ?? suffix
        return !tex.isEmpty
    }

    private static func matches(_ markdown: String, pattern: String) -> Bool {
        guard let re = try? NSRegularExpression(pattern: pattern) else { return true }
        return re.firstMatch(in: markdown, range: NSRange(markdown.startIndex..., in: markdown)) != nil
    }
}

/// Caps a prose block to `MarkdownProse.measure` only when its content is plain text; image/table/code blocks opt out
/// through `MarkdownProse.capsMeasure(_:)`.
struct MarkdownMeasureModifier: ViewModifier {
    let markdown: String

    func body(content: Content) -> some View {
        if MarkdownProse.capsMeasure(markdown) {
            MaxWidthLayout(max: MarkdownProse.measure) { content }
        } else {
            content
        }
    }
}

extension View {
    /// The block's raw Markdown decides the measure; call this on paragraph and heading labels only.
    func markdownMeasure(_ content: MarkdownContent) -> some View {
        modifier(MarkdownMeasureModifier(markdown: content.renderMarkdown()))
    }
}

/// Letter spacing for a Markdown run, applied as a point value in the text style so inline runs can override it.
/// `MarkdownTrackingModifier` resolves the points from the level and the reader's Dynamic Type size; inline code
/// passes zero through `MarkdownTracking(points: 0)` in the `.code` style so monospace never inherits prose tracking.
struct MarkdownTracking: TextStyle {
    let points: CGFloat

    func _collectAttributes(in attributes: inout AttributeContainer) {
        attributes.tracking = points
    }
}

/// Applies the level's size-tuned tracking (scaled like the font) to a Markdown block's runs.
struct MarkdownTrackingModifier: ViewModifier {
    let level: Theme.Level
    @Environment(\.dynamicTypeSize) private var typeSize

    func body(content: Content) -> some View {
        content.markdownTextStyle {
            MarkdownTracking(points: level.trackingPoints(textScale: Theme.textScale(typeSize)))
        }
    }
}

extension View {
    func markdownTracking(_ level: Theme.Level) -> some View {
        modifier(MarkdownTrackingModifier(level: level))
    }
}
