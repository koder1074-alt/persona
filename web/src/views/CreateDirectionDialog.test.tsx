// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { initI18n, t } from "../i18n";
import { DIRECTION_NAME_MAX_LENGTH } from "../lib/direction-quota";
import type { Direction } from "../lib/direction-tree";
import type { Session } from "../lib/types";
import { CreateDirectionDialog, type CreateDirectionDialogDeps } from "./CreateDirectionDialog";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const dir = (id: string, name: string): Direction => ({
  id,
  name,
  counts: { working: 0, needs_you: 0, stuck: 0, review: 0 },
  running: false,
  tasks: [],
});

const createdSession = (id = "conv-new", manager?: string): Session => ({
  machine_id: "m1",
  session_id: id,
  title: "",
  cwd: "/work",
  status: "idle",
  state: "idle",
  assistant: true,
  ...(manager ? { manager } : {}),
});

function setNativeValue(el: HTMLInputElement | HTMLTextAreaElement, value: string) {
  const proto = el instanceof HTMLTextAreaElement ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
  const setter = Object.getOwnPropertyDescriptor(proto, "value")?.set;
  setter?.call(el, value);
  el.dispatchEvent(new Event("input", { bubbles: true }));
}

describe("CreateDirectionDialog", () => {
  let host: HTMLDivElement;
  let root: Root;

  beforeEach(async () => {
    await initI18n("en");
    host = document.createElement("div");
    document.body.append(host);
    root = createRoot(host);
  });

  afterEach(async () => {
    act(() => root.unmount());
    host.remove();
    document.body.innerHTML = "";
    vi.restoreAllMocks();
    await initI18n("zh-Hans");
  });

  const nameInput = () => document.querySelector<HTMLInputElement>("[data-create-direction-name]")!;
  const promptInput = () => document.querySelector<HTMLTextAreaElement>("[data-create-direction-prompt]")!;
  const submitButton = () => document.querySelector<HTMLButtonElement>("[data-create-direction-submit]")!;
  const retryButton = () => document.querySelector<HTMLButtonElement>("[data-create-direction-retry]")!;
  const openChatButton = () => document.querySelector<HTMLButtonElement>("[data-create-direction-open-chat]")!;

  const flush = async () => {
    for (let i = 0; i < 6; i++) {
      await act(async () => {
        await Promise.resolve();
      });
    }
  };

  it("validates required trimmed name, auto-focuses input, and enforces backend maxLength", async () => {
    const startConversation = vi.fn();
    act(() => {
      root.render(
        <CreateDirectionDialog
          open
          onClose={vi.fn()}
          directions={[]}
          directionLimit={100}
          pinnedIds={[]}
          manager={null}
          deps={{ startConversation }}
        />,
      );
    });
    await flush();

    expect(document.activeElement).toBe(nameInput());
    expect(nameInput().maxLength).toBe(DIRECTION_NAME_MAX_LENGTH);
    expect(submitButton().disabled).toBe(true);

    // Whitespace-only input stays disabled and Enter displays inline validation error.
    act(() => {
      setNativeValue(nameInput(), "   ");
    });
    expect(submitButton().disabled).toBe(true);
    act(() => {
      nameInput().dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", bubbles: true, cancelable: true }));
    });
    expect(document.querySelector("[data-create-direction-name-error]")?.textContent).toBe(
      t("direction-sessions.create_name_required"),
    );
    expect(startConversation).not.toHaveBeenCalled();
  });

  it("creates an empty direction without sending a first message when prompt is blank", async () => {
    const session = createdSession("dir-empty");
    const deps: CreateDirectionDialogDeps = {
      startConversation: vi.fn().mockResolvedValue({ session }),
      makeDirection: vi.fn().mockResolvedValue({ id: "dir-empty" }),
      noteConversation: vi.fn(),
      upsertSession: vi.fn(),
      noteSent: vi.fn(),
      refresh: vi.fn().mockResolvedValue(undefined),
      navigate: vi.fn(),
      notify: vi.fn(),
    };
    const onClose = vi.fn();
    const onNavigate = vi.fn();

    act(() => {
      root.render(
        <CreateDirectionDialog
          open
          onClose={onClose}
          onNavigate={onNavigate}
          directions={[dir("d1", "Existing")]}
          directionLimit={100}
          pinnedIds={["d1"]}
          manager={null}
          deps={deps}
        />,
      );
    });
    await flush();

    expect(document.querySelector("[data-direction-quota]")?.textContent).toBe(
      t("direction-sessions.assign_quota", { used: 1, limit: 100 }),
    );

    act(() => {
      setNativeValue(nameInput(), "  Q4 Launch  ");
    });
    await act(async () => {
      submitButton().click();
    });
    await flush();

    expect(deps.startConversation).toHaveBeenCalledTimes(1);
    expect(deps.startConversation).toHaveBeenCalledWith({ prompt: "" }, undefined, expect.any(String));
    expect(deps.noteConversation).toHaveBeenCalledWith("dir-empty", undefined);
    expect(deps.upsertSession).toHaveBeenCalledWith(session);
    expect(deps.noteSent).not.toHaveBeenCalled();
    expect(deps.makeDirection).toHaveBeenCalledWith("dir-empty", { title: "Q4 Launch" }, undefined);
    expect(deps.refresh).toHaveBeenCalledTimes(1);
    expect(onClose).toHaveBeenCalledTimes(1);
    expect(deps.notify).toHaveBeenCalledWith(
      t("direction-sessions.create_done", { name: "Q4 Launch" }),
      "ok",
    );
    expect(deps.navigate).toHaveBeenCalledWith({ name: "persona", sid: "dir-empty" });
    expect(onNavigate).toHaveBeenCalledTimes(1);
  });

  it("sends initial prompt, records optimistic outbox, and passes X-Persona-Manager headers across start and make", async () => {
    const session = createdSession("dir-prompt");
    const deps: CreateDirectionDialogDeps = {
      startConversation: vi.fn().mockResolvedValue({ session }),
      makeDirection: vi.fn().mockResolvedValue({ id: "dir-prompt" }),
      noteConversation: vi.fn(),
      upsertSession: vi.fn(),
      noteSent: vi.fn(),
      refresh: vi.fn().mockResolvedValue(undefined),
      navigate: vi.fn(),
      notify: vi.fn(),
    };
    const onClose = vi.fn();

    act(() => {
      root.render(
        <CreateDirectionDialog
          open
          onClose={onClose}
          directions={[]}
          directionLimit={100}
          pinnedIds={[]}
          manager="ops"
          deps={deps}
        />,
      );
    });
    await flush();

    act(() => {
      setNativeValue(nameInput(), "Release Ops");
      setNativeValue(promptInput(), "  Audit rollout checklist  ");
    });
    await act(async () => {
      submitButton().click();
    });
    await flush();

    expect(deps.startConversation).toHaveBeenCalledWith(
      { prompt: "Audit rollout checklist" },
      { "X-Persona-Manager": "ops" },
      expect.any(String),
    );
    expect(deps.noteConversation).toHaveBeenCalledWith("dir-prompt", "ops");
    expect(deps.upsertSession).toHaveBeenCalledWith({ ...session, manager: "ops" });
    expect(deps.noteSent).toHaveBeenCalledWith("m1", "dir-prompt", { text: "Audit rollout checklist" });
    expect(deps.makeDirection).toHaveBeenCalledWith(
      "dir-prompt",
      { title: "Release Ops" },
      { "X-Persona-Manager": "ops" },
    );
    expect(deps.navigate).toHaveBeenCalledWith({ name: "persona", sid: "dir-prompt" });
    expect(onClose).toHaveBeenCalledTimes(1);
  });

  it("shows quota full state with unpinned-first in-place cleanup and unlocks creation after ending a direction", async () => {
    const session = createdSession("dir-after-cleanup");
    const deps: CreateDirectionDialogDeps = {
      startConversation: vi.fn().mockResolvedValue({ session }),
      makeDirection: vi.fn().mockResolvedValue({ id: "dir-after-cleanup" }),
      endDirection: vi.fn().mockResolvedValue({}),
      noteConversation: vi.fn(),
      upsertSession: vi.fn(),
      noteSent: vi.fn(),
      refresh: vi.fn().mockResolvedValue(undefined),
      navigate: vi.fn(),
      notify: vi.fn(),
    };
    const onClose = vi.fn();

    act(() => {
      root.render(
        <CreateDirectionDialog
          open
          onClose={onClose}
          directions={[dir("dir-pinned", "Pinned Direction"), dir("dir-stale", "Stale Unpinned")]}
          directionLimit={2}
          pinnedIds={["dir-pinned"]}
          manager="ops"
          deps={deps}
        />,
      );
    });
    await flush();

    expect(document.querySelector("[data-direction-quota]")?.textContent).toBe(
      t("direction-sessions.assign_quota_full", { used: 2, limit: 2 }),
    );
    const items = [...document.querySelectorAll<HTMLElement>("[data-direction-cleanup-item]")];
    expect(items.map((el) => el.dataset.directionCleanupItem)).toEqual(["dir-stale", "dir-pinned"]);
    expect(items[0].dataset.directionCleanupPinned).toBe("false");
    expect(items[1].dataset.directionCleanupPinned).toBe("true");

    act(() => {
      setNativeValue(nameInput(), "Fresh Direction");
    });
    expect(submitButton().disabled).toBe(true);

    // Inline two-step confirmation ends the unpinned direction and unlocks submission without closing dialog.
    act(() => {
      document.querySelector<HTMLButtonElement>('[data-direction-cleanup-end="dir-stale"]')!.click();
    });
    await act(async () => {
      document.querySelector<HTMLButtonElement>('[data-direction-cleanup-confirm="dir-stale"]')!.click();
    });
    await flush();

    expect(deps.endDirection).toHaveBeenCalledWith("dir-stale", { "X-Persona-Manager": "ops" });
    expect(onClose).not.toHaveBeenCalled();
    expect(document.querySelector("[data-direction-quota]")?.textContent).toBe(
      t("direction-sessions.assign_quota", { used: 1, limit: 2 }),
    );
    expect(document.querySelector("[data-direction-cleanup-panel]")).toBeNull();
    expect(submitButton().disabled).toBe(false);

    await act(async () => {
      submitButton().click();
    });
    await flush();

    expect(deps.startConversation).toHaveBeenCalledTimes(1);
    expect(deps.makeDirection).toHaveBeenCalledWith("dir-after-cleanup", { title: "Fresh Direction" }, { "X-Persona-Manager": "ops" });
    expect(onClose).toHaveBeenCalledTimes(1);
  });

  it("preserves created session on step-2 /make failure and retries only /make without duplicating conversations", async () => {
    const session = createdSession("dir-semi");
    const makeDirection = vi
      .fn()
      .mockRejectedValueOnce(new Error("503 service unavailable"))
      .mockResolvedValueOnce({ id: "dir-semi" });
    const deps: CreateDirectionDialogDeps = {
      startConversation: vi.fn().mockResolvedValue({ session }),
      makeDirection,
      noteConversation: vi.fn(),
      upsertSession: vi.fn(),
      noteSent: vi.fn(),
      refresh: vi.fn().mockResolvedValue(undefined),
      navigate: vi.fn(),
      notify: vi.fn(),
    };
    const onClose = vi.fn();

    act(() => {
      root.render(
        <CreateDirectionDialog
          open
          onClose={onClose}
          directions={[]}
          directionLimit={100}
          pinnedIds={[]}
          manager={null}
          deps={deps}
        />,
      );
    });
    await flush();

    act(() => {
      setNativeValue(nameInput(), "Design Review");
      setNativeValue(promptInput(), "Start the audit");
    });
    await act(async () => {
      submitButton().click();
    });
    await flush();

    expect(deps.startConversation).toHaveBeenCalledTimes(1);
    expect(makeDirection).toHaveBeenCalledTimes(1);
    expect(onClose).not.toHaveBeenCalled();
    expect(document.querySelector("[data-create-direction-error]")?.textContent).toContain("503 service unavailable");
    expect(promptInput().disabled).toBe(true);
    expect(retryButton()).not.toBeNull();
    expect(openChatButton()).not.toBeNull();

    // Retry ONLY calls /make and never creates a second conversation.
    await act(async () => {
      retryButton().click();
    });
    await flush();

    expect(deps.startConversation).toHaveBeenCalledTimes(1);
    expect(makeDirection).toHaveBeenCalledTimes(2);
    expect(makeDirection).toHaveBeenLastCalledWith("dir-semi", { title: "Design Review" }, undefined);
    expect(onClose).toHaveBeenCalledTimes(1);
    expect(deps.navigate).toHaveBeenCalledWith({ name: "persona", sid: "dir-semi" });
  });

  it("handles older 20-cap hub refusal during /make with in-place cleanup and fallback open-chat recovery", async () => {
    const session = createdSession("dir-cap");
    const dirs = Array.from({ length: 20 }, (_, i) => dir(`d-${i + 1}`, `Dir ${i + 1}`));
    const deps: CreateDirectionDialogDeps = {
      startConversation: vi.fn().mockResolvedValue({ session }),
      makeDirection: vi.fn().mockRejectedValueOnce(new Error("at most 20 directions may be active at once")),
      noteConversation: vi.fn(),
      upsertSession: vi.fn(),
      noteSent: vi.fn(),
      refresh: vi.fn().mockResolvedValue(undefined),
      navigate: vi.fn(),
      notify: vi.fn(),
    };
    const onClose = vi.fn();

    act(() => {
      root.render(
        <CreateDirectionDialog
          open
          onClose={onClose}
          directions={dirs}
          directionLimit={100}
          pinnedIds={[]}
          manager={null}
          deps={deps}
        />,
      );
    });
    await flush();

    act(() => {
      setNativeValue(nameInput(), "Overflow Dir");
    });
    await act(async () => {
      submitButton().click();
    });
    await flush();

    expect(document.querySelector("[data-direction-cleanup-panel]")).not.toBeNull();
    expect(document.querySelector("[data-direction-quota]")?.textContent).toBe(
      t("direction-sessions.assign_quota_full", { used: 20, limit: 20 }),
    );
    expect(retryButton().disabled).toBe(true);

    // Fallback opens the already-created chat directly without calling startConversation or makeDirection again.
    act(() => {
      openChatButton().click();
    });
    expect(onClose).toHaveBeenCalledTimes(1);
    expect(deps.navigate).toHaveBeenCalledWith({ name: "persona", sid: "dir-cap" });
  });

  it("enforces single-flight submission and fences stale completions on manager change", async () => {
    let resolveStart!: (value: { session: Session }) => void;
    const startConversation = vi.fn(
      () => new Promise<{ session: Session }>((resolve) => { resolveStart = resolve; }),
    );
    const makeDirection = vi.fn().mockResolvedValue({});
    const navigate = vi.fn();
    const onClose = vi.fn();

    act(() => {
      root.render(
        <CreateDirectionDialog
          open
          onClose={onClose}
          directions={[]}
          directionLimit={100}
          pinnedIds={[]}
          manager="alpha"
          deps={{ startConversation, makeDirection, navigate, noteConversation: vi.fn(), upsertSession: vi.fn(), refresh: vi.fn() }}
        />,
      );
    });
    await flush();

    act(() => {
      setNativeValue(nameInput(), "Single Flight");
    });
    act(() => {
      submitButton().click();
      submitButton().click();
    });
    expect(startConversation).toHaveBeenCalledTimes(1);

    // Switch manager while request is in flight: stale resolution must not call /make, close, or navigate.
    act(() => {
      root.render(
        <CreateDirectionDialog
          open
          onClose={onClose}
          directions={[]}
          directionLimit={100}
          pinnedIds={[]}
          manager="beta"
          deps={{ startConversation, makeDirection, navigate, noteConversation: vi.fn(), upsertSession: vi.fn(), refresh: vi.fn() }}
        />,
      );
    });
    await act(async () => {
      resolveStart({ session: createdSession("dir-stale-flight") });
    });
    await flush();

    expect(makeDirection).not.toHaveBeenCalled();
    expect(onClose).not.toHaveBeenCalled();
    expect(navigate).not.toHaveBeenCalled();
  });
});
