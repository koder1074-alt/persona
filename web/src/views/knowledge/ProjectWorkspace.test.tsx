// @vitest-environment jsdom
import { describe, expect, it } from "vitest";
import { projectDesks } from "./ProjectWorkspace";
import { projectWorkspaceSource } from "../../lib/labs-project-workspace";
import { CONFIGURATION_VERSION } from "../../lib/configuration/contract";

const storageKey = "persona.labs.project_workspace";

describe("Project workspace pilot", () => {
  const desk = { name: "Lake train", direction_id: "test-01", project: "travel", folder: "trips/directions/rail" };
  it("keeps multiple directions scoped to the exact project slug and ignores unrelated entries", () => {
    const second = { ...desk, name: "Walks", direction_id: "test-02", folder: "trips/directions/walk" };
    const index = JSON.stringify([desk, { ...desk, project: "other" }, second]);
    expect(projectDesks(index, "travel")).toEqual([desk, second]);
    expect(projectDesks(index, "renamed")).toEqual([]);
  });
  it("does not treat arbitrary paths or missing identities as workspaces", () => {
    const bad = [null, { ...desk, direction_id: "" }, ...["..", "file://", "/trips/directions/lake", "trips/directions/..", "trips/directions/lake/file"].map((folder) => ({ ...desk, folder }))];
    expect(projectDesks(JSON.stringify(bad), "travel")).toEqual([]);
  });
  it("defaults off with no stored choice and honors an explicit opt-in", async () => {
    localStorage.removeItem(storageKey);
    expect(await projectWorkspaceSource.read()).toMatchObject({
      values: { project_workspace: false },
      groups: [{ fields: [{ id: "project_workspace", default: false }] }],
    });
    localStorage.setItem(storageKey, "1");
    expect(await projectWorkspaceSource.read()).toMatchObject({ values: { project_workspace: true } });
    localStorage.removeItem(storageKey);
  });
  it("flips the choice through the settings source and reset returns to the off default", async () => {
    localStorage.removeItem(storageKey);
    const read = () => projectWorkspaceSource.read() as Promise<{ revision: string; values: Record<string, unknown> }>;

    let doc = await read();
    await projectWorkspaceSource.update({
      schema_version: CONFIGURATION_VERSION, id: "project-workspace", revision: doc.revision,
      changes: { project_workspace: true },
    });
    expect(localStorage.getItem(storageKey)).toBe("1");
    doc = await read();
    expect(doc.values.project_workspace).toBe(true);

    await projectWorkspaceSource.update({
      schema_version: CONFIGURATION_VERSION, id: "project-workspace", revision: doc.revision,
      changes: { project_workspace: false },
    });
    expect(localStorage.getItem(storageKey)).toBe("0");
    doc = await read();
    expect(doc.values.project_workspace).toBe(false);

    await projectWorkspaceSource.update({
      schema_version: CONFIGURATION_VERSION, id: "project-workspace", revision: doc.revision,
      reset: ["project_workspace"],
    });
    expect(localStorage.getItem(storageKey)).toBeNull();
    doc = await read();
    expect(doc.values.project_workspace).toBe(false);
  });
  it("refuses an update whose revision is stale", async () => {
    localStorage.removeItem(storageKey);
    await expect(projectWorkspaceSource.update({
      schema_version: CONFIGURATION_VERSION, id: "project-workspace", revision: "stale",
      changes: { project_workspace: true },
    })).rejects.toMatchObject({ code: "configuration_conflict" });
    expect(localStorage.getItem(storageKey)).toBeNull();
  });
});
