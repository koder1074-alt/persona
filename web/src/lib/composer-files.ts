// A composer's files (#8361, docs/protocol/protocol.md "Sending files"; iOS FileAttachments): each picked file is uploaded
// to the conversation's machine, `TOGETHER` at a time, and waits as a tile above the input until the message goes with
// it as a `<persona-file kind="file">` tag after what was typed. Nothing goes into the text. Kept per draft key outside
// the composer, so an upload goes on when the box shows another conversation or closes, and a failed one stays to try
// again or remove.
import { ApiError, errorText } from "./api";
import { conversationKeyDeleted } from "./conversation-deleted";
import { getComposerFiles, MAX_FILES, uploadState } from "./composer-file-drafts";
import { getState } from "./store";
import { t } from "../i18n";
import { toast } from "../ui/atoms";

export {
  fileXML, filesBusy, getComposerFiles, MAX_FILES, readyFiles, removeFile, restoreFiles, splitFileTags,
  takeReadyFiles, useComposerFiles, withFiles, type ComposerFile,
} from "./composer-file-drafts";

const { jobs, currentOwner, mounted, nextId, set, update, isFailed } = uploadState;

/** How many upload at once; the others wait their turn. */
export const TOGETHER = 3;
/** What the hub takes in one chat upload (proto.MaxUploadBytes). */
export const MAX_FILE_BYTES = 200 * 1024 * 1024;
/** Failed uploads stay retryable in their draft, but unmounted ones must not retain arbitrary File objects forever. */
const MAX_FAILED_JOBS = 40;
const MAX_FAILED_JOB_BYTES = 256 * 1024 * 1024;

/** Where a file goes: the composer's own destination (a health conversation's reports), else kept with the chat's
 *  pictures where the hub knows how or may (its features not in yet: an older hub refuses it and the file goes again
 *  without), else the temp directory as before. */
export function fileDestination(own: string | undefined, features: readonly string[]): string | undefined {
  return own ?? (!features.length || features.includes("upload_attachment") ? "attachment" : undefined);
}

/** Files picked for the composer `key` of a conversation on machine `mid`. Returns what was refused and why, for the
 *  composer to say: over the count, or too big. */
export function addFiles(key: string, mid: string, picked: File[], dest?: string): { tooMany: number; tooBig: string[] } {
  if (conversationKeyDeleted(key)) return { tooMany: 0, tooBig: [] };
  const room = Math.max(0, MAX_FILES - getComposerFiles(key).length);
  const tooBig = picked.slice(0, room).filter((f) => f.size > MAX_FILE_BYTES).map((f) => f.name);
  const taken = picked.slice(0, room).filter((f) => f.size <= MAX_FILE_BYTES);
  const where = fileDestination(dest, getState().features);
  const added = taken.map((blob) => {
    const id = nextId();
    jobs.set(id, { key, mid, blob, dest: where, owner: currentOwner(), pump });
    return { id, name: blob.name, size: blob.size, sent: 0, state: "waiting" as const };
  });
  if (added.length) set(key, [...getComposerFiles(key), ...added]);
  pump(key);
  return { tooMany: Math.max(0, picked.length - room), tooBig };
}

/** Releases the oldest failed upload Blobs from unmounted drafts while leaving the error tile and its name in place. */
export function trimFailedFileJobs(maxJobs = MAX_FAILED_JOBS, maxBytes = MAX_FAILED_JOB_BYTES): string[] {
  const evicted: string[] = [];
  for (;;) {
    const retained = [...jobs.entries()]
      .filter(([id, job]) => job.blob && isFailed(job.key, id))
      .map(([id, job]) => ({ id, job }));
    const bytes = retained.reduce((sum, { job }) => sum + (job.blob?.size ?? 0), 0);
    if (retained.length <= maxJobs && bytes <= maxBytes) break;
    const victim = retained.find(({ job }) => !mounted.has(job.key));
    if (!victim) break;
    victim.job.blob = undefined;
    update(victim.job.key, victim.id, { needsFile: true, error: undefined });
    evicted.push(victim.id);
  }
  return evicted;
}

/** A failed one goes again. False means its Blob was released and the caller should open the file picker instead. */
export function retryFile(key: string, id: string): boolean {
  const file = getComposerFiles(key).find((f) => f.id === id && f.state === "failed");
  const job = jobs.get(id);
  if (!file || !job?.blob || file.needsFile) {
    if (file && job && !job.blob) update(key, id, { needsFile: true, error: undefined });
    return false;
  }
  update(key, id, { state: "waiting", sent: 0, error: undefined, needsFile: undefined });
  pump(key);
  return true;
}

/** The upload code, loaded on first use (it stays out of the first screen) and once for every upload. */
let loaded: Promise<typeof import("./file-ops")> | undefined;
const uploadCode = () =>
  (loaded ??= import("./file-ops").catch((e) => {
    loaded = undefined; // a chunk that did not load is asked for again next time
    throw e;
  }));

/** Starts the next waiting ones of `key` while fewer than `TOGETHER` are on their way. */
function pump(key: string) {
  let running = getComposerFiles(key).filter((f) => f.state === "uploading").length;
  for (const f of getComposerFiles(key)) {
    if (running >= TOGETHER) break;
    if (f.state !== "waiting" || !jobs.has(f.id)) continue;
    running++;
    update(key, f.id, { state: "uploading" });
    void run(f.id);
  }
}

async function run(id: string) {
  const job = jobs.get(id);
  if (!job) return;
  const blob = job.blob;
  if (!blob) {
    update(job.key, id, { state: "failed", needsFile: true, error: undefined });
    return;
  }
  const ctl = new AbortController();
  job.ctl = ctl;
  const progress = (sent: number) => {
    if (jobs.get(id) === job) update(job.key, id, { sent });
  };
  try {
    const { uploadAttachment } = await uploadCode();
    if (jobs.get(id) !== job || job.owner !== currentOwner() || conversationKeyDeleted(job.key)) return;
    let out;
    try {
      out = await uploadAttachment(job.mid, blob, { dest: job.dest, signal: ctl.signal, onProgress: progress });
    } catch (e) {
      // an older hub refused the destination: the temp directory, as before
      if (job.dest !== "attachment" || !(e instanceof ApiError) || e.status !== 400 || !/unknown dest/.test(e.message)) throw e;
      job.dest = undefined;
      out = await uploadAttachment(job.mid, blob, { signal: ctl.signal, onProgress: progress });
    }
    if (jobs.get(id) !== job || job.owner !== currentOwner() || conversationKeyDeleted(job.key)) return;
    const size = out.size || blob.size;
    jobs.delete(id); // on the machine: the picked file is no longer needed
    update(job.key, id, { state: "ready", sent: size, size, file: { kind: "file", path: out.path, name: blob.name, size } });
  } catch (e) {
    if (jobs.get(id) !== job || ctl.signal.aborted) return;
    const error = e instanceof ApiError && e.code === "too_large" ? t("chat-composer.file_too_large") : errorText(e);
    update(job.key, id, { state: "failed", sent: 0, error });
    toast(t("chat-composer.upload_failed", { error }), "error");
  } finally {
    job.ctl = undefined;
    pump(job.key);
    trimFailedFileJobs();
  }
}
