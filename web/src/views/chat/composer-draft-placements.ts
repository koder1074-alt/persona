import type { ShellContribution } from "../../core/ui-contracts";
import type { UIPlacementVisibility } from "../../lib/ui-placements-wire";

type DraftTool = Extract<ShellContribution, { role: "composer"; region: "core/composer.draft-tools" }>;
export const COMPOSER_DRAFT_TOOLS = "core/composer.draft-tools" satisfies DraftTool["region"];
export const COMPOSER_DRAFT_PREVIEW = "core/composer.draft-preview" satisfies DraftTool["id"];

export const composerDraftPlacementBinding = {
  region: COMPOSER_DRAFT_TOOLS,
  entries: {
    [COMPOSER_DRAFT_PREVIEW]: { defaultVisibility: "hidden" },
  },
} as const;

// Draft tools stay beside the editor. Only an accepted Web placement can expose them.
export function projectComposerDraftTools(visibility: ReadonlyMap<string, UIPlacementVisibility>) {
  return { showPreview: visibility.get(COMPOSER_DRAFT_PREVIEW) === "pinned" };
}
