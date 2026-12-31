// @vitest-environment node
import { describe, expect, it } from "vitest";
import {
  channelAuthValue,
  channelConfigFromWizard,
  channelNameProblem,
  channelSlug,
  defaultGatewayEndpoints,
  endpointsFromDraft,
  endpointsProblem,
  gatewayProbeBody,
  primaryProbeConfig,
  resolveChannelName,
} from "./provider-channel";
import { formModel, newForm } from "./providers";

describe("provider-channel helpers", () => {
  it("normalizes slugs and resolves collision-free channel names within 40 chars", () => {
    expect(channelSlug("Team Relay!")).toBe("team-relay");
    expect(channelSlug("123.example.com")).toBe("p-123-example-com");
    expect(channelSlug("中文名字")).toBe("");
    expect(channelSlug("a".repeat(50)).length).toBeLessThanOrEqual(40);

    const taken = new Set(["team-relay", "team-relay-2", "gw-example-com"]);
    expect(resolveChannelName("custom_id", "Team Relay", "https://gw.example.com", taken)).toBe("custom_id");
    expect(resolveChannelName("", "Team Relay", "https://gw.example.com", taken)).toBe("team-relay-3");
    expect(resolveChannelName("", "团队中转", "https://gw.example.com", taken)).toBe("gw-example-com-2");
    expect(resolveChannelName("", "", "https://claude", new Set())).toBe("claude-2");
    expect(channelNameProblem("good_id-1")).toBe("");
    expect(channelNameProblem("1bad")).not.toBe("");
    expect(channelNameProblem("a".repeat(41))).not.toBe("");
  });

  it("maps checked protocols to primary probe parameters with per-protocol base URL overrides", () => {
    const f = {
      ...newForm(),
      base_url: "https://gw.example.com",
      api_key: "sk-test-123456",
      auth: "auto" as const,
      headers: "X-Team: blue",
      headers_touched: true,
      proxy: "http://proxy.example.com:8080",
      no_proxy: "gateway.example.com",
    };

    expect(primaryProbeConfig(defaultGatewayEndpoints(), f.base_url)).toMatchObject({
      api: "messages",
      agent: "claude",
      base_url: "https://gw.example.com",
      asksAuth: true,
      chatOnly: false,
    });
    expect(gatewayProbeBody(f, [{ protocol: "anthropic_messages", base_url: "https://gw.example.com/anthropic" }], "m1")).toEqual({
      base_url: "https://gw.example.com/anthropic",
      api: "messages",
      agent: "claude",
      auth: "auto",
      api_key: "sk-test-123456",
      headers: "X-Team: blue",
      proxy: "http://proxy.example.com:8080",
      no_proxy: "gateway.example.com",
      model: "m1",
      effort: "",
    });

    // OpenAI Responses only: no auth field sent, agent is codex.
    expect(gatewayProbeBody(f, [{ protocol: "openai_responses" }])).toEqual({
      base_url: "https://gw.example.com",
      api: "responses",
      agent: "codex",
      api_key: "sk-test-123456",
      headers: "X-Team: blue",
      proxy: "http://proxy.example.com:8080",
      no_proxy: "gateway.example.com",
    });

    // OpenAI Chat only: direct chat probe, no auth field.
    expect(gatewayProbeBody(f, [{ protocol: "openai_chat" }])).toEqual({
      base_url: "https://gw.example.com",
      api: "chat",
      agent: "",
      api_key: "sk-test-123456",
      headers: "X-Team: blue",
      proxy: "http://proxy.example.com:8080",
      no_proxy: "gateway.example.com",
    });

    // Gemini Native only: agy probe, no auth field.
    expect(primaryProbeConfig([{ protocol: "gemini_native" }], f.base_url)).toMatchObject({
      api: "messages",
      agent: "agy",
      asksAuth: false,
    });
  });

  it("infers endpoints from pasted drafts and validates endpoint overrides", () => {
    expect(endpointsFromDraft({ kind: "launcher", agent: "claude", api: "messages" })).toEqual([{ protocol: "anthropic_messages" }]);
    expect(endpointsFromDraft({ kind: "launcher", agent: "codex", api: "responses" })).toEqual([{ protocol: "openai_responses" }]);
    expect(endpointsFromDraft({ kind: "launcher", agent: "agy", api: "messages" })).toEqual([{ protocol: "gemini_native" }]);
    expect(endpointsFromDraft({ kind: "api", agent: "claude", api: "responses" })).toEqual([{ protocol: "openai_responses", api: true }]);
    expect(endpointsFromDraft({ kind: "api", agent: "claude", api: "chat" })).toEqual([{ protocol: "openai_chat", api: true }]);
    expect(endpointsFromDraft({ kind: "api", agent: "claude", api: "messages" })).toEqual([{ protocol: "anthropic_messages", api: true }]);

    expect(endpointsProblem([])).toBe("empty");
    expect(endpointsProblem([{ protocol: "anthropic_messages", base_url: "ftp://bad.example" }])).not.toBe("");
    expect(endpointsProblem([{ protocol: "anthropic_messages", base_url: "https://ok.example/anthropic" }])).toBe("");
  });

  it("builds a server-valid ChannelConfig with strict auth values, runtime settings, and secret references", () => {
    const base = {
      ...newForm(),
      display_name: "Team Gateway",
      base_url: "https://gw.example.com",
      auth: "auto" as const,
      auth_found: "api_key" as const,
      api_key: "sk-test-123456",
      headers: "X-Custom: ok",
      headers_touched: true,
      proxy: "http://127.0.0.1:7890",
      no_proxy: "localhost",
      models: [
        formModel({ id: "claude-opus-5-5", name: "Opus", context_window: 200000, efforts: ["low", "high"], default_effort: "high" }, true),
        formModel({ id: "claude-haiku-5-5" }, true),
        formModel({ id: "unchecked-model" }, false),
      ],
      model: "claude-opus-5-5",
      effort: "high",
      opus_model: "claude-opus-5-5",
      sonnet_model: "claude-sonnet-5-5",
      haiku_model: "claude-haiku-5-5",
      fable_model: "claude-fable-5-1",
      small_model: "claude-haiku-5-5",
      subagent_model: "claude-haiku-5-5",
      subagent_force: true,
      compact_window: "150000",
      max_context: "200000",
      args: "--verbose --debug",
    };

    const endpoints = [
      { protocol: "anthropic_messages", base_url: "https://gw.example.com/anthropic", api: true },
      { protocol: "openai_responses", base_url: "https://gw.example.com/v1" },
      { protocol: "gemini_native", api: true }, // gemini_native does not support direct API; stripped cleanly
    ];
    const cfg = channelConfigFromWizard(base, endpoints, new Set(["team-gateway"]), true);
    expect(cfg).toEqual({
      name: "team-gateway-2",
      display_name: "Team Gateway",
      base_url: "https://gw.example.com",
      api_key: "sk-test-123456",
      headers: "X-Custom: ok",
      auth: "api_key",
      proxy: "http://127.0.0.1:7890",
      no_proxy: "localhost",
      share: "all",
      endpoints: [
        { protocol: "anthropic_messages", base_url: "https://gw.example.com/anthropic", api: true },
        { protocol: "openai_responses", base_url: "https://gw.example.com/v1" },
        { protocol: "gemini_native" },
      ],
      models: [
        { canonical: "claude-opus-5-5", name: "Opus", context_window: 200000, efforts: ["low", "high"], default_effort: "high" },
        { canonical: "claude-haiku-5-5" },
      ],
      model_policy: { mode: "passthrough" },
      runtime_settings: [
        {
          runtime: "claude",
          model: "claude-opus-5-5",
          effort: "high",
          small_model: "claude-haiku-5-5",
          subagent_model: "claude-haiku-5-5",
          opus_model: "claude-opus-5-5",
          sonnet_model: "claude-sonnet-5-5",
          haiku_model: "claude-haiku-5-5",
          fable_model: "claude-fable-5-1",
          subagent_force: true,
          disable_one_million_suffix: true,
          compact_window: 150000,
          max_context: 200000,
          args: ["--verbose", "--debug"],
        },
      ],
    });

    // Secret reference key and non-Anthropic protocol omit auth and claude runtime_settings.
    const refCfg = channelConfigFromWizard(
      { ...base, key_by_reference: true, api_key: "op://vault/item/key" },
      [{ protocol: "openai_responses" }],
      new Set(),
    );
    expect(refCfg.api_key).toBeUndefined();
    expect(refCfg.api_key_reference).toBe("op://vault/item/key");
    expect(refCfg.auth).toBeUndefined();
    expect(refCfg.runtime_settings).toBeUndefined();

    // Unresolved auto auth stays empty (""), never "auto" or "x-api-key".
    expect(channelAuthValue({ ...newForm(), auth: "auto", auth_found: "" }, defaultGatewayEndpoints())).toBe("");
    expect(channelAuthValue({ ...newForm(), auth: "api_key" }, defaultGatewayEndpoints())).toBe("api_key");
    expect(channelAuthValue({ ...newForm(), auth: "bearer" }, defaultGatewayEndpoints())).toBe("bearer");
  });
});
