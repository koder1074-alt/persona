package models

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

const loopbackChannelPrefix = `{"base_url":"http://localhost:8000/v1","endpoints":[{"protocol":"anthropic_messages","api":true},{"protocol":"openai_responses"}]`

func TestChannelMachineGateways(t *testing.T) {
	s, h := tieredService(t)
	const path = "/api/v1/execution/channels/demo"
	const env = "SSL_CERT_FILE=sample.pem\nNODE_EXTRA_CA_CERTS=extra.pem\nOPENAI_BASE_URL=http://localhost:8000\nANTHROPIC_BASE_URL=http://localhost:8000"
	body := loopbackChannelPrefix + `,"machine_base_urls":{"mac":"http://127.0.0.1:8001/v1/","work":"http://127.0.0.1:8002/v1"},"env":"` + strings.ReplaceAll(env, "\n", `\n`) + `"}`
	res := request(s, "PUT", path, body)
	if res.Code != 200 {
		t.Fatal(res.Code, res.Body)
	}
	for _, raw := range []string{res.Body.String(), string(getJSON(t, s, "/api/v1/execution/channels")), string(getJSON(t, s, "/api/v1/launchers/demo-claude"))} {
		if !strings.Contains(raw, `"has_env":true`) || strings.Contains(raw, "sample.pem") || strings.Contains(raw, "env_sealed") || strings.Contains(raw, `"env":`) {
			t.Fatal("channel or alias exposed the environment or lost its presence flag")
		}
	}
	for machine, base := range map[string]string{"mac": "http://127.0.0.1:8001", "work": "http://127.0.0.1:8002"} {
		for alias, want := range map[string]string{"demo-claude": base, "demo-api-messages": base, "demo-codex": base + "/v1"} {
			pub, ok := catalogEntry(t, h, machine, alias)
			if !ok || !pub.Withheld || pub.Env != "" || pub.BaseURL != want {
				t.Fatalf("%s catalog for %s: found %t, base %q", machine, alias, ok, pub.BaseURL)
			}
			full, err := pull(t, s, machine, alias)
			if err != nil || full.APIKey != "" || full.BaseURL != want || full.Env != strings.ReplaceAll(env, "http://localhost:8000", want) {
				t.Fatalf("%s pull for %s: base %q, %v", machine, alias, full.BaseURL, err)
			}
		}
	}
	cfg, err := s.apiConfig(t.Context(), assistantwire.ModelBinding{Provider: "launcher.demo-api-messages", Model: "m"}, true)
	if err != nil || !cfg.Configured() || cfg.BaseURL != "http://localhost:8000" || cfg.APIKey != "" {
		t.Fatalf("direct API: %v, base %q", err, cfg.BaseURL)
	}

	// Older editors omit these fields. Older nodes receive the same resolved launcher without a catalog.
	if w := request(s, "PUT", path, loopbackChannelPrefix+`}`); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	alias, _ := s.ManagedNamed(t.Context(), "demo-claude")
	_, legacy, err := s.NodeLaunchersFor(t.Context(), []StoredLauncher{alias}, nil, "work")
	if err != nil || len(legacy) != 1 || legacy[0].BaseURL != "http://127.0.0.1:8002" || !strings.Contains(legacy[0].Env, "sample.pem") {
		t.Fatalf("legacy delivery: %v", err)
	}
	for _, key := range []string{ExecChannelsKey, execChannelLedgerKey} {
		var raw json.RawMessage
		if _, err := s.host.Store().Setting(t.Context(), key, &raw); err != nil || !strings.Contains(string(raw), "env_sealed") || strings.Contains(string(raw), "sample.pem") || strings.Contains(string(raw), `"env":`) {
			t.Fatalf("environment not sealed in %s: %v", key, err)
		}
	}
	if w := request(s, "PUT", path, loopbackChannelPrefix+`,"env":"","machine_base_urls":{"mac":null}}`); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	alias, _ = s.ManagedNamed(t.Context(), "demo-claude")
	if alias.EnvSealed != "" || alias.MachineBaseURLs["work"] == "" || s.ScopeReason(alias, "mac") != "err_scope_loopback" {
		t.Fatal("clearing a single override or the environment failed")
	}
	if _, ok := catalogEntry(t, h, "mac", alias.Name); ok {
		t.Fatal("hub loopback leaked into remote catalog")
	}
	_, err = pull(t, s, "mac", alias.Name)
	var re *rpc.Error
	if !errors.As(err, &re) || re.Code != proto.CodeLauncherOutOfScope {
		t.Fatalf("unscoped pull: %v", err)
	}
	if err := s.rollbackChannels(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	restored, err := pull(t, s, "mac", alias.Name)
	if err != nil || restored.BaseURL != "http://127.0.0.1:8001" || !strings.Contains(restored.Env, "sample.pem") {
		t.Fatalf("rollback: %v", err)
	}
}

func TestChannelGatewayValidation(t *testing.T) {
	s, _ := tieredService(t)
	const path = "/api/v1/execution/channels/demo"
	for _, extra := range []string{
		`,"remote_base_url":"https://gateway.example.com"`,
		`,"machine_base_urls":{"work":"https://gateway.example.com"}`,
		`,"env":"\ufeffexport OPENAI_BASE_URL=https://gateway.example.com"`,
		`,"env":"invalid secret-value"`,
		`,"api_key":"test","remote_base_url":"ftp://localhost"`,
		`,"api_key":"test","machine_base_urls":{"mac":"http://user:secret-value@localhost"}`,
		`,"api_key":"test","machine_base_urls":{"missing":"http://localhost"}`,
	} {
		if w := request(s, "PUT", path, loopbackChannelPrefix+extra+"}"); w.Code != 400 || strings.Contains(w.Body.String(), "secret-value") {
			t.Errorf("unsafe save %s: %d", extra, w.Code)
		}
	}
	for _, body := range []string{
		strings.Replace(loopbackChannelPrefix, "localhost", "gateway.example.com", 1),
		strings.Replace(loopbackChannelPrefix, `"api":true`, `"api":true,"base_url":"https://gateway.example.com"`, 1),
		loopbackChannelPrefix + `,"bindings":[{"api":"messages","base_url":"https://gateway.example.com"}]`,
	} {
		if w := request(s, "PUT", path, body+"}"); w.Code != 400 || !strings.Contains(w.Body.String(), "api_key") {
			t.Errorf("keyless external gateway: %d %s", w.Code, w.Body)
		}
	}
	if w := request(s, "PUT", path, loopbackChannelPrefix+`,"remote_base_url":"http://[::1]:8888/v1"}`); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	if full, err := pull(t, s, "work", "demo-codex"); err != nil || full.BaseURL != "http://[::1]:8888/v1" {
		t.Fatal("explicit remote loopback missing", err)
	}
}

func TestChannelEmptyGatewayEnvAllowedWithoutKey(t *testing.T) {
	s, _ := tieredService(t)
	const path = "/api/v1/execution/channels/demo"
	envCases := []string{
		"OPENAI_BASE_URL=",
		"ANTHROPIC_BASE_URL= # cleared",
		"OPENAI_BASE_URL=\nANTHROPIC_BASE_URL= # cleared",
		"ANTHROPIC_BASE_URL=   ",
	}

	for _, env := range envCases {
		body := loopbackChannelPrefix + `,"env":"` + strings.ReplaceAll(env, "\n", `\n`) + `"}`
		if w := request(s, "PUT", path, body); w.Code != 200 {
			t.Fatalf("empty gateway env %q: %d %s", env, w.Code, w.Body)
		}

		for _, tc := range []struct {
			alias, name string
		}{
			{"demo-claude", "ANTHROPIC_BASE_URL"},
			{"demo-codex", "OPENAI_BASE_URL"},
		} {
			full, err := pull(t, s, "server", tc.alias)
			if err != nil {
				t.Fatalf("pull %s with env %q: %v", tc.alias, env, err)
			}
			if full.Channel != "demo" || full.BaseURL == "" {
				t.Fatalf("%s with env %q: channel=%q base=%q", tc.alias, env, full.Channel, full.BaseURL)
			}
			// The hub preserves the shared env as saved; the node's launcher-env merge is responsible for not
			// letting a blank gateway variable erase the generated channel Base URL.
			if got := envValueMap(full.Env, tc.name); got != envValueMap(env, tc.name) {
				t.Fatalf("%s env %q: %s=%q, want preserved %q", tc.alias, env, tc.name, got, envValueMap(env, tc.name))
			}
		}
	}

	body := loopbackChannelPrefix + `,"env":"OPENAI_BASE_URL=https://gateway.example.com"}`
	if w := request(s, "PUT", path, body); w.Code != 400 || !strings.Contains(w.Body.String(), "api_key") {
		t.Fatalf("external gateway env: %d %s", w.Code, w.Body)
	}
}

func TestChannelRepeatedGatewayEnvUsesLastAssignmentForCredentials(t *testing.T) {
	s, _ := tieredService(t)
	const path = "/api/v1/execution/channels/demo"
	for _, env := range []string{
		"OPENAI_BASE_URL=https://gateway.example.com/v1\nOPENAI_BASE_URL=",
		"ANTHROPIC_BASE_URL=https://gateway.example.com\nANTHROPIC_BASE_URL=   ",
	} {
		body := loopbackChannelPrefix + `,"env":"` + strings.ReplaceAll(env, "\n", `\n`) + `"}`
		if w := request(s, "PUT", path, body); w.Code != 200 {
			t.Fatalf("final blank gateway env %q: %d %s", env, w.Code, w.Body)
		}
		full, err := pull(t, s, "server", "demo-codex")
		if err != nil {
			t.Fatal(err)
		}
		if full.BaseURL == "" || !strings.HasPrefix(full.BaseURL, "http://localhost:8000") {
			t.Fatalf("generated channel base %q was not preserved", full.BaseURL)
		}
	}

	for _, env := range []string{
		"OPENAI_BASE_URL=\nOPENAI_BASE_URL=https://gateway.example.com/v1",
		"ANTHROPIC_BASE_URL=\nANTHROPIC_BASE_URL=https://gateway.example.com",
	} {
		body := loopbackChannelPrefix + `,"env":"` + strings.ReplaceAll(env, "\n", `\n`) + `"}`
		if w := request(s, "PUT", path, body); w.Code != 400 || !strings.Contains(w.Body.String(), "api_key") {
			t.Fatalf("final external gateway env %q: %d %s", env, w.Code, w.Body)
		}
	}
}

func envValueMap(env, name string) string {
	v, _ := EnvValue(env, name)
	return v
}

func TestChannelFoldAndRestoreGateway(t *testing.T) {
	s, _ := tieredService(t)
	addProviderM7(t, s, `{"name":"original","base_url":"https://gateway.example.com","model":"m1","api_key":"test","remote_base_url":"https://remote.example.com","machine_base_urls":{"work":"http://127.0.0.1:8080"},"env":"SSL_CERT_FILE=sample.pem"}`)
	const path = "/api/v1/execution/channels/demo"
	w := request(s, "PUT", path, `{"base_url":"https://gateway.example.com","endpoints":["anthropic_messages"],"replace_launchers":["original"]}`)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	for _, folded := range []bool{true, false} {
		if !folded {
			if err := s.rollbackChannels(t.Context(), nil); err != nil {
				t.Fatal(err)
			}
		}
		l, ok := s.ManagedNamed(t.Context(), "original")
		if !ok || (l.ChannelAlias != "") != folded {
			t.Fatalf("alias after fold=%t", folded)
		}
		for machine, want := range map[string]string{"mac": "https://remote.example.com", "work": "http://127.0.0.1:8080"} {
			full, err := pull(t, s, machine, l.Name)
			if err != nil || full.BaseURL != want || full.Env != "SSL_CERT_FILE=sample.pem" || full.APIKey != "test" {
				t.Fatalf("%s after fold=%t: %v", machine, folded, err)
			}
		}
	}
}
