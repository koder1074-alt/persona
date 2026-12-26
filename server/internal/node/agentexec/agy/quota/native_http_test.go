package quota

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestAgyUsageACPRequiresVersionOne(t *testing.T) {
	for _, result := range []string{`{"protocolVersion":2}`, `{}`, `null`, `{"protocolVersion":"1"}`, `{"protocolVersion":1}`} {
		lines := bufio.NewScanner(strings.NewReader(`{"jsonrpc":"2.0","id":1,"result":` + result + "}\n" +
			`{"jsonrpc":"2.0","id":2,"result":{"sessions":[]}}`))
		var requests strings.Builder
		got := ProbeACP(json.NewEncoder(&requests), lines)
		want := result == `{"protocolVersion":1}`
		if got != want || strings.Contains(requests.String(), `"method":"session/list"`) != want {
			t.Errorf("initialize %s accepted = %v, requests = %s", result, got, requests.String())
		}
	}
}

func TestProbeACPJSONRPCNullErrorAndResult(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  bool
	}{
		{
			name: "explicit null error on initialize and session/list",
			input: "{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"protocolVersion\":1},\"error\":null}\n" +
				"{\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{\"sessions\":[]},\"error\":null}\n",
			want: true,
		},
		{
			name: "padded null error",
			input: "{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"protocolVersion\":1},\"error\": null }\n" +
				"{\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{},\"error\": null }\n",
			want: true,
		},
		{
			name: "null result on session/list rejected",
			input: "{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"protocolVersion\":1}}\n" +
				"{\"jsonrpc\":\"2.0\",\"id\":2,\"result\":null}\n",
			want: false,
		},
		{
			name: "non-null error with valid result rejected",
			input: "{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"protocolVersion\":1},\"error\":{\"code\":-32603}}\n" +
				"{\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{\"sessions\":[]}}\n",
			want: false,
		},
		{
			name: "null result with error on session/list rejected",
			input: "{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"protocolVersion\":1}}\n" +
				"{\"jsonrpc\":\"2.0\",\"id\":2,\"result\":null,\"error\":{\"code\":-32601}}\n",
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var requests strings.Builder
			got := ProbeACP(json.NewEncoder(&requests), bufio.NewScanner(strings.NewReader(tc.input)))
			if got != tc.want {
				t.Fatalf("ProbeACP = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNewCSRFTokenAndWithServerTokenEnv(t *testing.T) {
	tok1, err := NewCSRFToken()
	if err != nil || len(tok1) != 64 {
		t.Fatalf("NewCSRFToken = (%q, %v), want 64-hex token", tok1, err)
	}
	tok2, err := NewCSRFToken()
	if err != nil || len(tok2) != 64 || tok2 == tok1 {
		t.Fatalf("second NewCSRFToken = (%q, %v), want distinct 64-hex token", tok2, err)
	}

	backing := []string{"HOME=/h", serverTokenEnv + "=", serverTokenEnv + "=stale", "EXTRA=1"}
	got := WithServerTokenEnv(backing[:3], "fresh-token")
	want := []string{"HOME=/h", serverTokenEnv + "=fresh-token"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("WithServerTokenEnv = %v, want %v", got, want)
	}
	if backing[3] != "EXTRA=1" {
		t.Fatalf("caller backing array mutated: backing[3] = %q", backing[3])
	}
}

func TestReadNativeJSONCSRFQueryUserStatusAndWaitHTTPPort(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Connect-Protocol-Version") != "1" {
			t.Errorf("missing Connect-Protocol-Version header")
		}
		switch r.Header.Get("X-Codeium-Csrf-Token") {
		case "":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"code":"unauthenticated","message":"unauthenticated: missing CSRF token"}`)
		case "valid-csrf":
			_, _ = io.WriteString(w, `{"userStatus":{"email":"user@example.com","userTier":{"name":"Pro"}}}`)
		default:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"code":"unauthenticated","message":"unauthenticated: invalid CSRF token"}`)
		}
	}))
	defer server.Close()
	port := server.Listener.Addr().(*net.TCPAddr).Port
	client := NativeHTTPClient()

	if _, err := ReadNativeJSON(t.Context(), client, port, "", "GetUserStatus", `{"metadata":{}}`, 64<<10); err == nil {
		t.Fatal("expected missing CSRF token to fail against CSRF-enforcing server")
	}
	if _, err := ReadNativeJSON(t.Context(), client, port, "wrong-csrf", "GetUserStatus", `{"metadata":{}}`, 64<<10); err == nil {
		t.Fatal("expected mismatched CSRF token to fail against CSRF-enforcing server")
	}
	body, err := ReadNativeJSON(t.Context(), client, port, "valid-csrf", "GetUserStatus", `{"metadata":{}}`, 64<<10)
	if err != nil || !strings.Contains(string(body), `"user@example.com"`) {
		t.Fatalf("ReadNativeJSON(valid-csrf) = (%q, %v)", body, err)
	}
	if _, ok := QueryUserStatusPort(t.Context(), client, port, "wrong-csrf"); ok {
		t.Fatal("QueryUserStatusPort must fail on invalid CSRF")
	}
	us, ok := QueryUserStatusPort(t.Context(), client, port, "valid-csrf")
	if !ok || us.Email != "user@example.com" || us.Name != "user@example.com" || us.Plan != "Pro" {
		t.Fatalf("QueryUserStatusPort = (%+v, %v)", us, ok)
	}

	logPath := filepath.Join(t.TempDir(), "native.log")
	if err := os.WriteFile(logPath, []byte("booting\nrandom port at 43210 for HTTP\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := WaitHTTPPort(t.Context(), logPath); got != 43210 {
		t.Fatalf("WaitHTTPPort = %d, want 43210", got)
	}
}
