package modelswitch

import (
	"testing"

	"github.com/nwverse/persona/server/internal/modelhttp"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestChannelAliasBlankGatewayEnvKeepsGeneratedURL(t *testing.T) {
	t.Parallel()

	const generated = "http://127.0.0.1:8000"
	for _, env := range []string{
		"ANTHROPIC_BASE_URL=",
		"ANTHROPIC_BASE_URL=   ",
		"export ANTHROPIC_BASE_URL= # cleared",
	} {
		t.Run(env, func(t *testing.T) {
			t.Parallel()
			l := proto.ManagedLauncher{
				Name:    "demo-claude",
				Channel: "demo",
				Kind:    "api",
				API:     "messages",
				BaseURL: generated,
				Model:   "claude-sonnet-5-5",
				Env:     env,
			}

			if got := managedBaseURL(l); got != generated {
				t.Fatalf("managedBaseURL() = %q, want generated %q", got, generated)
			}
			for _, mainConversation := range []bool{false, true} {
				env := providerEnv(l, "", "", mainConversation)
				got := env["ANTHROPIC_BASE_URL"]
				if got != generated {
					t.Fatalf("main=%v: ANTHROPIC_BASE_URL = %q, want generated %q", mainConversation, got, generated)
				}
				if anthropicEndpoint(got) {
					t.Fatalf("main=%v: generated loopback URL classified as official Anthropic endpoint", mainConversation)
				}
			}
		})
	}
}

func TestChannelAliasRepeatedGatewayEnvLastAssignmentWins(t *testing.T) {
	t.Parallel()

	const generated = "http://127.0.0.1:8000"
	for _, tc := range []struct {
		name, env, want string
	}{
		{
			name: "external then blank restores generated",
			env:  "OPENAI_BASE_URL=https://gateway.example.com/v1\nOPENAI_BASE_URL=",
			want: generated + "/v1",
		},
		{
			name: "blank then external keeps external",
			env:  "OPENAI_BASE_URL=\nOPENAI_BASE_URL=https://custom.example.com/v1",
			want: "https://custom.example.com/v1",
		},
		{
			name: "whitespace and quoted blank restore generated",
			env:  "OPENAI_BASE_URL=https://gateway.example.com/v1\nOPENAI_BASE_URL='   '",
			want: generated + "/v1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			l := proto.ManagedLauncher{
				Name:    "demo-codex",
				Channel: "demo",
				Agent:   "codex",
				BaseURL: generated + "/v1",
				Env:     tc.env,
			}
			got := modelhttp.CodexEnvValue(LauncherEnvWithOverrides(nil, l), "OPENAI_BASE_URL")
			if got != tc.want {
				t.Fatalf("OPENAI_BASE_URL = %q, want %q", got, tc.want)
			}
		})
	}

	claude := proto.ManagedLauncher{
		Name:    "demo-claude",
		Channel: "demo",
		Kind:    "api",
		API:     "messages",
		BaseURL: generated,
		Model:   "claude-sonnet-5-5",
		Env:     "ANTHROPIC_BASE_URL=https://gateway.example.com\nANTHROPIC_BASE_URL=",
	}
	if got := providerEnv(claude, "", "", false)["ANTHROPIC_BASE_URL"]; got != generated {
		t.Fatalf("Claude ANTHROPIC_BASE_URL = %q, want generated %q", got, generated)
	}
}

func TestChannelAliasNonEmptyGatewayEnvStillWins(t *testing.T) {
	t.Parallel()

	const generated, override = "http://127.0.0.1:8000", "http://127.0.0.1:9000"
	l := proto.ManagedLauncher{
		Name:    "demo-claude",
		Channel: "demo",
		Kind:    "api",
		API:     "messages",
		BaseURL: generated,
		Model:   "claude-sonnet-5-5",
		Env:     "ANTHROPIC_BASE_URL=" + override,
	}

	if got := managedBaseURL(l); got != override {
		t.Fatalf("managedBaseURL() = %q, want explicit %q", got, override)
	}
	if got := providerEnv(l, "", "", false)["ANTHROPIC_BASE_URL"]; got != override {
		t.Fatalf("providerEnv ANTHROPIC_BASE_URL = %q, want explicit %q", got, override)
	}
}

func TestStandaloneLauncherBlankGatewayEnvStillMeansOfficialAPI(t *testing.T) {
	t.Parallel()

	l := proto.ManagedLauncher{
		Name:    "standalone",
		Kind:    "api",
		API:     "messages",
		BaseURL: "https://gw.example.com",
		Model:   "claude-sonnet-5-5",
		Env:     "ANTHROPIC_BASE_URL=",
	}

	if got := managedBaseURL(l); got != "" {
		t.Fatalf("managedBaseURL() = %q, want empty official default", got)
	}
	if got := providerEnv(l, "", "", false)["ANTHROPIC_BASE_URL"]; got != "" {
		t.Fatalf("providerEnv ANTHROPIC_BASE_URL = %q, want empty official default", got)
	}
}
