import { readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";
import { displayUsageAccounts, type UsageAccount } from "./usage-windows";

const file = new URL("../../../spec/fixtures/usage-windows/visibility.json", import.meta.url);
const fixture = JSON.parse(readFileSync(file, "utf8")) as { now: string; accounts: UsageAccount[]; visible: string[] };
const now = Date.parse(fixture.now);

describe("usage window visibility", () => {
  it("uses the manager's policy for meters without losing the identity or changing the cache", () => {
    const rows = displayUsageAccounts(fixture.accounts, now);
    expect(rows.filter((a) => a.windows.length).map((a) => a.id)).toEqual(fixture.visible);
    expect(rows.filter((a) => !a.windows.length && a.notice).map((a) => a.id)).toEqual(["expired", "flagged"]);
    expect(rows.flatMap((a) => a.windows.map((w) => w.used_percent))).toEqual([100, 0]);
    expect(displayUsageAccounts(fixture.accounts, now - 1).find((a) => a.id === "expired")?.windows[0].used_percent).toBe(37);
  });

  it("keeps the original stale reading from an older hub", () => {
    const old = { ...fixture.accounts[1], hide_stale_windows: undefined };
    expect(displayUsageAccounts([old], now)[0]).toMatchObject({ stale: true, windows: old.windows });
  });
});
