package updateprogram

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/nwverse/persona/server/internal/compat"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/identity"
	"github.com/nwverse/persona/server/internal/pgdocker"
	"github.com/nwverse/persona/server/internal/update"
)

// SetupServiceEnv is the narrow port the hub root setup hands the service installer: the machine values setup
// gathered, the options that shape it, and the command/ask/report seams tests swap. The root keeps its setupEnv;
// only this record crosses the package boundary.
type SetupServiceEnv = setupServiceEnv

type setupServiceEnv struct {
	Home string
	Root string
	GOOS string
	UID  int
	User string
	Lang i18n.Lang

	NoService bool
	Yes       bool

	Run        func(ctx context.Context, env []string, name string, args ...string) ([]byte, error)
	RunTTY     func(ctx context.Context, name string, args ...string) error
	LookPath   func(string) (string, error)
	Ask        func(question string) (yes, asked bool)
	PortFree   func(port int) bool
	Exe        func() (string, error)
	Getenv     func(string) string
	InspectPID func(pid int) (exe string, deleted bool, info os.FileInfo, ok bool)

	// RestartHub says config changed what a running hub reads only at start; RestartWhy names what.
	RestartHub bool
	RestartWhy []string
	// SetHubRestart writes back the root setupEnv.hubRestart callback, so setup_manager can undo a switch.
	SetHubRestart func(func(context.Context) error)

	UserSystemd func(context.Context) bool
	HubJSON     func() string
	HubAnswers  func(context.Context) bool

	Report      func(step string, ok bool, detail, next string)
	ErrText     func(error) string
	Fail        func(step, detail, next string) error
	WriteFailed func(path string, err error) string
	Sep         func() string
}

// SetupServiceConfig is the slice of hub.json setup reads for the service step (the listen addresses and whether
// the built-in manager starts with the hub).
type SetupServiceConfig = setupServiceConfig

type setupServiceConfig struct {
	Listen           string
	TLSListen        string
	AssistantBuiltin bool
}

// CompatibleHubUnits is the systemd unit family setup writes: the current personad names, or the former daemon
// names of an installation still on them.
type CompatibleHubUnits = compatibleHubUnits

type compatibleHubUnits struct {
	service, socket string
	legacy          bool
}

// hubLaunchdLabel is the launchd agent label of the hub (like com.persona.node).
const hubLaunchdLabel = "com.persona.hub"

// CompatDropin is the drop-in hub-systemd.sh adds for a unit that differs from its own text, with the unit's
// ExecStart in it.
const CompatDropin = "90-persona-compat.conf"

// setupService is the service step bound to one environment and the hub.json slice it reads.
type setupService struct {
	setupServiceEnv
	cfg setupServiceConfig
}

func newSetupService(env SetupServiceEnv, cfg SetupServiceConfig) *setupService {
	return &setupService{setupServiceEnv: env, cfg: cfg}
}

// RunSetupService installs and starts the hub's systemd user service or launchd agent (docs/assistant/onboarding.md
// 4.1 step 3).
func RunSetupService(ctx context.Context, env SetupServiceEnv, cfg SetupServiceConfig) error {
	return newSetupService(env, cfg).service(ctx)
}

// SystemdService writes and activates the systemd user units.
func SystemdService(ctx context.Context, env SetupServiceEnv, cfg SetupServiceConfig, bin string) error {
	return newSetupService(env, cfg).systemdService(ctx, bin)
}

// LaunchdService writes and activates the launchd agent.
func LaunchdService(ctx context.Context, env SetupServiceEnv, cfg SetupServiceConfig, bin string) error {
	return newSetupService(env, cfg).launchdService(ctx, bin)
}

// --- the service step --------------------------------------------------------------------------------------------

func (s *setupService) service(ctx context.Context) error {
	if s.NoService {
		s.Report("service", true, i18n.T(s.Lang, "hub-setup.service_skipped"), "")
		return nil
	}
	if err := s.portsFree(ctx); err != nil {
		return err
	}
	bin, err := s.hubBinary()
	if err != nil {
		return s.Fail("service", i18n.T(s.Lang, "hub-setup.binary_copy_failed", i18n.Args{"path": filepath.Join(s.Root, "bin", "personad"), "error": s.ErrText(err)}),
			i18n.T(s.Lang, "hub-setup.check_permissions"))
	}
	switch s.GOOS {
	case "linux":
		return s.systemdService(ctx, bin)
	case "darwin":
		return s.launchdService(ctx, bin)
	}
	return s.Fail("service", i18n.T(s.Lang, "hub-setup.service_unsupported", i18n.Args{"os": s.GOOS}), i18n.T(s.Lang, "hub-setup.service_unsupported_next"))
}

// splitHub is <root>/bin/persona-hub when the hub's systemd unit runs it in personad's place (docs/server/server.md
// "Programs"): it is there, it is <root>/bin/personad's build, and update.SplitEnv is not 0 (splitOff); "" otherwise.
// note says why a persona-hub there was passed over. <root>/bin/personad, not the file it links to: the service names
// this one.
func (s *setupService) splitHub(ctx context.Context) (prog, note string) {
	if s.splitOff() {
		return "", ""
	}
	return update.SplitBeside(ctx, filepath.Join(s.Root, "bin", "personad"), "persona-hub", s.programVersion)
}

// SplitHub runs splitHub with the given environment.
func SplitHub(env SetupServiceEnv, ctx context.Context) (string, string) {
	return newSetupService(env, SetupServiceConfig{}).splitHub(ctx)
}

// splitOff says setup runs with update.SplitEnv 0. The unit it writes then keeps it, so the hub and what it starts
// stay on personad too, until setup runs again without it.
func (s *setupService) splitOff() bool {
	return strings.TrimSpace(s.Getenv(update.SplitEnv)) == "0"
}

// MacStaysNote is what setup on a Mac says when the hub's agent ran personad before (an installed Mac) and a
// persona-hub is beside it: the agent stays on personad. macOS holds a LaunchAgent and what it starts to the agent's
// program for its privacy permissions (Full Disk Access): staying keeps the entry the user allowed; moving would need
// another one added. In l, with the separator that joins it to the line before.
func MacStaysNote(l i18n.Lang) string {
	return i18n.T(l, "hub-setup.sep") + i18n.T(l, "hub-setup.mac_stays")
}

// MacSwitchNote is what setup on a Mac adds when the hub's agent moved to another program (to): what the agent starts
// reads with that program's privacy permissions now.
func MacSwitchNote(l i18n.Lang, to string) string {
	return i18n.T(l, "hub-setup.sep") + i18n.T(l, "hub-setup.mac_switch", i18n.Args{"program": filepath.Base(to)})
}

// programVersion is what the program at path says to `version -v`.
func (s *setupService) programVersion(ctx context.Context, path string) (string, error) {
	out, err := s.Run(ctx, nil, path, "version", "-v")
	return strings.TrimSpace(string(out)), err
}

// ProgramVersion is what the program at path says to `version -v`.
func ProgramVersion(env SetupServiceEnv, ctx context.Context, path string) (string, error) {
	return newSetupService(env, SetupServiceConfig{}).programVersion(ctx, path)
}

// switchNote says the hub's service moved from one program to the other (before and after: what it ran and runs, as
// paths; "" when this run cannot tell); restarted: this run restarted the hub and the report does not say so yet;
// child: the built-in manager restarted with it, as the hub's child. In l, with the separator that joins it on.
func switchNote(l i18n.Lang, before, after string, restarted, child bool) string {
	if before == "" || after == "" || ResolvePath(before) == ResolvePath(after) {
		return ""
	}
	key := "hub-setup.switched"
	switch {
	case restarted && child:
		key = "hub-setup.switched_restarted_child"
	case restarted:
		key = "hub-setup.switched_restarted"
	case child:
		key = "hub-setup.switched_child"
	}
	return i18n.T(l, "hub-setup.sep") + i18n.T(l, key, i18n.Args{"program": filepath.Base(after)})
}

// ownProgram says p is a program setup writes into the hub's service: this root's personad (or its former name) or
// persona-hub. Anything else there (a wrapper an owner's drop-in runs) is not a switch.
func (s *setupService) ownProgram(p string) bool {
	if p == "" {
		return false
	}
	r := ResolvePath(p)
	for _, name := range []string{"personad", compat.DaemonBinary, "persona-hub"} {
		if r == ResolvePath(filepath.Join(s.Root, "bin", name)) {
			return true
		}
	}
	return false
}

// runsPersonad says p is this root's personad (or its former name): what an installed Mac's hub agent runs.
func (s *setupService) runsPersonad(p string) bool {
	if p == "" {
		return false
	}
	r := ResolvePath(p)
	for _, name := range []string{"personad", compat.DaemonBinary} {
		if r == ResolvePath(filepath.Join(s.Root, "bin", name)) {
			return true
		}
	}
	return false
}

// portsFree: the hub's ports are free, or held by this hub (its socket unit, or it answers with this token).
func (s *setupService) portsFree(ctx context.Context) error {
	addrs := []string{s.cfg.Listen}
	if s.cfg.TLSListen != "" {
		addrs = append(addrs, s.cfg.TLSListen)
	}
	var busy []string
	for _, a := range addrs {
		if p, err := strconv.Atoi(portOf(a)); err == nil && !s.PortFree(p) {
			busy = append(busy, portOf(a))
		}
	}
	if len(busy) == 0 || s.HubAnswers(ctx) || s.ownSocketActive(ctx) {
		return nil
	}
	return s.Fail("service", i18n.T(s.Lang, "hub-setup.ports_busy", i18n.Args{"ports": strings.Join(busy, i18n.T(s.Lang, "hub-setup.list_separator")), "count": len(busy)}),
		i18n.T(s.Lang, "hub-setup.ports_busy_next", i18n.Args{"path": s.HubJSON()}))
}

// portOf returns the port part of a host:port address, "" when it is not an address.
func portOf(addr string) string {
	_, port, _ := net.SplitHostPort(addr)
	return port
}

func (s *setupService) ownSocketActive(ctx context.Context) bool {
	if s.GOOS != "linux" {
		return false
	}
	_, err := s.Run(ctx, nil, "systemctl", "--user", "is-active", "--quiet", s.compatibleHubName("personad.socket"))
	return err == nil
}

// hubBinary is <root>/bin/personad, where the units run it from and self-update replaces it; copied from this
// executable when it is not there yet (personad run from somewhere else), with personad next to it.
func (s *setupService) hubBinary() (string, error) {
	return s.compatibleHubBinary()
}

// HubBinary installs and returns <root>/bin/personad for the environment's root.
func HubBinary(env SetupServiceEnv) (string, error) {
	return newSetupService(env, SetupServiceConfig{}).hubBinary()
}

// binaryStamp is where setup notes which <root>/bin/personad the service was last (re)started with.
func binaryStamp(bin string) string {
	return filepath.Join(filepath.Dir(bin), ".personad.setup-sha256")
}

// binaryStampFor is the stamp file for path: binaryStamp for personad (or its former name),
// or .<basename>.setup-sha256 for a split program such as persona-hub.
func binaryStampFor(path string) string {
	base := filepath.Base(path)
	if base == "" || base == "." || base == "personad" || base == compat.DaemonBinary {
		return binaryStamp(path)
	}
	return filepath.Join(filepath.Dir(path), "."+base+".setup-sha256")
}

// BinaryChanged says whether bin differs from the one the service last started with (install.sh replaced it, an
// upgrade): the running hub is then still the old one and has to be restarted. Without a note it cannot tell, so it
// says changed: one restart, which socket activation makes unnoticeable. sum goes to NoteBinary once restarted.
func BinaryChanged(bin string) (sum string, changed bool) {
	f, err := os.Open(bin)
	if err != nil {
		return "", true
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", true
	}
	sum = hex.EncodeToString(h.Sum(nil))
	old, err := os.ReadFile(binaryStamp(bin))
	return sum, err != nil || strings.TrimSpace(string(old)) != sum
}

// NoteBinary records the hash setup last started the service with.
func NoteBinary(bin, sum string) {
	if sum != "" {
		_ = os.WriteFile(binaryStamp(bin), []byte(sum+"\n"), 0o644)
	}
}

// CopyFile copies from to atomically (a temporary file renamed over to), with mode.
func CopyFile(from, to string, mode os.FileMode) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := to + ".setup-tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, to)
}

// --- systemd ------------------------------------------------------------------------------------------------------

func systemdQuoteValue(v string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`).Replace(v) + `"`
}

// hubExecStart is the hub's ExecStart, as hub-systemd.sh writes it: `<root>/bin/personad hub`, or with split
// `<root>/bin/persona-hub run`.
func hubExecStart(root string, split bool) string {
	if split {
		return "ExecStart=" + strings.ReplaceAll(systemdQuoteValue(root+"/bin/persona-hub"), "$", "$$") + " run"
	}
	return "ExecStart=" + strings.ReplaceAll(systemdQuoteValue(root+"/bin/personad"), "$", "$$") + " hub"
}

// HubServiceUnit is personad.service, as hub-systemd.sh writes it; split: it runs persona-hub; splitOff: it keeps
// update.SplitEnv 0 (hub-systemd.sh keeps it, as it keeps a unit's own lines).
func HubServiceUnit(root string, split, socket, splitOff bool) string {
	description := "Description=Persona hub (personad)"
	if split {
		description = "Description=Persona hub (persona-hub)"
	}
	lines := []string{"[Unit]", description, "After=network-online.target"}
	if socket {
		lines = append(lines, "Wants=personad.socket", "After=personad.socket")
	}
	lines = append(lines, "", "[Service]",
		hubExecStart(root, split),
		"Restart=always", "RestartSec=3", "TimeoutStopSec=20",
		"Environment="+systemdQuoteValue("PERSONA_HOME="+root),
		"Environment=PATH=%h/.local/bin:%h/bin:/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin")
	if splitOff {
		lines = append(lines, "Environment="+update.SplitEnv+"=0")
	}
	lines = append(lines, "", "[Install]", "WantedBy=default.target", "")
	return strings.Join(lines, "\n")
}

// HubSocketUnit is personad.socket, as hub-systemd.sh writes it: the plaintext and TLS addresses. FreeBind lets an
// address-bound listener (a new install's "<LAN address>:18662") come up while that address is not there yet or any
// more (DHCP), instead of failing the socket and with it the plaintext port.
func HubSocketUnit(listens []string) string {
	lines := []string{"[Unit]", "Description=Persona hub's listening sockets (docs/operations/hub-restart.md)", "", "[Socket]"}
	bound := false
	for _, a := range listens {
		if strings.HasPrefix(a, ":") {
			a = a[1:]
		} else {
			bound = true
		}
		lines = append(lines, "ListenStream="+a)
	}
	lines = append(lines, "Backlog=4096", "NoDelay=true")
	if bound {
		lines = append(lines, "FreeBind=true")
	}
	lines = append(lines, "Service=personad.service", "", "[Install]", "WantedBy=sockets.target", "")
	return strings.Join(lines, "\n")
}

func (s *setupService) unitDir() string {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		base = filepath.Join(s.Home, ".config")
	}
	return filepath.Join(base, "systemd", "user")
}

// UnitDir is the user systemd unit directory setup writes to.
func UnitDir(env SetupServiceEnv) string {
	return newSetupService(env, SetupServiceConfig{}).unitDir()
}

// unitProgram is the program the user's systemd starts for the unit name ("personad.service"): the unit and its
// drop-ins read as systemd reads them (UnitPrograms, over the user scope systemServices looks at); "" for none.
func (s *setupService) unitProgram(name string) string {
	data := os.Getenv("XDG_DATA_HOME")
	if data == "" {
		data = filepath.Join(s.Home, ".local", "share")
	}
	scope := NewUnitScope(true, s.unitDir(), "/etc/systemd/user", filepath.Join(data, "systemd", "user"), "/usr/lib/systemd/user")
	u, ok := scope.Units()[name]
	if !ok {
		return ""
	}
	programs := UnitPrograms(u.Path(), u.Dropins(), s.Home)
	if len(programs) == 0 {
		return ""
	}
	return programs[len(programs)-1]
}

// UnitProgram is the program the user's systemd starts for the unit name.
func UnitProgram(env SetupServiceEnv, name string) string {
	return newSetupService(env, SetupServiceConfig{}).unitProgram(name)
}

// runningProgramInfo inspects the hub service's main process executable on Linux via MainPID and /proc/<pid>/exe.
func (s *setupService) runningProgramInfo(ctx context.Context) (exe string, deleted bool, info os.FileInfo, ok bool) {
	out, err := s.Run(ctx, nil, "systemctl", "--user", "show", "-p", "MainPID", "--value", s.compatibleHubName("personad"))
	pid, perr := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || perr != nil || pid <= 0 {
		return "", false, nil, false
	}
	inspect := s.InspectPID
	if inspect == nil {
		inspect = update.InspectLinuxProcessExe
	}
	return inspect(pid)
}

// runningProgram is the program the hub's service runs now, its main process's; "" when it does not run or this
// cannot tell.
func (s *setupService) runningProgram(ctx context.Context) string {
	exe, _, _, _ := s.runningProgramInfo(ctx)
	return exe
}

// RunningProgram is the program the hub's service runs now.
func RunningProgram(env SetupServiceEnv, ctx context.Context) string {
	return newSetupService(env, SetupServiceConfig{}).runningProgram(ctx)
}

// syncDropin points the ExecStart lines in [Service] of the drop-in file (CompatDropin) at execStart, keeping an
// empty `ExecStart=` and every other line; changed says it wrote. Without the file there is nothing to do.
func syncDropin(file, execStart string) (changed bool, err error) {
	b, err := os.ReadFile(file)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	lines := strings.Split(string(b), "\n")
	section := ""
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") {
			section = trimmed
			continue
		}
		key, value, ok := strings.Cut(trimmed, "=")
		if ok && section == "[Service]" && strings.TrimSpace(key) == "ExecStart" && strings.TrimSpace(value) != "" {
			lines[i] = execStart
		}
	}
	text := strings.Join(lines, "\n")
	if text == string(b) {
		return false, nil
	}
	return true, os.WriteFile(file, []byte(text), 0o644)
}

func (s *setupService) systemctl(ctx context.Context, args ...string) error {
	for i, name := range args {
		args[i] = s.compatibleHubName(name)
	}
	out, err := s.Run(ctx, nil, "systemctl", append([]string{"--user"}, args...)...)
	if err != nil {
		if line := pgdocker.FirstLine(string(out)); line != "" {
			return errors.New(line)
		}
	}
	return err
}

// Systemctl runs a systemctl --user command with the unit names rewritten for a legacy installation.
func Systemctl(env SetupServiceEnv, ctx context.Context, args ...string) error {
	return newSetupService(env, SetupServiceConfig{}).systemctl(ctx, args...)
}

func (s *setupService) systemdService(ctx context.Context, bin string) error {
	units, unitErr := s.compatibleHubUnits()
	if unitErr != nil {
		return errors.New(s.ErrText(unitErr)) // printed as it is (personad's log.Fatal): in s.Lang
	}
	if !s.UserSystemd(ctx) {
		return s.Fail("service", i18n.T(s.Lang, "hub-setup.no_systemd"), i18n.T(s.Lang, "hub-setup.no_systemd_next", i18n.Args{"bin": bin}))
	}
	dir := s.unitDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return s.Fail("service", i18n.T(s.Lang, "hub-setup.mkdir_failed", i18n.Args{"path": dir, "error": err.Error()}), i18n.T(s.Lang, "hub-setup.check_permissions"))
	}
	socketChoice, explicitSocket := identity.LookupEnv("PERSONA_HUB_SOCKET")
	useSocket := socketChoice != "0"
	if units.legacy && !explicitSocket {
		_, err := os.Stat(filepath.Join(dir, units.socket))
		useSocket = err == nil
	}
	listens := []string{s.cfg.Listen}
	if s.cfg.TLSListen != "" {
		listens = append(listens, s.cfg.TLSListen)
	}
	servicePath, socketPath := filepath.Join(dir, units.service+".service"), filepath.Join(dir, units.socket)
	serviceBefore, _ := os.ReadFile(servicePath)
	socketBefore, _ := os.ReadFile(socketPath)
	// A unit under the former name keeps its text, and so the program it runs.
	split, splitNote := "", ""
	if !units.legacy {
		split, splitNote = s.splitHub(ctx)
	}
	wantProgram := filepath.Join(s.Root, "bin", "personad")
	if split != "" {
		wantProgram = split
	}
	programBefore := s.unitProgram(units.service + ".service")
	running, runningDeleted, runningInfo, runningOK := s.runningProgramInfo(ctx)
	if running != "" {
		programBefore = running
	}
	service := CompatibleUnitText(HubServiceUnit(s.Root, split != "", useSocket, s.splitOff()), units)
	if units.legacy && len(serviceBefore) > 0 {
		service = string(serviceBefore)
	}
	socket := ""
	if useSocket {
		socket = CompatibleUnitText(HubSocketUnit(listens), units)
		if units.legacy && SameSocketAddresses(string(socketBefore), listens) {
			socket = string(socketBefore)
		}
	}
	if err := os.WriteFile(servicePath, []byte(service), 0o644); err != nil {
		return s.Fail("service", s.WriteFailed(servicePath, err), i18n.T(s.Lang, "hub-setup.check_permissions"))
	}
	if useSocket {
		if err := os.WriteFile(socketPath, []byte(socket), 0o644); err != nil {
			return s.Fail("service", s.WriteFailed(socketPath, err), i18n.T(s.Lang, "hub-setup.check_permissions"))
		}
	} else {
		_ = os.Remove(socketPath)
	}
	changed := string(serviceBefore) != service
	if !units.legacy {
		dropin := filepath.Join(servicePath+".d", CompatDropin)
		dropinChanged, err := syncDropin(dropin, hubExecStart(s.Root, split != ""))
		if err != nil {
			return s.Fail("service", s.WriteFailed(dropin, err), i18n.T(s.Lang, "hub-setup.check_permissions"))
		}
		changed = changed || dropinChanged
	}
	sum, binChanged := BinaryChanged(bin)
	socketChanged := string(socketBefore) != socket
	programAfter := s.unitProgram(units.service + ".service")
	targetBin := bin
	if s.ownProgram(programAfter) {
		targetBin = programAfter
	}
	targetSum, targetChanged := "", false
	if ResolvePath(targetBin) != ResolvePath(bin) {
		var ok bool
		targetSum, targetChanged, ok = update.BinaryStampChanged(binaryStampFor(targetBin), targetBin)
		if !ok {
			targetChanged = false
		}
	}
	// The owner changed the program in a drop-in of their own since the service started.
	runsOther := running != "" && s.ownProgram(programAfter) && ResolvePath(running) != ResolvePath(programAfter)
	steps := [][]string{{"daemon-reload"}, {"enable", "personad"}}
	serviceActive := s.systemctl(ctx, "is-active", "--quiet", "personad") == nil
	socketActive := s.systemctl(ctx, "is-active", "--quiet", s.compatibleHubName("personad.socket")) == nil
	if serviceActive && s.ownProgram(programAfter) && runningOK {
		liveStale, liveCurrent := update.LinuxExecutableState(running, runningDeleted, runningInfo, targetBin, true)
		switch {
		case liveStale:
			binChanged = true
		case liveCurrent:
			binChanged = false
		default:
			binChanged = binChanged || targetChanged
		}
	} else {
		binChanged = binChanged || targetChanged
	}
	what := i18n.T(s.Lang, "hub-setup.systemd_installed_socket")
	if !useSocket {
		what = i18n.T(s.Lang, "hub-setup.systemd_installed")
	}
	restartSaid := false
	switch {
	case useSocket && (!socketActive || socketChanged):
		// First time, or other addresses: a running hub holds the port itself; one stop to hand it to the socket.
		// Both in one stop: the service stopped alone while the socket listens is started again by the next
		// connection, and the socket then cannot start while it runs (hub-systemd.sh, the same steps).
		steps = append(steps, []string{"stop", "personad.socket", "personad"}, []string{"enable", "personad.socket"},
			[]string{"start", "personad.socket"}, []string{"start", "personad"})
	case !useSocket && (socketActive || len(socketBefore) > 0):
		steps = append(steps, []string{"stop", "personad"}, []string{"disable", "--now", "personad.socket"}, []string{"start", "personad"})
	case changed || !serviceActive:
		steps = append(steps, []string{"restart", "personad"})
	case s.RestartHub:
		steps = append(steps, []string{"restart", "personad"})
		what = i18n.T(s.Lang, "hub-setup.service_restarted_hub", i18n.Args{"why": s.restartReason(binChanged)})
		restartSaid = true
	case binChanged:
		// The units are as they were, but the binary is new (an upgrade): the hub running is the old one. The port
		// stays with personad.socket, so the restart is not noticed (docs/operations/hub-restart.md).
		steps = append(steps, []string{"restart", "personad"})
		what = i18n.T(s.Lang, "hub-setup.service_updated")
		restartSaid = true
	case runsOther:
		steps = append(steps, []string{"restart", "personad"})
		what = i18n.T(s.Lang, "hub-setup.service_ready")
	default:
		what = i18n.T(s.Lang, "hub-setup.service_unchanged")
	}
	for _, step := range steps {
		if err := s.systemctl(ctx, step...); err != nil {
			return s.Fail("service", i18n.T(s.Lang, "hub-setup.systemctl_failed", i18n.Args{"args": strings.Join(step, " "), "error": err.Error()}),
				i18n.T(s.Lang, "hub-setup.journal_next"))
		}
	}
	NoteBinary(bin, sum)
	if targetSum != "" {
		update.WriteBinaryStamp(binaryStampFor(targetBin), targetSum)
	}
	s.SetHubRestart(func(ctx context.Context) error { return s.systemctl(ctx, "restart", "personad") })
	if s.ownProgram(programAfter) {
		what += switchNote(s.Lang, programBefore, programAfter, serviceActive && !restartSaid, serviceActive && s.cfg.AssistantBuiltin)
	}
	if splitNote != "" {
		what += s.Sep() + i18n.T(s.Lang, "hub-setup.split_skipped", i18n.Args{"why": splitNote})
	}
	detail, next := what, s.linger(ctx)
	if next != "" {
		detail += s.Sep() + i18n.T(s.Lang, "hub-setup.no_linger")
	}
	if !units.legacy && programAfter != "" && ResolvePath(programAfter) != ResolvePath(wantProgram) {
		// Another drop-in (the owner's) sets ExecStart: the service runs what it says, which setup leaves alone.
		detail += s.Sep() + i18n.T(s.Lang, "hub-setup.dropin_program", i18n.Args{"program": programAfter})
		fix := i18n.T(s.Lang, "hub-setup.dropin_fix", i18n.Args{"program": wantProgram})
		if next == "" {
			next = fix
		} else {
			next += s.Sep() + fix
		}
	}
	s.Report("service", true, detail, next)
	return nil
}

// linger keeps the user's services running after they log out (and starts them at boot): systemd user services stop
// with the last session otherwise. It may take sudo; that is asked once, saying why. Returns what is left to do.
func (s *setupService) linger(ctx context.Context) string {
	manual := i18n.T(s.Lang, "hub-setup.linger_manual", i18n.Args{"user": s.User})
	if _, err := s.LookPath("loginctl"); err != nil || s.User == "" {
		return ""
	}
	if out, err := s.Run(ctx, nil, "loginctl", "show-user", s.User, "--property=Linger", "--value"); err == nil && strings.TrimSpace(string(out)) == "yes" {
		return ""
	}
	if _, err := s.Run(ctx, nil, "loginctl", "enable-linger", s.User); err == nil {
		return ""
	}
	yes := s.Yes
	if !yes {
		var asked bool
		yes, asked = s.Ask(i18n.T(s.Lang, "hub-setup.linger_ask"))
		if !asked {
			return manual
		}
	}
	if !yes {
		return manual
	}
	if err := s.RunTTY(ctx, "sudo", "loginctl", "enable-linger", s.User); err != nil {
		return manual
	}
	return ""
}

// --- launchd ------------------------------------------------------------------------------------------------------

func (s *setupService) plistPath() string {
	return filepath.Join(s.Home, "Library", "LaunchAgents", hubLaunchdLabel+".plist")
}

// PlistPath is the path of the hub's own launchd agent plist.
func PlistPath(env SetupServiceEnv) string {
	return newSetupService(env, SetupServiceConfig{}).plistPath()
}

// HubPlist is the hub's launchd agent: it runs `<split> run` (persona-hub, splitHub) when split is set, else
// `<bin> hub` (<root>/bin/personad), which self-update finds either way; splitOff keeps update.SplitEnv 0 in its
// environment, as the Linux unit does.
func HubPlist(home, root, bin, split string, splitOff bool) string {
	x := html.EscapeString
	program, arg := bin, "hub"
	if split != "" {
		program, arg = split, "run"
	}
	keep := ""
	if splitOff {
		keep = "    <key>" + update.SplitEnv + "</key><string>0</string>\n"
	}
	log := filepath.Join(root, "hub.log")
	path := strings.Join([]string{filepath.Join(home, ".local", "bin"), filepath.Join(home, "bin"), filepath.Join(home, ".orbstack", "bin"),
		"/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin"}, ":")
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>Label</key><string>` + hubLaunchdLabel + `</string>
  <key>ProgramArguments</key><array><string>` + x(program) + `</string><string>` + arg + `</string></array>
  <key>EnvironmentVariables</key><dict>
    <key>PERSONA_HOME</key><string>` + x(root) + `</string>
    <key>PATH</key><string>` + x(path) + `</string>
` + keep + `  </dict>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>ThrottleInterval</key><integer>3</integer>
  <key>StandardOutPath</key><string>` + x(log) + `</string>
  <key>StandardErrorPath</key><string>` + x(log) + `</string>
</dict></plist>
`
}

// otherHubAgent is the label of a launchd agent someone set up before that already runs this hub ("" when none):
// left as it is, like hub-systemd.sh does. Matched the way that script matches: the job runs "<personad> hub", or
// this root's persona-hub with no arguments, "run" or "hub" (launchdJob), the binary resolved through symlinks and ~,
// so an agent naming ~/.persona/bin/personad is found when ~/.persona and ~/.persona are the same directory.
func (s *setupService) otherHubAgent(bin string) string {
	personad, split := ResolvePath(bin), ResolvePath(filepath.Join(s.Root, "bin", "persona-hub"))
	files, _ := filepath.Glob(filepath.Join(s.Home, "Library", "LaunchAgents", "*.plist"))
	sort.Strings(files)
	for _, f := range files {
		if filepath.Base(f) == hubLaunchdLabel+".plist" {
			continue
		}
		job, ok := ReadLaunchdJob(f)
		if !ok || len(job.Args()) == 0 {
			continue
		}
		label, prog := job.Label(), HomePath(job.Args()[0], s.Home)
		prog = ResolvePath(prog)
		switch {
		case prog == personad && len(job.Args()) >= 2 && job.Args()[1] == "hub":
		case prog == split && (len(job.Args()) == 1 || job.Args()[1] == "run" || job.Args()[1] == "hub"):
		default:
			continue
		}
		if label == "" {
			label = strings.TrimSuffix(filepath.Base(f), ".plist")
		}
		return label
	}
	return ""
}

// OtherHubAgent returns the label of a pre-existing agent running this hub, if any.
func OtherHubAgent(env SetupServiceEnv, bin string) string {
	return newSetupService(env, SetupServiceConfig{}).otherHubAgent(bin)
}

func (s *setupService) agentPlist(label string) string {
	return filepath.Join(s.Home, "Library", "LaunchAgents", label+".plist")
}

// restartReason says why setup restarts a running hub: a new binary, what config changed, or both.
func (s *setupService) restartReason(binChanged bool) string {
	why := s.RestartWhy
	if binChanged {
		why = append([]string{i18n.T(s.Lang, "hub-setup.restart_why_binary")}, why...)
	}
	return strings.Join(why, i18n.T(s.Lang, "hub-setup.list_separator"))
}

// relaunch is a launchd agent's restart, for undoing a switch to the built-in manager's own service.
func (s *setupService) relaunch(target string) func(context.Context) error {
	return func(ctx context.Context) error {
		if out, err := s.Run(ctx, nil, "launchctl", "kickstart", "-k", target); err != nil {
			return fmt.Errorf("%v: %s", err, pgdocker.FirstLine(string(out)))
		}
		return nil
	}
}

// kickstart restarts a loaded launchd agent (hub-systemd.sh's way on a Mac).
func (s *setupService) kickstart(ctx context.Context, target string) error {
	if out, err := s.Run(ctx, nil, "launchctl", "kickstart", "-k", target); err != nil {
		return s.Fail("service", i18n.T(s.Lang, "hub-setup.launchd_restart_failed", i18n.Args{"target": target, "error": pgdocker.FirstLine(string(out))}),
			i18n.T(s.Lang, "hub-setup.launchctl_print_next", i18n.Args{"target": target}))
	}
	return nil
}

// Kickstart restarts a loaded launchd agent.
func Kickstart(env SetupServiceEnv, ctx context.Context, target string) error {
	return newSetupService(env, SetupServiceConfig{}).kickstart(ctx, target)
}

func (s *setupService) launchdBinaryChanged(ctx context.Context, printOut, bin, targetBin string) (sum, targetSum string, changed bool) {
	sum, changed = BinaryChanged(bin)
	targetChanged := false
	if targetBin != "" && ResolvePath(targetBin) != ResolvePath(bin) {
		var ok bool
		targetSum, targetChanged, ok = update.BinaryStampChanged(binaryStampFor(targetBin), targetBin)
		if !ok {
			targetChanged = false
		}
	}
	checkTarget := targetBin
	if checkTarget == "" {
		checkTarget = bin
	}
	if pid, prog := update.ParseLaunchdRunningPID(printOut); pid > 0 {
		if lsofOut, err := s.Run(ctx, nil, "/usr/sbin/lsof", "-a", "-p", strconv.Itoa(pid), "-d", "txt", "-F0fiDn"); err == nil {
			liveStale, liveCurrent := update.LaunchdExecutableState(string(lsofOut), checkTarget, prog)
			switch {
			case liveStale:
				return sum, targetSum, true
			case liveCurrent:
				return sum, targetSum, false
			}
		}
	}
	return sum, targetSum, changed || targetChanged
}

func (s *setupService) launchdService(ctx context.Context, bin string) error {
	domain := "gui/" + strconv.Itoa(s.UID)
	if label := s.otherHubAgent(bin); label != "" {
		targetBin := bin
		if job, ok := ReadLaunchdJob(s.agentPlist(label)); ok && len(job.Args()) > 0 {
			targetBin = HomePath(job.Args()[0], s.Home)
		}
		detail := i18n.T(s.Lang, "hub-setup.launchd_existing", i18n.Args{"label": label})
		printOut, loadedErr := s.Run(ctx, nil, "launchctl", "print", domain+"/"+label)
		sum, targetSum, binChanged := s.launchdBinaryChanged(ctx, string(printOut), bin, targetBin)
		if loadedErr != nil {
			if out, err := s.Run(ctx, nil, "launchctl", "bootstrap", domain, s.agentPlist(label)); err != nil {
				return s.Fail("service", i18n.T(s.Lang, "hub-setup.launchd_start_failed", i18n.Args{"label": label, "error": pgdocker.FirstLine(string(out))}),
					i18n.T(s.Lang, "hub-setup.launchctl_print_next", i18n.Args{"target": domain + "/" + label}))
			}
		} else if binChanged || s.RestartHub {
			if err := s.kickstart(ctx, domain+"/"+label); err != nil {
				return err
			}
			detail += s.Sep() + i18n.T(s.Lang, "hub-setup.restarted_it", i18n.Args{"why": s.restartReason(binChanged)})
		}
		s.SetHubRestart(s.relaunch(domain + "/" + label))
		NoteBinary(bin, sum)
		if targetSum != "" {
			update.WriteBinaryStamp(binaryStampFor(targetBin), targetSum)
		}
		s.Report("service", true, detail, "")
		return nil
	}
	file := s.plistPath()
	before, beforeErr := os.ReadFile(file)
	programBefore := ""
	if job, ok := ReadLaunchdJob(file); ok && len(job.Args()) > 0 {
		programBefore = HomePath(job.Args()[0], s.Home)
	}
	// The program, as on Linux (splitHub), but for an agent that ran personad before (an installed Mac): it stays on
	// personad (MacStaysNote). One that runs it for the opt-out keeps the variable, and so is not that.
	split, splitNote, macNote := "", "", ""
	switch {
	case s.splitOff():
	case beforeErr == nil && s.runsPersonad(programBefore) && !strings.Contains(string(before), "<key>"+update.SplitEnv+"</key>"):
		if fi, err := os.Stat(filepath.Join(s.Root, "bin", "persona-hub")); err == nil && !fi.IsDir() {
			macNote = MacStaysNote(s.Lang)
		}
	default:
		split, splitNote = s.splitHub(ctx)
	}
	if splitNote != "" {
		macNote = s.Sep() + i18n.T(s.Lang, "hub-setup.split_skipped", i18n.Args{"why": splitNote})
	}
	programAfter := bin
	if split != "" {
		programAfter = split
	}
	want := HubPlist(s.Home, s.Root, bin, split, s.splitOff())
	printOut, loadedErr := s.Run(ctx, nil, "launchctl", "print", domain+"/"+hubLaunchdLabel)
	sum, targetSum, binChanged := s.launchdBinaryChanged(ctx, string(printOut), bin, programAfter)
	s.SetHubRestart(s.relaunch(domain + "/" + hubLaunchdLabel))
	if string(before) == want && loadedErr == nil {
		detail := i18n.T(s.Lang, "hub-setup.launchd_unchanged", i18n.Args{"label": hubLaunchdLabel})
		if binChanged || s.RestartHub {
			if err := s.kickstart(ctx, domain+"/"+hubLaunchdLabel); err != nil {
				return err
			}
			detail = i18n.T(s.Lang, "hub-setup.launchd_restarted", i18n.Args{"why": s.restartReason(binChanged), "label": hubLaunchdLabel})
		}
		NoteBinary(bin, sum)
		if targetSum != "" {
			update.WriteBinaryStamp(binaryStampFor(programAfter), targetSum)
		}
		s.Report("service", true, detail+macNote, "")
		return nil
	}
	if os.IsNotExist(beforeErr) && s.HubAnswers(ctx) {
		// A hub with this token runs already, started some other way (a terminal, an agent setup cannot tell runs
		// it): a second agent could not get the port and would restart forever. Leave it to the user.
		s.SetHubRestart(nil) // not restarted here: it runs with the hub.json it read when it started
		s.Report("service", true, i18n.T(s.Lang, "hub-setup.launchd_other_hub"), i18n.T(s.Lang, "hub-setup.launchd_other_hub_next"))
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return s.Fail("service", i18n.T(s.Lang, "hub-setup.mkdir_failed", i18n.Args{"path": filepath.Dir(file), "error": err.Error()}), i18n.T(s.Lang, "hub-setup.check_permissions"))
	}
	if err := os.WriteFile(file, []byte(want), 0o644); err != nil {
		return s.Fail("service", s.WriteFailed(file, err), i18n.T(s.Lang, "hub-setup.check_permissions"))
	}
	_, _ = s.Run(ctx, nil, "launchctl", "bootout", domain+"/"+hubLaunchdLabel)
	if out, err := s.Run(ctx, nil, "launchctl", "bootstrap", domain, file); err != nil {
		return s.Fail("service", i18n.T(s.Lang, "hub-setup.launchd_bootstrap_failed", i18n.Args{"error": pgdocker.FirstLine(string(out))}),
			i18n.T(s.Lang, "hub-setup.launchctl_print_next", i18n.Args{"target": domain + "/" + hubLaunchdLabel}))
	}
	NoteBinary(bin, sum)
	if targetSum != "" {
		update.WriteBinaryStamp(binaryStampFor(programAfter), targetSum)
	}
	detail := i18n.T(s.Lang, "hub-setup.launchd_installed", i18n.Args{"label": hubLaunchdLabel, "path": filepath.Join(s.Root, "hub.log")})
	if beforeErr == nil {
		if moved := switchNote(s.Lang, programBefore, programAfter, loadedErr == nil, loadedErr == nil && s.cfg.AssistantBuiltin); moved != "" {
			detail += moved + MacSwitchNote(s.Lang, programAfter)
		}
	}
	s.Report("service", true, detail+macNote, "")
	return nil
}

// --- legacy unit and binary names ---------------------------------------------------------------------------------

func (s *setupService) compatibleHubBinary() (string, error) {
	current := filepath.Join(s.Root, "bin", "personad")
	old := filepath.Join(s.Root, "bin", compat.DaemonBinary)
	a, ae := os.Stat(current)
	b, be := os.Stat(old)
	if ae != nil && !os.IsNotExist(ae) {
		return "", ae
	}
	if be != nil && !os.IsNotExist(be) {
		return "", be
	}
	if ae == nil && a.IsDir() || be == nil && b.IsDir() || ae == nil && be == nil && !os.SameFile(a, b) {
		return "", i18n.Err("hub-compatibility.service_conflict")
	}
	primary, alias := current, old
	if be == nil {
		primary, alias = old, current
	}
	if ae != nil && be != nil {
		exe, err := s.Exe()
		if err != nil {
			return "", err
		}
		if err := os.MkdirAll(filepath.Dir(primary), 0o755); err != nil {
			return "", err
		}
		if err := CopyFile(exe, primary, 0o755); err != nil {
			return "", err
		}
	}
	if _, err := os.Lstat(alias); os.IsNotExist(err) {
		// The former name is made only for an installation whose units still run it (#1445); one on personad's own
		// units gets none. A binary kept under the former name still gets personad beside it.
		if alias == old {
			if units, err := s.compatibleHubUnits(); err != nil || !units.legacy {
				return filepath.EvalSymlinks(primary)
			}
		}
		if err := os.Symlink(filepath.Base(primary), alias); err != nil && !os.IsExist(err) {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	a, ae = os.Stat(primary)
	b, be = os.Stat(alias)
	if ae != nil || be != nil || !os.SameFile(a, b) {
		return "", i18n.Err("hub-compatibility.service_conflict")
	}
	// Update the real file, not a symlink: an atomic swap must retain both names.
	return filepath.EvalSymlinks(primary)
}

func (s *setupService) compatibleHubUnits() (compatibleHubUnits, error) {
	current := compatibleHubUnits{"personad", "personad.socket", false}
	old := compatibleHubUnits{compat.HubService, compat.HubSocket, true}
	hasCurrent, hasOld := false, false
	for _, kind := range []string{"service", "socket"} {
		a, aerr := os.Stat(filepath.Join(s.unitDir(), current.service+"."+kind))
		b, berr := os.Stat(filepath.Join(s.unitDir(), old.service+"."+kind))
		hasCurrent = hasCurrent || aerr == nil
		hasOld = hasOld || berr == nil
		if aerr == nil && berr == nil && !os.SameFile(a, b) {
			return current, i18n.Err("hub-compatibility.service_conflict")
		}
	}
	if hasOld && hasCurrent {
		// A complete pair of exact file aliases is one installation, not two.
		for _, kind := range []string{"service", "socket"} {
			a, ae := os.Stat(filepath.Join(s.unitDir(), current.service+"."+kind))
			b, be := os.Stat(filepath.Join(s.unitDir(), old.service+"."+kind))
			if (ae == nil) != (be == nil) || ae == nil && !os.SameFile(a, b) {
				return current, i18n.Err("hub-compatibility.service_conflict")
			}
		}
	}
	if hasOld && !hasCurrent {
		return old, nil
	}
	return current, nil
}

// DetectCompatibleHubUnits detects the systemd unit family this installation uses.
func DetectCompatibleHubUnits(env SetupServiceEnv) (CompatibleHubUnits, error) {
	return newSetupService(env, SetupServiceConfig{}).compatibleHubUnits()
}

func (s *setupService) compatibleHubName(name string) string {
	units, err := s.compatibleHubUnits()
	if err != nil || !units.legacy {
		return name
	}
	switch name {
	case "personad":
		return units.service
	case "personad.socket":
		return units.socket
	}
	return name
}

// CompatibleUnitText rewrites personad unit/socket names in text to the legacy family's names.
func CompatibleUnitText(text string, units compatibleHubUnits) string {
	if !units.legacy {
		return text
	}
	return strings.NewReplacer("personad.service", units.service+".service", "personad.socket", units.socket).Replace(text)
}

// SameSocketAddresses reports whether a socket unit already listens on exactly want (addresses with a leading ":"
// are compared without it).
func SameSocketAddresses(text string, want []string) bool {
	var have []string
	for _, line := range strings.Split(text, "\n") {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), "ListenStream="); ok {
			have = append(have, value)
		}
	}
	if len(have) != len(want) {
		return false
	}
	for i, value := range want {
		if strings.HasPrefix(value, ":") {
			value = value[1:]
		}
		if value != have[i] {
			return false
		}
	}
	return true
}
