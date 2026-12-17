package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"codeflower-app/internal/config"
	"codeflower-app/internal/jobs"
	"codeflower-app/internal/sandbox"
)

func fsSub(files fs.FS, dir string) (fs.FS, error) {
	return fs.Sub(files, dir)
}

const maxLogLines = 400

// The connection line has its own copy button; the log does not repeat the
// token. Lines carry it plainly (token=…, the page link's key=…) and URL-encoded
// (token%3D… in the bridge's link to this client).
var tokenPattern = regexp.MustCompile(`(?i)(token|key)(=|%3D)[^&\s"'<>]+`)

// redact removes a worker's token from a line of text: by value when known,
// and by the pattern above for anything that looks like one.
func redact(line, token string) string {
	if token != "" {
		line = strings.ReplaceAll(line, token, "…")
		line = strings.ReplaceAll(line, url.QueryEscape(token), "…")
	}
	return tokenPattern.ReplaceAllString(line, "$1$2…")
}

// Where a worker in the list comes from.
const (
	// sourceStarted: a sandbox this client started and stops when it quits.
	sourceStarted = "started"
	// sourceAdded: a worker running elsewhere, added by its codeflower:// line.
	sourceAdded = "added"
	// sourceLocal: a sandbox started on this computer outside this client,
	// found through its run's registration; it is listed while it runs.
	sourceLocal = "local"
)

// worker is a sandbox the client started, or one running elsewhere that the
// user added by its address.
type worker struct {
	ID      string   `json:"id"`
	Source  string   `json:"source"`
	Engine  string   `json:"engine"`
	Project string   `json:"project"`
	State   string   `json:"state"`
	Inputs  []string `json:"inputs"`
	Outputs []string `json:"outputs"`
	Code    []string `json:"code"`
	Skills  []string `json:"skills"`
	// Allowlist is the file of allowed hosts when the network is isolated.
	Allowlist string    `json:"allowlist,omitempty"`
	Started   time.Time `json:"started"`
	// Kind of a local sandbox's run: worker, run or task (which has no chat).
	Kind string `json:"kind,omitempty"`
	// NoTunnel: a local sandbox run with --no-tunnel, which paired browsers
	// neither see nor use.
	NoTunnel bool `json:"noTunnel,omitempty"`

	mu sync.Mutex
	// address is the worker's host:port, safe to show.
	address string
	// name is the one the user gave it in the list (an added one's is remembered).
	name string
	// label names the sandbox: its project's name, when the client knows it.
	label string
	// engineName and image are what a started sandbox runs, as ListImages names it.
	engineName string
	image      string
	// status of a started worker: starting, ready, stopping, stopped, failed;
	// of an added one: connecting, ready, unreachable, unauthorized; of a
	// local one: starting, ready, unreachable, stopping, or task.
	status string
	url    string
	// connection holds the token; it never leaves the client.
	connection *sandbox.Connection
	// token is the one a started sandbox was given, kept out of its log.
	token    string
	relays   relays
	err      string
	code     int
	out      console
	activity *activity
	// fetchPlugins runs the plugin fetch run for a sandbox the client started;
	// fetching is set while one runs.
	fetchPlugins func(ctx context.Context, agent string) ([]sandbox.PluginFetchResult, error)
	fetching     bool
	cancel       context.CancelFunc
	done         chan struct{}
	// moved wakes an added worker's watcher when its address or token changes.
	moved chan struct{}
	// run is how a local sandbox registered, and watching its watchers' context.
	run      *sandbox.Running
	watching context.Context
}

type workerView struct {
	*worker
	Address  string   `json:"address,omitempty"`
	Name     string   `json:"name,omitempty"`
	Label    string   `json:"label"`
	Status   string   `json:"status"`
	URL      string   `json:"url,omitempty"`
	Error    string   `json:"error,omitempty"`
	ExitCode int      `json:"exitCode"`
	Log      []string `json:"log"`
	// LastOutput is when the sandbox last printed anything.
	LastOutput time.Time `json:"lastOutput,omitzero"`
	// Progress is the image download's, while the sandbox waits for one.
	Progress *sandbox.PullProgress `json:"progress,omitempty"`
	Activity *activity             `json:"activity,omitempty"`
	// Relays counts the pages connected to the worker through this client.
	Relays int `json:"relays"`
	// Quitting: what the worker does while the client quits (asked, done,
	// unsupported, stopped).
	Quitting string `json:"quitting,omitempty"`
}

func (w *worker) view() workerView {
	relays := w.relays.count()
	w.mu.Lock()
	defer w.mu.Unlock()
	return workerView{
		worker: w, Address: w.address, Name: w.name, Label: w.label, Status: w.status, URL: w.url, Error: w.err, ExitCode: w.code,
		Log: w.out.view(w.redact), LastOutput: w.out.last, Progress: w.out.progressView(), Activity: w.activity, Relays: relays,
	}
}

// activity is what the sandbox's agents do, as its bridge reports at /status:
// how many chats work or wait for the user, and whether a window (VS Code, a
// page) is connected.
type activity struct {
	Connected bool `json:"connected"`
	// Clients counts the connected windows, and MultiClient says they attach
	// side by side instead of taking the sandbox over (both missing from older
	// bridges).
	Clients     *int           `json:"clients,omitempty"`
	MultiClient bool           `json:"multiClient,omitempty"`
	Working     int            `json:"working"`
	Waiting     int            `json:"waiting"`
	Chats       []chatActivity `json:"chats"`
	// Agents: whether each runs, and its account and totals.
	Agents []agentActivity `json:"agents"`
	// WrapUp: the chats were asked to wrap up (missing from older bridges).
	WrapUp *wrapUpActivity `json:"wrapUp,omitempty"`
	// Ended lists the turns that ended in the last minute, and Turns counts
	// all that ended (both missing from older bridges).
	Ended []endedTurn `json:"ended,omitempty"`
	Turns *int        `json:"turns,omitempty"`
	// Versions are those of the sandbox's parts (missing from older bridges).
	Versions *sandboxVersions `json:"versions,omitempty"`
}

// sandboxVersions are the versions of a sandbox's parts, as its bridge
// reports them: the app that started it, its image, and what the image has.
type sandboxVersions struct {
	// App is the release of the app that started the sandbox, which may be
	// another computer's (a batch job's) than the client's.
	App string `json:"app,omitempty"`
	// Image is the image's release, and ImageRef what it was started as.
	Image    string `json:"image,omitempty"`
	ImageRef string `json:"imageRef,omitempty"`
	// Page is the codeflower-ui release of the page the image serves
	// (--server), and Storyteller the report library's.
	Page        string `json:"page,omitempty"`
	Storyteller string `json:"storyteller,omitempty"`
	// Agents are the agents' own releases, by agent (claude: Claude Code).
	Agents map[string]string `json:"agents,omitempty"`
}

// wrapUpActivity is the bridge's latest wrap-up: why (time, quit), whether
// its chats are still at it (running, done), and how many were asked.
type wrapUpActivity struct {
	Reason string `json:"reason"`
	State  string `json:"state"`
	Chats  int    `json:"chats"`
}

// agentActivity is one agent of the sandbox at /status: whether it runs, and
// its usage.
type agentActivity struct {
	ID      string `json:"id"`
	Running bool   `json:"running"`
	Usage   *usage `json:"usage,omitempty"`
}

// usage is an agent's login, its subscription quota, and the tokens and
// cost of the sandbox so far.
type usage struct {
	Auth struct {
		Kind  string `json:"kind"`
		Plan  string `json:"plan,omitempty"`
		Label string `json:"label,omitempty"`
	} `json:"auth"`
	Limits []usageLimit `json:"limits"`
	// The agent's cost is its own estimate at API prices (Claude Code).
	CostEstimate bool `json:"costEstimate"`
	Totals       struct {
		Tokens struct {
			Input       int64 `json:"inputTokens"`
			Output      int64 `json:"outputTokens"`
			CachedRead  int64 `json:"cachedReadTokens"`
			CachedWrite int64 `json:"cachedWriteTokens"`
			Total       int64 `json:"totalTokens"`
		} `json:"tokens"`
		Cost *struct {
			Amount   float64 `json:"amount"`
			Currency string  `json:"currency"`
		} `json:"cost,omitempty"`
	} `json:"totals"`
}

type usageLimit struct {
	ID          string   `json:"id"`
	Label       string   `json:"label"`
	UsedPercent *float64 `json:"usedPercent"`
	ResetsAt    *string  `json:"resetsAt"`
	Status      string   `json:"status,omitempty"`
}

type chatActivity struct {
	Key   string `json:"key"`
	Title string `json:"title"`
	// State is working or waiting; WaitingFor is plan, permission, question or
	// browser (the agent handed its browser to the user).
	State      string `json:"state"`
	WaitingFor string `json:"waitingFor,omitempty"`
	// Turn is false for a chat working with no turn running, e.g. on a
	// background command; older bridges leave it out.
	Turn *bool `json:"turn,omitempty"`
}

const activityInterval = 3 * time.Second

// watchActivity polls the worker's bridge until ctx ends, with the
// connection the worker has at each poll (an added worker's token can change).
// The token stays here; the page only gets the counts and titles. polled, if
// set, gets each poll's activity (nil when the bridge did not answer).
func (w *worker) watchActivity(ctx context.Context, polled func(*activity)) {
	ticker := time.NewTicker(activityInterval)
	defer ticker.Stop()
	defer func() {
		w.mu.Lock()
		w.activity = nil
		w.mu.Unlock()
	}()
	for {
		w.mu.Lock()
		connection := w.connection
		w.mu.Unlock()
		var current *activity
		err := errors.New("no connection")
		if connection != nil {
			current, err = fetchActivity(ctx, connection.Client(2*time.Second), connection.BridgeURL("/status"), connection.Token)
		}
		w.mu.Lock()
		if w.connection != connection {
			// It moved meanwhile: ask the new address instead.
			w.mu.Unlock()
			continue
		}
		if err != nil || ctx.Err() != nil {
			// A stopped sandbox reports nothing.
			current = nil
		}
		w.activity = current
		if w.Source == sourceLocal && ctx.Err() == nil && w.status != "stopping" {
			// The run is listed until it ends; meanwhile its bridge answers or not.
			if err == nil {
				w.status, w.err = "ready", ""
			} else {
				w.status = "unreachable"
			}
		}
		if w.Source == sourceAdded && ctx.Err() == nil {
			// An added worker's status is whether its bridge answers.
			switch {
			case err == nil:
				w.status, w.err = "ready", ""
			case errors.Is(err, errUnauthorized):
				w.status, w.err = "unauthorized", "The worker refused its token; edit it, or add its current line again."
			default:
				w.status, w.err = "unreachable", ""
			}
		}
		w.mu.Unlock()
		if polled != nil && ctx.Err() == nil {
			polled(current)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-w.moved:
		}
	}
}

var errUnauthorized = errors.New("the sandbox refused the token")

func fetchActivity(ctx context.Context, client *http.Client, url, token string) (*activity, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusUnauthorized {
		return nil, errUnauthorized
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the sandbox answered %s", response.Status)
	}
	var current activity
	if err := json.NewDecoder(response.Body).Decode(&current); err != nil {
		return nil, err
	}
	if current.Chats == nil {
		current.Chats = []chatActivity{}
	}
	return &current, nil
}

// workerSessions lists a worker's chats through its bridge's /sessions,
// which opens no window and so takes the worker over from none.
func (s *Server) workerSessions(w http.ResponseWriter, r *http.Request) {
	item := s.find(r.PathValue("id"))
	if item == nil {
		writeError(w, http.StatusNotFound, errors.New("no such sandbox"))
		return
	}
	item.mu.Lock()
	connection := item.connection
	item.mu.Unlock()
	if connection == nil {
		writeError(w, http.StatusConflict, errors.New("the sandbox is not running"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, connection.BridgeURL("/sessions"), nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	request.Header.Set("Authorization", "Bearer "+connection.Token)
	// Straight to the bridge, as the relay goes, not through a cluster's proxy.
	response, err := connection.Client(0).Do(request)
	if err != nil {
		writeError(w, http.StatusBadGateway, errors.New("the sandbox did not answer"))
		return
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		writeError(w, http.StatusNotImplemented, errors.New("this sandbox is older than listing chats here; update it"))
		return
	case http.StatusUnauthorized:
		writeError(w, http.StatusBadGateway, errUnauthorized)
		return
	default:
		writeError(w, http.StatusBadGateway, fmt.Errorf("the sandbox answered %s", response.Status))
		return
	}
	var listing struct {
		Sessions []json.RawMessage `json:"sessions"`
	}
	if err := json.NewDecoder(response.Body).Decode(&listing); err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	if listing.Sessions == nil {
		listing.Sessions = []json.RawMessage{}
	}
	writeJSON(w, http.StatusOK, listing)
}

func slicesClone(lines []string) []string {
	return append([]string(nil), lines...)
}

// Write collects the sandbox's output as log lines.
func (w *worker) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.out.write(data, w.redact)
	return len(data), nil
}

// PullProgress takes the image download's progress, for the page's bar.
func (w *worker) PullProgress(progress sandbox.PullProgress) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.out.setProgress(progress)
}

func (w *worker) redact(line string) string { return redact(line, w.token) }

func (w *worker) appendLine(line string) {
	w.out.flush(w.redact)
	w.out.add(w.redact(line))
	w.out.last = time.Now()
}

func (w *worker) setStatus(status string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.status = status
}

type startRequest struct {
	Inputs  []string `json:"inputs"`
	Outputs []string `json:"outputs"`
	Code    []string `json:"code"`
	Skills  []string `json:"skills"`
	Project string   `json:"project"`
	Engine  string   `json:"engine"`
	Image   string   `json:"image"`
	// ImageTag picks a build of the published image instead of Image.
	ImageTag string `json:"imageTag"`
	// IsolateNetwork limits the sandbox to its agents' services and the
	// project's allowlist.
	IsolateNetwork bool `json:"isolateNetwork"`
}

// withConfigSkills puts the config's always-mounted skills folders before the
// chosen ones, leaving out any the user chose as well.
func withConfigSkills(loaded *config.Config, chosen []string) []string {
	same := func(a, b string) bool {
		resolve := func(path string) string {
			if absolute, err := filepath.Abs(path); err == nil {
				path = absolute
			}
			if real, err := filepath.EvalSymlinks(path); err == nil {
				path = real
			}
			return path
		}
		return resolve(a) == resolve(b)
	}
	folders, _ := loaded.SkillFolders()
	var result []string
	for _, folder := range folders {
		if !slices.ContainsFunc(chosen, func(other string) bool { return same(folder, other) }) {
			result = append(result, folder)
		}
	}
	return append(result, chosen...)
}

var projectName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

func (s *Server) startWorker(w http.ResponseWriter, r *http.Request) {
	if s.options.ConnectOnly {
		writeError(w, http.StatusForbidden, errors.New("this client only connects to sandboxes running elsewhere"))
		return
	}
	var request startRequest
	if err := readJSON(r, &request); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	request.Project = strings.TrimSpace(request.Project)
	if request.Project == "" {
		request.Project = "default"
	}
	if !projectName.MatchString(request.Project) {
		writeError(w, http.StatusBadRequest, errors.New("the project name may use letters, digits, '.', '-' and '_'"))
		return
	}
	state := filepath.Join(s.options.ProjectsDirectory, request.Project)

	s.mu.Lock()
	for _, other := range s.workers {
		view := other.view()
		if other.State == state && (view.Status == "starting" || view.Status == "ready") {
			s.mu.Unlock()
			writeError(w, http.StatusConflict, fmt.Errorf("project %q is already running; stop it first or choose another project name", request.Project))
			return
		}
	}
	s.mu.Unlock()

	loaded, err := config.Load(s.options.ConfigDirectory)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	// The project's own agents' settings take the place of the config's.
	if loaded, err = sandbox.ProjectConfig(loaded, state); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	sandbox.SetImageDir(loaded.ImageDirectory())
	sandbox.SetAgentSettings(loaded.AgentsDirectory(), loaded.InstallAgents)
	apiKeys, err := loaded.APIKeys()
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	images, err := loaded.ImageGeneration()
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	binds, err := sandbox.Folders{
		Inputs: request.Inputs, Outputs: request.Outputs, Code: request.Code,
		Skills: withConfigSkills(loaded, request.Skills),
	}.Binds(nil)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if folder := loaded.IconsFolder(); folder != "" {
		bind, err := sandbox.IconsBind(folder)
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		binds = append(binds, bind)
	}

	named, err := s.image(request.Image, request.ImageTag)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	engine, err := sandbox.ChooseEngine(s.detectEngines(r.Context()), request.Engine, named)
	if err != nil {
		// No engine can run sandboxes here: say how to install or fix one.
		problem := noEngine{Error: err.Error(), Guide: sandbox.Guide()}
		if engine.Installed {
			problem.Error, problem.Fix = engine.Problem, engine.Fix
		}
		writeJSON(w, http.StatusPreconditionFailed, problem)
		return
	}
	image, err := sandbox.ResolveImage(named, engine.Name)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if request.IsolateNetwork {
		if err := sandbox.IsolationProblem(engine.Name); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
	}
	// The published image is downloaded when the sandbox starts, with its log.
	if err := sandbox.CheckImage(r.Context(), engine, named); err != nil && (!sandbox.IsPublished(named) || !errors.Is(err, sandbox.ErrNoImage)) {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	created := !sandbox.ProjectExists(state)
	state, err = sandbox.PrepareState(state)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	var env string
	if dir := loaded.EnvDirectory(); dir != "" {
		if env, err = sandbox.PrepareEnv(sandbox.EnvFolder(dir, state), state); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
	}
	_, workspace, err := sandbox.ChooseWorkspace(state, env, created, loaded.WorkspaceDirectory(), "")
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	var isolation *sandbox.Isolation
	if request.IsolateNetwork {
		allowlist, err := sandbox.PrepareAllowlist(sandbox.DefaultAllowlist(state))
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		isolation = &sandbox.Isolation{Allowlist: allowlist}
	}
	jobSettings, err := jobs.Setup(loaded, "")
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	s.settings.save(Settings{
		Inputs: request.Inputs, Outputs: request.Outputs, Code: request.Code,
		Skills: request.Skills, Project: request.Project, Engine: request.Engine, Image: request.Image, ImageTag: request.ImageTag,
		IsolateNetwork: request.IsolateNetwork,
	})

	ctx, cancel := context.WithCancel(context.Background())
	run := sandbox.Worker{
		Token:  sandbox.NewToken(),
		Engine: engine, Image: image, State: state, ProjectsDir: s.options.ProjectsDirectory, Env: env, Workspace: workspace, Binds: binds,
		Isolation: isolation, APIKeys: apiKeys, KeepKeysInSandbox: loaded.KeysInSandbox(), ProjectKeys: loaded.ProjectKeys(), Endpoints: loaded.Endpoints(), Telemetry: loaded.Telemetry(), Images: images, MCPServers: loaded.MCPServers(),
		Plugins: loaded.AllPlugins(), Jobs: jobSettings, NoChatMessages: loaded.ChatMessagesOff(),
	}
	item := &worker{
		ID:      sandbox.NewInstanceID()[:8],
		Source:  sourceStarted,
		label:   request.Project,
		Engine:  engine.Label,
		Project: request.Project,
		State:   state,
		Inputs:  nonNil(request.Inputs),
		Outputs: nonNil(request.Outputs),
		Code:    nonNil(request.Code),
		Skills:  nonNil(request.Skills),
		Started: time.Now(),
		status:  "starting",
		cancel:  cancel,
		done:    make(chan struct{}),
		token:   run.Token,

		engineName: engine.Name,
		image:      image,
	}
	run.Stdout, run.Stderr = item, item
	// The page's Fetch now, for a sandbox without the network: the same image
	// and project, briefly with it, for one agent.
	item.fetchPlugins = func(ctx context.Context, agent string) ([]sandbox.PluginFetchResult, error) {
		fetch := run
		fetch.Agent = agent
		fetch.Stdout = nil
		return fetch.FetchPlugins(ctx)
	}
	item.appendLine(fmt.Sprintf("Starting the sandbox of %s with %s (%s)…", request.Project, engine.Label, image))
	if isolation != nil {
		item.Allowlist = isolation.Allowlist
		hosts := append(sandbox.ProviderHostsOf(sandbox.Agents), sandbox.MCPHosts(loaded.MCPServers())...)
		item.appendLine(fmt.Sprintf("Network isolated: only %s and the hosts in %s", strings.Join(hosts, ", "), isolation.Allowlist))
	}
	s.mu.Lock()
	s.workers[item.ID] = item
	s.order = append(s.order, item.ID)
	s.mu.Unlock()
	fmt.Fprintf(s.options.Log, "Starting a sandbox for project %s\n", request.Project)

	go func() {
		defer close(item.done)
		watching, stopWatching := context.WithCancel(ctx)
		code, err := 1, error(nil)
		if sandbox.IsPublished(named) {
			err = sandbox.EnsureImage(ctx, engine, named, item)
			item.mu.Lock()
			item.out.progress = nil
			item.mu.Unlock()
			if err == nil {
				// The download names an Apptainer file after its release.
				run.Image, err = sandbox.ResolveImage(named, engine.Name)
				item.mu.Lock()
				item.image = run.Image
				item.mu.Unlock()
			}
		}
		if err == nil {
			code, err = run.Run(ctx, func(connection sandbox.Connection) {
				item.mu.Lock()
				item.url = connection.URL
				item.connection = &connection
				if item.status == "starting" {
					item.status = "ready"
				}
				item.mu.Unlock()
				go item.watchActivity(watching, s.noticesFor(item))
			})
		}
		stopWatching()
		item.mu.Lock()
		defer item.mu.Unlock()
		item.out.flush(item.redact)
		item.url = ""
		item.connection = nil
		item.code = code
		switch {
		case err != nil && item.status == "stopping" && ctx.Err() != nil:
			// Stopped while the image was downloading.
			item.status = "stopped"
		case err != nil:
			item.status, item.err = "failed", err.Error()
		case item.status == "stopping" || code == 0:
			item.status = "stopped"
		default:
			item.status, item.err = "failed", fmt.Sprintf("The sandbox stopped unexpectedly (exit status %d). See its log.", code)
		}
	}()
	writeJSON(w, http.StatusOK, item.view())
}

// noEngine is the answer to a start where no engine can run sandboxes: the
// problem, and the steps that fix it or the guide to install one.
type noEngine struct {
	Error string               `json:"error"`
	Fix   []sandbox.Step       `json:"fix,omitempty"`
	Guide sandbox.InstallGuide `json:"guide"`
}

func (s *Server) listWorkers(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	views := make([]workerView, 0, len(s.order))
	for index := len(s.order) - 1; index >= 0; index-- {
		view := s.workers[s.order[index]].view()
		if s.quitting != nil {
			view.Quitting = s.quitting.Workers[view.ID]
		}
		views = append(views, view)
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, views)
}

func (s *Server) find(id string) *worker {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.workers[id]
}

func (s *Server) stopWorker(w http.ResponseWriter, r *http.Request) {
	item := s.find(r.PathValue("id"))
	if item == nil {
		writeError(w, http.StatusNotFound, errors.New("no such sandbox"))
		return
	}
	if item.Source == sourceAdded {
		writeError(w, http.StatusConflict, errors.New("this sandbox runs elsewhere; stop it where it was started, or remove it from the list"))
		return
	}
	if item.Source == sourceLocal {
		// Its run stops it, as Ctrl+C in its terminal would, and the list
		// drops it once the run has ended.
		if err := item.run.Stop(); err != nil {
			writeError(w, http.StatusConflict, err)
			return
		}
		item.mu.Lock()
		item.status = "stopping"
		item.mu.Unlock()
		item.relays.closeAll()
		writeJSON(w, http.StatusOK, item.view())
		return
	}
	item.stop()
	writeJSON(w, http.StatusOK, item.view())
}

// fetchWorkerPlugins runs the plugin fetch run of an agent (?agent=) for a
// sandbox the client started, whose bridge then lists the plugins as fetched;
// the agent picks them up when it restarts. Answers {results}.
func (s *Server) fetchWorkerPlugins(w http.ResponseWriter, r *http.Request) {
	item := s.find(r.PathValue("id"))
	if item == nil {
		writeError(w, http.StatusNotFound, errors.New("no such sandbox"))
		return
	}
	agent := r.URL.Query().Get("agent")
	if !sandbox.HasPlugins(agent) {
		writeError(w, http.StatusBadRequest, fmt.Errorf("%s has no plugins in code flower", sandbox.AgentLabel(agent)))
		return
	}
	item.mu.Lock()
	fetch, busy := item.fetchPlugins, item.fetching
	if fetch != nil && !busy {
		item.fetching = true
	}
	item.mu.Unlock()
	switch {
	case fetch == nil:
		writeError(w, http.StatusConflict, errors.New("this sandbox was not started here: run `codeflower plugins fetch` "+
			"for its project where it was started, then restart the agent"))
		return
	case busy:
		writeError(w, http.StatusConflict, errors.New("the plugins are being fetched already"))
		return
	}
	defer func() {
		item.mu.Lock()
		item.fetching = false
		item.mu.Unlock()
	}()
	logLine := func(line string) {
		item.mu.Lock()
		defer item.mu.Unlock()
		item.appendLine(line)
	}
	logLine("Fetching plugins…")
	results, err := fetch(r.Context(), agent)
	for _, result := range results {
		what := result.Plugin
		if what == "" {
			what = "catalog " + result.Catalog
		}
		if result.Error != "" {
			logLine(fmt.Sprintf("Plugin %s: %s", what, result.Error))
		} else {
			logLine(fmt.Sprintf("Plugin %s fetched", what))
		}
	}
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	if results == nil {
		results = []sandbox.PluginFetchResult{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}

// stop stops a sandbox the client started and closes the pages relayed to it.
func (w *worker) stop() {
	w.mu.Lock()
	if w.status == "starting" || w.status == "ready" {
		w.status = "stopping"
		w.appendLine("Stopping…")
	}
	w.mu.Unlock()
	w.cancel()
	w.relays.closeAll()
}

func (s *Server) forgetWorker(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	item := s.find(id)
	if item == nil {
		writeError(w, http.StatusNotFound, errors.New("no such sandbox"))
		return
	}
	if item.Source == sourceLocal {
		writeError(w, http.StatusConflict, errors.New("this sandbox runs on this computer and is listed while it runs; stop it to remove it"))
		return
	}
	if item.Source == sourceAdded {
		// Stops watching it; the worker itself runs on.
		item.cancel()
	}
	select {
	case <-item.done:
	default:
		writeError(w, http.StatusConflict, errors.New("stop the sandbox first"))
		return
	}
	item.relays.closeAll()
	s.mu.Lock()
	delete(s.workers, id)
	s.order = removeString(s.order, id)
	s.saveAdded()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func removeString(values []string, value string) []string {
	result := values[:0]
	for _, item := range values {
		if item != value {
			result = append(result, item)
		}
	}
	return result
}

// stopAll stops every sandbox it started and waits for them (at most 30 s),
// stops watching the added ones, and closes every relay.
func (s *Server) stopAll() {
	s.mu.Lock()
	items := make([]*worker, 0, len(s.workers))
	started := 0
	for _, item := range s.workers {
		items = append(items, item)
		if item.Source == sourceStarted {
			started++
		}
	}
	s.mu.Unlock()
	go s.stopPulls()
	if started > 0 {
		fmt.Fprintf(s.options.Log, "Stopping %d sandbox(es)…\n", started)
	}
	deadline := time.After(30 * time.Second)
	for _, item := range items {
		item.cancel()
		item.relays.closeAll()
	}
	for _, item := range items {
		select {
		case <-item.done:
		case <-deadline:
			return
		}
	}
}

func nonNil(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

// Settings are the choices the window remembers between runs.
type Settings struct {
	Inputs  []string `json:"inputs"`
	Outputs []string `json:"outputs"`
	Code    []string `json:"code"`
	Skills  []string `json:"skills"`
	Project string   `json:"project,omitempty"`
	Engine  string   `json:"engine,omitempty"`
	Image   string   `json:"image,omitempty"`
	// ImageTag is the version of the published image (empty: the app's, DefaultImageTag).
	ImageTag string `json:"imageTag,omitempty"`

	IsolateNetwork bool `json:"isolateNetwork,omitempty"`
}

type settingsStore struct {
	path string
}

func newSettingsStore() *settingsStore {
	dir, err := os.UserConfigDir()
	if err != nil {
		return &settingsStore{}
	}
	return &settingsStore{path: filepath.Join(dir, "codeflower", "app.json")}
}

// SavedImage is the sandbox image the window starts sandboxes with, as its
// settings name it (empty for the app's release), for `codeflower images`.
func SavedImage() (string, error) {
	settings := newSettingsStore().load()
	if settings.ImageTag == "" {
		return settings.Image, nil
	}
	return sandbox.PublishedImage(settings.ImageTag)
}

func (store *settingsStore) load() Settings {
	var settings Settings
	if store.path == "" {
		return settings
	}
	if data, err := os.ReadFile(store.path); err == nil {
		_ = json.Unmarshal(data, &settings)
		// Versions before multiple folders saved one input and one output.
		var single struct{ Input, Output string }
		if json.Unmarshal(data, &single) == nil {
			if settings.Inputs == nil && single.Input != "" {
				settings.Inputs = []string{single.Input}
			}
			if settings.Outputs == nil && single.Output != "" {
				settings.Outputs = []string{single.Output}
			}
		}
	}
	settings.Inputs, settings.Outputs, settings.Code = nonNil(settings.Inputs), nonNil(settings.Outputs), nonNil(settings.Code)
	settings.Skills = nonNil(settings.Skills)
	return settings
}

func (store *settingsStore) save(settings Settings) {
	if store.path == "" {
		return
	}
	data, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(store.path), 0o700); err != nil {
		return
	}
	_ = os.WriteFile(store.path, append(data, '\n'), 0o600)
}
