// @vitest-environment jsdom
import { renderToStaticMarkup } from "react-dom/server";
import { beforeAll, describe, expect, it } from "vitest";
import { initI18n, t } from "../../i18n";
import type { RecapRow } from "../../lib/morning";
import { Today, Yesterday } from "./MorningStory";

beforeAll(async () => { await initI18n("en"); });

const row = (over: Partial<RecapRow> & Pick<RecapRow, "key" | "title">): RecapRow => ({ ok: true, ...over });

describe("recap rows in Today and Yesterday", () => {
  it("keeps today's clock, links and dismissal without repeating the day label", () => {
    const at = new Date(2026, 11, 1, 8, 48).toISOString();
    const html = renderToStaticMarkup(
      <Today
        rows={[]}
        now={new Date(2026, 11, 1, 9)}
        recap={[row({ key: "done:one", title: "Book tickets", at }), row({ key: "failed:routine:report:at", title: "Summary", ok: false, at })]}
        onDismiss={() => {}}
      />,
    );
    expect(html).toContain("data-overview-today-recap");
    expect(html).toContain('data-recap-row="done:one"');
    expect(html).toContain('href="/todos?id=one"');
    expect(html).toContain(t("overview-morning.recap_dismiss_aria", { title: "Summary" }));
    expect(html).toContain(t("overview-morning.recap_dismiss"));
    expect(html).not.toContain("data-recap-day=\"today\"");
    expect(html).toContain("08:48");
  });

  it("labels yesterday and earlier rows and can carry the single briefing source link", () => {
    const yesterday = new Date(2026, 10, 30, 22, 4).toISOString();
    const earlier = new Date(2026, 10, 29, 18, 5).toISOString();
    const html = renderToStaticMarkup(
      <Yesterday rows={[row({ key: "done:old", title: "Old task", at: yesterday }), row({ key: "done:older", title: "Older task", at: earlier })]} fromBrief now={new Date(2026, 11, 1, 9)} />,
    );
    expect(html).toContain('data-recap-day="yesterday"');
    expect(html).toContain("Yesterday");
    expect(html).toContain("Nov 29");
    expect(html).toContain('href="/routines"');
    expect(html).toContain("briefing");
    expect(html).not.toContain("data-recap-day=\"today\"");
  });
});
