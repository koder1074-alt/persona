// The input reads the same draft before, during and after an upload. Keeping this store synchronous
// lets the composer restore tiles and guard Send without loading the upload queue on first paint.
import { useEffect, useSyncExternalStore } from "react";
import { credentialOwner, onCredentialChange } from "./api";
import { conversationDeletionScope, conversationKeyDeleted, onConversationDeleted } from "./conversation-deleted";
import { FILE_RE } from "./compatibility";
import type { AttachedFile } from "./turns";
import { MountReferences } from "./mount-references";

/** How many files one message takes. */
export const MAX_FILES = 10;

export interface ComposerFile {
  id: string;
  name: string;
  size: number;
  sent: number;
  state: "waiting" | "uploading" | "ready" | "failed";
  /** Why it did not get there (failed). */
  error?: string;
  /** The retained error tile has no Blob; the retry action must ask the user to choose the file again. */
  needsFile?: boolean;
  /** Set once it is on the machine: what the message carries. */
  file?: AttachedFile;
}

interface Job {
  key: string;
  owner: string;
  mid: string;
  blob?: File;
  dest?: string;
  ctl?: AbortController;
  /** Only a queued file can release an upload slot. Ready or restored tiles need no uploader. */
  pump: (key: string) => void;
}

const lists = new Map<string, ComposerFile[]>();
const jobs = new Map<string, Job>();
const owners = new Map<string, string>();
const currentOwner = () => {
  let owner = "";
  try { owner = typeof localStorage === "undefined" ? "" : credentialOwner(); } catch { owner = ""; }
  return JSON.stringify([owner, conversationDeletionScope()]);
};
const listeners = new Set<() => void>();
const mounted = new MountReferences();
const EMPTY: ComposerFile[] = [];
let seq = 0;
const nextId = () => `f${++seq}`;

function emit() {
  listeners.forEach((l) => l());
}

function set(key: string, list: ComposerFile[]) {
  if (conversationKeyDeleted(key)) list = [];
  if (list.length) { lists.set(key, list); owners.set(key, currentOwner()); }
  else { lists.delete(key); owners.delete(key); }
  emit();
}

function update(key: string, id: string, change: Partial<ComposerFile>) {
  const list = lists.get(key);
  if (!list?.some((f) => f.id === id)) return;
  set(key, list.map((f) => (f.id === id ? { ...f, ...change } : f)));
}

/** Shared with the uploader, which is reached only through the picker or a file tile. */
export const uploadState = {
  jobs, currentOwner, mounted, nextId, set, update,
  isFailed: (key: string, id: string) => lists.get(key)?.some((file) => file.id === id && file.state === "failed"),
};

export function getComposerFiles(key: string): ComposerFile[] {
  return !conversationKeyDeleted(key) && owners.get(key) === currentOwner() ? lists.get(key) ?? EMPTY : EMPTY;
}

export function useComposerFiles(key: string): ComposerFile[] {
  useEffect(() => {
    mounted.retain(key);
    return () => { mounted.release(key); };
  }, [key]);
  return useSyncExternalStore(
    (l) => {
      listeners.add(l);
      return () => listeners.delete(l);
    },
    () => getComposerFiles(key),
    () => getComposerFiles(key),
  );
}

/** The files on the machine, in the order picked: what the message carries. */
export function readyFiles(key: string): AttachedFile[] {
  return getComposerFiles(key).flatMap((f) => (f.file ? [f.file] : []));
}

/** One still on its way: the message waits for it. */
export function filesBusy(key: string): boolean {
  return getComposerFiles(key).some((f) => f.state === "waiting" || f.state === "uploading");
}

/** Cancels one on its way, or takes it off the message. */
export function removeFile(key: string, id: string) {
  const job = jobs.get(id);
  job?.ctl?.abort();
  jobs.delete(id);
  set(key, getComposerFiles(key).filter((f) => f.id !== id));
  job?.pump(key);
}

/** The message went with the ready ones; a failed one stays to try again or remove. */
export function takeReadyFiles(key: string): AttachedFile[] {
  const list = getComposerFiles(key);
  const ready = list.filter((f) => f.file);
  ready.forEach((f) => jobs.delete(f.id));
  if (ready.length) set(key, list.filter((f) => !f.file));
  return ready.map((f) => f.file!);
}

/** Files already on the machine, ready tiles again (a send that did not go, a queued message taken back), as many as
 *  fit; returns the ones that did not. */
export function restoreFiles(key: string, files: AttachedFile[]): AttachedFile[] {
  if (conversationKeyDeleted(key)) return files;
  const room = Math.max(0, MAX_FILES - getComposerFiles(key).length);
  const back = files.slice(0, room).map((file) => ({ id: nextId(), name: file.name, size: file.size ?? 0, sent: file.size ?? 0, state: "ready" as const, file }));
  if (back.length) set(key, [...back, ...getComposerFiles(key)]);
  return files.slice(room);
}

/** The words of a message whose `<persona-file>` tags were taken out, and those files (an edit of the last message). */
export function splitFileTags(text: string): { text: string; files: AttachedFile[] } {
  const files: AttachedFile[] = [];
  const rest = text.replace(FILE_RE, (_, attrs: string) => {
    const a: Record<string, string> = {};
    for (const m of attrs.matchAll(/(\w+)="([^"]*)"/g)) a[m[1]] = unescapeAttr(m[2]);
    if (!a.path) return "";
    const num = (v?: string) => (v !== undefined && Number.isFinite(Number(v)) ? Number(v) : undefined);
    files.push({ kind: a.kind || "file", path: a.path, name: a.name || a.path.split("/").pop() || a.path, size: num(a.size), duration: num(a.duration) });
    return "\n";
  });
  return { text: files.length ? rest.trim() : text, files };
}

function escAttr(s: string) {
  return s.replace(/&/g, "&amp;").replace(/"/g, "&quot;").replace(/</g, "&lt;").replace(/>/g, "&gt;");
}

function unescapeAttr(s: string) {
  return s.replace(/&quot;/g, '"').replace(/&lt;/g, "<").replace(/&gt;/g, ">").replace(/&amp;/g, "&");
}

/** `<persona-file kind="file" path="…" name="…" size="…"/>`, as the phone writes it (iOS AttachedFile.xml). */
export function fileXML(f: AttachedFile): string {
  const d = f.duration !== undefined ? ` duration="${f.duration.toFixed(1)}"` : "";
  return `<persona-file kind="${escAttr(f.kind)}" path="${escAttr(f.path)}" name="${escAttr(f.name)}" size="${f.size ?? 0}"${d}/>`;
}

/** The message to send: what was typed, then a tag per file after a blank line. */
export function withFiles(text: string, files: AttachedFile[]): string {
  return files.length ? `${text}\n\n${files.map(fileXML).join("\n")}` : text;
}

// Retire the picked blobs as well as their tiles; an ignored abort must not restore the old conversation.
onConversationDeleted((mid, sid) => {
  const key = `${mid}/${sid}`;
  for (const [id, job] of jobs) if (job.key === key) { job.ctl?.abort(); jobs.delete(id); }
  set(key, []);
});
onCredentialChange(() => {
  for (const job of jobs.values()) job.ctl?.abort();
  jobs.clear(); lists.clear(); owners.clear(); emit();
});
