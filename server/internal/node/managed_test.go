package node

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/node/agentexec/claude"
	"github.com/nwverse/persona/server/internal/node/agentexec/modelswitch"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/secretref"
)

func launchArgv(agent string, args, respArgs []string, _, model string, env []string, catalog string) []string {
	return managedLaunchArgv(agent, args, respArgs, proto.CodexProviderOptions{}, model, env, catalog)
}

// setManagedEntries replaces the managed catalog from a map keyed by launcher name.
func setManagedEntries(n *Node, e map[string]proto.ManagedLauncher) {
	list := make([]proto.ManagedLauncher, 0, len(e))
	for _, v := range e {
		list = append(list, v)
	}
	n.setManaged(list)
}

func TestManagedLauncherRunsThroughPersonad(t *testing.T) {
	n := &Node{bin: "/opt/persona bin/personad"}
	if got := n.launcherCommand("cc_kiro"); got != "cc_kiro" {
		t.Fatalf("a ~/.zshrc launcher is its own name: %q", got)
	}
	n.setManaged([]proto.ManagedLauncher{{Name: "jv_strong", BaseURL: "http://gw.example.com", Model: "m1", APIKey: "k"}})
	if got := n.launcherCommand("jv_strong"); got != "'/opt/persona bin/personad' launch jv_strong" {
		t.Fatalf("a managed one runs as personad launch: %q", got)
	}
	env := n.launcherEnv("jv_strong")["env"].([]string)
	// ANTHROPIC_AUTH_TOKEN is there and empty: Claude Code would otherwise take one from ~/.claude/settings.json and
	// send it as a second credential.
	for _, want := range []string{"ANTHROPIC_BASE_URL=http://gw.example.com", "ANTHROPIC_API_KEY=k", "ANTHROPIC_AUTH_TOKEN=",
		"ANTHROPIC_MODEL=m1", "ANTHROPIC_DEFAULT_OPUS_MODEL=m1", "ANTHROPIC_SMALL_FAST_MODEL=m1"} {
		if !slices.Contains(env, want) {
			t.Errorf("env lacks %s: %v", want, env)
		}
	}
	if e := n.launcherEnv("nope"); e["error"] == nil {
		t.Fatal("an unknown name is an error")
	}
}

// A node started by launchd has a minimal PATH: a claude installed outside it must still be found.
func TestClaudeExecutableFallsBackToInstallLocations(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir())
	want := filepath.Join(home, ".local", "bin", "claude")
	if err := os.MkdirAll(filepath.Dir(want), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(want, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := claudeExecutable()
	if err != nil || got != want {
		t.Fatalf("got %q %v, want %q", got, err, want)
	}
}

// hideMachineAgents isolates the system and configured NVM/fnm directories that agentExecutable and commonNodePaths
// search. With a temporary PATH and HOME, the test finds only the agents it sets up (#5449, #6257).
func hideMachineAgents(t *testing.T) {
	t.Helper()
	t.Setenv("NVM_DIR", "")
	t.Setenv("FNM_DIR", "")
	t.Setenv("XDG_DATA_HOME", "")
	systemDirs, distroDir := agentSystemDirs, distroNodeDir
	agentSystemDirs, distroNodeDir = []string{t.TempDir()}, t.TempDir()
	t.Cleanup(func() { agentSystemDirs, distroNodeDir = systemDirs, distroDir })
}

func TestClaudeExecutableFallsBackToNVMAndActionableError(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir())
	// Not the machine's own claude, or "missing" would find it (#5449, #6257).
	hideMachineAgents(t)

	// 1. Missing claude returns actionable message noting service environment and remediation
	_, err := claudeExecutable()
	if err == nil {
		t.Fatal("expected error when claude is missing")
	}
	msg := err.Error()
	if !strings.Contains(msg, "not found in PATH or the usual install locations") {
		t.Fatalf("error missing base phrase: %q", msg)
	}
	if !strings.Contains(msg, "node service environment") {
		t.Fatalf("error missing service environment notice: %q", msg)
	}
	if !strings.Contains(msg, "symlink into ~/.local/bin") {
		t.Fatalf("error missing symlink advice: %q", msg)
	}

	// 2. Claude installed under an nvm version is found
	nvmClaude := filepath.Join(home, ".nvm", "versions", "node", "v22.1.0", "bin", "claude")
	if err := os.MkdirAll(filepath.Dir(nvmClaude), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nvmClaude, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := claudeExecutable()
	if err != nil || got != nvmClaude {
		t.Fatalf("got %q %v, want %q", got, err, nvmClaude)
	}

	// NVM can be installed elsewhere when a service inherits NVM_DIR.
	custom := filepath.Join(home, "custom NVM")
	t.Setenv("NVM_DIR", custom)
	customClaude := writeExecutable(t, filepath.Join(custom, "versions", "node", "v22.1.0", "bin", "claude"), "#!/bin/sh\n")
	if got, err := claudeExecutable(); err != nil || got != customClaude {
		t.Fatalf("got %q %v, want %q", got, err, customClaude)
	}
}

func TestAgentExecutableKeepsSuccessfulShellLookupWithOpenChildOutput(t *testing.T) {
	home := zshHome(t)
	const name = "persona-test-agent-from-rc"
	path := writeExecutable(t, filepath.Join(home, "custom agent", name), "#!/bin/sh\n")
	other := writeExecutable(t, filepath.Join(home, "other agent"), "#!/bin/sh\n")
	exitBanner := shellQuote("printf '%s\\n' " + shellQuote(other))
	writeFile(t, filepath.Join(home, ".zshrc"), "export PATH="+shellQuote(filepath.Dir(path))+":\"$PATH\"\n/bin/sleep 7 &!\ntrap "+exitBanner+" EXIT\n")
	start := time.Now()
	if got, err := agentExecutable(name); err != nil || got != path {
		t.Fatalf("got %q %v, want %q", got, err, path)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("lookup waited %s for a child that held stdout open", took)
	}
}

func TestAgentExecutableRejectsShellStartupPathWithoutLookup(t *testing.T) {
	home := zshHome(t)
	const name = "persona-test-agent-missing-from-rc"
	other := writeExecutable(t, filepath.Join(home, "other agent"), "#!/bin/sh\n")
	writeFile(t, filepath.Join(home, ".zshrc"), "printf '%s\\n' "+shellQuote(other)+"\n/bin/sleep 7 &!\nexit 0\n")
	if got, err := agentExecutable(name); got != "" || err == nil || !strings.Contains(err.Error(), "not found in PATH") {
		t.Fatalf("shell exited before the lookup: got %q, error %v", got, err)
	}
}

func TestManagedLauncherBearerAuth(t *testing.T) {
	n := &Node{bin: "personad"}
	n.setManaged([]proto.ManagedLauncher{{Name: "gw", BaseURL: "http://gw.example.com", Model: "m1", APIKey: "k", Auth: "bearer"}})
	env := n.launcherEnv("gw")["env"].([]string)
	if !slices.Contains(env, "ANTHROPIC_AUTH_TOKEN=k") || !slices.Contains(env, "ANTHROPIC_API_KEY=") {
		t.Fatalf("a bearer launcher's key goes in ANTHROPIC_AUTH_TOKEN, and ANTHROPIC_API_KEY is empty: %v", env)
	}
	if err := claude.ApproveAPIKey(append(env, "CLAUDE_CONFIG_DIR="+t.TempDir())); err != nil {
		t.Fatalf("no API key, nothing to approve: %v", err)
	}
	// The --settings env (launcher_settings.go) carries the same: the key, and the other variable empty, so the user's
	// settings.json cannot fill it in.
	for _, l := range []proto.ManagedLauncher{
		{BaseURL: "http://gw.example.com", APIKey: "k", Auth: "bearer"},
		{BaseURL: "http://gw.example.com", APIKey: "k"},
	} {
		got := managedSettingsEnv(l)
		key, other := "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"
		if l.BearerAuth() {
			key, other = other, key
		}
		if v, ok := got[other]; got[key] != "k" || !ok || v != "" {
			t.Errorf("auth %q: settings env %v", l.Auth, got)
		}
	}
}

// Without a key (none stored, or the hub could not open it) no credential variable is set, not even an empty one:
// Claude keeps what its settings or sign-in give it.
func TestManagedLauncherWithoutKeySetsNoCredential(t *testing.T) {
	for _, auth := range []string{"", "bearer"} {
		env := managedEnv(proto.ManagedLauncher{Name: "gw", BaseURL: "http://gw.example.com", Model: "m1", Auth: auth})
		for _, kv := range env {
			if strings.HasPrefix(kv, "ANTHROPIC_API_KEY=") || strings.HasPrefix(kv, "ANTHROPIC_AUTH_TOKEN=") {
				t.Errorf("auth %q: %s set without a key: %v", auth, kv, env)
			}
		}
		if _, ok := managedSettingsEnv(proto.ManagedLauncher{BaseURL: "http://gw.example.com", Auth: auth})["ANTHROPIC_AUTH_TOKEN"]; ok {
			t.Errorf("auth %q: the --settings env blanks a credential without a key", auth)
		}
	}
}

func TestRedactSecrets(t *testing.T) {
	def := strings.Join([]string{
		`export ANTHROPIC_API_KEY="sk-live-123"`,
		`export ANTHROPIC_AUTH_TOKEN=abc`,
		`export ANTHROPIC_API_KEY="$(<"$key_file")"`,
		`export ANTHROPIC_MODEL="m1"`,
	}, "\n")
	got := secretref.MaskFreeText(def)
	if strings.Contains(got, "sk-live-123") || strings.Contains(got, "=abc") {
		t.Fatalf("a literal secret shows: %s", got)
	}
	if !strings.Contains(got, `$(<"$key_file")`) || !strings.Contains(got, `ANTHROPIC_MODEL="m1"`) {
		t.Fatalf("where a key comes from and other settings stay: %s", got)
	}
}

// Plain claude starts in the machine's claude_start_dir (node.configure) when one is set: a computer logged in under
// a profile directory, not ~/.claude, answers "Not logged in" otherwise (#1459). Other launchers keep their own, a
// call that says nothing of it leaves it, and "" clears it.
func TestPlainClaudeStartsInTheConfiguredDir(t *testing.T) {
	n, _ := testNode(t)
	n.bin = "/opt/personad"
	n.setManaged([]proto.ManagedLauncher{{Name: "jv_strong", BaseURL: "http://gw.example.com"}})
	if got := n.launcherCommand("claude"); got != "claude" {
		t.Fatalf("unset: %q", got)
	}
	for _, c := range []struct{ dir, want string }{
		{"~/.config/claude-code/profiles/work", `CLAUDE_CONFIG_DIR="$HOME"/.config/claude-code/profiles/work claude`},
		{"/Users/me/My Claude", `CLAUDE_CONFIG_DIR='/Users/me/My Claude' claude`},
		{"~", `CLAUDE_CONFIG_DIR="$HOME" claude`},
	} {
		configureNode(t, n, map[string]any{"claude_start_dir": c.dir})
		if got := n.launcherCommand("claude"); got != c.want {
			t.Errorf("%s: %q, want %q", c.dir, got, c.want)
		}
	}
	if got := n.launcherCommand("cc_kiro"); got != "cc_kiro" {
		t.Errorf("a ~/.zshrc launcher keeps its own: %q", got)
	}
	if got := n.launcherCommand("jv_strong"); got != "/opt/personad launch jv_strong" {
		t.Errorf("a managed launcher keeps its own: %q", got)
	}
	configureNode(t, n, map[string]any{"botmux": true})
	if got := n.launcherCommand("claude"); got != `CLAUDE_CONFIG_DIR="$HOME" claude` {
		t.Errorf("a call without it changed it: %q", got)
	}
	configureNode(t, n, map[string]any{"claude_start_dir": ""})
	if got := n.launcherCommand("claude"); got != "claude" {
		t.Errorf("cleared: %q", got)
	}
}

func TestLauncherEnvEffort(t *testing.T) {
	n := &Node{}
	models := []proto.ProviderModel{
		{ID: "m1", DefaultEffort: "medium"},
	}
	n.setManaged([]proto.ManagedLauncher{
		{Name: "p-default", Kind: "api", Model: "m1", Models: models},
		{Name: "p-override", Kind: "api", Model: "m1", Models: models, Effort: "high"},
		{Name: "p-pinned", Kind: "api", Model: "m1", Models: models, Env: "CLAUDE_CODE_EFFORT_LEVEL=xhigh"},
	})
	// The default model's effort is sent as per-model defaults and reaches the session model through launchEffort.
	e1 := n.launcherEnv("p-default")
	if e1["effort"] != nil {
		t.Fatalf("p-default effort: %v, want no launcher-wide effort", e1["effort"])
	}
	defs, _ := e1["model_default_efforts"].(modelswitch.ModelEffortDefaults)
	if defs["m1"] != "medium" {
		t.Fatalf("p-default model_default_efforts: %v, want m1=medium", e1["model_default_efforts"])
	}
	if got := launchEffort("", defs, nil, "m1"); got != "medium" {
		t.Fatalf("p-default launchEffort: %q, want medium", got)
	}
	for _, kv := range e1["env"].([]string) {
		if strings.HasPrefix(kv, "CLAUDE_CODE_EFFORT_LEVEL=") {
			t.Fatalf("p-default has unexpected CLAUDE_CODE_EFFORT_LEVEL in env: %s", kv)
		}
	}

	// Provider configured effort wins over model default effort
	e2 := n.launcherEnv("p-override")
	if e2["effort"] != "high" {
		t.Fatalf("p-override effort: %v, want high", e2["effort"])
	}
	for _, kv := range e2["env"].([]string) {
		if strings.HasPrefix(kv, "CLAUDE_CODE_EFFORT_LEVEL=") {
			t.Fatalf("p-override has unexpected CLAUDE_CODE_EFFORT_LEVEL in env: %s", kv)
		}
	}

	// Explicit env pin in provider stays in environment
	e3 := n.launcherEnv("p-pinned")
	foundPin := false
	for _, kv := range e3["env"].([]string) {
		if kv == "CLAUDE_CODE_EFFORT_LEVEL=xhigh" {
			foundPin = true
			break
		}
	}
	if !foundPin {
		t.Fatalf("p-pinned missing CLAUDE_CODE_EFFORT_LEVEL=xhigh in env: %v", e3["env"])
	}
}

func TestManagedClaudeLaunchKeepsPromptFile(t *testing.T) {
	path := `C:\Users\First Last\.persona\task-instructions\prompt.txt`
	if runtime.GOOS == "windows" {
		if _, err := interactiveShell(); err != nil {
			t.Skip(err)
		}
	}
	resp := launcherEnvResponse{Args: []string{"--append-system-prompt", "launcher prompt"}, Effort: "high"}
	caller := []string{"-p", "--append-system-prompt-file", path}
	got, err := resp.claudeArgs(caller, t.TempDir(), func(msg string) { t.Log(msg) })
	want := append([]string{"claude", "--append-system-prompt", "launcher prompt", "--effort", "high"}, caller...)
	if err != nil || len(got) < len(want) || !slices.Equal(got[:len(want)], want) {
		t.Fatalf("managed launch = %q, %v, want prefix %q", got, err, want)
	}
}

func TestLaunchArgsCodexBeforePromptSeparator(t *testing.T) {
	got := launchArgv("codex", nil, []string{"--"}, "", "gpt-x", nil, "")
	if want := []string{"codex", "-m", "gpt-x", "--"}; !slices.Equal(got, want) {
		t.Fatalf("managed separator: got %v, want %v", got, want)
	}
	got = launchArgv("codex", nil, []string{"--", "--model", "prompt-word"}, "", "gpt-x", nil, "")
	if want := []string{"codex", "-m", "gpt-x", "--", "--model", "prompt-word"}; !slices.Equal(got, want) {
		t.Fatalf("prompt model text: got %v, want %v", got, want)
	}
	got = launchArgv("codex", []string{"-c", `mcp_servers.persona_reports.command="/bin/p"`, "--", "Inspect"}, []string{"--"}, "", "gpt-x", nil, "")
	if want := []string{"codex", "-m", "gpt-x", "-c", `mcp_servers.persona_reports.command="/bin/p"`, "--", "Inspect"}; !slices.Equal(got, want) {
		t.Fatalf("caller flags before managed separator: got %v, want %v", got, want)
	}
}

func TestCodexProviderLauncherResponse(t *testing.T) {
	n := &Node{}
	l := proto.ManagedLauncher{Name: "gateway", Agent: "codex", BaseURL: "https://gateway.example/v1",
		CodexProvider: proto.CodexProviderOptions{SupportsWebsockets: proto.BoolFalse, RemoteCompaction: proto.CodexCompactionUnsupported}}
	n.setManaged([]proto.ManagedLauncher{l})
	raw, err := json.Marshal(n.launcherEnv(l.Name))
	if err != nil {
		t.Fatal(err)
	}
	var resp launcherEnvResponse
	if err := json.Unmarshal(raw, &resp); err != nil || resp.CodexProvider != l.CodexProvider {
		t.Fatalf("provider options lost on local socket: %v", err)
	}
	owner := codexLaunchOwner{launchOwner{agent: "codex"}}
	argv, _, err := owner.postTicketArgv(l.Name, "", &resp, nil, nil, nil, "")
	flags := strings.Join(argv, " ")
	if err != nil || !strings.Contains(flags, "supports_websockets=false") || !strings.Contains(flags, `capabilities={remote_compaction="unsupported"}`) {
		t.Fatalf("launch = %q: %v", argv, err)
	}
}
