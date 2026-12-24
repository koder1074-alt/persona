// Shared direction quota, name length, and active-direction resolution helpers
// reused by DirectionAssignmentDialog and CreateDirectionDialog.
import { leaderDirections, type Direction, type DirectionTree } from "./direction-tree";
import type { AssistantInfo } from "./types";

/** Default active direction cap when an older hub omits `assistant.direction_limit`. */
export const DEFAULT_DIRECTION_LIMIT = 100;

/** Maximum length for a direction name (aligned with server `directionNameMost = 40`). */
export const DIRECTION_NAME_MAX_LENGTH = 40;

/** Extracts the numeric cap from a server direction-limit refusal (supports en/zh-Hans/ja and older 20-cap hubs). */
export function parseDirectionLimitError(message: string): number | null {
  if (!message) return null;
  const match =
    /at most\s+(\d+)\s+directions/i.exec(message)
    ?? /最多只能同时开启\s*(\d+)\s*个方向/.exec(message) // i18n-ignore: matches server zh-Hans direction_limit response
    ?? /同時に有効にできる方向は最大\s*(\d+)\s*件/.exec(message); // i18n-ignore: matches server ja direction_limit response
  if (!match) return null;
  const parsed = Number(match[1]);
  return Number.isFinite(parsed) && parsed > 0 ? parsed : null;
}

/** Resolves the effective direction cap from the assistant profile, defaulting to 100 on older hubs. */
export function resolveDirectionLimit(assistant: Pick<AssistantInfo, "direction_limit"> | null | undefined): number {
  return typeof assistant?.direction_limit === "number" && assistant.direction_limit > 0
    ? assistant.direction_limit
    : DEFAULT_DIRECTION_LIMIT;
}

/** Combines direction-tree leaders with any active `assistant.leaders` entries not yet present in the tree. */
export function resolveActiveDirections(
  tree: DirectionTree | null | undefined,
  assistant: Pick<AssistantInfo, "leaders" | "conversations"> | null | undefined,
): Direction[] {
  const fromTree = leaderDirections(tree);
  const knownIds = new Set(fromTree.map((d) => d.id));
  const missingFromTree: Direction[] = [];
  for (const id of assistant?.leaders ?? []) {
    if (!id || knownIds.has(id)) continue;
    const conv = assistant?.conversations?.find((c) => c.session_id === id);
    missingFromTree.push({
      id,
      name: conv?.title || id,
      counts: { working: 0, needs_you: 0, stuck: 0, review: 0 },
      running: false,
      tasks: [],
    });
  }
  return missingFromTree.length > 0 ? [...fromTree, ...missingFromTree] : fromTree;
}
