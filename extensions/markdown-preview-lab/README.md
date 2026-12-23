# Local Markdown Preview

Type or paste Markdown into a separate Persona page. Switch between the editor, the preview and a side-by-side view. Press Esc in preview mode to return to the editor. The page interface is in Simplified Chinese.

- Preview headings, nested lists, task lists, tables, quotes, fenced code, inline code, emphasis, strikethrough and links.
- Turn on the whitespace inspector to see tabs, indentation, trailing spaces and line breaks. Switching views leaves the source intact.
- Undo a clear while the page is open. Copy any text you want to keep before leaving the page. Closing or reloading it discards the draft.

The [manifest](persona-extension.json) declares a static navigation page with no permissions or backend. It only processes text entered on this page and cannot read or send a chat draft. The renderer escapes raw HTML, blocks images and restricts links to HTTP, HTTPS, mail and page anchors. Rendering makes no external requests. Following a link may open another site or app.

## Quick check

Load the sample, switch to preview and press Esc. Check the original spacing, then clear and undo. Load the safety sample and check that the HTML appears as text, unsafe links are inactive and the image is blocked.
