// Pure helpers for creating a multi-protocol execution channel from the ProviderWizard "Custom gateway" flow:
// protocol selection, probe mapping, collision-free channel name generation, and ChannelConfig construction.
import type { ChannelConfig, ChannelEndpoint, ChannelModel, ChannelRuntimeSettings } from "./execution";
import { launcherNameProblem } from "./launcher-presets";
import { chosenAuth, gatewayProblem, type ProviderAPI, type ProviderForm } from "./providers";

export const GATEWAY_PROTOCOLS = ["anthropic_messages", "openai_responses", "openai_chat", "gemini_native"] as const;
export type GatewayProtocol = (typeof GATEWAY_PROTOCOLS)[number];

/** Protocols that support the hub's own direct API calls (`ChannelEndpoint.api`). */
export const DIRECT_API_PROTOCOLS: ReadonlySet<string> = new Set([
  "anthropic_messages",
  "openai_responses",
  "openai_chat",
]);

/** Server-reserved launcher names (`server/internal/assistant/models/models_launchers.go` ReservedLauncherNames). */
const RESERVED_CHANNEL_NAMES = new Set(["claude", "presets", "test", "discover", "import", "health"]);

/** Matches `managedLauncherName` (`^[A-Za-z_][A-Za-z0-9_-]*$`) and channel length cap (<= 40 chars). */
export const CHANNEL_NAME_RE = /^[A-Za-z_][A-Za-z0-9_-]{0,39}$/;

export function defaultGatewayEndpoints(): ChannelEndpoint[] {
  return [{ protocol: "anthropic_messages" }];
}

/** Infers initial channel endpoints when a pasted configuration draft opens the unified custom gateway wizard. */
export function endpointsFromDraft(f: Pick<ProviderForm, "kind" | "agent" | "api">): ChannelEndpoint[] {
  if (f.kind === "api") {
    if (f.api === "responses") return [{ protocol: "openai_responses", api: true }];
    if (f.api === "chat") return [{ protocol: "openai_chat", api: true }];
    return [{ protocol: "anthropic_messages", api: true }];
  }
  if (f.agent === "codex") return [{ protocol: "openai_responses" }];
  if (f.agent === "agy") return [{ protocol: "gemini_native" }];
  return [{ protocol: "anthropic_messages" }];
}

/** Whether Anthropic Messages is enabled on the gateway (controls auth selection and Claude Code tier settings). */
export function hasAnthropicEndpoint(endpoints: readonly ChannelEndpoint[]): boolean {
  return endpoints.some((e) => e.protocol === "anthropic_messages");
}

/** Primary probe parameters (`/launchers/test` and `/launchers/discover`) derived from the checked endpoints. */
export function primaryProbeConfig(
  endpoints: readonly ChannelEndpoint[],
  fallbackBaseUrl: string,
): { api: ProviderAPI; agent: "claude" | "codex" | "agy"; base_url: string; asksAuth: boolean; chatOnly: boolean } {
  const byProto = (p: GatewayProtocol) => endpoints.find((e) => e.protocol === p);
  const anthropic = byProto("anthropic_messages");
  if (anthropic) {
    return {
      api: "messages",
      agent: "claude",
      base_url: (anthropic.base_url ?? "").trim() || fallbackBaseUrl.trim(),
      asksAuth: true,
      chatOnly: false,
    };
  }
  const responses = byProto("openai_responses");
  if (responses) {
    return {
      api: "responses",
      agent: "codex",
      base_url: (responses.base_url ?? "").trim() || fallbackBaseUrl.trim(),
      asksAuth: false,
      chatOnly: false,
    };
  }
  const chat = byProto("openai_chat");
  if (chat) {
    return {
      api: "chat",
      agent: "claude",
      base_url: (chat.base_url ?? "").trim() || fallbackBaseUrl.trim(),
      asksAuth: false,
      chatOnly: true,
    };
  }
  const gemini = byProto("gemini_native");
  if (gemini) {
    return {
      api: "messages",
      agent: "agy",
      base_url: (gemini.base_url ?? "").trim() || fallbackBaseUrl.trim(),
      asksAuth: false,
      chatOnly: false,
    };
  }
  return {
    api: "messages",
    agent: "claude",
    base_url: fallbackBaseUrl.trim(),
    asksAuth: true,
    chatOnly: false,
  };
}

/** Builds a `/launchers/test` or `/launchers/discover` probe payload for a multi-protocol custom gateway draft. */
export function gatewayProbeBody(
  f: ProviderForm,
  endpoints: readonly ChannelEndpoint[],
  model?: string,
): Record<string, unknown> {
  const primary = primaryProbeConfig(endpoints, f.base_url);
  const b: Record<string, unknown> = {
    base_url: primary.base_url,
    api: primary.api,
    agent: primary.chatOnly ? "" : primary.agent,
  };
  if (primary.asksAuth) b.auth = chosenAuth(f) || "auto";
  if (f.api_key.trim() && !f.key_by_reference) b.api_key = f.api_key.trim();
  if (f.headers_touched) b.headers = f.headers.trim();
  if (f.proxy.trim() || f.no_proxy.trim()) {
    b.proxy = f.proxy.trim();
    b.no_proxy = f.no_proxy.trim();
  }
  if (model !== undefined) {
    b.model = model;
    b.effort = f.effort.trim();
  }
  return b;
}

/** Validates the selected endpoints and any per-protocol override base URLs. */
export function endpointsProblem(endpoints: readonly ChannelEndpoint[]): string {
  if (endpoints.length === 0) return "empty";
  for (const e of endpoints) {
    const u = (e.base_url ?? "").trim();
    if (u && gatewayProblem(u)) return gatewayProblem(u);
  }
  return "";
}

/** Normalizes any string into a valid channel slug matching server `launcherSlug` (`models_presets.go`). */
export function channelSlug(raw: string): string {
  let out = "";
  let dash = false;
  for (const ch of raw.toLowerCase()) {
    if ((ch >= "a" && ch <= "z") || (ch >= "0" && ch <= "9") || ch === "_") {
      out += ch;
      dash = false;
    } else if (!dash) {
      out += "-";
      dash = true;
    }
  }
  let slug = out.replace(/^-+|-+$/g, "");
  if (slug.length > 40) slug = slug.slice(0, 40).replace(/-+$/g, "");
  if (slug && slug[0]! >= "0" && slug[0]! <= "9") {
    slug = `p-${slug}`;
    if (slug.length > 40) slug = slug.slice(0, 40).replace(/-+$/g, "");
  }
  return slug;
}

/** Derives a valid, collision-free channel name from explicit ID, display name, or Base URL host. */
export function resolveChannelName(
  typedName: string,
  displayName: string,
  baseUrl: string,
  takenNames: ReadonlySet<string>,
): string {
  const explicit = typedName.trim();
  if (explicit) return explicit;
  let host = "";
  try {
    host = new URL(baseUrl.trim()).hostname.replace(/^\[|\]$/g, "").toLowerCase();
  } catch {
    host = "";
  }
  const base = channelSlug(displayName) || channelSlug(host) || "gateway";
  const isTaken = (n: string) => takenNames.has(n) || RESERVED_CHANNEL_NAMES.has(n);
  if (!isTaken(base)) return base;
  for (let i = 2; ; i++) {
    const suffix = `-${i}`;
    const trimmed = base.slice(0, Math.max(1, 40 - suffix.length)).replace(/-+$/g, "") || "gateway";
    const candidate = `${trimmed}${suffix}`;
    if (!isTaken(candidate)) return candidate;
  }
}

/** Validates a user-typed channel startup ID against server `checkChannel` rules. */
export function channelNameProblem(name: string): string {
  const n = name.trim();
  if (!n) return "";
  const base = launcherNameProblem(n);
  if (base) return base;
  if (n.length > 40) return launcherNameProblem("1bad"); // falls back to invalid name copy
  return "";
}

const parsePositiveInt = (raw: string): number | undefined => {
  const n = raw.trim() ? parseInt(raw.trim(), 10) : 0;
  return Number.isFinite(n) && n > 0 ? n : undefined;
};

/** Maps wizard auth selection strictly to the server `checkChannel` contract (`"" | "api_key" | "bearer"`). */
export function channelAuthValue(f: ProviderForm, endpoints: readonly ChannelEndpoint[]): "" | "api_key" | "bearer" {
  if (!hasAnthropicEndpoint(endpoints)) return "";
  const resolved = chosenAuth(f);
  if (resolved === "bearer" || resolved === "api_key") return resolved;
  return "";
}

export interface ChannelSaveTarget {
  revision: number;
  existingNames: ReadonlySet<string>;
}

/** Builds a `PUT /execution/channels/{name}` ChannelConfig payload from the unified custom gateway wizard form. */
export function channelConfigFromWizard(
  f: ProviderForm,
  endpoints: readonly ChannelEndpoint[],
  takenNames: ReadonlySet<string>,
  disableOneMillionSuffix = false,
): ChannelConfig {
  const name = resolveChannelName(f.name, f.display_name, f.base_url, takenNames);
  const displayName = f.display_name.trim();
  const cleanEndpoints: ChannelEndpoint[] = endpoints.map((e) => {
    const ep: ChannelEndpoint = { protocol: e.protocol };
    const subUrl = (e.base_url ?? "").trim();
    if (subUrl) ep.base_url = subUrl;
    if (e.api && DIRECT_API_PROTOCOLS.has(e.protocol)) ep.api = true;
    return ep;
  });

  const models: ChannelModel[] = f.models
    .filter((m) => m.checked && m.id.trim())
    .map((m) => {
      const out: ChannelModel = { canonical: m.id.trim() };
      if (m.name.trim()) out.name = m.name.trim();
      const ctx = parsePositiveInt(m.context_window);
      if (ctx) out.context_window = ctx;
      if (m.meta.max_output_tokens && m.meta.max_output_tokens > 0) out.max_output_tokens = m.meta.max_output_tokens;
      if (m.efforts.length > 0) out.efforts = [...m.efforts];
      if (m.default_effort) out.default_effort = m.default_effort;
      return out;
    });

  let runtimeSettings: ChannelRuntimeSettings[] | undefined;
  if (hasAnthropicEndpoint(cleanEndpoints)) {
    const claude: ChannelRuntimeSettings = { runtime: "claude" };
    let hasClaudeSetting = false;
    const setStr = (k: "model" | "effort" | "small_model" | "subagent_model" | "opus_model" | "sonnet_model" | "haiku_model" | "fable_model", v: string) => {
      const t = v.trim();
      if (t) {
        claude[k] = t;
        hasClaudeSetting = true;
      }
    };
    setStr("model", f.model);
    setStr("effort", f.effort);
    setStr("small_model", f.small_model);
    setStr("subagent_model", f.subagent_model);
    setStr("opus_model", f.opus_model);
    setStr("sonnet_model", f.sonnet_model);
    setStr("haiku_model", f.haiku_model);
    setStr("fable_model", f.fable_model);
    if (f.subagent_force) {
      claude.subagent_force = true;
      hasClaudeSetting = true;
    }
    if (disableOneMillionSuffix) {
      claude.disable_one_million_suffix = true;
      hasClaudeSetting = true;
    }
    const compact = parsePositiveInt(f.compact_window);
    if (compact) {
      claude.compact_window = compact;
      hasClaudeSetting = true;
    }
    const maxCtx = parsePositiveInt(f.max_context);
    if (maxCtx) {
      claude.max_context = maxCtx;
      hasClaudeSetting = true;
    }
    const args = f.args.split(/\s+/).filter(Boolean);
    if (args.length > 0) {
      claude.args = args;
      hasClaudeSetting = true;
    }
    if (hasClaudeSetting) runtimeSettings = [claude];
  }

  const auth = channelAuthValue(f, cleanEndpoints);
  const config: ChannelConfig = {
    name,
    ...(displayName ? { display_name: displayName } : {}),
    base_url: f.base_url.trim(),
    ...(f.api_key.trim()
      ? f.key_by_reference
        ? { api_key_reference: f.api_key.trim() }
        : { api_key: f.api_key.trim() }
      : {}),
    ...(f.headers_touched && f.headers.trim() ? { headers: f.headers.trim() } : {}),
    ...(auth ? { auth } : {}),
    ...(f.proxy.trim() ? { proxy: f.proxy.trim() } : {}),
    ...(f.no_proxy.trim() ? { no_proxy: f.no_proxy.trim() } : {}),
    share: "all",
    endpoints: cleanEndpoints,
    ...(models.length > 0 ? { models } : {}),
    model_policy: { mode: "passthrough" },
    ...(runtimeSettings ? { runtime_settings: runtimeSettings } : {}),
  };
  return config;
}
