// Wave 12-3 Codex app-server command construction. The node root owns its
// launcher registry, environment clearing and shell/PowerShell helpers; this
// package assembles the launch command and environment behind a typed port.
package assistant

import (
	"os/exec"
	"runtime"
	"strings"

	"github.com/nwverse/persona/server/internal/identity"
	"github.com/nwverse/persona/server/internal/node/agentexec/codex/codexstart"
	"github.com/nwverse/persona/server/internal/proto"
)

// W123BCodexCommandDeps is the node state the Codex assistant command builder
// needs. Every method keeps the root launcher/process helpers in node.
type W123BCodexCommandDeps interface {
	BaseEnv() []string
	ClearEnv(env, clear []string) []string
	NodeDir() string
	LauncherForScript(name string) string
	ManagedLauncher(name string) (proto.ManagedLauncher, bool)
	CodexCatalog(l proto.ManagedLauncher) string
	ManagedEnv(l proto.ManagedLauncher) []string
	LaunchArgv(provider proto.ManagedLauncher, args []string, model string, env []string, catalog string) []string
	EnvClearFor(l proto.ManagedLauncher) []string
	OtherSpelling(key string) []string
	ShellEnvCarriers(assignments []string) (args, env []string)
	ShellFlag(shell string) string
	WithOpGuardEnv(env []string, dir string) []string
	PowerShellCodexCommand(command string, args []string, routeCodex bool) string
	PowerShellProcessScript(command string) string
	PowerShellManagedEnvironment(managed []string) string
	AppServerScript(launcher string) string
}

// CodexAssistantCommand is the command that runs the Codex assistant's
// app-server with launcher in shell.
func CodexAssistantCommand(d W123BCodexCommandDeps, shell, launcher string, args []string, resume bool) *exec.Cmd {
	env := identity.Environment(d.BaseEnv(), "PERSONA_ASSISTANT=1")
	if runtime.GOOS == "windows" {
		command := d.LauncherForScript(launcher) + " app-server"
		routeCodex := launcher == "codex"
		if provider, ok := d.ManagedLauncher(launcher); ok && provider.AgentType() == "codex" {
			catalog := d.CodexCatalog(provider)
			managed := d.ManagedEnv(provider)
			model := provider.Model
			if model == "" && !resume && NeedsManagedCodexCatalogModel(provider, managed) {
				model = PickManagedCodexCatalogModel(provider.Models)
			}
			prefix := d.LaunchArgv(provider, args, model, managed, catalog)
			args = append(prefix[1:], "app-server")
			env = identity.Environment(d.ClearEnv(env, d.EnvClearFor(provider)), managed...)
			command, routeCodex = "& 'codex'", true
			env = append(env, d.PowerShellManagedEnvironment(managed))
		}
		line := d.PowerShellCodexCommand(command, args, routeCodex)
		cmd := exec.Command(shell, "-NoLogo", "-NonInteractive", "-Command", d.PowerShellProcessScript(line))
		cmd.Env = d.WithOpGuardEnv(env, d.NodeDir())
		return cmd
	}
	var script string
	if provider, ok := d.ManagedLauncher(launcher); ok && provider.AgentType() == "codex" {
		catalog := d.CodexCatalog(provider)
		managed := d.ManagedEnv(provider)
		model := provider.Model
		if model == "" && !resume && NeedsManagedCodexCatalogModel(provider, managed) {
			model = PickManagedCodexCatalogModel(provider.Models)
		}
		prefix := d.LaunchArgv(provider, args, model, managed, catalog)
		// Keep the assistant's process and provider flags before app-server. Running
		// personad launch here bypasses the shell's codex wrapper and starts a TUI.
		args = append(prefix[1:], "app-server")
		script = codexstart.AssistantPathPrelude + `if [[ -n "${PERSONA_MODEL_SOURCE_BIN-}" && -n "${PERSONA_MODEL_SOURCE_HOSTS-}" ]]; then "${PERSONA_MODEL_SOURCE_BIN}" model-source codex "$@"; else builtin command codex "$@"; fi`
		env = identity.Environment(d.ClearEnv(env, d.EnvClearFor(provider)), managed...)
		var proxies []string
		for _, assignment := range managed {
			key, _, _ := strings.Cut(assignment, "=")
			if len(d.OtherSpelling(key)) > 0 {
				proxies = append(proxies, assignment)
			}
		}
		if len(proxies) > 0 {
			// The interactive shell can export a proxy or bypass list of its own. Restore the managed values after its rc files.
			carriers, extraEnv := d.ShellEnvCarriers(proxies)
			env = append(env, extraEnv...)
			args = append(carriers, args...)
			script = codexstart.ShellRestoreEnv + script
		}
	} else {
		script = d.AppServerScript(launcher)
	}

	cmd := exec.Command(shell, append([]string{d.ShellFlag(shell), script, "persona"}, args...)...)
	cmd.Env = d.WithOpGuardEnv(env, d.NodeDir())
	return cmd
}
