import { describe, expect, it } from "vitest";
import type { PublicPlacements } from "../../lib/ui-placements-client";
import { WEB_UI_PLACEMENTS_RELEASED } from "../../lib/ui-placements-released.gen";
import { releasedSpecFromDefaults, resolveRegionPlacements } from "../../lib/ui-placements-resolve";
import {
  uIPlacementID, uIPlacementManagerID, uIPlacementRegionID, uIPlacementRevision, uIPlacementScope,
  type UIPlacementBucket,
} from "../../lib/ui-placements-wire";
import {
  NAV_CONVERSATION_CREATE, NAV_CONVERSATION_DISPLAY, NAV_CONVERSATION_PINNED_SECTION,
  NAV_CONVERSATION_RECENT_SECTION, NAV_CONVERSATION_WAITING_SECTION, NAV_FULLSCREEN, NAV_OPEN_SPLIT,
  sidebarAgentsPlacementBinding, NAV_SEARCH_CHATS, NAV_THEME, SIDEBAR_CONVERSATIONS_REGION, SIDEBAR_HEADER_REGION,
} from "../sidebar-placements";
import { messageMorePlacementBinding } from "../chat/message-footer-placements";
import { tasksDetailToolbarPlacementBinding } from "../tasks/tasks-detail-toolbar-placements";
import { tasksDirectionOkrPlacementBinding } from "../tasks/tasks-direction-okr-placements";
import { agentsLaunchBarPlacementBinding } from "../agents/agents-launch-bar-placements";
import { WORKBENCH_REGIONS } from "./interface-layout-catalog";
import {
  applyOptimisticPlacementEdits,
  buildAdoptAndReorderOps,
  buildLimitOps,
  resolveWorkbenchRegion,
} from "./interface-layout-model";
import { reorderableOrderOf } from "./layout-workbench/projection";

function resolve(regionId: string, live: string[]) {
  const region = WORKBENCH_REGIONS.find(({ id }) => id === regionId)!;
  const region_id = uIPlacementRegionID(regionId);
  const scope = uIPlacementScope("web:regular");
  const bucket = (ids: string[]): UIPlacementBucket => ({
    region_id, scope, entries: ids.map((id) => ({ id: uIPlacementID(id), visibility: "pinned", binding: { hosts: ["web"] } })),
  });
  const releasedVis = new Map(
    (WEB_UI_PLACEMENTS_RELEASED[regionId]?.["web:regular"]?.entries ?? []).map((entry) => [entry.id, entry.visibility]),
  );
  const recBucket: UIPlacementBucket = {
    region_id,
    scope,
    entries: region.items
      .filter((item) => !item.hostProtected)
      .map((item) => ({
        id: uIPlacementID(item.id),
        visibility: releasedVis.get(item.id) ?? "pinned",
        binding: { hosts: ["web"] },
      })),
  };
  const snapshot: PublicPlacements = {
    layout: {
      owner: { kind: "hub_public", hub_scope: "test", manager_id: uIPlacementManagerID("owner") },
      revision: uIPlacementRevision("first"), baseline: [bucket(live)], overrides: [],
    },
    recommendation: { digest: "catalog", baseline: [recBucket] },
    effective: [bucket(live)],
  };
  const resolved = resolveWorkbenchRegion(region, snapshot, scope, "regular");
  return { snapshot, resolved, ids: resolved.items.map(({ item }) => item.id) };
}

describe("limit writes", () => {
  it("always emits a single limit leaf write without pre-adopting untouched regions", () => {
    const regionId = "core/message.footer";
    const { snapshot, resolved } = resolve(regionId, []);
    const ops = buildLimitOps(resolved, 2);
    expect(ops).toEqual([
      { op: "set_limit", target: { region_id: uIPlacementRegionID(regionId) }, limit: 2 },
    ]);

    const live = resolveWorkbenchRegion(
      WORKBENCH_REGIONS.find(({ id }) => id === regionId)!,
      snapshot, uIPlacementScope("web:regular"), "regular",
    );
    const afterFirst = { ...live, limit: 2, items: live.items.map((row) => ({ ...row, source: "live" as const })) };
    expect(buildLimitOps(afterFirst, 3)).toEqual([
      { op: "set_limit", target: { region_id: uIPlacementRegionID(regionId) }, limit: 3 },
    ]);
    expect(buildLimitOps(afterFirst, "unlimited")).toEqual([
      { op: "clear_override", target: { region_id: uIPlacementRegionID(regionId) }, leaf: "limit" },
    ]);

    const existing = resolve(SIDEBAR_CONVERSATIONS_REGION, []);
    expect(buildLimitOps(existing.resolved, 3)).toEqual([
      { op: "set_limit", target: { region_id: uIPlacementRegionID(SIDEBAR_CONVERSATIONS_REGION) }, limit: 3 },
    ]);
  });
});

describe("workbench catalog order", () => {
  it("anchors ordinary unadopted and protected entries through a local move", () => {
    for (const pair of [[NAV_THEME, NAV_FULLSCREEN], [NAV_FULLSCREEN, NAV_THEME]]) {
      const { ids, resolved } = resolve(SIDEBAR_HEADER_REGION, [NAV_SEARCH_CHATS, ...pair]);
      expect(ids).toEqual(["core/navigation.switch-assistant", NAV_SEARCH_CHATS, NAV_OPEN_SPLIT, ...pair, "protected/sidebar.collapse"]);
      expect(resolved.items[2].source).toBe("adoptable");
    }
  });

  it("keeps the actual hub anchors and adopts only Pinned when dragging Recent before it", () => {
    const live = [NAV_CONVERSATION_RECENT_SECTION, NAV_CONVERSATION_WAITING_SECTION, NAV_CONVERSATION_CREATE, NAV_CONVERSATION_DISPLAY];
    const { snapshot, resolved } = resolve(SIDEBAR_CONVERSATIONS_REGION, live);
    expect(resolved.liveEntryIds).toEqual(live);
    const { order, adoptable } = reorderableOrderOf(resolved);
    expect(order.filter((id) => !adoptable.includes(id))).toEqual([
      NAV_CONVERSATION_CREATE, NAV_CONVERSATION_DISPLAY, NAV_CONVERSATION_RECENT_SECTION, NAV_CONVERSATION_WAITING_SECTION,
    ]);
    const recent = uIPlacementID(NAV_CONVERSATION_RECENT_SECTION);
    const pinned = uIPlacementID(NAV_CONVERSATION_PINNED_SECTION);
    const edits = buildAdoptAndReorderOps(snapshot, uIPlacementRegionID(SIDEBAR_CONVERSATIONS_REGION), order, adoptable, recent, pinned);
    expect(edits).toMatchObject([
      { op: "adopt_recommendation", confirmed: [{ target: { id: pinned } }] },
      { op: "move_before", target: { id: pinned }, before_id: NAV_CONVERSATION_WAITING_SECTION },
    ]);
  });

  it.each([
    ["core/navigation.sidebar-hover-card", "core/navigation.hover-preview", "core/navigation.hover-activity", "core/navigation.hover-todo"],
    ["core/usage.popover", "core/usage.pinned-bar", "core/usage.refresh", "core/usage.scale-toggle"],
    ["core/conversation.task-tray", "core/conversation.task-tray-bar", "core/conversation.task-tray-needs", "core/conversation.task-tray-review"],
    ["core/message.process-blocks", "core/message.background-activity", "core/message.thinking-block", "core/message.turn-changes"],
  ])("only permutes the independently ordered controls of %s", (region, fixed, first, last) => {
    const { ids, resolved } = resolve(region, [last, fixed, first]);
    expect(ids).toEqual(resolved.region.items.map(({ id }) => id === first ? last : id === last ? first : id));
    if (region === "core/message.process-blocks") {
      expect(reorderableOrderOf(resolved).order).not.toContain(fixed);
    }
  });
});

describe("released action bindings in Interface layout", () => {
  it.each([messageMorePlacementBinding, sidebarAgentsPlacementBinding, tasksDetailToolbarPlacementBinding])(
    "covers every runtime binding and keeps its recommended default in $region",
    ({ region, entries }) => {
      const { resolved, snapshot } = resolve(region, []);
      const items = resolved.region.items.filter(item => !item.hostProtected);
      expect(Object.fromEntries(items.map(item => [item.id, item.defaultVisibility]))).toEqual(
        Object.fromEntries(Object.entries(entries).map(([id, binding]) => [
          id, typeof binding === "string" ? binding : binding.defaultVisibility,
        ])),
      );
      const scope = uIPlacementScope("web:regular");
      const releasedEntries = WEB_UI_PLACEMENTS_RELEASED[region]?.["web:regular"]?.entries ?? [];
      const releasedById = new Map(releasedEntries.map((entry) => [entry.id, entry]));
      const released = items.flatMap((item) => {
        const gen = releasedById.get(item.id);
        const expected = gen && !gen.mounts ? gen.visibility : item.releasedVisibility;
        return expected && expected !== item.defaultVisibility ? [{ item, expected }] : [];
      });
      expect(released.length).toBeGreaterThan(0);
      const bucket: UIPlacementBucket = {
        region_id: uIPlacementRegionID(region), scope,
        entries: released.map(({ item }) => ({ id: uIPlacementID(item.id), visibility: "hidden", binding: { hosts: ["web"] } })),
      };
      snapshot.recommendation.baseline = [bucket];
      for (const state of [undefined, snapshot]) {
        const rows = resolveWorkbenchRegion(resolved.region, state, scope, "regular").items;
        for (const { item, expected } of released) {
          expect(rows.find(row => row.item.id === item.id)).toMatchObject({
            source: state ? "adoptable" : "bundled", visibility: expected,
          });
        }
      }
      snapshot.effective = [bucket];
      const rows = resolveWorkbenchRegion(resolved.region, snapshot, scope, "regular").items;
      for (const { item } of released) {
        expect(rows.find(row => row.item.id === item.id)).toMatchObject({ source: "live", visibility: "hidden" });
      }
    },
  );

  it("keeps a released tool in More when its first edit is a reorder", () => {
    const region = uIPlacementRegionID("core/tasks.detail-toolbar");
    const tool = uIPlacementID("core/tasks.split");
    const refresh = uIPlacementID("core/tasks.refresh");
    const { snapshot } = resolve(region, [refresh]);
    const ops = buildAdoptAndReorderOps(snapshot, region, [tool, refresh], [tool], tool, refresh, "after");
    expect(ops.slice(0, 2)).toMatchObject([
      { op: "adopt_recommendation", confirmed: [{ target: { id: tool } }] },
      { op: "set_visibility", target: { id: tool }, visibility: "more" },
    ]);
  });

  it("exposes core/agents.launch-bar in WORKBENCH_REGIONS aligned with agentsLaunchBarPlacementBinding", () => {
    const region = WORKBENCH_REGIONS.find((r) => r.id === agentsLaunchBarPlacementBinding.region);
    expect(region).toBeDefined();
    expect(region?.scene).toBe("new_agent");
    expect(region?.clients).toEqual(["web"]);
    const catalogDefaults = Object.fromEntries(region!.items.map((item) => [item.id, item.defaultVisibility]));
    expect(catalogDefaults).toEqual(agentsLaunchBarPlacementBinding.entries);
  });

  it("exposes core/tasks.direction-okr in WORKBENCH_REGIONS aligned with tasksDirectionOkrPlacementBinding", () => {
    const region = WORKBENCH_REGIONS.find((r) => r.id === tasksDirectionOkrPlacementBinding.region);
    expect(region).toBeDefined();
    expect(region?.scene).toBe("tasks");
    expect(region?.clients).toEqual(["web"]);
    const catalogDefaults = Object.fromEntries(region!.items.map((item) => [item.id, item.defaultVisibility]));
    expect(catalogDefaults).toEqual(
      Object.fromEntries(
        Object.entries(tasksDirectionOkrPlacementBinding.entries).map(([id, b]) => [id, b.defaultVisibility]),
      ),
    );
  });

  it("drops stale server resolved during optimistic preview so edits appear immediately, then switches back on reread", () => {
    const scope = uIPlacementScope("web:regular");
    const regionId = uIPlacementRegionID("core/conversation.header");
    const tasksId = uIPlacementID("core/conversation.tasks");
    const filesId = uIPlacementID("core/conversation.files");
    const baseEntries = [
      { id: tasksId, visibility: "pinned" as const, binding: { hosts: ["web"] } },
      { id: filesId, visibility: "more" as const, binding: { hosts: ["web"] } },
    ];
    const spec = releasedSpecFromDefaults(regionId, "overflow", [tasksId, filesId], {
      [tasksId]: "pinned",
      [filesId]: "more",
    });

    const beforeWrite: PublicPlacements = {
      layout: {
        owner: { kind: "hub_public", hub_scope: "test", manager_id: uIPlacementManagerID("owner") },
        revision: uIPlacementRevision("r1"),
        baseline: [{ scope: uIPlacementScope("global"), region_id: regionId, entries: baseEntries }],
        overrides: [],
      },
      recommendation: {
        digest: "d1",
        baseline: [{ scope: uIPlacementScope("global"), region_id: regionId, entries: baseEntries }],
      },
      effective: [{ scope, region_id: regionId, entries: baseEntries }],
      resolved: [
        {
          scope,
          region_id: regionId,
          count_rule: "overflow",
          entries: [
            { id: tasksId, visibility: "pinned", source: "adopted" },
            { id: filesId, visibility: "more", source: "adopted" },
          ],
        },
      ],
    };

    // Before write: resolveRegionPlacements consumes the authoritative server resolved bucket.
    expect(resolveRegionPlacements(beforeWrite, "regular", spec)).toMatchObject({
      fromServerResolved: true,
      visibility: { [tasksId]: "pinned", [filesId]: "more" },
    });

    // Optimistic preview strips stale `resolved` so the user's hide edit is visible immediately via local merge.
    const preview = applyOptimisticPlacementEdits(beforeWrite, scope, [
      { op: "set_visibility", target: { region_id: regionId, id: tasksId }, visibility: "hidden" },
    ]);
    expect(preview.resolved).toBeUndefined();
    expect(resolveRegionPlacements(preview, "regular", spec)).toMatchObject({
      fromServerResolved: false,
      visibility: { [tasksId]: "hidden", [filesId]: "more" },
    });

    // After canonical GET reread returns fresh server `resolved`, resolveRegionPlacements switches back to the server result.
    const afterReread: PublicPlacements = {
      ...preview,
      layout: { ...preview.layout, revision: uIPlacementRevision("r2") },
      resolved: [
        {
          scope,
          region_id: regionId,
          count_rule: "overflow",
          entries: [
            { id: tasksId, visibility: "hidden", source: "override" },
            { id: filesId, visibility: "more", source: "adopted" },
          ],
        },
      ],
    };
    expect(resolveRegionPlacements(afterReread, "regular", spec)).toMatchObject({
      fromServerResolved: true,
      visibility: { [tasksId]: "hidden", [filesId]: "more" },
    });
  });
});

describe("unadopted Web workbench visibility matches WEB_UI_PLACEMENTS_RELEASED", () => {
  // Explicit allowlists — every newly added Web region/control is checked against
  // WEB_UI_PLACEMENTS_RELEASED by default unless explicitly justified here.
  const NON_UI_PLACEMENTS_WEB_REGIONS = new Set<string>([
    "core/navigation.sidebar-pages",
    "core/overview.cards-and-sections",
  ]);
  // core/message.more declares top-level visibility "hidden" with per-mount defaults in
  // WEB_UI_PLACEMENTS_RELEASED (`mounts.desktop` / `mounts.context` / `mounts.side`);
  // the workbench shows the in-mount shipped defaults.
  const MOUNT_SCOPED_EXCEPTIONS: Readonly<Record<string, Readonly<Record<"regular" | "compact", "pinned" | "more" | "hidden">>>> = {
    "core/message.read-side-threads": { regular: "more", compact: "more" },
    "core/message.send-to-parent": { regular: "pinned", compact: "more" },
    "core/message.promote-side-question": { regular: "pinned", compact: "hidden" },
    "core/message.publish-review": { regular: "more", compact: "more" },
    "core/message.pick-for-forward": { regular: "more", compact: "more" },
  };

  it("matches WEB_UI_PLACEMENTS_RELEASED across every Web region and form factor (empty layout, with and without recommendation)", () => {
    const webRegions = WORKBENCH_REGIONS.filter((region) => region.clients.includes("web"));
    const nonPlacementIds = webRegions.filter((region) => region.owner !== "ui_placements").map((r) => r.id).sort();
    expect(nonPlacementIds).toEqual([...NON_UI_PLACEMENTS_WEB_REGIONS].sort());

    const placementRegions = webRegions.filter((region) => region.owner === "ui_placements");
    const observedMountExceptions = new Set<string>();

    for (const formFactor of ["regular", "compact"] as const) {
      const scopeKey = formFactor === "compact" ? "web:compact" : "web:regular";
      const scope = uIPlacementScope(scopeKey);
      const recBuckets = new Map<string, UIPlacementBucket>();
      for (const region of placementRegions) {
        for (const item of region.items) {
          if (item.hostProtected) continue;
          if (item.formFactors && !item.formFactors.includes(formFactor)) continue;
          const targetRid = item.targetRegionId ?? region.id;
          let bucket = recBuckets.get(targetRid);
          if (!bucket) {
            bucket = { region_id: uIPlacementRegionID(targetRid), scope, entries: [] };
            recBuckets.set(targetRid, bucket);
          }
          // Mirror real server recommendations (where compact header session-overview/new-chat and
          // file preview publish-review/reload/history recommend "more" while shipped released differs).
          const recVis = (formFactor === "compact" && item.compactVisibility)
            ? item.compactVisibility
            : item.defaultVisibility;
          bucket.entries!.push({
            id: uIPlacementID(item.id),
            visibility: recVis,
            binding: { hosts: ["web"] },
          });
        }
      }
      const emptyLayoutWithRec: PublicPlacements = {
        layout: {
          owner: { kind: "hub_public", hub_scope: "test", manager_id: uIPlacementManagerID("owner") },
          revision: uIPlacementRevision("empty"),
          baseline: [],
          overrides: [],
        },
        recommendation: { digest: "real-rec", baseline: [...recBuckets.values()] },
        effective: [],
      };

      for (const snapshot of [undefined, emptyLayoutWithRec]) {
        const mode = snapshot ? "adoptable-with-rec" : "bundled-no-snapshot";
        for (const region of placementRegions) {
          const resolved = resolveWorkbenchRegion(region, snapshot, scope, formFactor);
          for (const row of resolved.items) {
            if (row.item.hostProtected) continue;
            const targetRid = row.item.targetRegionId ?? region.id;
            const genEntry =
              WEB_UI_PLACEMENTS_RELEASED[targetRid]?.[scopeKey]?.entries.find(
                (entry) => entry.id === row.item.id,
              ) ??
              (targetRid === "core/composer.actions"
                ? WEB_UI_PLACEMENTS_RELEASED["core/composer.status-bar"]?.[scopeKey]?.entries.find(
                    (entry) => entry.id === row.item.id,
                  )
                : undefined);
            expect(genEntry, `missing WEB_UI_PLACEMENTS_RELEASED entry for ${targetRid}/${row.item.id}@${scopeKey}`).toBeDefined();
            if (genEntry!.mounts) {
              expect(
                row.item.id in MOUNT_SCOPED_EXCEPTIONS,
                `unlisted mount-scoped entry ${targetRid}/${row.item.id}`,
              ).toBe(true);
              observedMountExceptions.add(row.item.id);
              expect(row.visibility, `${mode} ${region.id}/${row.item.id}@${scopeKey}`).toBe(
                MOUNT_SCOPED_EXCEPTIONS[row.item.id]![formFactor],
              );
              continue;
            }
            expect(row.visibility, `${mode} ${region.id}/${row.item.id}@${scopeKey}`).toBe(genEntry!.visibility);
          }
        }
      }
    }

    expect([...observedMountExceptions].sort()).toEqual(Object.keys(MOUNT_SCOPED_EXCEPTIONS).sort());
  });

  it("keeps native scope display defaults unchanged for multi-client regions", () => {
    const header = WORKBENCH_REGIONS.find((r) => r.id === "core/conversation.header")!;
    const iosCompact = resolveWorkbenchRegion(header, undefined, uIPlacementScope("ios:compact"), "compact");
    expect(iosCompact.items.find((r) => r.item.id === "core/conversation.session-overview")?.visibility).toBe("more");
    expect(iosCompact.items.find((r) => r.item.id === "core/conversation.new-chat")?.visibility).toBe("more");
    const webCompact = resolveWorkbenchRegion(header, undefined, uIPlacementScope("web:compact"), "compact");
    expect(webCompact.items.find((r) => r.item.id === "core/conversation.session-overview")?.visibility).toBe("pinned");
    expect(webCompact.items.find((r) => r.item.id === "core/conversation.new-chat")?.visibility).toBe("pinned");
  });
});
