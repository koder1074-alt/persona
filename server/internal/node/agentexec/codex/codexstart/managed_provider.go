package codexstart

import (
	"crypto/sha256"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/nwverse/persona/server/internal/modelhttp"
	"github.com/nwverse/persona/server/internal/node/agentexec/light"
	"github.com/nwverse/persona/server/internal/proto"
)

// HeaderBindingsEnv carries the header name to generated environment-variable
// binding table Codex's env_http_headers config is built from.
const HeaderBindingsEnv = "PERSONA_CODEX_HEADER_BINDINGS"

// OpenCodeSessionEnv names the environment variable holding the OpenCode
// session header value a gateway provider receives.
const OpenCodeSessionEnv = "PERSONA_OPENCODE_SESSION"

// ValueFlags are Codex's options that consume the next argument as their
// value, so that value is no option itself.
var ValueFlags = map[string]bool{"-m": true, "--model": true, "-c": true, "--config": true, "-p": true, "--profile": true,
	"-s": true, "--sandbox": true, "-a": true, "--ask-for-approval": true, "-C": true, "--cd": true, "-i": true, "--image": true,
	"--enable": true, "--disable": true, "--add-dir": true, "--local-provider": true, "--output-schema": true, "--color": true,
	"-o": true, "--output-last-message": true}

func envValue(env []string, key string) string {
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == key {
			return v
		}
	}
	return ""
}

func envNames(env []string) map[string]bool {
	names := make(map[string]bool, len(env))
	for _, kv := range env {
		if name, _, ok := strings.Cut(kv, "="); ok {
			names[name] = true
		}
	}
	return names
}

// WithCodexHeaders carries provider header values in generated environment
// variables. The separate bindings value contains only header and variable
// names; ManagedProviderArgs turns it into Codex's env_http_headers
// configuration.
func WithCodexHeaders(env []string, raw string) []string {
	headers := light.Headers(raw)
	if len(headers) == 0 {
		return env
	}
	used := envNames(env)
	env = slices.DeleteFunc(env, func(kv string) bool { return strings.HasPrefix(kv, HeaderBindingsEnv+"=") })
	names := make([]string, 0, len(headers))
	for name := range headers {
		names = append(names, name)
	}
	sort.Strings(names)
	bindings := make([]string, 0, len(names))
	for _, name := range names {
		sum := sha256.Sum256([]byte(strings.ToLower(name)))
		variable := fmt.Sprintf("PERSONA_CODEX_HEADER_%x", sum)
		for used[variable] {
			variable += "X"
		}
		used[variable] = true
		env = append(env, variable+"="+headers[name])
		bindings = append(bindings, name+"\t"+variable)
	}
	return append(env, HeaderBindingsEnv+"="+strings.Join(bindings, "\n"))
}

func headerBindings(env []string) map[string]string {
	bindings := map[string]string{}
	for _, line := range strings.Split(envValue(env, HeaderBindingsEnv), "\n") {
		if name, variable, ok := strings.Cut(line, "\t"); ok && name != "" && variable != "" {
			bindings[name] = variable
		}
	}
	return bindings
}

const providerKey = "model_providers.persona-launcher"

// ManagedProviderArgs point a managed Codex launcher's codex at its gateway:
// a model provider of Persona's own, read from the OPENAI_BASE_URL and
// OPENAI_API_KEY the launcher sets. Codex 0.16x no longer reads those two for
// its built-in OpenAI provider: it went to api.openai.com over a WebSocket,
// without the key, and every turn ended in "Reconnecting... 5/5". None when the
// launcher names no gateway, or its arguments choose a provider or profile
// themselves. With a key and catalog (the gateway's model catalog URL the
// node found, codex_catalog.go) the provider has its model_catalog_url too,
// so codex lists the gateway's models and runs them with the gateway's windows
// and thinking levels; without, the arguments are what they always were.
func ManagedProviderArgs(args, env []string, catalog string, options proto.CodexProviderOptions) []string {
	base := envValue(env, "OPENAI_BASE_URL")
	overrides := providerOverrides(args)
	if base == "" || overrides.chosen {
		return nil
	}
	if overrides.websockets {
		options.SupportsWebsockets = proto.BoolUnset
	}
	if overrides.compaction {
		options.RemoteCompaction = ""
	}
	bindings := headerBindings(env)
	if modelhttp.OpenCodeGo(base) && envValue(env, OpenCodeSessionEnv) != "" {
		explicit := false
		for name := range bindings {
			if strings.EqualFold(name, modelhttp.OpenCodeSessionHeader) {
				explicit = true
				break
			}
		}
		if !explicit {
			bindings[modelhttp.OpenCodeSessionHeader] = OpenCodeSessionEnv
		}
	}
	return ProviderArgs(base, envValue(env, "OPENAI_API_KEY") != "", catalog, bindings, options)
}

// ChoosesProvider reports whether Codex's options in args pick a model provider
// or profile themselves (-c model_provider=…, in any spelling, -p / --profile,
// --oss). Options end at "--": what follows is the prompt, whatever it says.
func ChoosesProvider(args []string) bool {
	return providerOverrides(args).chosen
}

// A provider table replaces every earlier field. Dotted keys only replace
// their own settings, so the other managed defaults still apply.
type providerFlags struct {
	chosen, subkey, websockets, compaction bool
}

func providerOverrides(args []string) providerFlags {
	return scanProviderOverrides(args, false)
}

// Only normalize the final, owned argv. Codex splits -c keys on dots and
// treats quotes around a provider id as literal characters in its name.
func scanProviderOverrides(args []string, normalize bool) providerFlags {
	var flags providerFlags
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return flags
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			continue
		}
		flag, val, attached := a, "", false
		if strings.HasPrefix(a, "--") {
			flag, val, attached = strings.Cut(a, "=")
		} else if len(a) > 2 { // -cKEY=V, -pNAME: a short option with its value attached
			flag, val, attached = a[:2], strings.TrimPrefix(a[2:], "="), true
		}
		if !attached && ValueFlags[flag] && i+1 < len(args) && args[i+1] != "--" {
			i++
			val = args[i]
		}
		switch flag {
		case "--oss", "-p", "--profile":
			flags.chosen = true
		case "-c", "--config":
			key, _, _ := strings.Cut(val, "=")
			key = strings.TrimSpace(key)
			switch key {
			case "model_provider", "profile", "model_providers", providerKey:
				flags.chosen = true
				continue
			}
			for _, quoted := range []string{`model_providers."persona-launcher".`, "model_providers.'persona-launcher'."} {
				if suffix, ok := strings.CutPrefix(key, quoted); ok {
					key = providerKey + "." + suffix
					if normalize {
						args[i] = strings.Replace(args[i], quoted, providerKey+".", 1)
					}
					break
				}
			}
			if strings.HasPrefix(key, providerKey+".") {
				flags.subkey = true
			}
			switch key {
			case providerKey + ".supports_websockets":
				flags.websockets = true
			case providerKey + ".capabilities", providerKey + ".capabilities.remote_compaction":
				flags.compaction = true
			}
		}
	}
	return flags
}
