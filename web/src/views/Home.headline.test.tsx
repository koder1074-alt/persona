// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeAll, beforeEach, expect, it, vi } from "vitest";
import { initI18n, t } from "../i18n";
import { receiveFeedItems } from "../lib/feed";
import { DIRECTION_OUTLINE_LAB_KEY } from "../lib/labs";
import { loadPages } from "../lib/lazy-page";
import { DISMISSED_RECAP_FAILURES_KEY } from "../lib/morning";
import { getState, reset } from "../lib/store";
import { Home } from "./Home";

vi.hoisted(() => {
  window.matchMedia ??= vi.fn().mockReturnValue({ matches: false, addEventListener() {}, removeEventListener() {} });
});

let pending: Promise<void> | undefined;
vi.mock("./overview/MorningStory", async (original) => {
  const story = await original<typeof import("./overview/MorningStory")>();
  return {
    ...story,
    FollowUps(props: React.ComponentProps<typeof story.FollowUps>) {
      if (pending) throw pending;
      return <story.FollowUps {...props} />;
    },
  };
});

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
let host: HTMLDivElement;
let root: Root;
const render = () => act(async () => root.render(<Home onToggleSidebar={() => {}} />));
const headline = () => host.querySelector("h1")!;
const links = () => [...headline().parentElement!.querySelectorAll("a")];
const highlighted = () => host.querySelectorAll(".outline-2[id^=overview-]");

beforeAll(async () => { await loadPages(); }, 60_000);

beforeEach(async () => {
  await initI18n("en");
  history.replaceState(null, "", "/overview");
  vi.stubGlobal("fetch", vi.fn(async () => Response.json({ tasks: [] })));
  const now = new Date();
  const at = now.toISOString();
  Object.assign(getState(), {
    loaded: true,
    assistant: { main: "daily", conversations: [], machine_id: "box" },
    interactions: [{ id: "question", kind: "question", machine_id: "box", session_id: "chat" }],
    todos: [{ id: "due", title: "Send the invoice", created_at: at, updated_at: at, due_at: at }],
  });
  receiveFeedItems([{
    id: "today", conversation: "daily", at, kind: "today",
    body: {
      date: now.toLocaleDateString("sv"),
      done: [{ id: "one", title: "Book tickets" }, { id: "two", title: "Pack" }],
      failed: [{ id: "report", title: "Summary", kind: "routine", at }],
      meetings: [{ title: "Planning", start: at }],
    },
  }]);
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});

afterEach(async () => {
  act(() => root.unmount());
  pending = undefined;
  host.remove();
  localStorage.removeItem(DIRECTION_OUTLINE_LAB_KEY);
  localStorage.removeItem(DISMISSED_RECAP_FAILURES_KEY);
  history.replaceState(null, "", "/");
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  reset();
  await initI18n("zh-Hans");
});

it.each(["en", "zh-Hans", "ja"] as const)("keeps each %s count inside its complete, focusable phrase", async (lang) => {
  await initI18n(lang);
  await render();
  const phrases = [
    t("overview-morning.needs", { count: 1 }),
    t("overview-morning.head_done", { count: 2, n: 2 }),
    t("overview-morning.head_meetings", { count: 1, n: 1 }),
    t("overview-morning.head_follow", { count: 1, n: 1 }),
  ];
  expect(headline().textContent).toBe(phrases.join(t("overview-morning.head_separator")));
  expect(links().map((a) => a.textContent)).toEqual([...phrases, t("overview-morning.failed", { count: 1 })]);
  expect(links().every((a) => a.tabIndex === 0)).toBe(true);
  const [needs, done, meetings, follow] = links();
  expect(needs.querySelector(".text-status-needs-ink .bg-status-needs[aria-hidden]")).not.toBeNull();
  expect(done.querySelector(".text-green")?.textContent).toBe("2");
  expect(meetings.querySelector(".text-accent")?.textContent).toBe("1");
  expect(follow.querySelector(".text-attention")?.textContent).toBe("1");
});

it("focuses, scrolls and briefly marks only the requested section, including clicks on the numbers", async () => {
  await render();
  vi.useFakeTimers();
  const [needs, done, meetings, follow, failed] = links();
  for (const [source, title] of [
    [needs, "lib-state-labels.needs_you"],
    [done.querySelector("span")!, "overview-morning.yesterday"],
    [meetings, "overview-morning.today"],
    [follow.querySelector("span")!, "overview-morning.follow"],
    [failed, "overview-morning.yesterday"],
  ] as const) {
    const heading = [...host.querySelectorAll("section h2")].find((h) => h.textContent === t(title))!;
    const section = heading.closest("section")!.parentElement!;
    section.scrollIntoView = vi.fn();
    act(() => source.click());
    expect(section.scrollIntoView).toHaveBeenCalledWith({ block: "start", behavior: "smooth" });
    expect(document.activeElement).toBe(section);
    expect([...highlighted()]).toEqual([section]);
    act(() => vi.advanceTimersByTime(800));
  }
  act(() => vi.advanceTimersByTime(800));
  expect(highlighted()).toHaveLength(0);
  expect(location.href).toMatch(/\/overview$/);
});

it("restarts feedback on the same destination and cancels the timer on unmount", async () => {
  await render();
  vi.useFakeTimers();
  const [, done, , , failed] = links();
  const target = host.querySelector<HTMLElement>(done.hash)!;
  target.scrollIntoView = vi.fn();
  act(() => done.click());
  act(() => vi.advanceTimersByTime(1000));
  act(() => failed.click());
  act(() => vi.advanceTimersByTime(600));
  expect(highlighted()[0]).toBe(target);
  expect(vi.getTimerCount()).toBe(1);
  act(() => root.render(null));
  expect(vi.getTimerCount()).toBe(0);
});

it("handles Space and reduced motion while Follow-ups is suspended", async () => {
  let resume!: () => void;
  pending = new Promise<void>((resolve) => { resume = resolve; });
  await render();
  const follow = links()[3];
  const target = host.querySelector<HTMLElement>(follow.hash)!;
  expect(target.querySelector("section")).toBeNull();
  target.scrollIntoView = vi.fn();
  vi.spyOn(window, "matchMedia").mockReturnValue({ matches: true } as MediaQueryList);
  follow.focus();
  const key = new KeyboardEvent("keydown", { key: " ", bubbles: true, cancelable: true });
  act(() => { follow.dispatchEvent(key); });
  expect(key.defaultPrevented).toBe(true);
  expect(target.scrollIntoView).toHaveBeenCalledWith({ block: "start", behavior: "auto" });
  await act(async () => { pending = undefined; resume(); });
  expect(target.querySelector("h2")?.textContent).toBe(t("overview-morning.follow"));
  expect(highlighted()[0]).toBe(target);
  expect(location.pathname).toBe("/overview");
});

it("opens To-dos when the direction outline replaces Follow-ups", async () => {
  localStorage.setItem(DIRECTION_OUTLINE_LAB_KEY, "1");
  await render();
  expect(host.querySelector("[data-overview-outline]")).not.toBeNull();
  expect(host.querySelector("#overview-follow")).toBeNull();
  const follow = links()[3];
  expect(follow.getAttribute("href")).toBe("/todos");
  act(() => follow.click());
  expect(location.pathname + location.search).toBe("/todos");
  expect(highlighted()).toHaveLength(0);
});

it("drops a recovered routine failure from the headline and renders it as muted history", async () => {
  const now = new Date();
  const failedAt = new Date(now.getTime() - 2 * 3_600_000).toISOString();
  const recoveredAt = new Date(now.getTime() - 3_600_000).toISOString();
  vi.stubGlobal("fetch", vi.fn(async () => Response.json({
    tasks: [
      { id: "report", title: "Summary", prompt: "", repeat: "daily", enabled: true, last_status: "ok", last_phase: "succeeded", last_run: recoveredAt },
      { id: "disabled", title: "Paused", prompt: "", repeat: "daily", enabled: false, last_status: "failed", last_run: failedAt },
    ],
  })));
  receiveFeedItems([{
    id: "today", conversation: "daily", at: now.toISOString(), kind: "today",
    body: {
      date: now.toLocaleDateString("sv"),
      done: [{ id: "one", title: "Book tickets" }],
      failed: [
        { id: "report", title: "Summary", kind: "routine", at: failedAt },
        { id: "disabled", title: "Paused", kind: "routine", at: failedAt },
      ],
    },
  }]);
  await render();
  expect(links().map((a) => a.textContent)).not.toContain(t("overview-morning.failed", { count: 1 }));
  expect(links().map((a) => a.textContent)).not.toContain(t("overview-morning.failed", { count: 2 }));
  const recoveredRow = host.querySelector(`[data-recap-row="failed:routine:report:${failedAt}"]`)!;
  expect(recoveredRow.getAttribute("data-recap-recovered")).toBe("true");
  expect(recoveredRow.textContent).toContain(t("overview-morning.recap_routine_recovered"));
  expect(recoveredRow.querySelector("button")).toBeNull();
  const stoppedRow = host.querySelector(`[data-recap-row="failed:routine:disabled:${failedAt}"]`)!;
  expect(stoppedRow.getAttribute("data-recap-stopped")).toBe("true");
  expect(stoppedRow.textContent).toContain(t("overview-morning.recap_routine_off"));
});

it("dismisses an active failure from the headline and remembers it across remounts", async () => {
  await render();
  expect(links().map((a) => a.textContent)).toContain(t("overview-morning.failed", { count: 1 }));
  const row = host.querySelector<HTMLLIElement>('[data-recap-row^="failed:routine:report:"]')!;
  const dismissBtn = row.querySelector<HTMLButtonElement>("button")!;
  expect(dismissBtn.textContent).toBe(t("overview-morning.recap_dismiss"));
  act(() => dismissBtn.click());
  expect(links().map((a) => a.textContent)).not.toContain(t("overview-morning.failed", { count: 1 }));
  expect(row.getAttribute("data-recap-dismissed")).toBe("true");
  expect(row.textContent).toContain(t("overview-morning.recap_dismissed"));
  expect(row.querySelector("button")).toBeNull();

  // Remounting Overview keeps the dismissed failure quiet in the headline.
  act(() => root.unmount());
  root = createRoot(host);
  await render();
  expect(links().map((a) => a.textContent)).not.toContain(t("overview-morning.failed", { count: 1 }));
  const remountedRow = host.querySelector<HTMLLIElement>('[data-recap-row^="failed:routine:report:"]')!;
  expect(remountedRow.getAttribute("data-recap-dismissed")).toBe("true");
});
