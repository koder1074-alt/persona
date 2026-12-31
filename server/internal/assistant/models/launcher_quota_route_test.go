package models

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
)

// A launcher's quota route is the binding dispatch uses, for clients: a gateway pool only when the configuration says
// so, the computer's own accounts only for a launcher with no address or key of its own, and an empty answer otherwise.
func TestLauncherQuotaRouteIsTheDispatchBinding(t *testing.T) {
	s, d := routingRigL2(t)
	ctx := context.Background()
	d.gatewayURLs = map[string]string{"src-b": "https://gateway-b.example.com"}
	if err := s.SaveChannel(ctx, proto.ChannelConfig{
		Name: "gateway-a", BaseURL: "https://gateway-a.example.com", APIKey: fakeKey,
		Endpoints: []proto.ChannelEndpoint{{Protocol: proto.ProtocolAnthropicMessages}},
		Quota:     &proto.ChannelQuota{Source: "src-a", Provider: "auto"},
		Models: []proto.ChannelModel{
			{Canonical: "claude-opus-5-5", QuotaPool: "claude-quota-group"},
			{Canonical: "claude-sonnet-5-5"},
		},
		LegacyBindings: []proto.LegacyChannelBinding{{Runtime: "claude", Alias: "channel-claude"}},
	}, nil); err != nil {
		t.Fatal(err)
	}
	putRcLaunchersL2(t, s, map[string][]proto.Launcher{"m1": {
		{Name: "claude", Source: "zshrc"},
		{Name: "gateway-b", BaseURL: "https://gateway-b.example.com/v1", Source: "zshrc"},
		{Name: "src-b", BaseURL: "https://elsewhere.example.com", Source: "zshrc"}, // only named like a source
		{Name: "official", BaseURL: "https://api.anthropic.com", Source: "zshrc"},
	}})

	for _, tc := range []struct{ machine, launcher, want string }{
		{"m1", "channel-claude", `{"source":"` + proto.PublicUsageSource("src-a") + `","provider":"auto","model_pools":{"claude-opus-5-5":"claude-quota-group"}}`},
		{"m1", "gateway-b", `{"source":"` + proto.PublicUsageSource("src-b") + `","provider":"auto"}`},
		{"m1", "src-b", `{}`},
		{"m1", "official", `{}`},
		{"m1", "claude", `{"local":true}`},
	} {
		got, err := json.Marshal(s.launcherQuotaRoute(ctx, tc.machine, proto.Launcher{Name: tc.launcher}))
		if err != nil || string(got) != tc.want {
			t.Errorf("%s on %s: %s (%v), want %s", tc.launcher, tc.machine, got, err, tc.want)
		}
	}
	// The address the machine's own list gives counts before the kept one knows the launcher.
	if got := s.launcherQuotaRoute(ctx, "m1", proto.Launcher{Name: "new", BaseURL: "https://elsewhere.example.com"}); got.Local || got.Source != "" {
		t.Errorf("a launcher with an unknown address: %+v", got)
	}
}

// A provider with a key and no address of its own is billed to that key, not to the computer's sign-in.
func TestLauncherQuotaRouteOfAKeyedProvider(t *testing.T) {
	s, _ := routingRigL2(t)
	putLaunchers(t, s,
		StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "keyed"}, KeySealed: "sealed"},
		StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "fallback", Kind: "fallback"}},
		StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "plain", Agent: "codex"}})
	for name, local := range map[string]bool{"keyed": false, "fallback": false, "plain": true} {
		if got := s.launcherQuotaRoute(context.Background(), "m1", proto.Launcher{Name: name}); got.Local != local || got.Source != "" {
			t.Errorf("%s: %+v, want local %v", name, got, local)
		}
	}
}

// The route of a pool that an extension reads names neither the extension nor its contribution, but the token that the
// pool's seats carry, and a pool's private name is only said to be one.
func TestLauncherQuotaRouteGivesNoPrivateNamesAway(t *testing.T) {
	s, _ := routingRigL2(t)
	ctx := context.Background()
	const direct = "extension:example-usage/team_pool"
	if err := s.SaveChannel(ctx, proto.ChannelConfig{
		Name: "gateway-a", BaseURL: "https://gateway-a.example.com", APIKey: fakeKey,
		Endpoints: []proto.ChannelEndpoint{{Protocol: proto.ProtocolAnthropicMessages}},
		Quota:     &proto.ChannelQuota{Source: direct, Provider: "claude"},
		Models: []proto.ChannelModel{
			{Canonical: "claude-opus-5-5", QuotaPool: direct},
			{Canonical: "gateway-a.example.com/claude-sonnet-5-5", QuotaPool: "claude-quota-group"},
			{Canonical: "claude-haiku-5-5", QuotaPool: "192.0.2.7:8080"},
			{Canonical: "claude-fable-5-2", QuotaPool: "[2001:db8::7]:8443"},
			{Canonical: "claude-opus-4-6", QuotaPool: "192.0.2.7:7"},
			{Canonical: "claude-sonnet-4-6", QuotaPool: "[2001:db8::7]:7"},
			{Canonical: "192.0.2.7:8080", QuotaPool: "claude-quota-group"},
			{Canonical: "192.0.2.7:7", QuotaPool: "claude-quota-group"},
		},
		LegacyBindings: []proto.LegacyChannelBinding{{Runtime: "claude", Alias: "channel-claude"}},
	}, nil); err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(s.launcherQuotaRoute(ctx, "m1", proto.Launcher{Name: "channel-claude"}))
	want := `{"source":"` + proto.PublicUsageSource(direct) + `","provider":"claude","model_pools":{"claude-fable-5-2":"","claude-haiku-5-5":"","claude-opus-4-6":"","claude-opus-5-5":"","claude-sonnet-4-6":"","claude-sonnet-5-5":"claude-quota-group"}}`
	if err != nil || string(got) != want {
		t.Errorf("%s (%v), want %s", got, err, want)
	}
}
