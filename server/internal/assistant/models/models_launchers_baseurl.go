package models

import (
	"context"
	"net"
	"net/url"
	"strings"

	"github.com/nwverse/persona/server/internal/proto"
)

// Tiered Base URLs (#36162). A provider's Base URL (or the ANTHROPIC_BASE_URL its env sets) may be a loopback address
// such as http://127.0.0.1:8088: right on the hub's own computer, where the gateway listens, and unreachable from any
// other. Each computer is therefore told the address it can reach, decided here once for everything it gets (the
// catalog, launchers.pull and launchers.managed), so the node writes the same ANTHROPIC_BASE_URL into every settings
// file it makes for the provider:
//
//  1. a computer's own entry in MachineBaseURLs;
//  2. the hub's own computer, through its local entry or a link one on it (and one the device layer does not know): the
//     address as stored, loopback or not;
//  3. any other computer (link, SSH): RemoteBaseURL, else the stored address when it is not loopback;
//  4. else, for such a computer, nothing: the provider is out of its scope (err_scope_loopback), naming the address.

// deliveredBase is the Base URL one computer gets for a provider.
type deliveredBase struct {
	// URL replaces the stored Base URL and any ANTHROPIC_BASE_URL the provider's env sets, when Override.
	URL      string
	Override bool
	// Loopback is the loopback address that is all the provider has for this (remote) computer: it is not given it.
	Loopback string
}

// loopbackBase: base is an http(s) address whose host is this computer's own (localhost, 127.0.0.0/8, ::1).
func loopbackBase(base string) bool {
	u, err := url.Parse(strings.TrimSpace(base))
	if err != nil || u.Host == "" {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// shownBase is base as a message may name it: scheme, host and port, nothing that could carry a credential.
func shownBase(base string) string {
	u, err := url.Parse(strings.TrimSpace(base))
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// machineRemote: machine is a computer other than the hub's own (a link or SSH node), as the device layer lists it.
// One it does not know, or lists without a kind, is not: it keeps the address as stored, as before #36162. Nor is a
// link entry that reaches the hub's own computer (the device layer merged it with the local entry by machine_uid,
// Summary.HubOwn): a gateway on the hub's loopback is right there (#36529).
func (c *Component) machineRemote(machine string) bool {
	devs := c.host.DeviceLayer()
	if devs == nil || machine == "" {
		return false
	}
	d, ok := devs.Summary(machine)
	return ok && !d.HubOwn && d.Kind != "" && d.Kind != "local"
}

// launchBase is base as provider l's agent takes it (proto.ManagedLauncher.LaunchBaseURL).
func launchBase(l StoredLauncher, base string) string {
	m := l.ManagedLauncher
	m.BaseURL = strings.TrimRight(strings.TrimSpace(base), "/")
	return m.LaunchBaseURL()
}

// Environment overrides are applied last on the node. Channel aliases share these
// variables even when each runtime reads a different one.
var channelBaseEnv = []string{"ANTHROPIC_BASE_URL", "OPENAI_BASE_URL", "GOOGLE_GEMINI_BASE_URL"}

func baseEnvNames(channel string) []string {
	if channel == "" {
		return channelBaseEnv[:1] // Standalone launchers tier only ANTHROPIC_BASE_URL.
	}
	return channelBaseEnv
}

// deliveredBaseFor is the Base URL machine gets for provider l (the rules above). The device layer is asked only when
// the provider has something to tier (a remote address, or a loopback one): any other provider goes as stored.
func (c *Component) deliveredBaseFor(l StoredLauncher, machine string) deliveredBase {
	if l.Kind == proto.KindFallback {
		return deliveredBase{}
	}
	for m, base := range l.MachineBaseURLs {
		if base != "" && (m == machine || c.host.SameMachine(m, machine)) {
			return deliveredBase{URL: launchBase(l, base), Override: true}
		}
	}
	if l.RemoteBaseURL != "" {
		if !c.machineRemote(machine) {
			return deliveredBase{}
		}
		return deliveredBase{URL: launchBase(l, l.RemoteBaseURL), Override: true}
	}
	stored := l.LaunchBaseURL()
	effective := stored
	if l.EnvSealed != "" {
		if env, err := c.OpenKey(l.EnvSealed); err == nil {
			for _, name := range baseEnvNames(l.ChannelAlias) {
				base, ok := EnvValue(env, name)
				if !ok {
					continue
				}
				if l.ChannelAlias != "" && strings.TrimSpace(base) == "" {
					// A blank final assignment clears an earlier custom override and restores the stored/generated
					// channel address, matching the node's last-assignment-wins environment merge. Other runtimes
					// share this environment, so their gateway variables can still require a remote fallback.
					if strings.TrimSpace(stored) != "" {
						effective = stored
					}
					continue
				}
				if l.ChannelAlias == "" || loopbackBase(base) {
					effective = base
					break
				}
			}
		}
	}
	if !loopbackBase(effective) || !c.machineRemote(machine) {
		return deliveredBase{}
	}
	if stored != "" && !loopbackBase(stored) {
		// The env's loopback address is the hub's way to the gateway; the stored one is everyone else's.
		return deliveredBase{URL: stored, Override: true}
	}
	return deliveredBase{Loopback: effective}
}

// hubMachine identifies the local sender even if the assistant runs on another computer.
func (c *Component) hubMachine(ctx context.Context) string {
	devs := c.host.DeviceLayer()
	hub := c.host.Settings(ctx).machineID
	var legacy string
	for _, d := range c.host.DeviceList(ctx) {
		if d.Kind == "local" {
			return d.ID
		}
		if devs != nil {
			if info, ok := devs.Summary(d.ID); ok {
				if info.HubOwn || info.Kind == "local" {
					return d.ID
				}
				if d.Kind == "" {
					d.Kind = info.Kind
				}
			}
		}
		// Older inventories omit the kind. Only then use the configured ID as a fallback.
		if d.Kind == "" && hub != "" && (d.ID == hub || c.host.SameMachine(d.ID, hub)) {
			legacy = d.ID
		}
	}
	return legacy
}

// directBase chooses the gateway for a stored API call or probe. Only an explicit
// via sends credentials to a node. HTTP clients never apply the CLI environment.
func (c *Component) directBase(ctx context.Context, l StoredLauncher, via string) (string, error) {
	l.EnvSealed = ""
	machine := strings.TrimSpace(via)
	if machine != "" {
		if reason := c.ScopeReason(l, machine); reason != "" {
			return "", c.scopeRefusal(ctx, c.host.Lang(ctx), reason, l, machine)
		}
	} else if len(l.MachineBaseURLs) != 0 {
		machine = c.hubMachine(ctx)
	}
	if machine != "" {
		if d := c.deliveredBaseFor(l, machine); d.Override {
			return d.URL, nil
		}
	}
	return l.LaunchBaseURL(), nil
}

// withEnvValue is env (one NAME=value a line) with every line that sets name setting value instead.
func withEnvValue(env, name, value string) string {
	lines := strings.Split(env, "\n")
	for i, line := range lines {
		if _, ok := EnvValue(line, name); ok {
			lines[i] = name + "=" + value
		}
	}
	return strings.Join(lines, "\n")
}

// apply puts machine's Base URL (d) into m, the provider as that computer gets it.
func (d deliveredBase) apply(m *proto.ManagedLauncher) {
	if !d.Override {
		return
	}
	m.BaseURL = d.URL
	if m.Env != "" {
		for _, name := range baseEnvNames(m.Channel) {
			m.Env = withEnvValue(m.Env, name, d.URL)
		}
	}
}
