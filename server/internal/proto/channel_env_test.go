package proto

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestChannelEnvironmentIsWriteOnly(t *testing.T) {
	var in ChannelConfig
	if err := json.Unmarshal([]byte(`{"name":"demo","env":"SAMPLE=hidden","remote_base_url":"","machine_base_urls":{"a":null}}`), &in); err != nil {
		t.Fatal(err)
	}
	if in.Env == nil || *in.Env != "SAMPLE=hidden" || in.RemoteBaseURL == nil || *in.RemoteBaseURL != "" || len(in.MachineBaseURLs) != 1 || in.MachineBaseURLs["a"] != nil {
		t.Fatal("lost an explicit update")
	}
	in.HasEnv = true
	raw, err := json.Marshal(in)
	if err != nil || strings.Contains(string(raw), `"env":`) || strings.Contains(string(raw), "hidden") || !strings.Contains(string(raw), `"has_env":true`) {
		t.Fatal("channel environment was not redacted")
	}
	var old struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &old); err != nil || old.Name != "demo" {
		t.Fatal("old client could not read channel")
	}
	var legacy ChannelConfig
	if err := json.Unmarshal([]byte(`{"name":"demo","endpoints":["anthropic_messages"]}`), &legacy); err != nil || legacy.Env != nil || legacy.HasEnv || legacy.RemoteBaseURL != nil || legacy.MachineBaseURLs != nil {
		t.Fatal("legacy config would overwrite new fields")
	}
}
