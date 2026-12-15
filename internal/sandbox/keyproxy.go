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
	"codeflower-app/internal/config"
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
func keyProxyRoutes(agentIDs []string, keys map[string]string, keep map[string]bool, endpoints map[string]config.Endpoint) (map[string]keyRoute, error) {
	routes := map[string]keyRoute{}
	for _, id := range agentIDs {
		key := keys[id]
		if key == "" || keep[id] || IsSubscriptionToken(id, key) {
			continue
		}
		address, own := keyProxyUpstream(id, endpoints[id])
		if address == "" {
			continue
		}
		upstream, err := url.Parse(address)
		if err != nil || upstream.Host == "" || !(upstream.Scheme == "https" || own && upstream.Scheme == "http") {
			return nil, fmt.Errorf("agent %s: key proxy upstream %q is not an https URL", id, address)
		}
		placeholder, err := newPlaceholder(id)
		if err != nil {
			return nil, err
		}
		routes[id] = keyRoute{upstream: upstream, key: key, placeholder: placeholder}
	}
	return routes, nil
}

// keyProxyUpstream is where the proxy sends an agent's requests: the config's
// endpoint of the user's own (own, which may be plain http, as a model on the
// cluster often is), else the provider the config names, else the agent's
// one provider. "" when the proxy does not carry the key: a provider it does
// not know, or an agent of many providers without one named.
func keyProxyUpstream(id string, endpoint config.Endpoint) (address string, own bool) {
	descriptor, ok := agents.Get(id)
	switch {
	case !ok:
		return "", false
	case endpoint.BaseURL != "":
		return endpoint.BaseURL, true
	case endpoint.Provider != "":
		return descriptor.KeyProxy.Providers[endpoint.Provider], false
	case descriptor.Endpoint.Provider:
		return "", false
	}
	return descriptor.KeyProxy.Upstream, false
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
	path := strings.TrimPrefix(r.URL.Path, "/")
	agent, rest, _ := strings.Cut(path, "/")
	route, ok := h.routes[agent]
	if _, named := agents.Get(agent); !ok && !named {
		// A request outside the agent's path, from a part of the agent that
		// keeps only the origin of its base URL (dsh's web tools add /v1/tools
		// to it): the placeholder it carries names the agent, whose provider
		// alone it may reach.
		for _, candidate := range h.routes {
			if carries(r, candidate.placeholder) != "" {
				route, rest, ok = candidate, path, true
				break
			}
		}
	}
	if !ok {
		http.Error(w, "codeflower key proxy: no such agent", http.StatusNotFound)
		return
	}
	// Which header the agent sends its key in, which gets the key in turn.
	header := carries(r, route.placeholder)
	if header == "" {
		http.Error(w, "codeflower key proxy: the request does not carry this sandbox's key", http.StatusForbidden)
		return
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(request *httputil.ProxyRequest) {
			request.Out.URL = &url.URL{
				Scheme:   route.upstream.Scheme,
				Host:     route.upstream.Host,
				Path:     strings.TrimSuffix(route.upstream.Path, "/") + "/" + rest,
				RawQuery: request.In.URL.RawQuery,
			}
			request.Out.Host = ""
			for _, name := range keyHeaders {
				request.Out.Header.Del(name)
			}
			if header == "Authorization" {
				request.Out.Header.Set("Authorization", "Bearer "+route.key)
			} else {
				request.Out.Header.Set(header, route.key)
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

// keyHeaders are the headers agents send their key in: Anthropic's, Google's
// (Antigravity's Gemini API key) and a bearer token. None of them leaves the
// proxy as the agent sent it.
var keyHeaders = []string{"X-Api-Key", "X-Goog-Api-Key", "Authorization"}

// carries is the header in which r carries placeholder, or "".
func carries(r *http.Request, placeholder string) string {
	switch {
	case same(r.Header.Get("X-Api-Key"), placeholder):
		return "X-Api-Key"
	case same(r.Header.Get("X-Goog-Api-Key"), placeholder):
		return "X-Goog-Api-Key"
	case same(r.Header.Get("Authorization"), "Bearer "+placeholder):
		return "Authorization"
	}
	return ""
}

func same(got, want string) bool {
	return got != "" && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}
