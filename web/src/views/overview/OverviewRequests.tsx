import { t } from "../../i18n";
import { cardState, requestRoute } from "../../lib/card-focus";
import { conversationRoute } from "../../lib/conversation-page";
import { decisionSource } from "../../lib/decision-details";
import { feedCacheScope, readMemoryPage } from "../../lib/feed-cache";
import { interactionCanAnswer, sessionCan } from "../../lib/format";
import { interactionTitle } from "../../lib/inbox";
import { interactionTitleSources, realInteractionTitle, resolveInteractionFallbackTitle } from "../../lib/interaction-title";
import { sameManager } from "../../lib/manager-choice";
import { permissionContext } from "../../lib/permission-context";
import { agentKey } from "../../lib/pins";
import { href, onLinkClick, type Route } from "../../lib/router";
import { findSensitiveMatches } from "../../lib/share-redact";
import { cardSessionRow, useStore } from "../../lib/store";
import type { AssistantInfo, Interaction, Session } from "../../lib/types";
import { Icon } from "../../ui/icons";
import { ListError, ListLoading } from "../../ui/ListError";
import { StatusMark } from "../../ui/StatusMark";
import { OVERVIEW_FOLLOW_ALL } from "../overview-header-placements";
import { Rule } from "./MorningParts";
import type { useOverviewActions } from "./use-overview-actions";

// cardSessionRow can return the assistant's conversation even when the agent list is empty.
// An unstamped conversation belongs to that assistant, including during a manager switch.
function requestSession(ix: Interaction, assistant: AssistantInfo | null, mid = ix.machine_id, sid = ix.session_id) {
  const row = cardSessionRow(mid, sid);
  if (!row) return;
  const manager = row.manager ?? (assistant?.manager && assistant.conversations.includes(row) ? assistant.manager : undefined);
  return sameManager(manager, ix.manager) ? row : undefined;
}

function cardDestination(ix: Interaction, assistant: AssistantInfo | null, standalone: boolean): Route {
  // A plain child URL redirects to its parent. Open the issuer directly when that parent is hidden.
  const target: Route = standalone ? { name: "session", mid: ix.machine_id, sid: ix.session_id } : requestRoute(ix);
  if (target.name !== "session") return target;
  const { mid, sid } = target;
  const own = assistant && sameManager(assistant.manager, ix.manager) ? assistant : null;
  const to = conversationRoute(mid, sid, {}, own, requestSession(ix, assistant, mid, sid));
  // A transcript item belongs only to the exact session that issued the request. Never put a
  // child's message id in the parent's URL or load transcripts just to populate Overview.
  const page = mid === ix.machine_id && sid === ix.session_id && readMemoryPage(feedCacheScope(), mid, sid);
  const items = page && sameManager(page.manager, ix.manager) ? page.items : [];
  const at = ix.kind === "permission" ? permissionContext(ix, items)?.sourceItemId : decisionSource(ix, items, false);
  if (to.name === "session") return { ...to, view: "chat", at, standalone: standalone || undefined };
  return to.name === "persona" || to.name === "track" ? { ...to, at } : to;
}

// Keep command lines, private details and sensitive previews inside the original card.
function preview(text?: string) {
  const value = text?.trim();
  if (!value || /[/\\`]|(?:^|\s)\$\s|(?:^|\s)--?\w+\b/.test(value)) return;
  if (findSensitiveMatches(value, {
    mode: "redact", categories: { secrets: true, networkPaths: true, pii: true, custom: false }, customTerms: [],
  }).length) return;
  return value;
}

function cardAction(ix: Interaction, session: Session | undefined, readOnly: boolean) {
  if (readOnly || !interactionCanAnswer(ix, session)) return t("overview-morning.view_request");
  switch (ix.kind) {
    case "question": return t("overview-morning.answer_question");
    case "permission": return t("overview-morning.review_request");
    case "plan": return t("overview-morning.view_plan");
    case "screen": return t("overview-morning.view_prompt");
    case "elicitation": return t("overview-morning.view_request");
  }
}

function RequestLine({ title, detail, action, to, card }: {
  title: string; detail?: string; action: string; to: Route; card?: Interaction;
}) {
  return (
    <a
      data-overview-request={card?.id ?? "terminal"}
      href={href(to)}
      onClick={(e) => onLinkClick(e, to, card && to.name !== "request" ? cardState(card.id) : null)}
      className="flex min-w-0 items-start gap-2.5 rounded-card bg-surface px-3 py-2.5 shadow-card transition-colors hover:bg-hover"
    >
      <span className="mt-1 flex w-4 shrink-0 justify-center"><StatusMark state="needs_you" /></span>
      <span className="min-w-0 flex-1 [overflow-wrap:anywhere]">
        <span className="line-clamp-2 text-meta font-medium text-ink">{title}</span>
        {detail && detail !== title && <span className="mt-0.5 line-clamp-2 text-label text-ink-2">{detail}</span>}
        <span className="mt-1 block text-label font-medium text-status-needs-ink">{action}</span>
      </span>
      <Icon name="chevronRight" size={14} className="mt-1 shrink-0 text-ink-3" />
    </a>
  );
}

export default function OverviewRequests({ overview, showFollowAll, children }: {
  overview: NonNullable<ReturnType<typeof useOverviewActions>>;
  showFollowAll: boolean;
  children: React.ReactNode;
}) {
  const { cards, dialogs, todos, current, count, loading, error, retry } = overview;
  const sources = useStore((s) => ({ assistant: s.assistant, sessions: s.sessions, sessionSummaries: s.sessionSummaries }));
  const { assistant } = sources;
  const readOnly = useStore((s) => s.readOnlySession);
  return (
    <section data-overview-needs-you>
      <Rule
        title={t("lib-state-labels.needs_you")}
        count={count || undefined}
        tone="text-status-needs-ink"
        link={current.length && showFollowAll ? { to: { name: "todos" }, label: t("overview-morning.follow_all"), placementId: OVERVIEW_FOLLOW_ALL } : undefined}
      />
      <div className="flex flex-col gap-1.5">
        {cards.map((ix) => {
          const session = requestSession(ix, assistant);
          const { isolated } = interactionTitleSources(ix, { ...sources, session });
          // Only preview question text. Permission summaries and even the generic ask line can be shell input.
          const detail = !isolated && ix.kind === "question" ? preview(ix.questions?.[0]?.question) : undefined;
          const title = isolated ? t("overview-morning.private_request")
            : preview(realInteractionTitle(ix.session_title) || resolveInteractionFallbackTitle(ix, { assistant, session, todos }))
              || detail || interactionTitle(ix);
          return (
            <RequestLine key={ix.id} title={title} detail={detail} action={cardAction(ix, session, readOnly)}
              card={ix} to={cardDestination(ix, assistant, overview.standaloneCards.has(ix.id))} />
          );
        })}
        {dialogs.map((s) => (
          <RequestLine
            key={agentKey(s)}
            title={(!interactionTitleSources(s, sources).isolated && preview(s.title)) || t("home.session")}
            detail={t("lib-state-labels.terminal_dialog")}
            action={sessionCan(s, "terminal") ? t("overview-morning.open_terminal") : t("overview-morning.open_session")}
            to={{ name: "session", mid: s.machine_id, sid: s.session_id, view: sessionCan(s, "terminal") ? "term" : "chat" }}
          />
        ))}
        {children}
        {error ? <ListError text={t("sidebar.agents_read_failed")} onRetry={retry} /> : loading && <ListLoading />}
      </div>
    </section>
  );
}
