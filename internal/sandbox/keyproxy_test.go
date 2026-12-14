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
		{"/codex/v1/responses", "Authorization", "Bearer " + route.placeholder, http.StatusNotFound},
		{"/v1/messages", "X-Api-Key", route.placeholder, http.StatusNotFound},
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
	keys := map[string]string{"claude": "sk-ant-api03-key", "codex": "sk-openai", "dsh": "sk-deepseek"}
	routes, err := keyProxyRoutes([]string{"claude", "codex", "dsh", "opencode"}, keys, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) != 2 || routes["claude"].upstream.Host != "api.anthropic.com" || routes["codex"].upstream.Host != "api.openai.com" {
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
	routes, _ = keyProxyRoutes([]string{"claude", "codex"}, keys, map[string]bool{"codex": true})
	if len(routes) != 0 {
		t.Fatalf("routes %+v", routes)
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
				banner = "stored in the project"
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
