// Lines and kinds of files as the file panels read them, which load after the first screen.
import { PATH_LINE_END } from "./path-refs";

const WINDOWS_PATH = /^[A-Za-z]:[\\/]|^\\\\/;

function normWindows(s: string): { raw: string; key: string } {
  const unc = s.startsWith("\\\\");
  const body = (unc ? s.slice(2) : s).replace(/[\\/]+/g, "/").replace(/\/+$/, "");
  const raw = unc ? "//" + body : body;
  // Drive letters and UNC host/share prefixes are ASCII-case-insensitive on Windows.
  const key = unc
    ? raw.replace(/^\/\/[^/]+(?:\/[^/]+)?/, (m) => m.replace(/[A-Z]/g, (c) => c.toLowerCase()))
    : raw.slice(0, 2).toLowerCase() + raw.slice(2);
  return { raw, key };
}

/** The folders of `path` below `root` (["a", "b"] for root/a/b), [] for root itself, null when it is not inside. */
export function below(root: string, path: string): string[] | null {
  if (WINDOWS_PATH.test(root)) {
    if (!WINDOWS_PATH.test(path) || root.startsWith("\\\\") !== path.startsWith("\\\\")) return null;
    const r = normWindows(root);
    const p = normWindows(path);
    if (p.key === r.key) return [];
    if (!p.key.startsWith(r.key + "/")) return null;
    return p.raw.slice(r.raw.length + 1).split("/").filter(Boolean);
  }
  const r = root.replace(/\/+$/, ""),
    p = path.replace(/\/+$/, "");
  if (p === r) return [];
  if (!p.startsWith(r + "/")) return null;
  return p.slice(r.length + 1).split("/").filter(Boolean);
}

/** First line from a source suffix (`:12[:5]`, `:12-20,30-40`) or Markdown fragment (`#L12[-L20]`). */
export function linkLine(ref: string): number | undefined {
  const r = ref.trim().replace(/^<|>$/g, "");
  const hash = r.indexOf("#");
  const m = hash < 0 ? null : /^#L(\d{1,7})(?:-L?\d{1,7})?$/i.exec(r.slice(hash));
  const n = Number((m ?? PATH_LINE_END.exec(r.split(/[?#]/)[0]))?.[1]);
  return n > 0 ? n : undefined;
}

/** Office documents drawn in the browser (docx-preview, lib/pptx.ts); the rest go through the machine's LibreOffice. */
export const OFFICE_RENDERED = ["docx", "docm", "dotx", "pptx", "pptm", "ppsx", "potx"];

export const OFFICE_CONVERTED = ["doc", "dot", "ppt", "pps", "rtf", "odt", "odp", "pages", "key", "wps", "wpd"];

/** Tables: delimited text, and workbooks SheetJS reads (lib/sheets.ts). */
export const DELIMITED_EXTS = ["csv", "tsv", "tab"];

export const WORKBOOK_EXTS = ["xlsx", "xlsm", "xlsb", "xls", "ods", "numbers"];
