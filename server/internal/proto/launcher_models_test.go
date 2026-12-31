package proto

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestStartModelCapabilityIsOptionalOnTheWire(t *testing.T) {
	for _, tc := range []struct {
		wire      string
		supported bool
	}{
		{`{"agent":"omp","models":[]}`, false},
		{`{"agent":"omp","models":[],"supports_start_model":true}`, true},
	} {
		var response LauncherModels
		if err := json.Unmarshal([]byte(tc.wire), &response); err != nil || response.SupportsStartModel != tc.supported {
			t.Fatalf("decoded %s as %+v: %v", tc.wire, response, err)
		}
		encoded, err := json.Marshal(response)
		if err != nil || string(encoded) != tc.wire {
			t.Fatalf("encoded %+v as %s: %v", response, encoded, err)
		}
	}
}

func TestPanesResponseJSON(t *testing.T) {
	b, err := json.Marshal(PanesResponse{Hosts: []PaneHost{{Kind: "herdr", Panes: []PaneItem{{Pane: "w1:p1", Terminal: "pane:w1:p1"}}}}})
	if err != nil || !strings.Contains(string(b), `"terminal":"pane:w1:p1"`) || strings.Contains(string(b), "session_id") ||
		strings.Contains(string(b), "abilities") { // unset abilities read as an older node's: the clients' own table
		t.Errorf("json = %s, %v", b, err)
	}
}

func TestCodexProviderOptionsWire(t *testing.T) {
	var launcher ManagedLauncher
	if err := json.Unmarshal([]byte(`{"name":"gateway","agent":"codex","args":["--search"]}`), &launcher); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(launcher)
	if err != nil || strings.Contains(string(raw), "codex_provider") {
		t.Fatalf("legacy launcher changed: %s, %v", raw, err)
	}
	launcher.CodexProvider = CodexProviderOptions{SupportsWebsockets: BoolFalse, RemoteCompaction: CodexCompactionV2}
	raw, err = json.Marshal(launcher)
	if err != nil || !strings.Contains(string(raw), `"codex_provider":{"supports_websockets":false,"remote_compaction":"v2"}`) {
		t.Fatalf("explicit false lost: %s, %v", raw, err)
	}
	var legacy struct {
		Name string   `json:"name"`
		Args []string `json:"args"`
	}
	if err := json.Unmarshal(raw, &legacy); err != nil || legacy.Name != "gateway" || len(legacy.Args) != 1 || legacy.Args[0] != "--search" {
		t.Fatalf("older node read %+v: %v", legacy, err)
	}
}
