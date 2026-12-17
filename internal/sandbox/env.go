package sandbox

import (
	"encoding/json"
	"path/filepath"
	"strings"

	"codeflower-app/internal/agents"
)

// AppVersion is the app's release, which it gives the sandboxes it starts
// (CODEFLOWER_APP_VERSION); the command line sets it.
var AppVersion = "dev"

// ContainerEnvironment keeps every tool's state, logins, and installs in the
// project, so they survive restarts and every worker of the project sees them.
func ContainerEnvironment() map[string]string {
	state := ContainerState
	env := state + "/env"
	cache := state + "/cache"
	values := map[string]string{
		"HOME":                    state + "/home",
		"CODEFLOWER_SESSIONS_DIR": state + "/sessions",
		"CODEFLOWER_RUN_DIR":      state + "/run",
		"CODEFLOWER_WORKSPACE":    state + "/workspace",
		"VIRTUAL_ENV":             env + "/venv",
		"CONDA_ENVS_DIRS":         env + "/conda",
		"CONDA_PKGS_DIRS":         cache + "/conda-pkgs",
		"UV_CACHE_DIR":            cache + "/uv",
		"PIP_CACHE_DIR":           cache + "/pip",
		"NPM_CONFIG_PREFIX":       env + "/npm",
		"NPM_CONFIG_CACHE":        cache + "/npm",
		"CARGO_HOME":              env + "/cargo",
		// One R library per R version (R expands %v): packages built for
		// another version do not load. renv's cache holds what renv projects
		// link to, so it is part of the environment, not a cache.
		"R_LIBS_USER":      env + "/R/%v",
		"RENV_PATHS_CACHE": env + "/R/renv-cache",
		"R_USER_CACHE_DIR": cache + "/R",
		// Copilot's cache (settings and lock files): the image's
		// COPILOT_PKG_CACHE_HOME holds its unpacked program, read-only.
		"COPILOT_CACHE_HOME": cache + "/copilot",
		// No display in the sandbox: figures are written to files.
		"MPLBACKEND": "Agg",
		"CODEFLOWER_PREPEND_PATH": strings.Join(
			[]string{env + "/venv/bin", env + "/npm/bin", env + "/cargo/bin"}, ":"),
	}
	// The host's clock, not UTC (the image has tzdata).
	if zone := HostTimeZone(); zone != "" {
		values["TZ"] = zone
	}
	// Each agent's home (CLAUDE_CONFIG_DIR, CODEX_HOME, DSH_HOME, …), from its descriptor.
	for _, descriptor := range agents.All() {
		values[descriptor.Home.Variable] = state + "/" + descriptor.Home.Path
	}
	return values
}

// WorkerSettings describe one worker for the bridge inside the sandbox.
type WorkerSettings struct {
	Agent         string
	InstanceID    string
	Token         string
	ListenHost    string
	AdvertiseHost string
	Port          int
	HostState     string
	// ProjectsDir is Worker.ProjectsDir.
	ProjectsDir string
	// HostWorkspace is the workspace folder, when it is not in HostState.
	HostWorkspace string
	Engine        string
	SlurmJobID    string
	AppPID        int
	// Binds are listed for VS Code, which shows them next to the workspace.
	Binds []Bind
}

type mountInfo struct {
	Target   string `json:"target"`
	Source   string `json:"source"`
	Given    string `json:"given,omitempty"`
	ReadOnly bool   `json:"readOnly"`
}

// WorkerEnvironment is the full environment the bridge starts with.
func WorkerEnvironment(settings WorkerSettings) map[string]string {
	values := ContainerEnvironment()
	// The one agent of a task, a terminal UI or a fetch run; a worker for
	// windows runs them all.
	if settings.Agent != "" {
		values["CODEFLOWER_AGENT"] = settings.Agent
	}
	values["CODEFLOWER_INSTANCE_ID"] = settings.InstanceID
	values["CODEFLOWER_TOKEN"] = settings.Token
	values["CODEFLOWER_CONNECTION_FILE"] = ContainerState + "/instances/" + settings.InstanceID + ".json"
	values["CODEFLOWER_LISTEN_HOST"] = settings.ListenHost
	values["CODEFLOWER_ADVERTISE_HOST"] = settings.AdvertiseHost
	values["CODEFLOWER_PORT"] = itoa(settings.Port)
	values["CODEFLOWER_APP_PID"] = itoa(settings.AppPID)
	// Shown in VS Code next to the worker.
	values["CODEFLOWER_HOST_STATE"] = settings.HostState
	// What the user's codeflower commands call the project, for the agent to
	// give them (`codeflower projects export ARG`).
	if settings.HostState != "" {
		values["CODEFLOWER_PROJECT"] = filepath.Base(settings.HostState)
		values["CODEFLOWER_PROJECT_ARG"] = ProjectArgument(settings.HostState, settings.ProjectsDir)
	}
	// The workspace's own folder, when it is not HostState/workspace.
	if settings.HostWorkspace != "" {
		values["CODEFLOWER_HOST_WORKSPACE"] = settings.HostWorkspace
	}
	values["CODEFLOWER_ENGINE"] = settings.Engine
	mounts := make([]mountInfo, 0, len(settings.Binds))
	for _, bind := range settings.Binds {
		mounts = append(mounts, mountInfo{Target: bind.Target, Source: bind.Source, Given: bind.Given, ReadOnly: bind.ReadOnly})
	}
	if encoded, err := json.Marshal(mounts); err == nil {
		values["CODEFLOWER_MOUNTS"] = string(encoded)
	}
	if settings.SlurmJobID != "" {
		values["CODEFLOWER_SLURM_JOB_ID"] = settings.SlurmJobID
	}
	return values
}

// ProjectArgument is what `codeflower projects` commands take for the
// project in state: its name when it is in projectsDir (the folder they list
// without --projects-dir), else its folder.
func ProjectArgument(state, projectsDir string) string {
	if projectsDir != "" && sameFolder(filepath.Dir(state), projectsDir) {
		return filepath.Base(state)
	}
	return state
}
