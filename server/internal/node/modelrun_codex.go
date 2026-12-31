package node

import (
	"context"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/nwverse/persona/server/internal/modelhttp/sourceproxy"
	"github.com/nwverse/persona/server/internal/node/agentexec"
	"github.com/nwverse/persona/server/internal/node/agentexec/codex/codexdiscovery"
	"github.com/nwverse/persona/server/internal/node/agentexec/codex/codexstart"
	"github.com/nwverse/persona/server/internal/node/agentexec/codex/codexwrapper"
	"github.com/nwverse/persona/server/internal/node/agentexec/modelpool"
	"github.com/nwverse/persona/server/internal/node/agentexec/modelswitch"
	"github.com/nwverse/persona/server/internal/node/agentexec/usagequota"
	mprobe "github.com/nwverse/persona/server/internal/node/machineops/probe"
	"github.com/nwverse/persona/server/internal/node/secgate/cmdrules"
	"github.com/nwverse/persona/server/internal/textfmt"
)

// codexResolvePorts supplies the node-owned source attribution, shim rewrite
// and symlink guard operations the command-resolution core needs.
func (n *Node) codexResolvePorts(ctx context.Context) modelpool.CodexResolvePorts {
	return modelpool.NewCodexResolvePorts(
		func() []string { return modelswitch.ModelSourceEnvironment(sourceproxy.SourceOrBackground(ctx), n.bin) },
		codexstart.StartProgram,
		guardCodexWritableSymlinks,
		modelswitch.CodexModelSource,
	)
}

// codexRunDeps supplies the full codex run port set: command construction stays
// on the Node because it owns managed launchers, probes and shell fallback.
func (n *Node) codexRunDeps() modelpool.CodexRunDeps {
	return modelpool.NewCodexRunDeps(
		n.dir,
		modelpool.NewCodexExecDeps(codexstart.StartProgram, agentExecutableOnDisk, killGroupOnCancel),
		n.modelRunCodexCommand,
		checkOutput,
		func(s string) string { return textfmt.ClipText(redactCheck(s), 400) },
	)
}

// modelRunCodexCommand returns the command and whether it came from a managed launcher.
func (n *Node) modelRunCodexCommand(ctx context.Context, launcher string, args []string, dir string, input *os.File) (*exec.Cmd, bool, error) {
	if provider, ok := n.managed.Launcher(launcher); ok && provider.AgentType() == "codex" {
		provider, err := n.readyManagedLauncher(ctx, launcher)
		if err != nil {
			return nil, false, err
		}
		bin, err := agentExecutable("codex")
		if err != nil {
			return nil, false, err
		}
		if codexReadonlyConflict(provider.Args) {
			return nil, false, errors.New("model.run: cannot isolate Codex launcher")
		}
		managed := managedEnv(provider)
		env := append(withoutEnv(os.Environ(), envNames(managed)), managed...)
		respArgs := provider.Args
		if runtime.GOOS == "windows" {
			if !codexwrapper.IsWindowsNativeCodexBin(bin) {
				return nil, false, errors.New("model.run: cannot isolate Codex launcher")
			}
		} else {
			var launchArgs []string
			var envMap map[string]string
			bin, launchArgs, envMap, err = n.resolveAuditedCodexRun(mprobe.Probe{File: bin, Shell: envListToMap(env)}, "", dir)
			if err != nil {
				return nil, false, err
			}
			env = append(withoutEnv(envList(envMap), envNames(managed)), managed...)
			if provider.Model != "" {
				launchArgs = agentexec.WithoutModelArgs(launchArgs)
			}
			respArgs = append(append([]string(nil), launchArgs...), provider.Args...)
		}
		argv := managedLaunchArgv("codex", args, respArgs, provider.CodexProvider, provider.Model, managed, "")
		argv[0] = bin
		cmd, err := n.resolvedCodexCommand(ctx, bin, argv, withOpGuardEnv(env, n.dir), dir, input)
		return cmd, true, err
	}
	if cmd, handled, err := n.nativeModelRunCodexCommand(ctx, launcher, args, dir, input); handled {
		return cmd, false, err
	}
	var bin string
	var launch mprobe.Probe
	var err error
	if words, ok := n.codexArgv(launcher); ok && len(words) == 1 && filepath.IsAbs(words[0]) && mprobe.DefaultDiscovery.ScriptPath(launcher) == "" {
		bin = words[0]
		launch, err = mprobe.ShellEnvProbe(ctx, runLoginShellOutput)
		if err == nil {
			launch.Agent = "codex"
		}
	} else {
		launch, err = n.codexRunProbe(ctx, launcher)
		if strings.EqualFold(filepath.Ext(launch.File), ".ps1") {
			return nil, false, errors.New("model.run: cannot isolate Codex launcher")
		}
		if err == nil && launch.File != "" && launch.Shell == nil {
			if shell, shellErr := mprobe.ShellEnvProbe(ctx, runLoginShellOutput); shellErr == nil {
				launch.Shell = shell.Shell
			}
		}
	}
	if err != nil {
		return nil, false, err
	}
	var launchArgs []string
	var env map[string]string
	if runtime.GOOS == "windows" {
		if launch.Agent != "codex" || launch.EnvUnknown || codexOnRemote(launch.Args) || codexReadonlyConflict(launch.Args) ||
			strings.EqualFold(filepath.Ext(launch.File), ".ps1") {
			return nil, false, errors.New("model.run: cannot isolate Codex launcher")
		}
		env = launch.Shell
		if env == nil {
			env = envListToMap(os.Environ())
		}
		for _, key := range launch.Unset {
			delete(env, key)
		}
		maps.Copy(env, launch.Env)
		if bin == "" && filepath.IsAbs(launch.Program) {
			bin = launch.Program
		}
		if bin == "" {
			bin = agentExecutableOnDisk("codex")
		}
		if !codexwrapper.IsWindowsNativeCodexBin(bin) {
			return nil, false, errors.New("model.run: cannot isolate Codex launcher")
		}
		launchArgs = launch.Args
	} else {
		bin, launchArgs, env, err = n.resolveAuditedCodexRun(launch, bin, dir)
		if err != nil {
			return nil, false, err
		}
	}
	argv := append([]string{bin}, launchArgs...)
	cmd, err := n.resolvedCodexCommand(ctx, bin, append(argv, args...), envList(env), dir, input)
	return cmd, false, err
}

func (n *Node) resolveAuditedCodexRun(launch mprobe.Probe, bin, dir string) (string, []string, map[string]string, error) {
	refuse := errors.New("model.run: cannot isolate Codex launcher")
	env := envListToMap(os.Environ())
	if launch.Shell != nil {
		env = maps.Clone(launch.Shell)
	}
	for _, key := range launch.Unset {
		delete(env, key)
	}
	var seen []string
	if launch.File != "" && launch.Agent == "" {
		if codexdiscovery.IsCLIExecutable(launch.File) {
			bin, launch.Agent = launch.File, "codex"
		} else {
			sp, err := scriptProbeIn(launch.File, n.home, nil)
			if err != nil || sp.Agent != "codex" || sp.EnvUnknown || codexOnRemote(sp.Args) || codexScriptHasRemote(launch.File, n.home) || codexReadonlyConflict(sp.Args) {
				return "", nil, nil, refuse
			}
			sp.Shell = launch.Shell
			launch = sp
		}
	}
	if launch.Agent != "codex" || launch.EnvUnknown || codexOnRemote(launch.Args) || codexReadonlyConflict(launch.Args) {
		return "", nil, nil, refuse
	}
	if ch := launch.Env["CODEX_HOME"]; ch != "" && !filepath.IsAbs(ch) {
		return "", nil, nil, refuse
	}
	maps.Copy(env, launch.Env)
	if launch.File != "" && !codexdiscovery.IsCLIExecutable(launch.File) {
		seen = append(seen, launch.File)
	}
	if bin == "" && filepath.IsAbs(launch.Program) {
		bin = launch.Program
	}
	if bin == "" {
		if len(seen) > 0 {
			bin = codexwrapper.ResolveNextCodexOnPath(env["PATH"], dir, seen)
		} else {
			bin = cmdrules.ResolveBareExec("codex", env["PATH"], dir)
		}
	}
	finalBin, finalArgs, finalEnv, missing, refused := codexwrapper.PeelCodexWrapperChain(bin, env["PATH"], dir, n.home, env, launch.Args, seen, codexdiscovery.IsCLIExecutable, codexWrapperProbeFn)
	if missing {
		return "", nil, nil, errors.New("model.run: Codex executable not found")
	}
	if refused {
		return "", nil, nil, refuse
	}
	return finalBin, finalArgs, finalEnv, nil
}

func (n *Node) codexRunProbe(ctx context.Context, launcher string) (mprobe.Probe, error) {
	if launcher != "codex" || runtime.GOOS == "windows" {
		return n.launcherProbe(ctx, launcher)
	}
	script := codexwrapper.CodexRunProbeFilePrelude(mprobe.LauncherProbeEnv, mprobe.LauncherProbeShellEnv, mprobe.LauncherProbeMarker) + `function __persona_run { codex "$@"; }
if [[ -n "${ZSH_VERSION-}" ]] && (( $+functions[codex] )); then
  functions[__persona_run]=$functions[codex]
fi
` + mprobe.Script("__persona_run")
	out, err := oneShot(loginShell(ctx, script)).Output()
	if err != nil {
		return mprobe.Probe{}, err
	}
	launch, ok := mprobe.ParseProbe(string(out))
	if launch.File != "" {
		return launch, nil
	}
	if !ok {
		return mprobe.Probe{}, usagequota.ErrProbeUnseen
	}
	return launch, nil
}

func (n *Node) resolvedCodexCommand(ctx context.Context, bin string, argv, env []string, dir string, input *os.File) (*exec.Cmd, error) {
	return modelpool.ResolveCodexCommand(ctx, bin, argv, env, dir, input, n.home, n.codexResolvePorts(ctx))
}
