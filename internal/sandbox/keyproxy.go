package sandbox

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"codeflower-app/internal/agents"
)

// The key proxy keeps the agents' API keys out of the sandbox. The bridge
// stores a placeholder in the agent's files instead of the key, and points the
// agent at the app (CODEFLOWER_KEY_PROXY): each request must carry the
// placeholder, which the proxy replaces with the key on its way to the agent's
// one provider. A prompt injection that reads the agent's files or
// environment finds only the placeholder, which works nowhere else and only
// while the sandbox runs.
//
//	agent ── http://127.0.0.1:<port>/<agent>/… ── bridge's forwarder ──┬─ <net folder>/provider.sock  (Linux, Apptainer)
//	                                                                   └─ host.docker.internal:<port> (Docker, Podman in a VM)
//	app: key proxy ── placeholder → key ── https://<provider>/…
const (
	// KeyProxyLabel marks an image whose bridge takes CODEFLOWER_KEY_PROXY.
	KeyProxyLabel = "codeflower.key-proxy"
	keySocket     = "provider.sock"
	// KeyProxyVariable lists the agents whose keys the app keeps, as JSON.
	KeyProxyVariable   = "CODEFLOWER_KEY_PROXY"
	keySocketVariable  = "CODEFLOWER_KEY_SOCKET"
	keyAddressVariable = "CODEFLOWER_KEY_ADDRESS"
)

// keyRoute is one agent's way to its provider.
type keyRoute struct {
	upstream    *url.URL
	key         string
	placeholder string
}

// keyProxy serves the routes on one listener, for as long as a sandbox runs.
type keyProxy struct {
	listener net.Listener
	server   *http.Server
	// directory is removed on Close when the proxy made it (an open network);
	// an isolated sandbox's gateway removes its own.
	directory string
	done      sync.WaitGroup
}

// keyProxyRoutes are the routes for the agents the sandbox runs that have a
// key from the config and a provider the proxy knows, unless the config turns
// the proxy off for them (keep). A Claude subscription token stays in the
// sandbox: Anthropic does not allow others to route requests with one.
func keyProxyRoutes(agentIDs []string, keys map[string]string, keep map[string]bool) (map[string]keyRoute, error) {
	routes := map[string]keyRoute{}
	for _, id := range agentIDs {
		key := keys[id]
		if key == "" || keep[id] || IsSubscriptionToken(id, key) {
			continue
		}
		descriptor, ok := agents.Get(id)
		if !ok || descriptor.KeyProxy.Upstream == "" {
			continue
		}
		upstream, err := url.Parse(descriptor.KeyProxy.Upstream)
		if err != nil || upstream.Scheme != "https" || upstream.Host == "" {
			return nil, fmt.Errorf("agent %s: key proxy upstream %q is not an https URL", id, descriptor.KeyProxy.Upstream)
		}
		placeholder, err := newPlaceholder(id)
		if err != nil {
			return nil, err
		}
		routes[id] = keyRoute{upstream: upstream, key: key, placeholder: placeholder}
	}
	return routes, nil
}

// IsSubscriptionToken is whether key is a Claude subscription token
// (`claude setup-token`), which the bridge stores as CLAUDE_CODE_OAUTH_TOKEN.
func IsSubscriptionToken(agent, key string) bool {
	return agent == "claude" && strings.HasPrefix(key, "sk-ant-oat")
}

// newPlaceholder looks like the agent's keys, so that the bridge and the agent
// treat it as one: Claude's must not look like a subscription token.
func newPlaceholder(agent string) (string, error) {
	bytes := make([]byte, 24)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	prefix := "sk-cfproxy-"
	if agent == "claude" {
		prefix = "sk-ant-api03-cfproxy-"
	}
	return prefix + hex.EncodeToString(bytes), nil
}

// keyProxyListener is where the sandbox reaches the proxy: a socket in
// directory when the engine shares sockets with the app, else a port on the
// app's loopback, which Docker Desktop and Podman's VM reach under a name of
// their own. It returns the variables that tell the bridge.
func keyProxyListener(engine, directory string) (net.Listener, map[string]string, error) {
	if engine == EngineApptainer || runtime.GOOS == "linux" {
		path := filepath.Join(directory, keySocket)
		listener, err := net.Listen("unix", path)
		if err != nil {
			return nil, nil, fmt.Errorf("could not start the key proxy: %w", err)
		}
		if err := os.Chmod(path, 0o600); err != nil {
			listener.Close()
			return nil, nil, err
		}
		return listener, map[string]string{keySocketVariable: ContainerNet + "/" + keySocket}, nil
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, nil, fmt.Errorf("could not start the key proxy: %w", err)
	}
	host := "host.docker.internal"
	if engine == EnginePodman {
		host = "host.containers.internal"
	}
	port := listener.Addr().(*net.TCPAddr).Port
	return listener, map[string]string{keyAddressVariable: net.JoinHostPort(host, strconv.Itoa(port))}, nil
}

// startKeyProxy serves routes on listener.
func startKeyProxy(listener net.Listener, routes map[string]keyRoute, directory string, log func(string)) *keyProxy {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// The node's own proxy, as the egress proxy uses it.
	transport.Proxy = http.ProxyFromEnvironment
	handler := &keyProxyHandler{routes: routes, transport: transport, log: log}
	p := &keyProxy{listener: listener, directory: directory, server: &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 30 * time.Second,
		// Errors of the sandbox's clients are theirs to report.
		ErrorLog: nil,
	}}
	p.done.Add(1)
	go func() {
		defer p.done.Done()
		_ = p.server.Serve(listener)
	}()
	return p
}

// Close stops the proxy and its connections, and removes its folder when it
// made it.
func (p *keyProxy) Close() {
	_ = p.server.Close()
	p.done.Wait()
	if p.directory != "" {
		_ = os.RemoveAll(p.directory)
	}
}

// keyProxyEnvironment tells the bridge which agents' keys the app keeps.
func keyProxyEnvironment(values map[string]string, routes map[string]keyRoute, listen map[string]string) {
	ids := make([]string, 0, len(routes))
	for id := range routes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	data, _ := json.Marshal(ids)
	values[KeyProxyVariable] = string(data)
	for name, value := range listen {
		values[name] = value
	}
}

type keyProxyHandler struct {
	routes    map[string]keyRoute
	transport http.RoundTripper
	log       func(string)
}

func (h *keyProxyHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	agent, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	route, ok := h.routes[agent]
	if !ok {
		http.Error(w, "codeflower key proxy: no such agent", http.StatusNotFound)
		return
	}
	// Which header the agent sends its key in, which gets the key in turn.
	header := ""
	switch {
	case same(r.Header.Get("X-Api-Key"), route.placeholder):
		header = "X-Api-Key"
	case same(r.Header.Get("Authorization"), "Bearer "+route.placeholder):
		header = "Authorization"
	}
	if header == "" {
		http.Error(w, "codeflower key proxy: the request does not carry this sandbox's key", http.StatusForbidden)
		return
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(request *httputil.ProxyRequest) {
			request.Out.URL = &url.URL{
				Scheme:   route.upstream.Scheme,
				Host:     route.upstream.Host,
				Path:     "/" + rest,
				RawQuery: request.In.URL.RawQuery,
			}
			request.Out.Host = ""
			request.Out.Header.Del("X-Api-Key")
			request.Out.Header.Del("Authorization")
			if header == "Authorization" {
				request.Out.Header.Set("Authorization", "Bearer "+route.key)
			} else {
				request.Out.Header.Set("X-Api-Key", route.key)
			}
		},
		Transport: h.transport,
		// Streamed answers (server-sent events) arrive as they come.
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			if !errors.Is(err, context.Canceled) {
				h.log(fmt.Sprintf("key proxy: could not reach %s: %v", route.upstream.Host, err))
			}
			http.Error(w, "codeflower key proxy: could not reach "+route.upstream.Host, http.StatusBadGateway)
		},
	}
	proxy.ServeHTTP(w, r)
}

func same(got, want string) bool {
	return got != "" && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}
