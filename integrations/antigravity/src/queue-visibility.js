import { findLeadingContextBlocks, hasContextKind } from "../../runtime-sdk/lib/compat.js";

function verifiedSupervisionSource(meta) {
  if (!meta || typeof meta !== "object" || meta.author === "user" || meta.kind !== "supervision") return false;
  return meta.relay_id === undefined || typeof meta.relay_id === "string" &&
    /^[A-Za-z0-9][A-Za-z0-9:_.-]{0,255}$/.test(meta.relay_id);
}

function entrySource(entry) {
  return entry?.params?.message_source ?? entry?.messageSource;
}

// Structured provenance for inputs Persona created for internal supervision. This never matches
// a composer-visible phrase: callers supply the RPC message_source or the persisted source envelope.
export function internalQueueText(text, source) {
  if (source && typeof source === "object") return verifiedSupervisionSource(source);
  const value = typeof text === "string" ? text : "";
  const { blocks } = findLeadingContextBlocks(value);
  for (const block of blocks) {
    if (!hasContextKind(block.attrs, ["message-source"], false)) continue;
    try {
      const meta = JSON.parse(value.slice(block.openEnd, block.closeAt).trim());
      if (meta && typeof meta === "object") return verifiedSupervisionSource(meta);
    } catch {
      // Malformed metadata is not proof of supervision.
    }
    // The first message-source block is authoritative, as in StructuredItemSource.
    return false;
  }
  return false;
}

export function visibleQueueIndexes(entries) {
  const visible = [];
  const internal = [];
  for (let i = 0; i < entries.length; i++) {
    const entry = entries[i];
    (internalQueueText(entry?.queueText, entrySource(entry)) ? internal : visible).push(i);
  }
  return { visible, internal };
}

export function visibleQueue(entries) {
  return visibleQueueIndexes(entries).visible.map(i => entries[i].queueText);
}

export function visibleUnconfirmed(entries, reviewIndexes) {
  const { visible } = visibleQueueIndexes(entries);
  const positions = new Map(visible.map((real, shown) => [real, shown]));
  return reviewIndexes.flatMap(real => positions.has(real) ? [positions.get(real)] : []);
}

export function internalUnconfirmedCount(entries) {
  return entries.filter(entry => internalQueueText(entry?.queueText, entrySource(entry)) && !!entry.input?.dispatch).length;
}

// reorderVisibleQueue keeps every internal entry in its original slot. Deletion
// removes only unkept owner slots; an explicit permutation fills kept owner slots
// in the requested order. Entry identity is retained for cancellation/journaling.
export function reorderVisibleQueue(entries, indexes) {
  const { visible } = visibleQueueIndexes(entries);
  const keepReal = indexes.map(index => visible[index]);
  const kept = new Set(keepReal);
  const moved = indexes.some((index, order) => order > 0 && index < indexes[order - 1]);
  let next = 0;
  return entries.flatMap((entry, real) => {
    if (internalQueueText(entry?.queueText, entrySource(entry))) return [entry];
    if (!kept.has(real)) return [];
    return [entries[moved ? keepReal[next++] : real]];
  });
}
