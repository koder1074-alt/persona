// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { initI18n } from "../../i18n";
import type { HubUpdateStatus } from "../../lib/hub-update";

let current: HubUpdateStatus;

type SettingsBody = { auto_update_nodes?: boolean };

const updateApi = vi.fn(async (path: string, opts?: { json?: SettingsBody }) => {
  switch (path) {
    case "/hub/update":
      return current;
    case "/hub/update/backups":
      return { backups: [] };
    case "/hub/update/history":
      return { history: [] };
    case "/hub/update/settings":
      current = { ...current, ...opts?.json };
      return current;
    default:
      return {};
  }
});

vi.mock("../../lib/api", async (original) => ({
  ...(await original<typeof import("../../lib/api")>()),
  api: (...args: Parameters<typeof updateApi>) => updateApi(...args),
}));

await initI18n("en");
const { HubSettings } = await import("./HubSettings");

let root: Root;
let host: HTMLDivElement;

const status = (overrides: Partial<HubUpdateStatus> = {}): HubUpdateStatus => ({
  version: "v1.0.0",
  build: 202612270000,
  channel: "release",
  source: "release",
  can_update: true,
  state: "idle",
  busy: [],
  auto: false,
  auto_update_nodes: false,
  auto_notice: false,
  hide_update_notice: false,
  confirmed: true,
  ...overrides,
});

const mount = async (next: HubUpdateStatus) => {
  current = next;
  await act(async () => root.render(<HubSettings />));
};

const computerSwitch = (label = "Update computers automatically") =>
  host.querySelector<HTMLButtonElement>(`button[role="switch"][aria-label="${label}"]`);

beforeEach(async () => {
  await initI18n("en");
  updateApi.mockClear();
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});

afterEach(async () => {
  await act(async () => root.unmount());
  host.remove();
});

describe("Settings › Hub automatic computer updates", () => {
  it.each([
    ["release", "Off by default. When on, each assistant updates the Persona service on supported computers after the Persona server confirms an update."],
    ["web-dev", "after the Persona server confirms the commit"],
  ] as const)("shows the opt-in switch and source-specific copy for %s", async (source, footer) => {
    await mount(status({ source, development: source === "web-dev" ? { configured: true, branch: "main" } : undefined }));

    const toggle = computerSwitch();
    expect(toggle).not.toBeNull();
    expect(toggle!.getAttribute("aria-checked")).toBe("false");
    expect(host.textContent).toContain(footer);
  });

  it.each(["release", "web-dev"] as const)("saves auto_update_nodes when toggled from %s", async (source) => {
    await mount(status({ source, development: source === "web-dev" ? { configured: true, branch: "main" } : undefined }));

    await act(async () => computerSwitch()!.click());

    expect(updateApi).toHaveBeenCalledWith("/hub/update/settings", {
      method: "PUT",
      json: { auto_update_nodes: true },
    });
    expect(computerSwitch()!.getAttribute("aria-checked")).toBe("true");
  });

  it.each([
    ["docker", { channel: "docker", can_update: false }],
    ["blocked release update", { can_update: false, why_not: "An update is blocked." }],
    ["unavailable web-dev update", { source: "web-dev", can_update: false, development: { configured: true, branch: "main" } }],
  ] as const)("keeps the policy visible and editable for %s", async (_label, overrides) => {
    await mount(status(overrides));

    const toggle = computerSwitch();
    expect(toggle).not.toBeNull();
    expect(host.querySelector('[data-settings-group="hub-computer-auto-update"]')).not.toBeNull();
    expect(host.querySelector('[data-settings-group="hub-auto-update"]')).toBeNull();

    await act(async () => toggle!.click());

    expect(updateApi).toHaveBeenCalledWith("/hub/update/settings", {
      method: "PUT",
      json: { auto_update_nodes: true },
    });
    expect(computerSwitch()!.getAttribute("aria-checked")).toBe("true");
  });

  it.each([
    ["zh-Hans", "自动更新电脑服务", "Persona 服务器确认更新后"],
    ["ja", "コンピューターを自動更新", "更新を確認した後"],
  ] as const)("renders the release copy in %s", async (lang, label, footer) => {
    await initI18n(lang);
    await mount(status());

    expect(computerSwitch(label)?.getAttribute("aria-label")).toBe(label);
    expect(host.textContent).toContain(footer);
  });

  it("hides the switch when an older Hub does not report the policy", async () => {
    await mount(status({ auto_update_nodes: undefined }));
    expect(computerSwitch()).toBeNull();
  });
});
