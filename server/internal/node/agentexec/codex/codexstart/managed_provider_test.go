package codexstart

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
	"github.com/pelletier/go-toml/v2"
)

func TestChoosesProvider(t *testing.T) {
	cases := []struct {
		args []string
		want bool
	}{
		{[]string{"codex", "-c", "model_provider=custom"}, true},
		{[]string{"codex", "--config=model_provider=custom"}, true},
		{[]string{"codex", "--config=model_provider=custom", "exec", "hi"}, true},
		{[]string{"codex", "--config=model_provider=custom", "--json"}, true},
		{[]string{"codex", "-cmodel_provider=custom"}, true},
		{[]string{"codex", "-c", "profile=work"}, true},
		{[]string{"codex", "-c=model_provider=custom"}, true},
		{[]string{"codex", "-p", "work"}, true},
		{[]string{"codex", "--profile", "work"}, true},
		{[]string{"codex", "--oss"}, true},
		{[]string{"codex", "-c", "model=gpt-x"}, false},
		{[]string{"codex", "exec", "--", "-c", "model_provider=custom"}, false},
		{[]string{"codex", "exec"}, false},
	}
	for _, tc := range cases {
		if got := ChoosesProvider(tc.args); got != tc.want {
			t.Errorf("ChoosesProvider(%v)=%v want %v", tc.args, got, tc.want)
		}
	}
}

func TestProviderArgsTOML(t *testing.T) {
	const tricky = "\"},extra=true,field={x=\"\\\n\r\t\x00\x1f\x7f雪"
	base, catalog := "https://gateway.example/v1/"+tricky, "https://gateway.example/models?q="+tricky
	headers := map[string]string{"Z": "LAST", "A" + tricky: "VAR" + tricky}
	for _, tc := range []struct {
		ws   bool
		mode proto.CodexRemoteCompaction
	}{{false, proto.CodexCompactionV2}, {true, proto.CodexCompactionUnsupported}} {
		opts := proto.CodexProviderOptions{SupportsWebsockets: proto.BoolOf(tc.ws), RemoteCompaction: tc.mode}
		args := ProviderArgs(base, true, catalog, headers, opts)
		if len(args) != 4 || !slices.Equal(args[:3], []string{"-c", `model_provider="persona-launcher"`, "-c"}) {
			t.Fatalf("provider flags = %q", args)
		}
		var got map[string]any
		if err := toml.Unmarshal([]byte(args[3]), &got); err != nil {
			t.Fatal(err)
		}
		want := map[string]any{"model_providers": map[string]any{"persona-launcher": map[string]any{
			"name": "Persona launcher", "base_url": base, "wire_api": "responses", "env_key": "OPENAI_API_KEY", "model_catalog_url": catalog,
			"env_http_headers":    map[string]any{"Z": "LAST", "A" + tricky: "VAR" + tricky},
			"supports_websockets": tc.ws, "capabilities": map[string]any{"remote_compaction": string(tc.mode)},
		}}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("decoded provider = %#v, want %#v", got, want)
		}
	}
}

func TestManagedProviderOverridePrecedence(t *testing.T) {
	const ws = "model_providers.persona-launcher.supports_websockets"
	const caps = "model_providers.persona-launcher.capabilities"
	const compact = caps + ".remote_compaction"
	env := []string{"OPENAI_BASE_URL=https://gateway.example/v1"}
	opts := proto.CodexProviderOptions{SupportsWebsockets: proto.BoolFalse, RemoteCompaction: proto.CodexCompactionV2}
	for _, tc := range []struct {
		args        []string
		ws, compact bool
	}{
		{nil, true, true},
		{[]string{"-c", ws + " = true"}, false, true},
		{[]string{"--config=" + caps + `={remote_compaction="unsupported"}`}, true, false},
		{[]string{"-c=" + compact + "=unsupported", "-c" + ws + "=true"}, false, false},
		{[]string{"--config", compact + "=unsupported"}, true, false},
		{[]string{"-cmodel_providers.other.supports_websockets=true", "--", "-c", ws + "=true"}, true, true},
	} {
		got := ManagedProviderArgs(tc.args, env, "", opts)
		if len(got) != 4 || strings.Contains(got[3], "supports_websockets=false") != tc.ws ||
			strings.Contains(got[3], `capabilities={remote_compaction="v2"}`) != tc.compact {
			t.Errorf("args %q generated %q", tc.args, got)
		}
	}
	for _, args := range [][]string{{"-p", "mine"}, {"--oss"}, {"-cmodel_provider=mine"}, {"--config=model_providers.persona-launcher={name='mine'}"}, {"-c", "model_providers={}"}} {
		if got := ManagedProviderArgs(args, env, "", opts); len(got) != 0 {
			t.Errorf("explicit provider %q got %q", args, got)
		}
	}
	if got := ManagedProviderArgs(nil, nil, "", opts); len(got) != 0 {
		t.Errorf("no base URL got %q", got)
	}
	opts.RemoteCompaction = `v2"},extra=true`
	if got := ManagedProviderArgs(nil, env, "", opts); strings.Contains(got[3], "capabilities") || !strings.Contains(got[3], "supports_websockets=false") {
		t.Fatalf("unknown mode: %q", got)
	}
}

func TestManagedProviderWithContextOverrides(t *testing.T) {
	const ws = "--config=model_providers.persona-launcher.supports_websockets=true"
	const compact = `model_providers.persona-launcher.capabilities.remote_compaction="unsupported"`
	launcher := []string{"--config=model_context_window=200000", ws, "--", "prompt"}
	caller := []string{"-c", "model_auto_compact_token_limit=150000", "-c", "project_doc_max_bytes=64000", "-c", compact, "--", "more"}
	opts := proto.CodexProviderOptions{SupportsWebsockets: proto.BoolFalse, RemoteCompaction: proto.CodexCompactionV2}
	env := []string{"OPENAI_BASE_URL=https://gateway.example/v1"}
	got := BuildManagedLaunchArgv("codex", caller, launcher, opts, "sample", env, "", nil)
	want := []string{"codex", "-c", `model_provider="persona-launcher"`, "-c", `model_providers.persona-launcher={name="Persona launcher",base_url="https://gateway.example/v1",wire_api="responses"}`,
		launcher[0], ws, "-m", "sample", "-c", "model_auto_compact_token_limit=150000", "-c", "project_doc_max_bytes=64000", "-c", compact, "--", "prompt", "more"}
	if !slices.Equal(got, want) {
		t.Fatalf("argv = %q, want %q", got, want)
	}
}

// A managed Codex launcher's gateway reaches codex as a model provider of its own: Codex 0.16x reads neither
// OPENAI_BASE_URL nor OPENAI_API_KEY for its built-in provider, and went to api.openai.com instead.
func TestLaunchArgsCodexGateway(t *testing.T) {
	launch := func(args, launcher []string, model string, env []string, catalog string) []string {
		return BuildManagedLaunchArgv("codex", args, launcher, proto.CodexProviderOptions{}, model, env, catalog, nil)
	}
	env := []string{"OPENAI_BASE_URL=http://127.0.0.1:9/v1", "OPENAI_API_KEY=k"}
	provider := []string{"-c", `model_provider="persona-launcher"`,
		"-c", `model_providers.persona-launcher={name="Persona launcher",base_url="http://127.0.0.1:9/v1",wire_api="responses",env_key="OPENAI_API_KEY"}`}
	got := launch([]string{"exec", "--ephemeral", "hi"}, nil, "gpt-x", env, "")
	if want := append(append([]string{"codex"}, provider...), "-m", "gpt-x", "exec", "--ephemeral", "hi"); !slices.Equal(got, want) {
		t.Fatalf("gateway: got %v, want %v", got, want)
	}
	keyless := launch(nil, nil, "", env[:1], "")
	if want := []string{"codex", "-c", `model_provider="persona-launcher"`, "-c", `model_providers.persona-launcher={name="Persona launcher",base_url="http://127.0.0.1:9/v1",wire_api="responses"}`}; !slices.Equal(keyless, want) {
		t.Fatalf("no key: got %v", keyless)
	}
	for _, own := range [][]string{{"-c", "model_provider=mine"}, {"--config=model_provider=\"mine\""}, {"-cmodel_provider=mine"}, {"-c=model_provider=mine"},
		{"-c", "profile=work"}, {"--config", "profile=work"}, {"--config=profile=work"}, {"-cprofile=work"}, {"-c=profile=work"}, {"-p", "work"}, {"-pwork"}, {"--profile=work"}, {"--oss"}} {
		if got := launch(own, nil, "", env, ""); !slices.Equal(got, append([]string{"codex"}, own...)) {
			t.Fatalf("own provider %v: got %v", own, got)
		}
	}
	if got := launch(nil, []string{"-c", "model_provider=mine"}, "", env, ""); !slices.Equal(got, []string{"codex", "-c", "model_provider=mine"}) {
		t.Fatalf("the launcher's own provider: got %v", got)
	}
	if got := launch(nil, nil, "gpt-x", nil, ""); !slices.Equal(got, []string{"codex", "-m", "gpt-x"}) {
		t.Fatalf("no gateway: got %v", got)
	}
	// The gateway's model catalog the node found goes in the provider table, and only there.
	catalog := "http://127.0.0.1:9/v1/models"
	withCatalog := launch([]string{"exec", "hi"}, nil, "gpt-x", env, catalog)
	if want := []string{"codex", "-c", `model_provider="persona-launcher"`,
		"-c", `model_providers.persona-launcher={name="Persona launcher",base_url="http://127.0.0.1:9/v1",wire_api="responses",env_key="OPENAI_API_KEY",model_catalog_url="http://127.0.0.1:9/v1/models"}`,
		"-m", "gpt-x", "exec", "hi"}; !slices.Equal(withCatalog, want) {
		t.Fatalf("catalog: got %v, want %v", withCatalog, want)
	}
	if got := launch(nil, nil, "", env[:1], catalog); !slices.Equal(got, keyless) {
		t.Fatalf("a keyless provider with a catalog: got %v, want %v", got, keyless) // codex would fetch it with no key
	}
	for _, own := range [][]string{{"-c", "model_provider=mine"}, {"-p", "work"}, {"--oss"}} {
		if got := launch(own, nil, "", env, catalog); !slices.Equal(got, append([]string{"codex"}, own...)) {
			t.Fatalf("own provider %v with a catalog: got %v", own, got)
		}
	}
	if got := launch(nil, nil, "gpt-x", nil, catalog); !slices.Equal(got, []string{"codex", "-m", "gpt-x"}) {
		t.Fatalf("no gateway with a catalog: got %v", got)
	}
	// The prompt after "--" is no option, and an option's value is not one either: the gateway still applies.
	for _, prompt := range [][]string{{"--", "--oss"}, {"--", "-p"}, {"-m", "-p"}, {"exec", "--", "--profile=work"}, {"--", "-c", "profile=work"}, {"-c", "other=x"}} {
		if got, want := launch(prompt, nil, "", env, ""), append(append([]string{"codex"}, provider...), prompt...); !slices.Equal(got, want) {
			t.Fatalf("prompt %v: got %v", prompt, got)
		}
	}
}

func TestLauncherProviderSubkeys(t *testing.T) {
	env := []string{"OPENAI_BASE_URL=https://gateway.example/v1", "OPENAI_API_KEY=unused"}
	opts := proto.CodexProviderOptions{SupportsWebsockets: proto.BoolFalse, RemoteCompaction: proto.CodexCompactionV2}
	defaults := ManagedProviderArgs(nil, env, "", opts)
	for _, field := range []string{
		`base_url="https://explicit.example/v1"`,
		`env_http_headers={"X-Explicit"="REVIEW_VAR"}`,
		`http_headers={"X-Mode"="a=b"}`,
		`wire_api="responses"`,
		`env_key="CUSTOM_KEY"`,
		`request_max_retries=3`,
	} {
		launcher := []string{"--search", "--config=" + providerKey + "." + field, "--", "prompt"}
		caller := []string{"-c", providerKey + `.base_url="https://caller.example/v1"`, "--", "more"}
		got := BuildManagedLaunchArgv("codex", caller, launcher, opts, "", env, "", nil)
		want := slices.Concat([]string{"codex"}, defaults, launcher[:2], caller[:2], []string{"--", "prompt", "more"})
		if !slices.Equal(got, want) {
			t.Errorf("%s: got %q, want %q", field, got, want)
		}
	}
}

func TestQuotedLauncherProviderKeys(t *testing.T) {
	env := []string{"OPENAI_BASE_URL=https://gateway.example/v1"}
	opts := proto.CodexProviderOptions{SupportsWebsockets: proto.BoolTrue, RemoteCompaction: proto.CodexCompactionV2}
	for _, id := range []string{`"persona-launcher"`, "'persona-launcher'"} {
		prefix := "model_providers." + id + "."
		launcher := []string{"--config=" + prefix + `http_headers={"X-Note"='model_providers."persona-launcher".base_url'}`, "-c", prefix + "supports_websockets=false"}
		caller := []string{"-c=" + prefix + `capabilities.remote_compaction="unsupported"`}
		before := slices.Concat(launcher, caller)
		got := BuildManagedLaunchArgv("codex", caller, launcher, opts, "", env, "", nil)
		defaults := ManagedProviderArgs(nil, env, "", proto.CodexProviderOptions{})
		want := slices.Concat([]string{"codex"}, defaults, []string{
			`--config=model_providers.persona-launcher.http_headers={"X-Note"='model_providers."persona-launcher".base_url'}`,
			"-c", providerKey + ".supports_websockets=false", "-c=" + providerKey + `.capabilities.remote_compaction="unsupported"`})
		if !slices.Equal(got, want) || !slices.Equal(before, slices.Concat(launcher, caller)) {
			t.Errorf("quoted %s: got %q, want %q", id, got, want)
		}
	}
}

func TestUnrelatedProviderKeysKeepOrder(t *testing.T) {
	if flags := providerOverrides([]string{"-c", "--", "-c", providerKey + ".env_key=OTHER"}); flags.subkey {
		t.Fatal("a trailing config flag consumed the prompt separator")
	}
	env := []string{"OPENAI_BASE_URL=https://gateway.example/v1"}
	opts := proto.CodexProviderOptions{}
	text := `--config=model_providers."persona-launcher".base_url="prompt"`
	launcher := []string{"--config=model_providers.persona-launcher-alt.env_key='OTHER'", "-m", text, "--", text, "-c", providerKey + ".supports_websockets=false"}
	got := BuildManagedLaunchArgv("codex", nil, launcher, opts, "", env, "", nil)
	want := slices.Concat([]string{"codex"}, launcher[:3], ManagedProviderArgs(nil, env, "", opts), launcher[3:])
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestQuotedWholeProviderTableIsDistinctLiteral(t *testing.T) {
	env := []string{"OPENAI_BASE_URL=https://gateway.example/v1"}
	for _, id := range []string{`"persona-launcher"`, `'persona-launcher'`} {
		whole := providerConfigArgs(0, "model_providers."+id, `{base_url="https://literal.example/v1"}`)
		caller := []string{"-c", "model_context_window=200000"}
		before := slices.Clone(caller)
		got := BuildManagedLaunchArgv("codex", caller, whole, proto.CodexProviderOptions{}, "", env, "", nil)
		want := slices.Concat([]string{"codex"}, whole, ManagedProviderArgs(nil, env, "", proto.CodexProviderOptions{}), caller)
		if !slices.Equal(got, want) || !slices.Equal(caller, before) {
			t.Errorf("quoted whole table %s: got %q, want %q", id, got, want)
		}
		if flags := scanProviderOverrides(slices.Clone(whole), false); flags.chosen || flags.subkey {
			t.Errorf("quoted whole table %s was classified as the managed provider: %+v", id, flags)
		}
	}

	launcher := []string{"-c", `model_providers.'persona-launcher'.base_url="https://literal.example/v1"`}
	got := ManagedProviderArgs(launcher, env, "", proto.CodexProviderOptions{})
	if len(got) != 4 {
		t.Errorf("a literal quoted provider table suppressed the managed table: %q", got)
	}
}
