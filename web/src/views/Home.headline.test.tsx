// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeAll, beforeEach, expect, it, vi } from "vitest";
import { initI18n, t } from "../i18n";
import { receiveFeedItems } from "../lib/feed";
import { DIRECTION_OUTLINE_LAB_KEY } from "../lib/labs";
import { loadPages } from "../lib/lazy-page";
import { chooseManager, resetManagerChoice } from "../lib/manager-choice";
import { resetRoster, setRoster } from "../lib/managers";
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

const atLocalDay = (dayOffset: number, hour: number) => {
  const now = new Date();
  return new Date(now.getFullYear(), now.getMonth(), now.getDate() + dayOffset, hour, 15).toISOString();
};

function replaceToday(body: { done?: { id: string; title: string; at?: string }[]; failed?: { id: string; title: string; kind: "routine"; at: string }[] }) {
  const now = new Date();
  receiveFeedItems([{
    id: "today", conversation: "daily", at: now.toISOString(), kind: "today",
    body: { date: now.toLocaleDateString("sv"), meetings: [], ...body },
  }]);
}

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
  localStorage.removeItem(`${DISMISSED_RECAP_FAILURES_KEY}:m-2`);
  history.replaceState(null, "", "/");
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  resetRoster();
  resetManagerChoice();
  reset();
  await initI18n("zh-Hans");
});

it.each(["en", "zh-Hans", "ja"] as const)("keeps each %s count inside its complete, focusable phrase", async (lang) => {
  await initI18n(lang);
  await render();
  const phrases = [
    t("overview-morning.needs", { count: 1 }),
    t("overview-morning.head_follow", { count: 1, n: 1 }),
    t("overview-morning.head_meetings", { count: 1, n: 1 }),
    t("overview-morning.head_done_day", { count: 2, n: 2, day: t("overview-morning.head_day_today") }),
  ];
  expect(headline().textContent).toBe(phrases.join(t("overview-morning.head_separator")));
  expect(links().map((a) => a.textContent)).toEqual([...phrases, t("overview-morning.failed", { count: 1 })]);
  expect(links().every((a) => a.tabIndex === 0)).toBe(true);
  const [needs, follow, meetings, done] = links();
  expect(needs.querySelector(".text-status-needs-ink .bg-status-needs[aria-hidden]")).not.toBeNull();
  expect(done.querySelector(".text-green")?.textContent).toBe("2");
  expect(meetings.querySelector(".text-accent")?.textContent).toBe("1");
  expect(follow.querySelector(".text-attention")?.textContent).toBe("1");
  const order = ["overview-follow", "overview-today", "overview-yesterday"].map((id) => host.querySelector(`#${id}`)!);
  expect(order.every((section, i) => i === 0 || order[i - 1].compareDocumentPosition(section) & Node.DOCUMENT_POSITION_FOLLOWING)).toBe(true);
});

it("focuses, scrolls and briefly marks only the requested section, including clicks on the numbers", async () => {
  await render();
  vi.useFakeTimers();
  const [needs, follow, meetings, done, failed] = links();
  for (const source of [
    needs,
    follow,
    meetings,
    done,
    failed,
  ] as const) {
    const section = host.querySelector<HTMLElement>(source.hash)!;
    expect(section).not.toBeNull();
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
  const [, , , done, failed] = links();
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
  const follow = links()[1];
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
  const follow = links()[1];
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

it("puts all-yesterday completions and failures in Yesterday and links the headline there", async () => {
  const yesterdayAt = atLocalDay(-1, 18);
  replaceToday({
    done: [{ id: "old", title: "Finished last evening", at: yesterdayAt }],
    failed: [{ id: "old-failure", title: "Old failure", kind: "routine", at: yesterdayAt }],
  });
  await render();
  const done = links().find((a) => a.textContent === t("overview-morning.head_done_day", { count: 1, n: 1, day: t("overview-morning.head_day_yesterday") }))!;
  const failed = links().at(-1)!;
  expect(done.hash).toBe("#overview-yesterday");
  expect(failed.hash).toBe("#overview-yesterday");
  expect(host.querySelector("#overview-yesterday [data-recap-row^='done:old']")).not.toBeNull();
  expect(host.querySelector("#overview-yesterday [data-recap-row^='failed:routine:old-failure']")).not.toBeNull();
  expect(host.querySelector("[data-overview-today-recap]")).toBeNull();
  expect(host.querySelector("#overview-yesterday [data-recap-day='today']")).toBeNull();
});

it.each([
  [0, 1, "1 thing done today", "#overview-today"],
  [0, 2, "2 things done today", "#overview-today"],
  [-1, 1, "1 thing done yesterday", "#overview-yesterday"],
  [-1, 2, "2 things done yesterday", "#overview-yesterday"],
] as const)("renders the English single-day done phrase at day offset %i with %i item(s)", async (day, count, expected, hash) => {
  const at = atLocalDay(day, 7);
  replaceToday({
    done: Array.from({ length: count }, (_, i) => ({ id: `phrase-${i}`, title: `Finished ${i}`, at })),
    failed: [],
  });
  await render();
  const done = links().find((a) => a.querySelector(".text-green"))!;
  expect(done.textContent).toBe(expected);
  expect(done.hash).toBe(hash);
});

it("uses the spanning wording and Today target when completions cross local calendar days", async () => {
  const todayAt = atLocalDay(0, 7);
  const yesterdayAt = atLocalDay(-1, 18);
  replaceToday({
    done: [
      { id: "early", title: "Finished this morning", at: todayAt },
      { id: "late", title: "Finished last evening", at: yesterdayAt },
    ],
    failed: [{ id: "old-failure", title: "Old failure", kind: "routine", at: yesterdayAt }],
  });
  await render();
  const done = links().find((a) => a.textContent === t("overview-morning.head_done", { count: 2, n: 2 }))!;
  const failed = links().at(-1)!;
  expect(done.hash).toBe("#overview-today");
  expect(failed.hash).toBe("#overview-yesterday");
  expect(host.querySelector("#overview-today [data-recap-row='done:early']")).not.toBeNull();
  expect(host.querySelector("#overview-yesterday [data-recap-row='done:late']")).not.toBeNull();
  expect(host.querySelector("#overview-yesterday [data-recap-row='done:early']")).toBeNull();
});

it("does not call older-than-yesterday completions yesterday-only", async () => {
  replaceToday({
    done: [{ id: "older", title: "Finished earlier", at: atLocalDay(-2, 18) }],
    failed: [],
  });
  await render();
  const done = links().find((a) => a.textContent === t("overview-morning.head_done", { count: 1, n: 1 }))!;
  expect(done.hash).toBe("#overview-yesterday");
  expect(host.querySelector("#overview-yesterday [data-recap-row='done:older']")).not.toBeNull();
  expect(host.querySelector("#overview-today [data-recap-row='done:older']")).toBeNull();
});

it("sends an active today failure to Today even when all completions are yesterday", async () => {
  const todayAt = atLocalDay(0, 7);
  const yesterdayAt = atLocalDay(-1, 18);
  replaceToday({
    done: [{ id: "old", title: "Finished last evening", at: yesterdayAt }],
    failed: [{ id: "new-failure", title: "New failure", kind: "routine", at: todayAt }],
  });
  await render();
  const failed = links().at(-1)!;
  expect(failed.textContent).toBe(t("overview-morning.failed", { count: 1 }));
  expect(failed.hash).toBe("#overview-today");
  expect(host.querySelector("#overview-today [data-recap-row^='failed:routine:new-failure']")).not.toBeNull();
  expect(host.querySelector("#overview-yesterday [data-recap-row^='failed:routine:new-failure']")).toBeNull();
});

it("dismisses an active failure from the headline and remembers it across remounts", async () => {
  await render();
  expect(links().map((a) => a.textContent)).toContain(t("overview-morning.failed", { count: 1 }));
  const row = host.querySelector<HTMLLIElement>('[data-recap-row^="failed:routine:report:"]')!;
  const dismissBtn = row.querySelector<HTMLButtonElement>("button")!;
  expect(dismissBtn.textContent).toBe(t("overview-morning.recap_dismiss"));
  expect(dismissBtn.className).toContain("touch-hit");
  expect(dismissBtn.className).toContain("whitespace-nowrap");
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

it("refetches routines and prevents cross-assistant crosstalk when switching managers on a mounted Overview", async () => {
  const now = new Date();
  const failedAt = new Date(now.getTime() - 2 * 3_600_000).toISOString();
  const recoveredAt = new Date(now.getTime() - 3_600_000).toISOString();
  setRoster({
    default: "assistant",
    managers: [
      { id: "assistant", name: "Default", online: true, builtin: true },
      { id: "m-2", name: "Work", online: true },
    ],
  });
  const requests: { manager: string; resolve: (res: Response) => void }[] = [];
  vi.stubGlobal("fetch", vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), "http://hub.example.com");
    const manager = new Headers(init?.headers).get("X-Persona-Manager") ?? "default";
    if (url.pathname === "/api/v1/assistant") {
      return Promise.resolve(Response.json({ main: manager === "m-2" ? "daily-m2" : "daily", conversations: [], machine_id: "box" }));
    }
    if (url.pathname !== "/api/v1/assistant/tasks") return Promise.resolve(Response.json({}));
    return new Promise<Response>((resolve) => {
      requests.push({ manager, resolve });
    });
  }));
  receiveFeedItems([
    {
      id: "today-1", conversation: "daily", at: now.toISOString(), kind: "today",
      body: {
        date: now.toLocaleDateString("sv"),
        done: [],
        failed: [{ id: "morning", title: "Morning brief", kind: "routine", at: failedAt }],
      },
    },
    {
      id: "today-2", conversation: "daily-m2", at: now.toISOString(), kind: "today",
      body: {
        date: now.toLocaleDateString("sv"),
        done: [],
        failed: [{ id: "morning", title: "Morning brief", kind: "routine", at: failedAt }],
      },
    },
  ]);

  await render();
  expect(requests.map((r) => r.manager)).toEqual(["default"]);
  await act(async () => {
    requests[0].resolve(Response.json({
      tasks: [{ id: "morning", title: "Morning brief", prompt: "", repeat: "daily", enabled: true, last_status: "ok", last_phase: "succeeded", last_run: recoveredAt }],
    }));
  });
  expect(host.querySelector(`[data-recap-row="failed:routine:morning:${failedAt}"]`)?.getAttribute("data-recap-recovered")).toBe("true");
  expect(links().map((a) => a.textContent)).not.toContain(t("overview-morning.failed", { count: 1 }));

  // Switch to m-2 with a genuine failure on the same shared routine ID ("morning") while m-2's /assistant/tasks is still pending.
  await act(async () => { chooseManager("m-2"); });
  expect(requests.map((r) => r.manager)).toEqual(["default", "m-2"]);
  // Immediately after switching (before m-2's routines resolve), the previous manager's recovered routine must NOT hide m-2's failure.
  const m2RowPending = host.querySelector(`[data-recap-row="failed:routine:morning:${failedAt}"]`)!;
  expect(m2RowPending).not.toBeNull();
  expect(m2RowPending.getAttribute("data-recap-recovered")).toBeNull();
  expect(links().map((a) => a.textContent)).toContain(t("overview-morning.failed", { count: 1 }));

  // Resolve m-2 with its own failed routine; failure remains active.
  await act(async () => {
    requests[1].resolve(Response.json({
      tasks: [{ id: "morning", title: "Morning brief", prompt: "", repeat: "daily", enabled: true, last_status: "failed", last_phase: "failed", last_run: failedAt }],
    }));
  });
  expect(links().map((a) => a.textContent)).toContain(t("overview-morning.failed", { count: 1 }));

  // Dismissing m-2's failure must not leak to the default assistant's failure with the same key.
  act(() => host.querySelector<HTMLButtonElement>(`[data-recap-row="failed:routine:morning:${failedAt}"] button`)!.click());
  expect(links().map((a) => a.textContent)).not.toContain(t("overview-morning.failed", { count: 1 }));

  // Switch back to default while starting a slow fetch for default, then switch to m-2 before default's response lands:
  // a late response from default must not overwrite m-2's routines.
  await act(async () => { chooseManager(null); });
  expect(requests.map((r) => r.manager)).toEqual(["default", "m-2", "default"]);
  // Default assistant's failure is NOT marked dismissed just because m-2 dismissed the same routine key.
  const defaultRowPending = host.querySelector(`[data-recap-row="failed:routine:morning:${failedAt}"]`)!;
  expect(defaultRowPending).not.toBeNull();
  expect(defaultRowPending.getAttribute("data-recap-dismissed")).toBeNull();

  // Switch back to m-2 with a new failure timestamp and let the stale default request resolve late.
  const newerFailedAt = new Date(now.getTime() - 1_800_000).toISOString();
  receiveFeedItems([{
    id: "today-3", conversation: "daily-m2", at: now.toISOString(), kind: "today",
    body: {
      date: now.toLocaleDateString("sv"),
      done: [],
      failed: [{ id: "morning", title: "Morning brief", kind: "routine", at: newerFailedAt }],
    },
  }]);
  await act(async () => { chooseManager("m-2"); });
  expect(requests.map((r) => r.manager)).toEqual(["default", "m-2", "default", "m-2"]);
  // Late stale response from default with recovered routine after newerFailedAt must be ignored.
  await act(async () => {
    requests[2].resolve(Response.json({
      tasks: [{ id: "morning", title: "Morning brief", prompt: "", repeat: "daily", enabled: true, last_status: "ok", last_phase: "succeeded", last_run: now.toISOString() }],
    }));
  });
  expect(host.querySelector(`[data-recap-row="failed:routine:morning:${newerFailedAt}"]`)?.getAttribute("data-recap-recovered")).toBeNull();
  expect(links().map((a) => a.textContent)).toContain(t("overview-morning.failed", { count: 1 }));
});
