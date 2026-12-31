package models

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

func TestDirectGatewayRoutes(t *testing.T) {
	s, _ := tieredService(t)
	body := loopbackChannelPrefix + `,"machine_base_urls":{"server":"http://127.0.0.1:8101/v1","mac":"http://127.0.0.1:8102/v1"}}`
	if w := request(s, "PUT", "/api/v1/execution/channels/demo", body); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	l, ok := s.ManagedNamed(t.Context(), "demo-api-messages")
	if !ok {
		t.Fatal("missing API alias")
	}
	binding := assistantwire.ModelBinding{Provider: "launcher." + l.Name, Model: "m"}
	for _, tc := range []struct{ via, remote, want string }{
		{"", "", "http://127.0.0.1:8101"},
		{"mac", "http://localhost:8103", "http://127.0.0.1:8102"},
		{"work", "http://localhost:8103", "http://localhost:8103"},
		{"work", "", ""},
	} {
		l.ViaMachine, l.RemoteBaseURL = tc.via, tc.remote
		ctx := WithManagedSnapshot(t.Context(), []StoredLauncher{l})
		cfg, err := s.ApiConfig(ctx, binding)
		probe, probeErr := s.ProbeTarget(ctx, ProbeInput{Name: l.Name, BaseURL: l.BaseURL})
		if tc.want == "" {
			if reason := s.ScopeReason(l, tc.via); reason != "err_scope_loopback" {
				t.Fatal(reason)
			}
			for _, e := range []error{err, probeErr} {
				var re *rpc.Error
				if !errors.As(e, &re) || re.Code != proto.CodeLauncherOutOfScope {
					t.Fatalf("inherited hub loopback: %v", e)
				}
			}
			continue
		}
		if err != nil || cfg.BaseURL != tc.want || cfg.ViaMachine != tc.via || !cfg.Configured() {
			t.Errorf("API via %q: base %q, %v", tc.via, cfg.BaseURL, err)
		}
		if probeErr != nil || probe.base != tc.want || probe.Via != tc.via {
			t.Errorf("probe via %q: base %q, %v", tc.via, probe.base, probeErr)
		}
	}
	// The form can switch a stored remote destination back to the hub.
	ctx := WithManagedSnapshot(t.Context(), []StoredLauncher{l})
	for via, want := range map[string]string{"": "http://127.0.0.1:8101", "mac": "http://127.0.0.1:8102"} {
		probe, err := s.ProbeTarget(ctx, ProbeInput{Name: l.Name, ViaMachine: &via})
		if err != nil || probe.base != want || probe.Via != via {
			t.Errorf("form via %q: base %q, %v", via, probe.base, err)
		}
	}
}

func TestDirectGatewayLegacyHub(t *testing.T) {
	s, h := scopeService(t)
	l := StoredLauncher{ManagedLauncher: proto.ManagedLauncher{BaseURL: "http://localhost:8100"},
		MachineBaseURLs: map[string]string{"server": "http://localhost:8101"}}
	if got, err := s.directBase(t.Context(), l, ""); err != nil || got != l.MachineBaseURLs["server"] {
		t.Fatalf("legacy inventory: %q, %v", got, err)
	}
	h.mu.Lock()
	h.devs = kindDevs{kinds: map[string]string{"server": "link", "mac": "local"}}
	h.mu.Unlock()
	if got, err := s.directBase(t.Context(), l, ""); err != nil || got != l.BaseURL {
		t.Fatalf("used a remote override for the hub: %q, %v", got, err)
	}
}

func TestDirectGatewaySave(t *testing.T) {
	s, _ := tieredService(t)
	const path = "/api/v1/launchers"
	const prefix = `{"name":"direct","kind":"api","api":"messages","model":"m","base_url":`
	const external = `"https://gateway.example.com"`
	const local = `"http://localhost:8100"`
	for _, fields := range []string{
		external,
		external + `,"api_key":" "`,
		local + `,"remote_base_url":"https://gateway.example.com"`,
		local + `,"machine_base_urls":{"mac":"https://gateway.example.com"}`,
	} {
		if w := request(s, "POST", path, prefix+fields+"}"); w.Code != 400 {
			t.Fatalf("uncredentialed save: %d", w.Code)
		}
	}
	if _, ok := s.ManagedNamed(t.Context(), "direct"); ok {
		t.Fatal("rejected provider persisted")
	}
	if w := request(s, "POST", path, prefix+local+"}"); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	if w := request(s, "PUT", path+"/direct", prefix+external+"}"); w.Code != 400 {
		t.Fatalf("changed to public gateway without key: %d", w.Code)
	}
	for _, fields := range []string{
		external + `,"share":"selected","scope_machines":["mac"],"via_machine":"mac","machine_keys":{"mac":"synthetic-key"}`,
		external + `,"via_machine":"","api_key":"synthetic-key"`,
		external,
	} {
		if w := request(s, "PUT", path+"/direct", prefix+fields+"}"); w.Code != 200 {
			t.Fatal(w.Code, w.Body)
		}
	}
}

func TestDirectGatewayMachineKeyScope(t *testing.T) {
	const path = "/api/v1/launchers"
	const provider = `{"name":"direct","kind":"api","api":"messages","model":"m","via_machine":"mac","machine_keys":{"mac":"synthetic-mac-key"},`
	const public = `"base_url":"https://gateway.example.com"`
	const local = `"base_url":"http://localhost:8100"`
	const remote = `,"remote_base_url":"https://remote.example.com"`
	const selected = `,"share":"selected","scope_machines":["mac"]`
	for _, tc := range []struct{ name, fields string }{
		{"default", public},
		{"remote", public + remote},
		{"remote only", local + remote},
		{"selected without key", public + remote + `,"share":"selected","scope_machines":["mac","work"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := tieredService(t)
			if w := request(s, "POST", path, provider+tc.fields+"}"); w.Code != 400 {
				t.Fatalf("save returned %d, want 400", w.Code)
			}
			if _, ok := s.ManagedNamed(t.Context(), "direct"); ok {
				t.Fatal("rejected provider persisted")
			}
		})
	}
	s, _ := tieredService(t)
	if w := request(s, "POST", path, provider+public+remote+selected+"}"); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	got, err := pull(t, s, "mac", "direct")
	if err != nil || got.APIKey != "synthetic-mac-key" || got.BaseURL != "https://remote.example.com" {
		t.Fatalf("selected node: %v", err)
	}
	if _, err := pull(t, s, "work", "direct"); err == nil {
		t.Fatal("unselected node could pull")
	}
	// Neither widening the scope nor switching to the manager can borrow the selected node's key.
	for _, edit := range []string{`,"share":"all"`, `,"via_machine":""`} {
		body := `{"kind":"api","api":"messages","model":"m",` + public + edit + "}"
		if w := request(s, "PUT", path+"/direct", body); w.Code != 400 {
			t.Fatalf("uncredentialed edit returned %d", w.Code)
		}
	}
	// A second node may use its own keyless loopback instead of the shared remote gateway.
	mixed := provider + public + remote + `,"share":"selected","scope_machines":["mac","work"],"machine_base_urls":{"work":"http://127.0.0.1:8102"}}`
	if w := request(s, "PUT", path+"/direct", mixed); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	if got, err := pull(t, s, "work", "direct"); err != nil || got.BaseURL != "http://127.0.0.1:8102" || got.APIKey != "" {
		t.Fatalf("keyless loopback pull: %v", err)
	}
	if w := request(s, "PUT", path+"/direct", provider+public+remote+`,"share":"all","machine_base_urls":{"work":null},"api_key":"synthetic-global-key"}`); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	for node, want := range map[string]string{"mac": "synthetic-mac-key", "work": "synthetic-global-key"} {
		got, err := pull(t, s, node, "direct")
		if err != nil || got.APIKey != want {
			t.Fatalf("wrong credential on %s: %v", node, err)
		}
	}
}

func TestGatewayHTTPRequiresCredential(t *testing.T) {
	s, _ := tieredService(t)
	ctx := t.Context()
	calls := 0
	tr := probeRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Hostname() == "localhost" && (r.Header.Values("Authorization") != nil || r.Header.Values("X-Api-Key") != nil) {
			t.Error("empty authentication header")
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"m"}]}`)), Request: r}, nil
	})
	client := &http.Client{Transport: tr}
	const local = "http://localhost:8100"
	for _, base := range []string{"http://0.0.0.0:8100", "https://gateway.example.com"} {
		if _, err := s.ProbeTarget(ctx, ProbeInput{BaseURL: base}); !errors.Is(err, errGatewayKeyRequired) {
			t.Errorf("probe setup: %v", err)
		}
		// A caller constructing its own target must still check the actual destination.
		target := probeTarget{base: local, through: tr}
		if _, err := target.do(ctx, http.MethodGet, base+"/v1/models", nil); !errors.Is(err, errGatewayKeyRequired) {
			t.Errorf("probe: %v", err)
		}
		if _, err := fetchDiscoveredModels(ctx, client, base+"/v1/models", "", "", "", proto.ProtocolAnthropicMessages, false); !errors.Is(err, errModelDiscovery) {
			t.Errorf("discovery: %v", err)
		}
	}
	if calls != 0 {
		t.Fatalf("sent %d unauthenticated requests outside loopback", calls)
	}
	for base, key := range map[string]string{local: "", "https://gateway.example.com": "synthetic-key"} {
		target, err := s.ProbeTarget(ctx, ProbeInput{BaseURL: base, APIKey: key})
		if err != nil {
			t.Fatal(err)
		}
		target.through = tr
		res, err := target.do(ctx, http.MethodGet, base+"/v1/models", nil)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if models, err := fetchDiscoveredModels(ctx, client, base+"/v1/models", key, "", "", proto.ProtocolAnthropicMessages, false); err != nil || len(models) != 1 {
			t.Fatalf("discovery: %v", err)
		}
	}
	if calls != 4 {
		t.Fatalf("sent %d allowed requests", calls)
	}
}
