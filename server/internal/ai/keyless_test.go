package ai

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestKeylessLoopbackRequests(t *testing.T) {
	for _, tc := range []struct {
		api      string
		bearer   bool
		response string
	}{
		{"messages", false, `{"content":[{"type":"text","text":"ok"}]}`},
		{"messages", true, `{"content":[{"type":"text","text":"ok"}]}`},
		{"responses", false, "data: {\"type\":\"response.completed\"}\n\n"},
		{"chat", false, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"},
		{"gemini", false, `{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`},
	} {
		t.Run(fmt.Sprintf("%s/bearer=%t", tc.api, tc.bearer), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for _, name := range []string{"Authorization", "X-Api-Key", "X-Goog-Api-Key"} {
					if r.Header.Values(name) != nil {
						t.Errorf("unexpected %s header", name)
					}
				}
				fmt.Fprint(w, tc.response)
			}))
			defer srv.Close()
			_, err := New(Config{API: tc.api, Bearer: tc.bearer, BaseURL: srv.URL, Model: "m"}).Chat(t.Context(), Request{Messages: []Message{{RoleUser, "hi"}}, MaxTokens: 42})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestKeylessGatewayBoundaries(t *testing.T) {
	for _, base := range []string{"http://localhost:8080/v1", "https://[::1]/", "http://127.0.0.1"} {
		if !(Config{BaseURL: base, Model: "m"}).Configured() || (Config{BaseURL: base}).Configured() {
			t.Errorf("unexpected configuration for %s", base)
		}
	}
	for _, base := range []string{"https://gateway.example.com", "https://localhost.example.com", "http://gw.localhost", "http://127.0.0.1.example.com", "http://127.0.0.1@gateway.example.com", "http://user@localhost", "http://[::]", "//localhost", "file://localhost", "bad"} {
		if (Config{BaseURL: base, Model: "m"}).Configured() {
			t.Errorf("accepted %q without a key", base)
		}
	}
	file := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(file, []byte(" \n"), 0600); err != nil {
		t.Fatal(err)
	}
	tr := new(countingTransport)
	for _, cfg := range []Config{
		{BaseURL: "https://gateway.example.com", Model: "m"},
		{BaseURL: "https://gateway.example.com", Model: "m", APIKey: "  "},
		{BaseURL: "https://gateway.example.com", Model: "m", APIKeyFile: file},
	} {
		if _, err := NewWith(cfg, tr).Chat(t.Context(), Request{}); !IsNotConfigured(err) {
			t.Fatalf("missing credential: %v", err)
		}
	}
	if tr.calls.Load() != 0 {
		t.Fatal("sent a request without credentials")
	}
	c := New(Config{BaseURL: "http://localhost", Model: "m"})
	dest := httptest.NewRequest("GET", "https://gateway.example.com", nil)
	if c.checkRedirect(dest, []*http.Request{httptest.NewRequest("GET", c.cfg.BaseURL, nil)}) != http.ErrUseLastResponse {
		t.Fatal("followed a keyless redirect off loopback")
	}
}
