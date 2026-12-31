package models

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nwverse/persona/server/internal/ai"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

type apiProxyFixture struct {
	upstream      *httptest.Server
	proxy         *httptest.Server
	host          string
	upstreamCalls atomic.Int32
	proxied       atomic.Int32
}

func newAPIProxyFixture(t *testing.T, api string) *apiProxyFixture {
	t.Helper()
	f := &apiProxyFixture{}
	f.upstream = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.upstreamCalls.Add(1)
		if r.Host != r.URL.Host && r.URL.IsAbs() {
			t.Errorf("upstream received proxy-form request for %s", r.URL)
		}
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"data":[{"id":"m"}]}`))
			return
		}
		issue11075Reply(w, api)
	}))
	// Loopback is automatically excluded from proxy selection by net/http. Bind the upstream to a non-loopback address
	// so a broken no_proxy implementation really would send the request through the trap proxy.
	host := ""
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, addr := range addrs {
		ipnet, ok := addr.(*net.IPNet)
		if !ok || ipnet.IP.IsLoopback() {
			continue
		}
		if ip4 := ipnet.IP.To4(); ip4 != nil {
			host = ip4.String()
			break
		}
	}
	if host == "" {
		t.Skip("no non-loopback IPv4 address for an environment-proxy regression test")
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		t.Skipf("non-loopback test address is unavailable: %v", err)
	}
	f.host = host
	f.upstream.Listener.Close()
	f.upstream.Listener = ln
	f.upstream.Start()
	t.Cleanup(f.upstream.Close)

	f.proxy = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.proxied.Add(1)
		if r.Method == http.MethodConnect {
			http.Error(w, "CONNECT is not expected for a plaintext test upstream", http.StatusBadGateway)
			return
		}
		if r.URL.Scheme != "http" || r.URL.Host == "" {
			http.Error(w, "not an absolute proxy request", http.StatusBadRequest)
			return
		}
		directTransport := http.DefaultTransport.(*http.Transport).Clone()
		directTransport.Proxy = nil
		t.Cleanup(directTransport.CloseIdleConnections)
		clone := r.Clone(r.Context())
		clone.RequestURI = ""
		clone.URL.Scheme = "http"
		clone.URL.Host = r.URL.Host
		resp, err := directTransport.RoundTrip(clone)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, values := range resp.Header {
			for _, v := range values {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(f.proxy.Close)
	return f
}

func blockHostProxy(t *testing.T, proxyURL string) {
	t.Helper()
	for _, key := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy", "REQUEST_METHOD"} {
		t.Setenv(key, "")
	}
	t.Setenv("HTTP_PROXY", proxyURL)
	t.Setenv("HTTPS_PROXY", proxyURL)
	t.Setenv("http_proxy", proxyURL)
	t.Setenv("https_proxy", proxyURL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
}

func newDirectAPIProvider(t *testing.T, s *Component, name, api, baseURL, proxy, noProxy string) StoredLauncher {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"name": name, "kind": "api", "api": api, "base_url": baseURL, "model": "m",
		"api_key": "synthetic-provider-key", "proxy": proxy, "no_proxy": noProxy,
	})
	code, response := launcherCall(t, s.host.(*serviceHost), http.MethodPost, "/api/v1/launchers", string(body))
	if code != http.StatusOK {
		t.Fatalf("save %s provider: %d %s", api, code, response)
	}
	for _, l := range s.StoredLaunchers(context.Background()) {
		if l.Name == name {
			return l
		}
	}
	t.Fatalf("saved provider %q not found", name)
	return StoredLauncher{}
}

func assertAPICompletion(t *testing.T, s *Component, name, api string) {
	t.Helper()
	ctx := context.Background()
	cfg, err := s.ApiConfig(ctx, assistantwire.ModelBinding{Provider: "launcher." + name})
	if err != nil {
		t.Fatalf("ApiConfig(%s): %v", api, err)
	}
	if cfg.Proxy == "" && cfg.NoProxy == "" {
		t.Fatalf("ApiConfig(%s) dropped routing: %+v", api, cfg)
	}
	if !cfg.Configured() {
		t.Fatalf("ApiConfig(%s) is not configured: base=%q model=%q keyBytes=%d keyFile=%q via=%q", api, cfg.BaseURL, cfg.Model, len(cfg.APIKey), cfg.APIKeyFile, cfg.ViaMachine)
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"proxy"`) || strings.Contains(string(raw), `"no_proxy"`) || cfg.Proxy != "" && strings.Contains(string(raw), cfg.Proxy) {
		t.Fatalf("proxy routing leaked into serialized config: %s", raw)
	}
	answer, err := s.AiClient(cfg).Complete(ctx, "system", "hello", 16)
	if err != nil || answer != "ok" {
		t.Fatalf("AiClient(%s): answer=%q err=%v", api, answer, err)
	}
	if err := s.SaveModelRecord(ctx, "kb", 0, assistantwire.ModelBinding{Provider: "launcher." + name, Model: "m"}); err != nil {
		t.Fatalf("SaveModelRecord: %v", err)
	}
	answer, err = s.PurposeModel("kb").Complete(ctx, "system", "hello", 16)
	if err != nil || answer != "ok" {
		t.Fatalf("PurposeModel(%s): answer=%q err=%v", api, answer, err)
	}
}

func TestDirectAPIProxyNoProxyAndExplicitProxy(t *testing.T) {
	for _, api := range issue11075APIs {
		for _, mode := range []string{"no_proxy_star", "no_proxy_host", "no_proxy_cidr", "explicit_proxy"} {
			t.Run(api+"/"+mode, func(t *testing.T) {
				f := newAPIProxyFixture(t, api)
				blockHostProxy(t, f.proxy.URL)
				s, _, _ := modelService(t)
				proxy, noProxy := "", "*"
				switch mode {
				case "no_proxy_host":
					noProxy = f.host
				case "no_proxy_cidr":
					noProxy = f.host + "/32"
				case "explicit_proxy":
					proxy, noProxy = f.proxy.URL, ""
				}
				name := "direct-" + api
				newDirectAPIProvider(t, s, name, api, f.upstream.URL, proxy, noProxy)
				assertAPICompletion(t, s, name, api)
				// One direct AiClient call and one PurposeModel call, both through the same provider route.
				if mode == "explicit_proxy" {
					if f.proxied.Load() != 2 || f.upstreamCalls.Load() != 2 {
						t.Fatalf("proxy/upstream counts after explicit route: proxy=%d upstream=%d", f.proxied.Load(), f.upstreamCalls.Load())
					}
				} else if f.proxied.Load() != 0 || f.upstreamCalls.Load() != 2 {
					t.Fatalf("proxy/upstream counts after bypass: proxy=%d upstream=%d", f.proxied.Load(), f.upstreamCalls.Load())
				}

				beforeUpstream, beforeProxied := f.upstreamCalls.Load(), f.proxied.Load()
				out := s.ProviderTest(context.Background(), ProbeInput{Name: name})
				if out["error"] != nil {
					t.Fatalf("ProviderTest(%s): %v", api, out)
				}
				if f.upstreamCalls.Load() != beforeUpstream+1 || mode == "explicit_proxy" && f.proxied.Load() != beforeProxied+1 || mode != "explicit_proxy" && f.proxied.Load() != beforeProxied {
					t.Fatalf("probe did not use the provider route: before upstream=%d proxy=%d after upstream=%d proxy=%d", beforeUpstream, beforeProxied, f.upstreamCalls.Load(), f.proxied.Load())
				}
			})
		}
	}
}

func TestDirectAPIInvalidProxyFailsClosedAtSaveProbeAndRuntime(t *testing.T) {
	for _, api := range issue11075APIs {
		t.Run(api, func(t *testing.T) {
			f := newAPIProxyFixture(t, api)
			s, _, _ := modelService(t)
			for _, bad := range []string{"ftp://proxy.example.com:21", "http://", "proxy.example.com:8080", "http://user:synthetic-proxy-secret@"} {
				body := map[string]any{"name": "invalid", "kind": "api", "api": api, "base_url": f.upstream.URL, "model": "m", "proxy": bad}
				raw, _ := json.Marshal(body)
				code, response := launcherCall(t, s.host.(*serviceHost), http.MethodPost, "/api/v1/launchers", string(raw))
				if code != http.StatusBadRequest || !strings.Contains(response, ErrProxy.Error()) && !strings.Contains(response, ErrProxyCredentials.Error()) {
					t.Fatalf("save %q: %d %s", bad, code, response)
				}
				if strings.Contains(response, "synthetic-proxy-secret") {
					t.Fatalf("save error leaked proxy credentials: %s", response)
				}
			}
			if f.upstreamCalls.Load() != 0 || f.proxied.Load() != 0 {
				t.Fatal("rejected saves sent a request")
			}
			key, err := s.SealKey("synthetic-provider-key")
			if err != nil {
				t.Fatal(err)
			}
			l := StoredLauncher{KeySealed: key, ManagedLauncher: proto.ManagedLauncher{
				Name: "invalid-runtime", Kind: "api", API: api, BaseURL: f.upstream.URL, Model: "m", Proxy: "ftp://proxy.example.com:21",
			}}
			putLaunchers(t, s, l)
			if _, err := s.ProbeTarget(context.Background(), ProbeInput{Name: l.Name}); err == nil || err.Error() != ErrProxy.Error() {
				t.Fatalf("probe error=%v", err)
			}
			cfg := ai.Config{API: api, BaseURL: f.upstream.URL, APIKey: "synthetic", Model: "m", Proxy: "ftp://proxy.example.com:21"}
			if _, err := s.AiClient(cfg).Complete(context.Background(), "system", "hello", 8); err == nil || !strings.Contains(err.Error(), ErrProxy.Error()) {
				t.Fatalf("runtime error=%v", err)
			}
			if f.upstreamCalls.Load() != 0 || f.proxied.Load() != 0 {
				t.Fatal("invalid runtime proxy was bypassed")
			}
		})
	}
}

func TestDirectAPIProxyConfigNeverSerializesCredentials(t *testing.T) {
	cfg := ai.Config{Proxy: "http://user:synthetic-proxy-secret@proxy.example:8080", NoProxy: "gateway.example"}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"synthetic-proxy-secret", "proxy.example", "gateway.example", `"proxy"`, `"no_proxy"`} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("serialized config contains %q: %s", secret, raw)
		}
	}
}

func TestAIClientUsesCredentialedProxyOnlyInMemory(t *testing.T) {
	f := newAPIProxyFixture(t, "messages")
	s, _, _ := modelService(t)
	cfg := ai.Config{
		API: "messages", BaseURL: f.upstream.URL, APIKey: "synthetic-key", Model: "m",
		Proxy: strings.Replace(f.proxy.URL, "http://", "http://user:synthetic-proxy-secret@", 1),
	}
	answer, err := s.AiClient(cfg).Complete(context.Background(), "system", "hello", 16)
	if err != nil || answer != "ok" || f.proxied.Load() != 1 || f.upstreamCalls.Load() != 1 {
		t.Fatalf("answer=%q err=%v proxy=%d upstream=%d", answer, err, f.proxied.Load(), f.upstreamCalls.Load())
	}
}

func TestDirectAPIProbeDraftRoutingAndViaMachineBoundary(t *testing.T) {
	for _, api := range issue11075APIs {
		t.Run(api, func(t *testing.T) {
			f := newAPIProxyFixture(t, api)
			blockHostProxy(t, f.proxy.URL)
			s, _, _ := modelService(t)
			in := ProbeInput{API: api, BaseURL: f.upstream.URL, Model: "m", APIKey: "synthetic", Proxy: ptr(""), NoProxy: ptr("*")}
			if out := s.ProviderTest(context.Background(), in); out["error"] != nil {
				t.Fatalf("draft no_proxy probe: %v", out)
			}
			if f.upstreamCalls.Load() != 1 || f.proxied.Load() != 0 {
				t.Fatalf("draft probe route upstream=%d proxy=%d", f.upstreamCalls.Load(), f.proxied.Load())
			}

			via := "server"
			in.ViaMachine = &via
			if _, err := s.ProbeTarget(context.Background(), in); err == nil || err.Error() != ErrViaProxy.Error() {
				t.Fatalf("via probe error=%v", err)
			}
			cfg := ai.Config{API: api, BaseURL: f.upstream.URL, APIKey: "synthetic", Model: "m", ViaMachine: via, NoProxy: "*"}
			if _, err := s.AiClient(cfg).Complete(context.Background(), "system", "hello", 8); err == nil || !strings.Contains(err.Error(), ErrViaProxy.Error()) {
				t.Fatalf("via runtime error=%v", err)
			}
			if f.upstreamCalls.Load() != 1 {
				t.Fatal("via boundary sent a request")
			}

		})
	}
}

func TestDirectAPIViaProxyRejectedAtSaveAndResolve(t *testing.T) {
	s, h, _ := modelService(t)
	h.devs = &viaDevs{}
	for _, field := range []string{`"proxy":"http://proxy.example.com:8080"`, `"no_proxy":"*"`} {
		body := `{"name":"via-route","kind":"api","api":"messages","base_url":"http://gateway.example.com","model":"m","via_machine":"server",` + field + `}`
		code, response := launcherCall(t, h, http.MethodPost, "/api/v1/launchers", body)
		if code != http.StatusBadRequest || !strings.Contains(response, ErrViaProxy.Error()) {
			t.Fatalf("save via %s: %d %s", field, code, response)
		}
	}
	key, err := s.SealKey("synthetic-provider-key")
	if err != nil {
		t.Fatal(err)
	}
	putLaunchers(t, s, StoredLauncher{KeySealed: key, ViaMachine: "server", ManagedLauncher: proto.ManagedLauncher{
		Name: "via-stored", Kind: "api", API: "messages", BaseURL: "http://gateway.example.com", Model: "m", NoProxy: "*",
	}})
	if _, err := s.ApiConfig(context.Background(), assistantwire.ModelBinding{Provider: "launcher.via-stored"}); err == nil || err.Error() != ErrViaProxy.Error() {
		t.Fatalf("ApiConfig via error=%v", err)
	}
}

func TestChannelRejectsInvalidProxyOnSave(t *testing.T) {
	s, _, _ := modelService(t)
	err := s.SaveChannel(context.Background(), proto.ChannelConfig{
		Name: "invalid-route", BaseURL: "http://gateway.example.com", Proxy: "ftp://proxy.example.com:21",
		Endpoints: []proto.ChannelEndpoint{{Protocol: proto.ProtocolOpenAIChat, API: true}},
	}, nil)
	if err == nil || err.Error() != ErrProxy.Error() {
		t.Fatalf("SaveChannel invalid proxy error=%v", err)
	}
}

func TestChannelAPIProxyAliasesWorkAtProbeAndRuntime(t *testing.T) {
	for _, api := range issue11075APIs {
		for _, mode := range []string{"explicit_proxy", "no_proxy_star"} {
			t.Run(api+"/"+mode, func(t *testing.T) {
				f := newAPIProxyFixture(t, api)
				blockHostProxy(t, f.proxy.URL)
				s, _, _ := modelService(t)
				protocol := map[string]proto.WireProtocol{"messages": proto.ProtocolAnthropicMessages, "responses": proto.ProtocolOpenAIResponses, "chat": proto.ProtocolOpenAIChat}[api]
				proxy, noProxy := f.proxy.URL, ""
				if mode == "no_proxy_star" {
					proxy, noProxy = "", "*"
				}
				name := "route-" + api
				defaultModel := "m"
				err := s.SaveChannel(context.Background(), proto.ChannelConfig{
					Name: name, BaseURL: f.upstream.URL, APIKey: "synthetic-channel-key", Proxy: proxy, NoProxy: noProxy,
					Endpoints:       []proto.ChannelEndpoint{{Protocol: protocol, API: true}},
					RuntimeSettings: []proto.ChannelRuntimeSettings{{API: api, Model: &defaultModel}},
				}, nil)
				if err != nil {
					t.Fatalf("SaveChannel: %v", err)
				}
				alias := name + "-api-" + api
				var found bool
				for _, l := range s.StoredLaunchers(context.Background()) {
					if l.Name == alias {
						found = true
						if l.ChannelAlias == "" || l.Proxy != proxy || l.NoProxy != noProxy {
							t.Fatalf("channel alias routing=%+v", l.ManagedLauncher)
						}
					}
				}
				if !found {
					t.Fatalf("channel alias %q was not created", alias)
				}
				assertAPICompletion(t, s, alias, api)
				if mode == "explicit_proxy" && (f.proxied.Load() != 2 || f.upstreamCalls.Load() != 2) {
					t.Fatalf("channel runtime route upstream=%d proxy=%d", f.upstreamCalls.Load(), f.proxied.Load())
				}
				if mode == "no_proxy_star" && (f.proxied.Load() != 0 || f.upstreamCalls.Load() != 2) {
					t.Fatalf("channel bypass route upstream=%d proxy=%d", f.upstreamCalls.Load(), f.proxied.Load())
				}
				if out := s.ProviderTest(context.Background(), ProbeInput{Name: alias}); out["error"] != nil {
					t.Fatalf("channel probe: %v", out)
				}
				if mode == "explicit_proxy" && (f.proxied.Load() != 3 || f.upstreamCalls.Load() != 3) {
					t.Fatalf("channel probe route upstream=%d proxy=%d", f.upstreamCalls.Load(), f.proxied.Load())
				}
				if mode == "no_proxy_star" && (f.proxied.Load() != 0 || f.upstreamCalls.Load() != 3) {
					t.Fatalf("channel probe bypass upstream=%d proxy=%d", f.upstreamCalls.Load(), f.proxied.Load())
				}
			})
		}
	}
}
