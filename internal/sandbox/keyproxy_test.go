package sandbox

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"codeflower-app/internal/config"
)

// keyProxyFor serves the proxy in front of upstream (an httptest TLS server)
// for the agent "claude", and returns its address.
func keyProxyFor(t *testing.T, upstream *httptest.Server) (string, keyRoute) {
	t.Helper()
	target, _ := url.Parse(upstream.URL)
	route := keyRoute{upstream: target, key: "sk-ant-api03-real", placeholder: "sk-ant-api03-cfproxy-run"}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	proxy := startKeyProxy(listener, map[string]keyRoute{"claude": route}, "", func(string) {})
	proxy.server.Handler.(*keyProxyHandler).transport = upstream.Client().Transport
	t.Cleanup(proxy.Close)
	return "http://" + listener.Addr().String(), route
}

func TestKeyProxyReplacesThePlaceholderWithTheKey(t *testing.T) {
	type seen struct{ path, query, apiKey, authorization, host string }
	got := make(chan seen, 2)
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- seen{r.URL.Path, r.URL.RawQuery, r.Header.Get("X-Api-Key"), r.Header.Get("Authorization"), r.Host}
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer upstream.Close()
	address, route := keyProxyFor(t, upstream)

	for _, header := range []string{"X-Api-Key", "Authorization"} {
		request, _ := http.NewRequest(http.MethodPost, address+"/claude/v1/messages?beta=true", strings.NewReader("{}"))
		if header == "Authorization" {
			request.Header.Set("Authorization", "Bearer "+route.placeholder)
		} else {
			request.Header.Set("X-Api-Key", route.placeholder)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(response.Body)
		response.Body.Close()
		if response.StatusCode != http.StatusOK || string(body) != `{"ok":true}` {
			t.Fatalf("%s: %d %s", header, response.StatusCode, body)
		}
		s := <-got
		if s.path != "/v1/messages" || s.query != "beta=true" || s.host != strings.TrimPrefix(upstream.URL, "https://") {
			t.Fatalf("%s: upstream got %+v", header, s)
		}
		want := seen{s.path, s.query, "sk-ant-api03-real", "", s.host}
		if header == "Authorization" {
			want = seen{s.path, s.query, "", "Bearer sk-ant-api03-real", s.host}
		}
		if s != want {
			t.Fatalf("%s: upstream got %+v, want %+v", header, s, want)
		}
	}
}

// Antigravity sends its Gemini API key in Google's header, which gets the key
// in turn; the path under the agent's prefix and the query stay.
func TestKeyProxyReplacesThePlaceholderInGooglesHeader(t *testing.T) {
	got := make(chan http.Header, 1)
	var path, query string
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, query = r.URL.Path, r.URL.RawQuery
		got <- r.Header.Clone()
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer upstream.Close()
	address, route := keyProxyFor(t, upstream)
	request, _ := http.NewRequest(http.MethodPost, address+"/claude/v1beta/models/gemini:streamGenerateContent?alt=sse", strings.NewReader("{}"))
	request.Header.Set("X-Goog-Api-Key", route.placeholder)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status %d", response.StatusCode)
	}
	header := <-got
	if header.Get("X-Goog-Api-Key") != route.key || header.Get("X-Api-Key") != "" || header.Get("Authorization") != "" {
		t.Fatalf("upstream got %v", header)
	}
	if path != "/v1beta/models/gemini:streamGenerateContent" || query != "alt=sse" {
		t.Fatalf("upstream got %s?%s", path, query)
	}
	// Another sandbox's placeholder in it is refused.
	request, _ = http.NewRequest(http.MethodPost, address+"/claude/v1beta/models", nil)
	request.Header.Set("X-Goog-Api-Key", "sk-cfproxy-other")
	response, err = http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("other placeholder: status %d", response.StatusCode)
	}
}

func TestKeyProxyRefusesRequestsWithoutThisSandboxsPlaceholder(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("reached the provider: %s", r.URL)
	}))
	defer upstream.Close()
	address, route := keyProxyFor(t, upstream)
	for _, c := range []struct {
		path, header, value string
		status              int
	}{
		{"/claude/v1/messages", "", "", http.StatusForbidden},
		{"/claude/v1/messages", "X-Api-Key", "sk-ant-api03-cfproxy-other", http.StatusForbidden},
		{"/claude/v1/messages", "Authorization", route.placeholder, http.StatusForbidden},
		// Another agent's path, which this sandbox's proxy does not serve.
		{"/codex/v1/responses", "Authorization", "Bearer " + route.placeholder, http.StatusNotFound},
		// No agent's path: only with a placeholder of this sandbox.
		{"/v1/messages", "X-Api-Key", "sk-ant-api03-cfproxy-other", http.StatusNotFound},
		{"/v1/messages", "", "", http.StatusNotFound},
	} {
		request, _ := http.NewRequest(http.MethodPost, address+c.path, nil)
		if c.header != "" {
			request.Header.Set(c.header, c.value)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != c.status {
			t.Errorf("%s %s=%q: %d, want %d", c.path, c.header, c.value, response.StatusCode, c.status)
		}
	}
}

func TestKeyProxyStreamsAnswers(t *testing.T) {
	release := make(chan struct{})
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: message_start\n\n")
		w.(http.Flusher).Flush()
		<-release
		fmt.Fprint(w, "event: message_stop\n\n")
	}))
	defer upstream.Close()
	defer close(release)
	address, route := keyProxyFor(t, upstream)
	request, _ := http.NewRequest(http.MethodPost, address+"/claude/v1/messages", nil)
	request.Header.Set("X-Api-Key", route.placeholder)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	line := make(chan string, 1)
	go func() {
		text, _ := bufio.NewReader(response.Body).ReadString('\n')
		line <- text
	}()
	select {
	case text := <-line:
		if text != "event: message_start\n" {
			t.Fatalf("got %q", text)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the first event did not arrive before the answer ended")
	}
}

// Codex opens its Responses connection as a WebSocket first.
func TestKeyProxyPassesWebSocketUpgrades(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "websocket" || r.Header.Get("Authorization") != "Bearer sk-ant-api03-real" {
			http.Error(w, "no upgrade", http.StatusBadRequest)
			return
		}
		connection, buffered, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer connection.Close()
		fmt.Fprint(buffered, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		buffered.Flush()
		text, _ := buffered.ReadString('\n')
		fmt.Fprint(buffered, "echo "+text)
		buffered.Flush()
	}))
	upstream.EnableHTTP2 = false
	defer upstream.Close()
	address, route := keyProxyFor(t, upstream)
	connection, err := net.Dial("tcp", strings.TrimPrefix(address, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	connection.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(connection, "GET /claude/v1/responses HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nAuthorization: Bearer %s\r\n\r\n", route.placeholder)
	reader := bufio.NewReader(connection)
	response, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status %d", response.StatusCode)
	}
	fmt.Fprint(connection, "hello\n")
	if text, _ := reader.ReadString('\n'); text != "echo hello\n" {
		t.Fatalf("got %q", text)
	}
}

func TestKeyProxyRoutesOnlyKeysItMayKeep(t *testing.T) {
	keys := map[string]string{"claude": "sk-ant-api03-key", "codex": "sk-openai", "dsh": "sk-deepseek", "opencode": "sk-or"}
	// OpenCode's key, of no provider named, stays out.
	keys["antigravity"] = "AIza-gemini"
	routes, err := keyProxyRoutes([]string{"claude", "codex", "dsh", "opencode", "antigravity"}, keys, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) != 4 || routes["claude"].upstream.Host != "api.anthropic.com" || routes["codex"].upstream.Host != "api.openai.com" ||
		routes["dsh"].upstream.String() != "https://api.deepseek.com" ||
		routes["antigravity"].upstream.String() != "https://generativelanguage.googleapis.com" {
		t.Fatalf("routes %+v", routes)
	}
	if p := routes["claude"].placeholder; !strings.HasPrefix(p, "sk-ant-api03-cfproxy-") || len(p) < 60 {
		t.Fatalf("claude placeholder %q", p)
	}
	if p := routes["codex"].placeholder; !strings.HasPrefix(p, "sk-cfproxy-") || p == keys["codex"] {
		t.Fatalf("codex placeholder %q", p)
	}
	// A subscription token, and a key the config keeps in the sandbox, go in.
	keys["claude"] = "sk-ant-oat01-token"
	routes, _ = keyProxyRoutes([]string{"claude", "codex"}, keys, map[string]bool{"codex": true}, nil)
	if len(routes) != 0 {
		t.Fatalf("routes %+v", routes)
	}
}

func TestKeyProxyRoutesFollowTheConfigsProviderAndEndpoint(t *testing.T) {
	keys := map[string]string{"dsh": "sk-cluster", "opencode": "sk-or"}
	endpoints := map[string]config.Endpoint{
		"dsh":      {BaseURL: "http://llm.cluster:8000/v1"},
		"opencode": {Provider: "openrouter"},
	}
	routes, err := keyProxyRoutes([]string{"dsh", "opencode"}, keys, nil, endpoints)
	if err != nil {
		t.Fatal(err)
	}
	if routes["dsh"].upstream.String() != "http://llm.cluster:8000/v1" || routes["opencode"].upstream.String() != "https://openrouter.ai/api/v1" {
		t.Fatalf("routes %+v", routes)
	}
	// A provider the proxy does not carry: the key goes into the sandbox.
	endpoints["opencode"] = config.Endpoint{Provider: "google"}
	if routes, _ = keyProxyRoutes([]string{"opencode"}, keys, nil, endpoints); len(routes) != 0 {
		t.Fatalf("routes %+v", routes)
	}
	// An endpoint of the user's own wins over the provider's own URL.
	endpoints["opencode"] = config.Endpoint{Provider: "openai", BaseURL: "https://gateway.example.org/openai/v1"}
	if routes, _ = keyProxyRoutes([]string{"opencode"}, keys, nil, endpoints); routes["opencode"].upstream.Host != "gateway.example.org" {
		t.Fatalf("routes %+v", routes)
	}
}

func TestKeyProxyRoutesCopilotsProviderKeysButNotItsGitHubToken(t *testing.T) {
	keys := map[string]string{"copilot": "sk-provider"}
	for provider, want := range map[string]string{
		"openai":     "https://api.openai.com/v1",
		"anthropic":  "https://api.anthropic.com",
		"openrouter": "https://openrouter.ai/api/v1",
	} {
		routes, err := keyProxyRoutes([]string{"copilot"}, keys, nil, map[string]config.Endpoint{"copilot": {Provider: provider}})
		if err != nil || routes["copilot"].upstream.String() != want {
			t.Errorf("%s: %+v, %v", provider, routes, err)
		}
	}
	routes, _ := keyProxyRoutes([]string{"copilot"}, keys, nil, map[string]config.Endpoint{"copilot": {BaseURL: "http://llm.cluster:8000/v1"}})
	if routes["copilot"].upstream.String() != "http://llm.cluster:8000/v1" {
		t.Fatalf("base_url: %+v", routes)
	}
	// A GitHub token: Copilot trades it for tokens of its own, so it goes in.
	keys["copilot"] = "github_pat_token"
	if routes, _ = keyProxyRoutes([]string{"copilot"}, keys, nil, nil); len(routes) != 0 {
		t.Fatalf("token: %+v", routes)
	}
}

// Pi: the proxy stands for OpenRouter's /api, where its Claude models take
// Anthropic's API and the others OpenAI's under /api/v1.
func TestKeyProxyRoutesPisProviderKeys(t *testing.T) {
	keys := map[string]string{"pi": "sk-provider"}
	for provider, want := range map[string]string{
		"anthropic":  "https://api.anthropic.com",
		"openai":     "https://api.openai.com/v1",
		"openrouter": "https://openrouter.ai/api",
		"deepseek":   "https://api.deepseek.com",
		"google":     "https://generativelanguage.googleapis.com/v1beta",
	} {
		routes, err := keyProxyRoutes([]string{"pi"}, keys, nil, map[string]config.Endpoint{"pi": {Provider: provider}})
		if err != nil || routes["pi"].upstream.String() != want {
			t.Errorf("%s: %+v, %v", provider, routes, err)
		}
	}
	// Without a provider, the key's provider is unknown: no route.
	if routes, _ := keyProxyRoutes([]string{"pi"}, keys, nil, nil); len(routes) != 0 {
		t.Fatalf("no provider: %+v", routes)
	}
}

func TestKeyProxyKeepsTheUpstreamsPathAndKnowsThePlaceholderElsewhere(t *testing.T) {
	got := make(chan string, 2)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.URL.Path + " " + r.Header.Get("Authorization")
	}))
	defer upstream.Close()
	target, _ := url.Parse(upstream.URL + "/api/v1/")
	route := keyRoute{upstream: target, key: "sk-real", placeholder: "sk-cfproxy-run"}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	proxy := startKeyProxy(listener, map[string]keyRoute{"dsh": route}, "", func(string) {})
	defer proxy.Close()
	for path, want := range map[string]string{
		"/dsh/chat/completions": "/api/v1/chat/completions Bearer sk-real",
		// dsh's web tools keep only the origin of their base URL.
		"/v1/tools/search": "/api/v1/v1/tools/search Bearer sk-real",
	} {
		request, _ := http.NewRequest(http.MethodPost, "http://"+listener.Addr().String()+path, strings.NewReader("{}"))
		request.Header.Set("Authorization", "Bearer "+route.placeholder)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if seen := <-got; seen != want {
			t.Errorf("%s: upstream got %q, want %q", path, seen, want)
		}
	}
	// Elsewhere without the placeholder: no agent to find.
	response, err := http.Post("http://"+listener.Addr().String()+"/v1/tools/search", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("status %d", response.StatusCode)
	}
}

func TestWorkerKeepsTheKeyAndGivesThePlaceholder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a shell script as the engine")
	}
	for _, c := range []struct {
		name, labels, key string
		proxied           bool
	}{
		{"key", `{"codeflower.key-proxy":"1"}`, "sk-ant-api03-secret-key", true},
		{"older image", `{}`, "sk-ant-api03-secret-key", false},
		{"subscription token", `{"codeflower.key-proxy":"1"}`, "sk-ant-oat01-secret-token", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			directory := t.TempDir()
			t.Setenv("XDG_RUNTIME_DIR", directory)
			state := filepath.Join(directory, "project")
			if err := os.MkdirAll(state, 0o700); err != nil {
				t.Fatal(err)
			}
			out := filepath.Join(directory, "out")
			// The engine notes what the sandbox would get and whether the proxy's socket is there.
			engine := filepath.Join(directory, "apptainer")
			script := "#!/bin/sh\n[ \"$1\" = inspect ] && { echo '{\"data\":{\"attributes\":{\"labels\":" + c.labels + "}}}'; exit 0; }\n" +
				"env | grep '^APPTAINERENV_' | sort > " + out + "\necho \"$@\" >> " + out + "\n" +
				"for a in \"$@\"; do case $a in *:/codeflower-net) ls \"${a%:/codeflower-net}\" >> " + out + ";; esac; done\n"
			if err := os.WriteFile(engine, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			stderr := new(strings.Builder)
			worker := Worker{
				Agent: "claude", Task: "t1", TaskAttempt: 1,
				Engine:  EngineStatus{Name: EngineApptainer, Executable: engine},
				Image:   filepath.Join(directory, "image.sif"),
				State:   state,
				APIKeys: map[string]string{"claude": c.key},
				Stdout:  io.Discard, Stderr: stderr,
			}
			if code, err := worker.Run(context.Background(), nil); code != 0 || err != nil {
				t.Fatalf("run: %d, %v", code, err)
			}
			data, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			seen := string(data)
			if strings.Contains(seen, c.key) != !c.proxied {
				t.Fatalf("the key reached the sandbox: %v, want %v:\n%s", strings.Contains(seen, c.key), !c.proxied, seen)
			}
			for _, want := range []string{
				`APPTAINERENV_CODEFLOWER_API_KEYS={"claude":"sk-ant-api03-cfproxy-`,
				`APPTAINERENV_CODEFLOWER_KEY_PROXY=["claude"]`,
				"APPTAINERENV_CODEFLOWER_KEY_SOCKET=/codeflower-net/provider.sock\n",
				":/codeflower-net",
				"\nprovider.sock\n",
			} {
				if strings.Contains(seen, want) != c.proxied {
					t.Errorf("%q in what the sandbox got: %v, want %v:\n%s", want, !c.proxied, c.proxied, seen)
				}
			}
			banner := "kept outside the sandbox"
			if !c.proxied {
				banner = "in the sandbox where the agent can read it"
			}
			if !strings.Contains(stderr.String(), banner) {
				t.Errorf("banner: %s", stderr)
			}
			// The proxy's folder goes with the run.
			if entries, _ := filepath.Glob(filepath.Join(directory, netDirectoryPrefix+"*")); len(entries) > 0 {
				t.Errorf("left %v", entries)
			}
		})
	}
}

func TestWorkerGivesTheEndpointAndNoKeyToAnOlderImage(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a shell script as the engine")
	}
	for _, c := range []struct {
		name, labels, banner string
		current              bool
	}{
		{"current image", `{"codeflower.key-proxy":"1"}`, "kept outside the sandbox, for OpenCode (openrouter)", true},
		{"older image", `{}`, "endpoint from the config not used for OpenCode: this image is older", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			directory := t.TempDir()
			t.Setenv("XDG_RUNTIME_DIR", directory)
			state := filepath.Join(directory, "project")
			if err := os.MkdirAll(state, 0o700); err != nil {
				t.Fatal(err)
			}
			out := filepath.Join(directory, "out")
			engine := filepath.Join(directory, "apptainer")
			script := "#!/bin/sh\n[ \"$1\" = inspect ] && { echo '{\"data\":{\"attributes\":{\"labels\":" + c.labels + "}}}'; exit 0; }\n" +
				"env | grep '^APPTAINERENV_' | sort > " + out + "\n"
			if err := os.WriteFile(engine, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			stderr := new(strings.Builder)
			worker := Worker{
				Agent: "opencode", Task: "t1", TaskAttempt: 1,
				Engine:    EngineStatus{Name: EngineApptainer, Executable: engine},
				Image:     filepath.Join(directory, "image.sif"),
				State:     state,
				APIKeys:   map[string]string{"opencode": "sk-or-secret"},
				Endpoints: map[string]config.Endpoint{"opencode": {Provider: "openrouter"}},
				Stdout:    io.Discard, Stderr: stderr,
			}
			if code, err := worker.Run(context.Background(), nil); code != 0 || err != nil {
				t.Fatalf("run: %d, %v", code, err)
			}
			data, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			seen := string(data)
			if strings.Contains(seen, "sk-or-secret") {
				t.Fatalf("the key reached the sandbox:\n%s", seen)
			}
			for _, want := range []string{
				`APPTAINERENV_CODEFLOWER_AGENT_ENDPOINTS={"opencode":{"provider":"openrouter"}}`,
				`APPTAINERENV_CODEFLOWER_API_KEYS={"opencode":"sk-cfproxy-`,
				`APPTAINERENV_CODEFLOWER_KEY_PROXY=["opencode"]`,
			} {
				if strings.Contains(seen, want) != c.current {
					t.Errorf("%q in what the sandbox got: %v, want %v:\n%s", want, !c.current, c.current, seen)
				}
			}
			if !strings.Contains(stderr.String(), c.banner) {
				t.Errorf("banner: %s", stderr)
			}
		})
	}
}

// The agents whose telemetry the config allows reach the bridge, which turns
// it off for the others.
func TestWorkerGivesTheAgentsWhoseTelemetryTheConfigAllows(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a shell script as the engine")
	}
	for _, allowed := range [][]string{nil, {"antigravity"}} {
		directory := t.TempDir()
		t.Setenv("XDG_RUNTIME_DIR", directory)
		t.Setenv("CODEFLOWER_AGENTS_DIR", filepath.Join(directory, "agents"))
		state := filepath.Join(directory, "project")
		if err := os.MkdirAll(state, 0o700); err != nil {
			t.Fatal(err)
		}
		out := filepath.Join(directory, "out")
		engine := filepath.Join(directory, "apptainer")
		script := "#!/bin/sh\n[ \"$1\" = inspect ] && { echo '{\"data\":{\"attributes\":{\"labels\":{}}}}'; exit 0; }\n" +
			"env | grep '^APPTAINERENV_' | sort > " + out + "\n"
		if err := os.WriteFile(engine, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		worker := Worker{
			Agent: "codex", Task: "t1", TaskAttempt: 1,
			Engine:    EngineStatus{Name: EngineApptainer, Executable: engine},
			Image:     filepath.Join(directory, "image.sif"),
			State:     state,
			Telemetry: allowed,
			Stdout:    io.Discard, Stderr: io.Discard,
		}
		if code, err := worker.Run(context.Background(), nil); code != 0 || err != nil {
			t.Fatalf("run: %d, %v", code, err)
		}
		data, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		has := strings.Contains(string(data), `APPTAINERENV_CODEFLOWER_AGENT_TELEMETRY=["antigravity"]`)
		if has != (allowed != nil) || allowed == nil && strings.Contains(string(data), "TELEMETRY") {
			t.Fatalf("telemetry %v; the sandbox got:\n%s", allowed, data)
		}
	}
}
