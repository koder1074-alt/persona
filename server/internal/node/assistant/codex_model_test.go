package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

func TestResolveCodexStartModel(t *testing.T) {
	managedEnvFn := func(l proto.ManagedLauncher) []string {
		var env []string
		if base := l.LaunchBaseURL(); base != "" {
			env = append(env, "OPENAI_BASE_URL="+base)
		}
		return env
	}

	t.Run("omitted model picks first usable chat model from managed catalog", func(t *testing.T) {
		provider := proto.ManagedLauncher{
			Name:    "relay-codex",
			Agent:   "codex",
			BaseURL: "https://relay.example.com/v1",
			Models: []proto.ProviderModel{
				{ID: "text-embedding-3-large"},
				{ID: "bad model"},
				{ID: "vendor/relay-codex-alpha"},
				{ID: "vendor/relay-codex-beta"},
			},
		}
		got, err := ResolveCodexStartModel(
			context.Background(),
			"codex", "relay-codex", "", false, "",
			nil, nil,
			func(name string) (proto.ManagedLauncher, bool) { return provider, name == provider.Name },
			managedEnvFn,
			nil,
		)
		if err != nil {
			t.Fatalf("ResolveCodexStartModel: %v", err)
		}
		if got != "vendor/relay-codex-alpha" {
			t.Fatalf("picked model = %q, want %q", got, "vendor/relay-codex-alpha")
		}
	})

	t.Run("omitted model prefers live gateway catalog default when model_catalog_url is active", func(t *testing.T) {
		provider := proto.ManagedLauncher{
			Name:    "relay-codex-live",
			Agent:   "codex",
			BaseURL: "https://relay.example.com/v1",
		}
		cmd := exec.Command("codex", "-c", `model_providers.persona-launcher={name="Persona launcher",base_url="https://relay.example.com/v1",wire_api="responses",env_key="OPENAI_API_KEY",model_catalog_url="https://relay.example.com/v1/models"}`, "app-server")
		call := func(_ context.Context, method string, _ any, result any) error {
			if method != "model/list" {
				t.Fatalf("unexpected RPC method %q", method)
			}
			raw := `{"data":[{"model":"vendor/hidden-default","hidden":true,"isDefault":true},{"model":"text-embedding-3-large","isDefault":true},{"model":"vendor/first-visible"},{"model":"vendor/gateway-default","isDefault":true}]}`
			return json.Unmarshal([]byte(raw), result)
		}
		got, err := ResolveCodexStartModel(
			context.Background(),
			"codex", "relay-codex-live", "", false, "",
			cmd, nil,
			func(name string) (proto.ManagedLauncher, bool) { return provider, name == provider.Name },
			managedEnvFn,
			call,
		)
		if err != nil {
			t.Fatalf("ResolveCodexStartModel: %v", err)
		}
		if got != "vendor/gateway-default" {
			t.Fatalf("picked model = %q, want %q", got, "vendor/gateway-default")
		}
	})

	t.Run("omitted model picks first visible live gateway model when none is marked default", func(t *testing.T) {
		provider := proto.ManagedLauncher{
			Name:    "relay-codex-live-first",
			Agent:   "codex",
			BaseURL: "https://relay.example.com/v1",
		}
		cmd := exec.Command("codex", "-c", `model_providers.persona-launcher={model_catalog_url="https://relay.example.com/v1/models"}`, "app-server")
		call := func(_ context.Context, _ string, _ any, result any) error {
			raw := `{"data":[{"model":"whisper-1"},{"model":"vendor/first-chat-model"}]}`
			return json.Unmarshal([]byte(raw), result)
		}
		got, err := ResolveCodexStartModel(
			context.Background(),
			"codex", "relay-codex-live-first", "", false, "",
			cmd, nil,
			func(name string) (proto.ManagedLauncher, bool) { return provider, name == provider.Name },
			managedEnvFn,
			call,
		)
		if err != nil {
			t.Fatalf("ResolveCodexStartModel: %v", err)
		}
		if got != "vendor/first-chat-model" {
			t.Fatalf("picked model = %q, want %q", got, "vendor/first-chat-model")
		}
	})

	t.Run("empty or unusable catalog fails fast with structured refusal", func(t *testing.T) {
		cases := []struct {
			name     string
			provider proto.ManagedLauncher
			cmd      *exec.Cmd
			call     func(context.Context, string, any, any) error
		}{
			{
				name: "empty static catalog without model_catalog_url",
				provider: proto.ManagedLauncher{
					Name:    "relay-empty-codex",
					Agent:   "codex",
					BaseURL: "https://relay.example.com/v1",
				},
			},
			{
				name: "non-chat models only",
				provider: proto.ManagedLauncher{
					Name:    "relay-nonchat-codex",
					Agent:   "codex",
					BaseURL: "https://relay.example.com/v1",
					Models: []proto.ProviderModel{
						{ID: "text-embedding-3-large"},
						{ID: "tts-1"},
					},
				},
			},
			{
				name: "live model_catalog_url returns no usable chat models",
				provider: proto.ManagedLauncher{
					Name:    "relay-live-empty-codex",
					Agent:   "codex",
					BaseURL: "https://relay.example.com/v1",
				},
				cmd: exec.Command("codex", "-c", `model_providers.persona-launcher={model_catalog_url="https://relay.example.com/v1/models"}`, "app-server"),
				call: func(_ context.Context, _ string, _ any, result any) error {
					return json.Unmarshal([]byte(`{"data":[{"model":"vendor/hidden-only","hidden":true},{"model":"whisper-1"}]}`), result)
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got, err := ResolveCodexStartModel(
					i18n.With(context.Background(), i18n.En),
					"codex", tc.provider.Name, "", false, "",
					tc.cmd, nil,
					func(name string) (proto.ManagedLauncher, bool) { return tc.provider, name == tc.provider.Name },
					managedEnvFn,
					tc.call,
				)
				if got != "" {
					t.Fatalf("picked model = %q, want empty on error", got)
				}
				var re *rpc.Error
				if !errors.As(err, &re) || re.Code != "codex_default_model_unavailable" {
					t.Fatalf("err = %v, want *rpc.Error codex_default_model_unavailable", err)
				}
				wantMsg := i18n.T(i18n.En, "rpc-errors.codex_default_model_unavailable", i18n.Args{"launcher": tc.provider.Name})
				if re.Message != wantMsg {
					t.Fatalf("message = %q, want %q", re.Message, wantMsg)
				}
				var data map[string]any
				if err := json.Unmarshal(re.Data, &data); err != nil {
					t.Fatalf("unmarshal error data: %v", err)
				}
				if data["launcher"] != tc.provider.Name {
					t.Fatalf("data[launcher] = %v, want %q", data["launcher"], tc.provider.Name)
				}
				if retryable, ok := data["retryable"].(bool); !ok || retryable {
					t.Fatalf("data[retryable] = %v (ok=%v), want false", data["retryable"], ok)
				}
				if data["delivered"] != "none" {
					t.Fatalf("data[delivered] = %v, want %q", data["delivered"], "none")
				}
			})
		}
	})

	t.Run("live model/list bounds sub-timeout and distinguishes context or RPC failures from empty catalog", func(t *testing.T) {
		catalogCmd := exec.Command("codex", "-c", `model_providers.persona-launcher={model_catalog_url="https://relay.example.com/v1/models"}`, "app-server")

		t.Run("PickLiveCodexCatalogModel applies bounded sub-timeout shorter than parent", func(t *testing.T) {
			parentCtx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()
			got, err := PickLiveCodexCatalogModel(parentCtx, func(callCtx context.Context, _ string, _ any, result any) error {
				deadline, ok := callCtx.Deadline()
				if !ok {
					t.Fatal("expected bounded deadline on live model/list context")
				}
				remaining := time.Until(deadline)
				if remaining <= 0 || remaining > liveCodexCatalogTimeout {
					t.Fatalf("sub-timeout remaining = %v, want in (0, %v]", remaining, liveCodexCatalogTimeout)
				}
				return json.Unmarshal([]byte(`{"data":[{"model":"vendor/bounded-model"}]}`), result)
			})
			if err != nil || got != "vendor/bounded-model" {
				t.Fatalf("got = %q, err = %v; want vendor/bounded-model, nil", got, err)
			}
		})

		t.Run("sub-timeout expires while parent context stays live", func(t *testing.T) {
			parentCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, err := pickLiveCodexCatalogModel(parentCtx, func(callCtx context.Context, _ string, _ any, _ any) error {
				<-callCtx.Done()
				return callCtx.Err()
			}, 20*time.Millisecond)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("err = %v, want context.DeadlineExceeded", err)
			}
			if parentCtx.Err() != nil {
				t.Fatalf("parent context unexpectedly done: %v", parentCtx.Err())
			}
		})

		t.Run("later page RPC failure or sub-timeout preserves page-1 candidate", func(t *testing.T) {
			for _, tc := range []struct {
				name    string
				page2   func(callCtx context.Context) error
				timeout time.Duration
			}{
				{
					name:    "page 2 RPC error",
					timeout: time.Second,
					page2:   func(context.Context) error { return rpc.ErrClosed },
				},
				{
					name:    "page 2 sub-timeout",
					timeout: 30 * time.Millisecond,
					page2: func(callCtx context.Context) error {
						<-callCtx.Done()
						return callCtx.Err()
					},
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					calls := 0
					got, err := pickLiveCodexCatalogModel(context.Background(), func(callCtx context.Context, _ string, _ any, result any) error {
						calls++
						if calls == 1 {
							return json.Unmarshal([]byte(`{"data":[{"model":"vendor/page-one-chat"}],"nextCursor":"p2"}`), result)
						}
						return tc.page2(callCtx)
					}, tc.timeout)
					if err != nil || got != "vendor/page-one-chat" {
						t.Fatalf("got = %q, err = %v; want vendor/page-one-chat, nil", got, err)
					}
				})
			}
		})

		t.Run("parent cancellation on page 2 propagates error instead of keeping page-1 candidate", func(t *testing.T) {
			parentCtx, cancel := context.WithCancel(context.Background())
			calls := 0
			got, err := pickLiveCodexCatalogModel(parentCtx, func(_ context.Context, _ string, _ any, result any) error {
				calls++
				if calls == 1 {
					return json.Unmarshal([]byte(`{"data":[{"model":"vendor/page-one-chat"}],"nextCursor":"p2"}`), result)
				}
				cancel()
				return errors.New("broken pipe")
			}, time.Second)
			if got != "" || err == nil || !errors.Is(parentCtx.Err(), context.Canceled) {
				t.Fatalf("got = %q, err = %v (parentErr=%v); want empty and error", got, err, parentCtx.Err())
			}
		})

		t.Run("parent context cancellation propagates instead of returning catalog fallback or refusal", func(t *testing.T) {
			canceledCtx, cancel := context.WithCancel(context.Background())
			cancel()
			provider := proto.ManagedLauncher{
				Name:    "relay-canceled",
				Agent:   "codex",
				BaseURL: "https://relay.example.com/v1",
				Models:  []proto.ProviderModel{{ID: "vendor/static-fallback"}},
			}
			got, err := ResolveCodexStartModel(
				canceledCtx,
				"codex", provider.Name, "", false, "",
				catalogCmd, nil,
				func(name string) (proto.ManagedLauncher, bool) { return provider, name == provider.Name },
				managedEnvFn,
				func(context.Context, string, any, any) error {
					t.Fatal("should not invoke model/list when parent context is already canceled")
					return nil
				},
			)
			if got != "" || !errors.Is(err, context.Canceled) {
				t.Fatalf("got = %q, err = %v; want empty, context.Canceled", got, err)
			}
		})

		t.Run("parent context canceled during model/list propagates ctx.Err", func(t *testing.T) {
			parentCtx, cancel := context.WithCancel(context.Background())
			provider := proto.ManagedLauncher{
				Name:    "relay-cancel-mid",
				Agent:   "codex",
				BaseURL: "https://relay.example.com/v1",
				Models:  []proto.ProviderModel{{ID: "vendor/static-fallback"}},
			}
			got, err := ResolveCodexStartModel(
				parentCtx,
				"codex", provider.Name, "", false, "",
				catalogCmd, nil,
				func(name string) (proto.ManagedLauncher, bool) { return provider, name == provider.Name },
				managedEnvFn,
				func(context.Context, string, any, any) error {
					cancel()
					return errors.New("broken pipe")
				},
			)
			if got != "" || !errors.Is(err, context.Canceled) {
				t.Fatalf("got = %q, err = %v; want empty, context.Canceled", got, err)
			}
		})

		t.Run("live RPC or sub-timeout error without static catalog returns transport error, not empty-catalog refusal", func(t *testing.T) {
			provider := proto.ManagedLauncher{
				Name:    "relay-rpc-err",
				Agent:   "codex",
				BaseURL: "https://relay.example.com/v1",
			}
			for _, tc := range []struct {
				name string
				err  error
			}{
				{name: "transport closed", err: rpc.ErrClosed},
				{name: "sub-timeout deadline exceeded", err: context.DeadlineExceeded},
			} {
				t.Run(tc.name, func(t *testing.T) {
					got, err := ResolveCodexStartModel(
						context.Background(),
						"codex", provider.Name, "", false, "",
						catalogCmd, nil,
						func(name string) (proto.ManagedLauncher, bool) { return provider, name == provider.Name },
						managedEnvFn,
						func(context.Context, string, any, any) error { return tc.err },
					)
					if got != "" || !errors.Is(err, tc.err) {
						t.Fatalf("got = %q, err = %v; want empty wrapping %v", got, err, tc.err)
					}
					var re *rpc.Error
					if errors.As(err, &re) && re.Code == "codex_default_model_unavailable" {
						t.Fatalf("transport/timeout error misclassified as codex_default_model_unavailable: %v", err)
					}
				})
			}
		})

		t.Run("live RPC error with static catalog falls back to static model", func(t *testing.T) {
			provider := proto.ManagedLauncher{
				Name:    "relay-rpc-fallback",
				Agent:   "codex",
				BaseURL: "https://relay.example.com/v1",
				Models:  []proto.ProviderModel{{ID: "vendor/static-fallback"}},
			}
			got, err := ResolveCodexStartModel(
				context.Background(),
				"codex", provider.Name, "", false, "",
				catalogCmd, nil,
				func(name string) (proto.ManagedLauncher, bool) { return provider, name == provider.Name },
				managedEnvFn,
				func(context.Context, string, any, any) error { return rpc.ErrClosed },
			)
			if err != nil || got != "vendor/static-fallback" {
				t.Fatalf("got = %q, err = %v; want vendor/static-fallback, nil", got, err)
			}
		})
	})

	t.Run("explicit model preserves existing behavior without touching catalog", func(t *testing.T) {
		provider := proto.ManagedLauncher{
			Name:    "relay-empty-explicit",
			Agent:   "codex",
			BaseURL: "https://relay.example.com/v1",
		}
		called := false
		got, err := ResolveCodexStartModel(
			context.Background(),
			"codex", provider.Name, "vendor/explicit-model", false, "",
			exec.Command("codex", "-c", `model_providers.persona-launcher={model_catalog_url="https://relay.example.com/v1/models"}`),
			func(string) error { called = true; return errors.New("should not validate") },
			func(name string) (proto.ManagedLauncher, bool) { return provider, name == provider.Name },
			managedEnvFn,
			func(context.Context, string, any, any) error {
				called = true
				return errors.New("should not call model/list")
			},
		)
		if err != nil {
			t.Fatalf("ResolveCodexStartModel: %v", err)
		}
		if got != "vendor/explicit-model" || called {
			t.Fatalf("got = %q (called=%v), want vendor/explicit-model (called=false)", got, called)
		}
	})

	t.Run("builtin codex validates config.toml and resume or non-relay launchers stay unchanged", func(t *testing.T) {
		sentinel := errors.New("invalid config model")
		if _, err := ResolveCodexStartModel(
			context.Background(),
			"codex", "codex", "", false, "/tmp/codex-home",
			nil,
			func(home string) error {
				if home != "/tmp/codex-home" {
					t.Fatalf("home = %q, want /tmp/codex-home", home)
				}
				return sentinel
			},
			nil, nil, nil,
		); !errors.Is(err, sentinel) {
			t.Fatalf("builtin codex err = %v, want %v", err, sentinel)
		}

		for _, tc := range []struct {
			name     string
			resume   bool
			provider proto.ManagedLauncher
		}{
			{name: "resume skips catalog check", resume: true, provider: proto.ManagedLauncher{Name: "relay-codex", Agent: "codex", BaseURL: "https://relay.example.com/v1"}},
			{name: "official openai gateway", provider: proto.ManagedLauncher{Name: "openai-gw", Agent: "codex", BaseURL: "https://api.openai.com/v1"}},
			{name: "configured launcher model", provider: proto.ManagedLauncher{Name: "pinned-gw", Agent: "codex", BaseURL: "https://relay.example.com/v1", Model: "vendor/pinned"}},
			{name: "args choose model", provider: proto.ManagedLauncher{Name: "arg-m", Agent: "codex", BaseURL: "https://relay.example.com/v1", Args: []string{"-m", "vendor/arg"}}},
			{name: "args choose attached -c=model=", provider: proto.ManagedLauncher{Name: "arg-c-eq-model", Agent: "codex", BaseURL: "https://relay.example.com/v1", Args: []string{"-c=model=vendor/arg"}}},
			{name: "args choose provider", provider: proto.ManagedLauncher{Name: "arg-p", Agent: "codex", BaseURL: "https://relay.example.com/v1", Args: []string{"-c", "model_provider=custom"}}},
			{name: "args choose local provider", provider: proto.ManagedLauncher{Name: "arg-local", Agent: "codex", BaseURL: "https://relay.example.com/v1", Args: []string{"--local-provider", "ollama"}}},
			{name: "local launcher", provider: proto.ManagedLauncher{Name: "local-codex", Agent: "codex", Local: true, BaseURL: "https://relay.example.com/v1"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got, err := ResolveCodexStartModel(
					context.Background(),
					"codex", tc.provider.Name, "", tc.resume, "",
					nil, nil,
					func(name string) (proto.ManagedLauncher, bool) { return tc.provider, name == tc.provider.Name },
					managedEnvFn,
					nil,
				)
				if err != nil || got != "" {
					t.Fatalf("got = %q, err = %v; want empty, nil", got, err)
				}
			})
		}
	})

	t.Run("NeedsManagedCodexCatalogModel honors first-wins OPENAI_BASE_URL and -c=model= parity", func(t *testing.T) {
		base := proto.ManagedLauncher{Name: "relay-env", Agent: "codex"}
		if !NeedsManagedCodexCatalogModel(base, []string{"OPENAI_BASE_URL=https://relay.example.com/v1", "OPENAI_BASE_URL=https://api.openai.com/v1"}) {
			t.Fatal("expected first-wins custom OPENAI_BASE_URL to require catalog model")
		}
		if NeedsManagedCodexCatalogModel(base, []string{"OPENAI_BASE_URL=https://api.openai.com/v1", "OPENAI_BASE_URL=https://relay.example.com/v1"}) {
			t.Fatal("expected first-wins official OPENAI_BASE_URL to skip catalog model")
		}
		withBase := proto.ManagedLauncher{Name: "relay-cleared", Agent: "codex", BaseURL: "https://relay.example.com/v1"}
		if NeedsManagedCodexCatalogModel(withBase, []string{"OPENAI_BASE_URL="}) {
			t.Fatal("expected explicit empty OPENAI_BASE_URL= to clear custom BaseURL")
		}
		withAttachedModel := proto.ManagedLauncher{Name: "relay-attached", Agent: "codex", BaseURL: "https://relay.example.com/v1", Args: []string{"-c=model=vendor/pinned"}}
		if NeedsManagedCodexCatalogModel(withAttachedModel, nil) {
			t.Fatal("expected -c=model=... to skip catalog default model")
		}
	})
}

type fakeCodexCommandDeps struct {
	provider proto.ManagedLauncher
	gotModel string
}

func (f *fakeCodexCommandDeps) BaseEnv() []string                    { return nil }
func (f *fakeCodexCommandDeps) ClearEnv(env, _ []string) []string    { return env }
func (f *fakeCodexCommandDeps) NodeDir() string                      { return "/tmp/node" }
func (f *fakeCodexCommandDeps) LauncherForScript(name string) string { return name }
func (f *fakeCodexCommandDeps) ManagedLauncher(name string) (proto.ManagedLauncher, bool) {
	return f.provider, name == f.provider.Name
}
func (f *fakeCodexCommandDeps) CodexCatalog(proto.ManagedLauncher) string { return "" }
func (f *fakeCodexCommandDeps) ManagedEnv(l proto.ManagedLauncher) []string {
	return []string{"OPENAI_BASE_URL=" + l.LaunchBaseURL(), "OPENAI_API_KEY=test-key"}
}
func (f *fakeCodexCommandDeps) LaunchArgv(provider proto.ManagedLauncher, args []string, model string, _ []string, _ string) []string {
	f.gotModel = model
	prefix := []string{provider.Agent}
	if model != "" {
		prefix = append(prefix, "-m", model)
	}
	return append(prefix, args...)
}
func (f *fakeCodexCommandDeps) EnvClearFor(proto.ManagedLauncher) []string                 { return nil }
func (f *fakeCodexCommandDeps) OtherSpelling(string) []string                              { return nil }
func (f *fakeCodexCommandDeps) ShellEnvCarriers([]string) ([]string, []string)             { return nil, nil }
func (f *fakeCodexCommandDeps) ShellFlag(string) string                                    { return "-c" }
func (f *fakeCodexCommandDeps) WithOpGuardEnv(env []string, _ string) []string             { return env }
func (f *fakeCodexCommandDeps) PowerShellCodexCommand(c string, _ []string, _ bool) string { return c }
func (f *fakeCodexCommandDeps) PowerShellProcessScript(c string) string                    { return c }
func (f *fakeCodexCommandDeps) PowerShellManagedEnvironment([]string) string               { return "" }
func (f *fakeCodexCommandDeps) AppServerScript(name string) string                         { return name }

func TestCodexAssistantCommandPicksCatalogDefault(t *testing.T) {
	provider := proto.ManagedLauncher{
		Name:    "relay-codex",
		Agent:   "codex",
		BaseURL: "https://relay.example.com/v1",
		Models: []proto.ProviderModel{
			{ID: "text-embedding-3-small"},
			{ID: "vendor/relay-codex-default"},
		},
	}

	t.Run("new start injects catalog default", func(t *testing.T) {
		deps := &fakeCodexCommandDeps{provider: provider}
		cmd := CodexAssistantCommand(deps, "/bin/sh", "relay-codex", []string{"--disable", "memories"}, false)
		if deps.gotModel != "vendor/relay-codex-default" {
			t.Fatalf("LaunchArgv respModel = %q, want %q", deps.gotModel, "vendor/relay-codex-default")
		}
		if !slices.Contains(cmd.Args, "-m") || !slices.Contains(cmd.Args, "vendor/relay-codex-default") {
			t.Fatalf("cmd.Args = %q, want -m vendor/relay-codex-default", strings.Join(cmd.Args, " "))
		}
	})

	t.Run("thread resume does not inject fallback model flag", func(t *testing.T) {
		deps := &fakeCodexCommandDeps{provider: provider}
		cmd := CodexAssistantCommand(deps, "/bin/sh", "relay-codex", []string{"--disable", "memories"}, true)
		if deps.gotModel != "" {
			t.Fatalf("LaunchArgv respModel on resume = %q, want empty", deps.gotModel)
		}
		if slices.Contains(cmd.Args, "-m") || slices.Contains(cmd.Args, "vendor/relay-codex-default") {
			t.Fatalf("cmd.Args on resume = %q, must not inject -m fallback", strings.Join(cmd.Args, " "))
		}
	})
}
