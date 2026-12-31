package node

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/nwverse/persona/server/internal/node/agentexec"
	"github.com/nwverse/persona/server/internal/node/agentexec/agy"
	"github.com/nwverse/persona/server/internal/node/agentexec/agy/agymodels"
	"github.com/nwverse/persona/server/internal/node/agentexec/claude/claudemodels"
	"github.com/nwverse/persona/server/internal/node/agentexec/codex/codexmodels"
	"github.com/nwverse/persona/server/internal/node/agentexec/codex/traex"
	"github.com/nwverse/persona/server/internal/node/agentexec/cursor"
	"github.com/nwverse/persona/server/internal/node/agentexec/omp"
	mprobe "github.com/nwverse/persona/server/internal/node/machineops/probe"
	"github.com/nwverse/persona/server/internal/node/transcriptindex"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/secretref"
	"github.com/nwverse/persona/server/internal/textfmt"
)

// modelAdapters are the CLIs this node can list the models of and run one isolated request on. They read this node's
// own launchers and accounts, so each node has its own table: it is filled once and only read after. What a connected
// driver offers is in the process's registry (driverRegistry) and never here.
type modelAdapters struct {
	once  sync.Once
	table agentexec.Registry
	agy   *agyModelRuns
}

func (n *Node) modelAdapterTable() *agentexec.Registry {
	n.adapters.once.Do(func() {
		shell, facts := catalogShell{n}, launcherFacts{n}
		for family, source := range map[agentexec.Family]agentexec.ModelCatalog{
			agentexec.FamilyClaude: claudemodels.NewCatalog(shell, facts, claudeModelsHost{n}),
			agentexec.FamilyCodex:  codexmodels.NewCatalog(shell, facts, codexModelsHost{n}),
			agentexec.FamilyTraex:  traex.NewCatalog(shell, facts),
			agentexec.FamilyAgy:    agymodels.NewCatalog(shell, agyModelsHost{launcherFacts: facts}, nativeAgyAccount{n}),
			agentexec.FamilyCursor: cursor.NewCatalog(shell),
			agentexec.FamilyOmp:    omp.NewCatalog(ompModelsHost{launcherFacts: facts}),
		} {
			if err := n.adapters.table.ModelCatalogs.Register(agentexec.AsAdapterKey(family), source); err != nil {
				panic("node model adapters: " + err.Error())
			}
		}
		n.adapters.agy = newAgyModelRuns(n)
		for family, invoker := range map[agentexec.Family]agentexec.ModelInvoker{
			agentexec.FamilyClaude: claudemodels.NewInvoker(claudeRunHost{n}),
			agentexec.FamilyCodex:  codexmodels.NewInvoker(n.codexRunDeps()),
			agentexec.FamilyAgy:    n.adapters.agy,
		} {
			if err := n.adapters.table.ModelInvokers.Register(agentexec.ModelRunKey(family), invoker); err != nil {
				panic("node model adapters: " + err.Error())
			}
		}
	})
	return &n.adapters.table
}

func (n *Node) modelCatalog(agent string) (agentexec.ModelCatalog, bool) {
	return n.modelAdapterTable().ModelCatalogs.Lookup(agentexec.AsAdapterKey(agentexec.Family(agent)))
}

// catalogShell runs a launcher for its model list (agentexec.LauncherShell).
type catalogShell struct{ n *Node }

func (s catalogShell) Launcher(name string) string { return s.n.launcherForScript(name) }

func (s catalogShell) Direct(program string) bool { return canProbeManagedDirectly(program) }

func (s catalogShell) ErrorDetail(parts ...string) string {
	var nonEmpty []string
	for _, p := range parts {
		if text := strings.TrimSpace(p); text != "" {
			nonEmpty = append(nonEmpty, text)
		}
	}
	if len(nonEmpty) == 0 {
		return ""
	}
	return textfmt.LauncherErrorSummary(secretref.MaskFreeText(strings.Join(nonEmpty, "\n")), 200)
}

func (s catalogShell) Command(ctx context.Context, c agentexec.CatalogCommand) (*exec.Cmd, error) {
	var cmd *exec.Cmd
	env := c.Env
	if c.Managed != "" {
		cmd = exec.CommandContext(ctx, s.n.bin, append([]string{"launch", c.Managed}, c.Args...)...)
		env = append(slices.Clone(env), managedModelProbeEnv+"=1")
	} else {
		shell, err := interactiveShell()
		if err != nil {
			return nil, err
		}
		if runtime.GOOS == "windows" {
			cmd = shellCLICommand(ctx, shell, c.Script, c.Args)
		} else {
			cmd = exec.CommandContext(ctx, shell, append([]string{shellFlag(shell), c.Script, "persona"}, c.Args...)...)
		}
	}
	cmd.Dir = c.Dir
	if len(env) > 0 {
		cmd.Env = append(withoutEnv(cmd.Environ(), envNames(env)), env...)
	}
	killGroupOnCancel(cmd)
	return cmd, nil
}

// launcherFacts is what this node knows of a launcher (agentexec.LauncherFacts).
type launcherFacts struct{ n *Node }

func (f launcherFacts) Managed(name string) (proto.ManagedLauncher, bool) {
	return f.n.managed.Launcher(name)
}

func (f launcherFacts) OwnConfig(name string) bool {
	_, managed := f.n.managed.Launcher(name)
	return f.n.home != "" && !managed
}

func (f launcherFacts) PassesModel(ctx context.Context, name string) error {
	_, err := f.n.launcherModelCheck(ctx, name, modelCheckProbe)
	return err
}

func (f launcherFacts) Run(ctx context.Context, name string, fresh bool) (agentexec.LauncherRun, bool) {
	if m, ok := f.n.managed.Launcher(name); ok {
		env := managedEnv(m)
		argv := managedLaunchArgv(m.AgentType(), nil, m.Args, m.CodexProvider, m.Model, env, "")
		return agentexec.LauncherRun{Agent: m.AgentType(), Args: argv[1:], Env: envListToMap(env),
			Shell: envListToMap(withoutEnv(os.Environ(), envClearFor(m)))}, true
	}
	probe := f.n.keptProbe
	if fresh {
		probe = f.n.launcherProbe
	}
	p, err := probe(ctx, name)
	if err != nil {
		return agentexec.LauncherRun{}, false
	}
	run := agentexec.LauncherRun{Agent: p.Agent, Args: p.Args, Env: p.Env, Shell: p.Shell, Unset: p.Unset, EnvUnknown: p.EnvUnknown}
	if p.File != "" && p.Shell == nil && !p.EnvUnknown {
		// The static wrapper probe sees its flags and exports. Read the inherited shell separately.
		shell, err := mprobe.ShellEnvProbe(ctx, runLoginShellOutput)
		if err != nil {
			return agentexec.LauncherRun{}, false
		}
		run.Shell = shell.Shell
	}
	return run, true
}

type claudeModelsHost struct{ n *Node }

func (h claudeModelsHost) StartSettings(ctx context.Context, launcher, ours, cwd string, configDirs ...string) string {
	return h.n.claudeSettings(ctx, launcher, ours, cwd, configDirs...)
}

func (h claudeModelsHost) OwnSettings(ctx context.Context, launcher string) (arg, shown string, known bool) {
	if nativeHerdrCoreHost(h.n.startKind(ctx)) {
		return "", "", false // PowerShell profile functions are not POSIX launcher aliases
	}
	if arg = h.n.launcherOwnSettings(ctx, launcher); arg != "" {
		shown = scriptShown(shellPath(strings.TrimSpace(arg), h.n.home), h.n.home)
	}
	return arg, shown, true
}

func (h claudeModelsHost) SettingsFile(arg, cwd string) ([]byte, error) {
	return launcherSettingsBytes(arg, cwd, h.n.home)
}

func (h claudeModelsHost) UserChoice() (model, effort string) {
	raw, _ := h.n.readClaudeSettings()
	model, _ = raw["model"].(string)
	effort, _ = raw["effortLevel"].(string)
	return model, effort
}

func (h claudeModelsHost) GatewayModels(ctx context.Context, m proto.ManagedLauncher) []proto.AgentModel {
	return h.n.gatewayModels(ctx, m)
}

func (h claudeModelsHost) Home() string { return h.n.home }

// claudeRunHost is what an isolated Claude request needs of this node (claudemodels.RunHost).
type claudeRunHost struct{ n *Node }

func (h claudeRunHost) Launcher(name string) string { return h.n.launcherForScript(name) }

func (h claudeRunHost) LoginShell(ctx context.Context, script string) *exec.Cmd {
	cmd := loginShell(ctx, script)
	killGroupOnCancel(cmd)
	return cmd
}

func (h claudeRunHost) RunSettings(ctx context.Context, launcher, ours, dir, purpose string) (string, error) {
	return h.n.sourceClaudeSettings(ctx, launcher, dir, h.n.claudeSettings(ctx, launcher, ours, dir), "", modelRunSource(purpose))
}

func (h claudeRunHost) Forget(dir string)            { h.n.removeCheckProject(dir) }
func (h claudeRunHost) Summary(output string) string { return checkOutput(output) }
func (h claudeRunHost) Clip(text string) string      { return textfmt.ClipText(redactCheck(text), 400) }

type codexModelsHost struct{ n *Node }

func (h codexModelsHost) AppServer(launcher string) string { return h.n.codexAppServerScript(launcher) }
func (h codexModelsHost) CodexHome() string                { return h.n.codexHome() }
func (h codexModelsHost) UserHome() string                 { return h.n.home }

type ompModelsHost struct{ launcherFacts }

func (h ompModelsHost) TakesModel(ctx context.Context, launcher string) error {
	return h.n.checkOmpStartModel(ctx, launcher, modelCheckProbe)
}

func (h ompModelsHost) UserChoice() (model, effort string) {
	b, err := os.ReadFile(h.n.ompConfigPath())
	if err != nil {
		return "", ""
	}
	values := yamlSimpleParse(string(b))
	model, _ = values["modelRoles.default"].(string)
	effort, _ = values["defaultThinkingLevel"].(string)
	return model, effort
}

type agyModelsHost struct{ launcherFacts }

func (h agyModelsHost) CompanionOnly(ctx context.Context) bool {
	return assistantLauncherPurpose(ctx) || h.n.startKind(ctx) == agyAgent
}

func (h agyModelsHost) DataRoot() string { return h.n.agyDataRoot() }

func (h agyModelsHost) Window(column string) int { return transcriptindex.ParseAgyModelWindow(column) }

func (h agyModelsHost) Record(models []proto.AgentModel, windows map[string]int) bool {
	wider, changed := recordAgyModelWindows(windows), recordAgyModelCatalog(models)
	return wider || changed
}

func (h agyModelsHost) PaneLive() bool { return h.n.hasLiveAgyPane() }

// nativeAgyAccount proves which account `agy` and the local companion use (agymodels.NativeAccount).
type nativeAgyAccount struct{ n *Node }

func (a nativeAgyAccount) LauncherVerified(ctx context.Context, refresh bool) bool {
	rc := launcherRCStamp()
	force := mprobe.DefaultDiscovery.NeedsRefresh(rc, refresh)
	if _, err := a.n.shellLaunchers(ctx, force); err != nil {
		return false
	}
	return a.snapshotVerified(launcherRCStamp())
}

func (nativeAgyAccount) LauncherStamp() string { return launcherRCStamp() }

func (a nativeAgyAccount) LauncherUnchanged(stamp string) bool {
	rc := launcherRCStamp()
	return rc == stamp && a.snapshotVerified(rc)
}

func (a nativeAgyAccount) snapshotVerified(rc string) bool {
	_, managed := a.n.managed.Launcher(agyAgent)
	_, listed := a.n.managed.Catalog(agyAgent)
	if managed || listed {
		return false
	}
	bin, snapshotRC, ready, list, scripts, agyEnvs := mprobe.DefaultDiscovery.AgySnapshot()
	ok := ready && snapshotRC == rc &&
		agy.NativeLauncherSnapshotVerified(list, scripts, agyEnvs)
	onPath, _ := exec.LookPath(agyAgent)
	return ok && agy.NativeLauncherBinaryVerified(bin, onPath) && !agy.ShellRCOverridesAgyAccount(a.n.home)
}

func (a nativeAgyAccount) Companion(root string) (agymodels.Companion, bool) {
	if a.n.runtimes == nil || !filepath.IsAbs(root) {
		return nil, false
	}
	h := a.n.runtimes.launcherRuntime(agyAgent)
	if h == nil || (!a.n.isBuiltinAgyRuntime(h) && !h.localAgyRuntime()) || h.agent() != agyAgent || h.remoteAgent() {
		return nil, false
	}
	h.mu.Lock()
	ok := h.ready && h.peer != nil && h.daemon == "" && !h.hello.Caps.RemoteAgent && h.hello.Caps.Models
	h.mu.Unlock()
	if dir := h.agyDataDir(); !ok || !filepath.IsAbs(dir) || !sameDir(dir, root) {
		return nil, false
	}
	gen, err := a.n.runtimes.checkPeerGen(h, false, 0, false)
	return nativeAgyCompanion{n: a.n, h: h, gen: gen, root: root}, err == nil
}

// nativeAgyCompanion is the verified companion at one generation of its connection and account.
type nativeAgyCompanion struct {
	n    *Node
	h    *runtimeConn
	gen  uint64
	root string
}

func (c nativeAgyCompanion) ID() string { return fmt.Sprintf("%d\x00%d", c.h.serial, c.gen) }

func (c nativeAgyCompanion) Models(ctx context.Context, refresh bool) (proto.LauncherModels, error) {
	ctx, cancel := context.WithTimeout(ctx, runtimeCallTimeout)
	defer cancel()
	var res proto.LauncherModels
	err := c.h.peer.Call(ctx, "launchers.models", map[string]any{"launcher": agyAgent, "refresh": refresh}, &res)
	res.Models = cleanLauncherModels(res.Models)
	return res, err
}

func (c nativeAgyCompanion) Same() bool {
	_, err := c.n.runtimes.checkPeerGen(c.h, false, c.gen, true)
	dir := c.h.agyDataDir()
	return err == nil && (c.n.isBuiltinAgyRuntime(c.h) || c.h.localAgyRuntime()) &&
		filepath.IsAbs(dir) && sameDir(dir, c.root) && sameDir(dir, c.n.agyDataRoot())
}
