import { useEffect, useState } from "react";
import { t } from "../../i18n";
import { api, enc, errorText, isAbort } from "../../lib/api";
import { conversationPage } from "../../lib/conversation-page";
import { MANAGER_HEADER } from "../../lib/manager-choice";
import { openPanel } from "../../lib/panel";
import { href, onLinkClick } from "../../lib/router";
import { useStore } from "../../lib/store";
import { Button, Dialog, IconButton, Loading, toast } from "../../ui/atoms";
import { Icon } from "../../ui/icons";
import { Card, SectionTitle } from "./KBParts";

type Scope = { auth: { token: string; tokenOwner: string; headers: Record<string, string> }; current: () => boolean };
type Desk = { project: string; name: string; direction_id: string; folder: string; worker?: boolean };

// Only the assistant's own local index supplies folders. A KB link, tag or generated summary cannot name a file.
export function projectDesks(text: string, project: string): Desk[] {
  const index: unknown = JSON.parse(text);
  if (!Array.isArray(index)) throw new Error(t("knowledge-kbdetail.unavailable"));
  return index.filter((d): d is Desk => d?.project === project && typeof d.name === "string" && d.name.trim() &&
    typeof d.direction_id === "string" && /^[\w-]+$/.test(d.direction_id) &&
    typeof d.folder === "string" && /^[a-z0-9_-]+\/directions\/[a-z0-9_-]+$/.test(d.folder));
}

export function useProjectDesks(project: string, auth: Scope["auth"], current: Scope["current"]) {
  const assistant = useStore((s) => s.assistant);
  const mid = assistant?.machine_id;
  const cwd = assistant?.cwd;
  const [retry, setRetry] = useState(0);
  const [result, setResult] = useState<{ path: string; desks?: Desk[] }>();
  const path = project && cwd && mid && assistant?.manager === auth.headers[MANAGER_HEADER]
    ? `/machines/${enc(mid)}/file?path=${enc(cwd + "/workspaces/projects.json")}` : "";
  useEffect(() => {
    if (!path || !current()) return;
    const controller = new AbortController();
    const valid = () => !controller.signal.aborted && current();
    void api<{ text: string }>(path, { ...auth, signal: controller.signal }).then(({ text }) => {
      if (valid()) setResult({ path, desks: projectDesks(text, project) });
    }).catch((err) => {
      if (valid() && !isAbort(err)) setResult({ path });
    });
    return () => controller.abort();
  }, [auth, current, path, project, retry]);
  const desks = result?.path === path ? result.desks : undefined;
  return { desks, mid, cwd, manager: assistant?.manager, loading: path && result?.path !== path,
    reload: () => { setResult(undefined); setRetry((n) => n + 1); } };
}

export function ProjectWorkspace({ workspace, expanded, current }: {
  workspace: ReturnType<typeof useProjectDesks>; expanded: boolean; current: Scope["current"];
}) {
  const { desks, mid, cwd, manager, loading, reload } = workspace;
  if (!expanded && !desks?.length) return null;
  if (loading) return <Loading />;
  if (!desks || !mid || !cwd) return <div className="text-sm text-ink-2">
    {t("knowledge-kbdetail.unavailable")}
    <Button tone="quiet" onClick={reload}>{t("knowledge-kbdetail.retry")}</Button>
  </div>;
  if (!desks.length) return <p className="text-sm leading-relaxed text-ink-2">{t("knowledge-kbdetail.no_workspace")}</p>;
  return <section className="space-y-3">
    {!expanded && <SectionTitle title={t("knowledge-kbdetail.workspace")} />}
    {desks.map((desk) => {
      const route = conversationPage(desk.direction_id, mid, manager);
      const root = cwd + "/workspaces/" + desk.folder;
      const files = [
        ["CURRENT.md", "pin", t("knowledge-kbdetail.context")],
        ["DECISIONS.md", "list", t("knowledge-kbdetail.decisions")],
        ["INDEX.md", "book", t("knowledge-kbdetail.documents")],
        ["FILES.md", "folder", t("knowledge-kbdetail.outputs")],
      ];
      if (expanded && desk.worker) files.push(["WORKER.md", "file", t("knowledge-kbdetail.worker")]);
      return <Card key={desk.direction_id}>
        <a href={href(route)} onClick={(ev) => onLinkClick(ev, route)} className="flex items-center gap-2 px-4 py-3 text-sm font-medium text-ink hover:bg-hover">
          <Icon name="chat" size={16} className="text-ink-2" />
          <span className="min-w-0 flex-1 truncate">{desk.name}</span>
          <span className="text-xs font-normal text-ink-2">{t("knowledge-kbdetail.open_chat")}</span>
          <Icon name="chevronRight" size={13} className="text-ink-3" />
        </a>
        <div className={expanded ? "flex flex-col" : "grid grid-cols-2"}>
          {files.map(([file, icon, title]) => <button key={file} type="button"
            onClick={() => { if (current()) openPanel({ kind: "file", mid, path: root + "/" + file }); }}
            className="flex min-w-0 items-center gap-2 px-4 py-3 text-left text-sm text-ink hover:bg-hover">
            <Icon name={icon} size={15} className="shrink-0 text-ink-3" />
            <span className="min-w-0 flex-1 break-words">{title}</span>
            {expanded && <span className="text-xs text-ink-3">{file}</span>}
            <Icon name="chevronRight" size={12} className="text-ink-3" />
          </button>)}
        </div>
      </Card>;
    })}
    {expanded && <p className="px-1 text-xs leading-relaxed text-ink-2">{t("knowledge-kbdetail.scope")}</p>}
  </section>;
}

export function RenameProject({ project, name, auth, current, onSaved }: Scope & { project: string; name: string; onSaved: () => void }) {
  const [draft, setDraft] = useState<string>();
  const [busy, setBusy] = useState(false);
  const close = () => { if (!busy) setDraft(undefined); };
  const rename = async () => {
    if (!current() || busy || !draft?.trim() || draft.trim() === name) return;
    setBusy(true);
    try {
      await api(`/kb/projects/${enc(project)}`, { ...auth, method: "PUT", json: { name: draft.trim() } });
      if (current()) { setDraft(undefined); onSaved(); }
    } catch (err) {
      if (current()) toast(errorText(err), "error");
    } finally { setBusy(false); }
  };
  const label = t("knowledge-projecttree.rename");
  return <>
    <IconButton icon="pencil" label={label} onClick={() => setDraft(name)} />
    <Dialog open={draft !== undefined} title={label} onClose={close}>
      <form onSubmit={(e) => { e.preventDefault(); void rename(); }}>
        <input autoFocus aria-label={label} value={draft ?? ""} disabled={busy} onChange={(e) => setDraft(e.target.value)}
          className="w-full rounded-control border border-line bg-field px-3 py-2 text-sm text-ink" />
        <div className="mt-4 flex justify-end gap-2">
          <Button tone="quiet" disabled={busy} onClick={close}>{t("common.cancel")}</Button>
          <Button type="submit" tone="accent" busy={busy} disabled={!draft?.trim() || draft.trim() === name}>{t("common.save")}</Button>
        </div>
      </form>
    </Dialog>
  </>;
}
