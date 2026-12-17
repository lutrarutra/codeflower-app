// Package config reads the app's persistent settings: config.yaml in the
// config directory (default ~/.codeflower), and the skills folder next to it.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"codeflower-app/internal/agents"
)

// FileName is the config file in the config directory.
const FileName = "config.yaml"

// SkillsFolder is mounted read-only in every sandbox when it exists in the
// config directory.
const SkillsFolder = "skills"

// IconsFolder is the user's icon gallery in the config directory, mounted
// read-write in every sandbox so all projects share it.
const IconsFolder = "icons"

// ImageProviders are the services `images:` may name, with their API host.
var ImageProviders = map[string]string{
	"openai": "api.openai.com",
	"google": "generativelanguage.googleapis.com",
}

// Agent holds the defaults for one agent.
type Agent struct {
	// Model: the model `codeflower task` asks the agent for, as the agent
	// names it; the task stops when the agent has no such model.
	Model string `yaml:"model"`
	// Effort: the reasoning effort `codeflower task` asks for (the agent's
	// thought level, e.g. low, medium or high).
	Effort string `yaml:"effort"`
	// Options: other settings of the agent for `codeflower task`, by the ids
	// the agent gives them (as with `--option ID=VALUE`).
	Options map[string]string `yaml:"options"`
	// APIKey: the agent's API key, written here. Set at most one of api_key,
	// api_key_env and api_key_file; config.yaml must then not be readable by
	// other users. A subscription login in the project is kept. For Copilot
	// without provider or base_url, a fine-grained GitHub token with the
	// Copilot Requests permission (not a classic ghp_ one), which goes into
	// the sandbox, where the agent can read it.
	APIKey string `yaml:"api_key"`
	// APIKeyEnv: the environment variable on this computer that holds the
	// agent's API key.
	APIKeyEnv string `yaml:"api_key_env"`
	// APIKeyFile: a file on this computer that holds the agent's API key.
	APIKeyFile string `yaml:"api_key_file"`
	// KeyProxy: false puts the API key into the sandbox, in the agent's files
	// or environment, where the agent can read it. By default the app keeps it
	// and adds it to the agent's requests (a Claude subscription token, and a
	// key for an OpenCode provider the proxy does not know, always go into the
	// sandbox).
	KeyProxy *bool `yaml:"key_proxy"`
	// Provider: for OpenCode, which of its providers the key is for, by
	// OpenCode's name (openrouter, anthropic, openai, deepseek, opencode, …), or
	// a name of your own with base_url. For Copilot: openai, anthropic or
	// openrouter, whose models it offers next to GitHub's. For Pi: anthropic,
	// openai, openrouter, deepseek or google (a key of another provider goes
	// into pi itself: Sign in…), or a name of your own with base_url.
	Provider string `yaml:"provider"`
	// BaseURL: an OpenAI-compatible endpoint of your own (vLLM, Open WebUI,
	// LiteLLM, …), for dsh, OpenCode, Copilot and Pi, such as https://llm.example.org/v1.
	// The key, if any, is for it.
	BaseURL string `yaml:"base_url"`
	// Models: the endpoint's models to offer; without them, those its
	// GET /models lists when the sandbox starts. For Copilot also with
	// provider: without a GitHub sign-in, new chats start on the first.
	Models []string `yaml:"models"`
	// Telemetry: true lets an agent that sends its maker telemetry
	// (Antigravity, Copilot) do so; code flower turns it off otherwise. Some of
	// Antigravity's models from other makers need it on.
	Telemetry *bool `yaml:"telemetry"`

	// source is the file the entry's key and what it is for came from, when
	// not config.yaml: a project's settings (WithProjectAgents).
	source string
}

// keyed says whether the entry names a key or what a key is for.
func (a Agent) keyed() bool {
	return a.APIKey != "" || a.APIKeyEnv != "" || a.APIKeyFile != "" || a.KeyProxy != nil ||
		a.Provider != "" || a.BaseURL != "" || len(a.Models) > 0
}

// FromProject says whether the agent's key, and what it is for, come from a
// project's settings rather than config.yaml.
func (a Agent) FromProject() bool {
	return a.source != ""
}

// Endpoint is where an agent's key from the config is for, when the agent
// does not have one provider (agents.<id>.provider, base_url, models).
type Endpoint struct {
	Provider string   `json:"provider,omitempty"`
	BaseURL  string   `json:"baseURL,omitempty"`
	Models   []string `json:"models,omitempty"`
}

// Icons configures the icon gallery.
type Icons struct {
	// Folder replaces <config dir>/icons; "off" mounts no gallery.
	Folder string `yaml:"folder"`
}

// Images configures the image model codeflower-sketch generates icons with.
type Images struct {
	// Provider: openai or google. An isolated sandbox may reach its API.
	Provider string `yaml:"provider"`
	// Model replaces the provider's default model.
	Model string `yaml:"model"`
	// APIKey: the provider's API key, written here (at most one of api_key,
	// api_key_env and api_key_file).
	APIKey string `yaml:"api_key"`
	// APIKeyEnv: the environment variable on this computer that holds the key.
	APIKeyEnv string `yaml:"api_key_env"`
	// APIKeyFile: a file on this computer that holds the key.
	APIKeyFile string `yaml:"api_key_file"`
}

// ImageGeneration is a configured image model with its resolved key.
type ImageGeneration struct {
	Provider string
	Model    string
	Key      string
}

// Tunnel configures remote access through a code flower tunnel
// (`codeflower tunnel login`).
type Tunnel struct {
	// URL is the tunnel; the hosted one when empty.
	URL string `yaml:"url"`
	// EUOnly routes the tunnel only through EU datacenters. Unset until the
	// first `codeflower tunnel login` asks.
	EUOnly *bool `yaml:"eu_only"`
	// Hardened limits each paired browser to the workers chosen when pairing,
	// and runs the connector as a separate, confined process.
	Hardened bool `yaml:"hardened"`
	// Manage lets remote browsers browse folders, start sandboxes and forget
	// them; without it they use and stop existing sandboxes only.
	Manage bool `yaml:"manage"`
}

// Client configures codeflower client.
type Client struct {
	// ConnectOnly: never start sandboxes here, e.g. on a login node.
	ConnectOnly bool `yaml:"connect_only"`
	// WrapUpMinutes: how long quitting waits at most for the chats in the
	// client's sandboxes to wrap up (default 10).
	WrapUpMinutes int `yaml:"wrap_up_minutes"`
	// Tray: show an icon in the system tray or menu bar where there is one
	// (default true).
	Tray *bool `yaml:"tray"`
	// Notifications: tell the desktop when a chat waits for an answer or
	// ends its turn (default true).
	Notifications *bool `yaml:"notifications"`
}

// Config is the content of config.yaml; every field is optional.
type Config struct {
	// Engine: auto, docker, podman or apptainer, for the sandboxes the
	// command line starts when neither --engine nor $CODEFLOWER_ENGINE is set.
	Engine string `yaml:"engine"`
	// Image: the sandbox image (a Docker/Podman image name or an Apptainer
	// .sif file) for the sandboxes the command line starts when neither
	// --image nor $CODEFLOWER_IMAGE is set.
	Image string `yaml:"image"`
	// IsolateNetwork: start the command line's sandboxes as with
	// --isolate-network.
	IsolateNetwork *bool `yaml:"isolate_network"`
	// ChatMessages: whether the chats of a sandbox see what the others do
	// (codeflower-chat who), message each other (codeflower-chat send), and
	// hear when another chat edited a file they edit (default true). False
	// turns all of it off in the sandboxes started from now on.
	ChatMessages *bool `yaml:"chat_messages"`
	// ProjectsDir: the folder of projects started by name, when --projects-dir
	// is not given (default ~/codeflower/projects). ~ and $VARIABLES are
	// expanded in it, EnvDir and WorkspaceDir, and relative paths are in the config directory.
	ProjectsDir string `yaml:"projects_dir"`
	// EnvDir: a folder for what the projects can download or rebuild
	// (software environments, caches, the chats' browsers), e.g. on scratch,
	// when --env-dir is not given; each project gets a subfolder. Unset, they
	// stay in the project.
	EnvDir string `yaml:"env_dir"`
	// WorkspaceDir: a folder for the workspaces of new projects (the agent's
	// scripts, downloads, intermediate and processed data), e.g. on group
	// storage, when --workspace-dir is not given; each project gets a
	// subfolder. Unlike env_dir, it holds what cannot be made again, so not
	// on scratch that is cleaned up. A project keeps where its workspace is
	// in its settings: this only chooses for new projects (codeflower
	// projects move-workspace moves an existing one's). Unset, it is in the
	// project.
	WorkspaceDir string `yaml:"workspace_dir"`
	// ImageDir: the folder of the images the app downloads, when
	// $CODEFLOWER_IMAGE_DIR is not set (default ~/codeflower/images):
	// Apptainer's .sif files, and the copy (.tar) batch jobs' nodes load.
	// Set (here or in the variable), Podman also saves a copy of each build
	// of the published image it downloads there, and loads it instead of
	// downloading again, for machines whose Podman storage does not last
	// (per job on clusters).
	ImageDir string `yaml:"image_dir"`
	// AgentsDir: the folder of the agents the sandboxes run from outside the
	// image, when $CODEFLOWER_AGENTS_DIR is not set (default: agents next to
	// the image folder, ~/codeflower/agents). Each sandbox mounts it
	// read-only; the image's codeflower-agents installs into it (`codeflower
	// agents install`, or Install in a window). On a cluster, a folder the
	// login and compute nodes share.
	AgentsDir string `yaml:"agents_dir"`
	// InstallAgents: the agents to install with the image, by id (dsh,
	// claude, codex, opencode, copilot, antigravity, pi): `codeflower
	// pull` and each sandbox's start install the version the image needs,
	// as they do for every agent already in agents_dir. `codeflower agents
	// add` and `remove` change this list.
	InstallAgents []string `yaml:"install_agents"`
	// Skills: more folders of skills, mounted read-only in every sandbox
	// besides <config dir>/skills; relative paths are in the config directory.
	Skills []string `yaml:"skills"`
	// Agents: settings of each agent, by its id.
	Agents map[string]Agent `yaml:"agents"`
	Icons  Icons            `yaml:"icons"`
	Images Images           `yaml:"images"`
	Client Client           `yaml:"client"`
	Tunnel Tunnel           `yaml:"tunnel"`
	// MCP are the MCP servers given to the agent of every sandbox, by name.
	MCP map[string]MCPServer `yaml:"mcp_servers"`
	// Plugins are the agents' own plugins every sandbox gets, by agent id.
	Plugins map[string][]PluginEntry `yaml:"plugins"`
	// Jobs lets the agents ask the app to submit batch jobs, each run in a
	// sandbox of its own.
	Jobs Jobs `yaml:"jobs"`

	// Directory is the config directory; Path is the file, whether or not it exists.
	Directory string `yaml:"-"`
	Path      string `yaml:"-"`
}

// Directory returns the config directory: the explicit one, else
// $CODEFLOWER_CONFIG, else ~/.codeflower.
func Directory(explicit string) string {
	if explicit == "" {
		explicit = os.Getenv("CODEFLOWER_CONFIG")
	}
	if explicit != "" {
		return expandHome(explicit)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".codeflower")
}

// Load reads the config of a directory. A missing directory or file gives the
// defaults. Unknown keys are errors, so a typo is not silently ignored, and a
// file with an inline API key must not be readable by other users.
func Load(directory string) (*Config, error) {
	config := &Config{Directory: directory}
	if directory == "" {
		return config, nil
	}
	config.Path = filepath.Join(directory, FileName)
	data, err := os.ReadFile(config.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return config, nil
	}
	if err != nil {
		return nil, fmt.Errorf("could not read %s: %w", config.Path, err)
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(config); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: %w", config.Path, err)
	}
	if err := checkAgents(config.Agents); err != nil {
		return nil, fmt.Errorf("%s: %w", config.Path, err)
	}
	for _, name := range config.InstallAgents {
		if !knownAgent(name) {
			return nil, fmt.Errorf("%s: unknown agent %q under install_agents: use %s", config.Path, name, strings.Join(agents.IDs(), ", "))
		}
	}
	if provider := config.Images.Provider; provider != "" {
		if _, ok := ImageProviders[provider]; !ok {
			return nil, fmt.Errorf("%s: unknown provider %q under images: use openai or google", config.Path, provider)
		}
	} else if config.Images != (Images{}) {
		return nil, fmt.Errorf("%s: images: needs a provider (openai or google)", config.Path)
	}
	if err := config.checkMCP(); err != nil {
		return nil, err
	}
	if err := config.checkPlugins(); err != nil {
		return nil, err
	}
	if err := config.checkJobs(); err != nil {
		return nil, err
	}
	if config.hasInlineKey() || config.hasMCPSecrets() {
		if err := checkPrivate(config.Path, "an API key or MCP server env or headers"); err != nil {
			return nil, err
		}
	}
	return config, nil
}

// checkAgents checks the agents: entries of config.yaml or a project's settings.
func checkAgents(entries map[string]Agent) error {
	for name, entry := range entries {
		if !knownAgent(name) {
			return fmt.Errorf("unknown agent %q under agents: use %s", name, strings.Join(agents.IDs(), ", "))
		}
		if err := checkEndpoint(name, entry); err != nil {
			return err
		}
		if descriptor, _ := agents.Get(name); entry.Telemetry != nil && !descriptor.Telemetry {
			return fmt.Errorf("agents.%s.telemetry: %s has no telemetry for code flower to turn off", name, descriptor.Name)
		}
	}
	return nil
}

// WithProjectAgents is the config with a project's own agents: entries, from
// its settings file (path), which take the place of config.yaml's for that
// project. An entry that names a key or what a key is for (api_key,
// api_key_env, api_key_file, key_proxy, provider, base_url, models) brings
// all of these, so a project's key never goes to the endpoint config.yaml
// names, nor config.yaml's key to the project's endpoint; a relative
// api_key_file is next to the settings file. Its model, effort, options and
// telemetry each replace config.yaml's.
func (c *Config) WithProjectAgents(path string, project map[string]Agent) (*Config, error) {
	if len(project) == 0 {
		return c, nil
	}
	if err := checkAgents(project); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for _, entry := range project {
		if entry.APIKey != "" {
			if err := checkPrivate(path, "an API key"); err != nil {
				return nil, err
			}
			break
		}
	}
	merged := Config{}
	if c != nil {
		merged = *c
	}
	merged.Agents = maps.Clone(merged.Agents)
	if merged.Agents == nil {
		merged.Agents = map[string]Agent{}
	}
	for name, entry := range project {
		combined := merged.Agents[name]
		if entry.keyed() {
			combined.APIKey, combined.APIKeyEnv, combined.APIKeyFile = entry.APIKey, entry.APIKeyEnv, entry.APIKeyFile
			combined.KeyProxy = entry.KeyProxy
			combined.Provider, combined.BaseURL, combined.Models = entry.Provider, entry.BaseURL, entry.Models
			combined.source = path
		}
		if entry.Model != "" {
			combined.Model = entry.Model
		}
		if entry.Effort != "" {
			combined.Effort = entry.Effort
		}
		if len(entry.Options) > 0 {
			options := maps.Clone(combined.Options)
			if options == nil {
				options = map[string]string{}
			}
			maps.Copy(options, entry.Options)
			combined.Options = options
		}
		if entry.Telemetry != nil {
			combined.Telemetry = entry.Telemetry
		}
		merged.Agents[name] = combined
	}
	return &merged, nil
}

// checkEndpoint checks an agent's provider, base_url and models against what
// its descriptor says it takes.
func checkEndpoint(name string, entry Agent) error {
	descriptor, _ := agents.Get(name)
	if entry.Provider != "" && !descriptor.Endpoint.Provider {
		return fmt.Errorf("agents.%s.provider: %s has one provider", name, descriptor.Name)
	}
	if entry.Provider != "" && !providerName.MatchString(entry.Provider) {
		return fmt.Errorf("agents.%s.provider: %q is not a provider name (letters, digits, - and _)", name, entry.Provider)
	}
	// Copilot and Pi take a provider by its key alone only where the key proxy
	// knows its address; another needs its base_url.
	if (name == "copilot" || name == "pi") && entry.Provider != "" && entry.BaseURL == "" && descriptor.KeyProxy.Providers[entry.Provider] == "" {
		return fmt.Errorf("agents.%s.provider: %s knows %s; another provider needs its base_url", name, descriptor.Name,
			strings.Join(slices.Sorted(maps.Keys(descriptor.KeyProxy.Providers)), ", "))
	}
	if entry.BaseURL != "" {
		if !descriptor.Endpoint.BaseURL {
			return fmt.Errorf("agents.%s.base_url: %s takes no endpoint of your own", name, descriptor.Name)
		}
		parsed, err := url.Parse(strings.TrimSpace(entry.BaseURL))
		if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" || parsed.User != nil ||
			parsed.RawQuery != "" || parsed.Fragment != "" {
			return fmt.Errorf("agents.%s.base_url: %q is not an http(s) URL such as https://llm.example.org/v1", name, entry.BaseURL)
		}
	}
	// Copilot offers a provider's models only as listed (else all it serves),
	// and without a GitHub sign-in its new chats start on the first.
	if len(entry.Models) > 0 && entry.BaseURL == "" && !(name == "copilot" && entry.Provider != "") {
		return fmt.Errorf("agents.%s.models: only with base_url", name)
	}
	for _, model := range entry.Models {
		if strings.TrimSpace(model) == "" || strings.ContainsAny(model, "\r\n") {
			return fmt.Errorf("agents.%s.models: %q is not a model name", name, model)
		}
	}
	return nil
}

var providerName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

// Endpoints are the agents' endpoint settings, by agent: only those with one.
func (c *Config) Endpoints() map[string]Endpoint {
	endpoints := map[string]Endpoint{}
	if c == nil {
		return endpoints
	}
	for agent, entry := range c.Agents {
		if entry.Provider != "" || entry.BaseURL != "" {
			endpoints[agent] = entry.Endpoint()
		}
	}
	return endpoints
}

// ChatMessagesOff says whether the config turns chat messages off (chat_messages: false).
func (c *Config) ChatMessagesOff() bool {
	return c != nil && c.ChatMessages != nil && !*c.ChatMessages
}

// Telemetry are the agents whose telemetry the config allows, sorted.
func (c *Config) Telemetry() []string {
	var allowed []string
	if c == nil {
		return allowed
	}
	for agent, entry := range c.Agents {
		if entry.Telemetry != nil && *entry.Telemetry {
			allowed = append(allowed, agent)
		}
	}
	slices.Sort(allowed)
	return allowed
}

func knownAgent(name string) bool {
	_, ok := agents.Get(name)
	return ok
}

func (c *Config) hasInlineKey() bool {
	if c.Images.APIKey != "" {
		return true
	}
	for _, agent := range c.Agents {
		if agent.APIKey != "" {
			return true
		}
	}
	return false
}

// checkPrivate refuses a file holding secrets (what) that other users can
// read; Windows has no such mode.
func checkPrivate(path, what string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%s holds %s but can be read by other users: run chmod 600 %s", path, what, path)
	}
	return nil
}

// Agent returns the defaults of an agent, empty when it has none.
func (c *Config) Agent(name string) Agent {
	if c == nil {
		return Agent{}
	}
	return c.Agents[name]
}

// SkillFolders are the folders always mounted as skills: the config
// directory's skills folder when it exists, then the existing folders of the
// skills list. Listed folders that are missing are returned in missing.
func (c *Config) SkillFolders() (folders, missing []string) {
	if c == nil || c.Directory == "" {
		return nil, nil
	}
	own := filepath.Join(c.Directory, SkillsFolder)
	if info, err := os.Stat(own); err == nil && info.IsDir() {
		folders = append(folders, own)
	}
	for _, listed := range c.Skills {
		path := expandHome(listed)
		if !filepath.IsAbs(path) {
			path = filepath.Join(c.Directory, path)
		}
		if info, err := os.Stat(path); err != nil || !info.IsDir() {
			missing = append(missing, path)
			continue
		}
		folders = append(folders, path)
	}
	return folders, missing
}

// APIKey resolves the agent's API key; it is empty when none is configured.
func (c *Config) APIKey(agent string) (string, error) {
	entry := c.Agent(agent)
	path, directory := c.Path, c.Directory
	if entry.source != "" {
		path, directory = entry.source, filepath.Dir(entry.source)
	}
	key, err := resolveKey(path, directory, "agents."+agent, entry.APIKey, entry.APIKeyEnv, entry.APIKeyFile)
	if err == nil && IsGitHubToken(agent, entry.Endpoint()) && strings.HasPrefix(key, "ghp_") {
		return "", fmt.Errorf("%s: agents.%s: Copilot does not take a classic GitHub token (ghp_): "+
			"make a fine-grained one with the Copilot Requests permission at https://github.com/settings/personal-access-tokens/new", path, agent)
	}
	return key, err
}

// IsGitHubToken is whether the agent's key, with that endpoint, is a GitHub
// token: Copilot's key when the config names no provider or base_url. It
// goes into the sandbox, where the agent can read it.
func IsGitHubToken(agent string, endpoint Endpoint) bool {
	return agent == "copilot" && endpoint.Provider == "" && endpoint.BaseURL == ""
}

// Endpoint is the entry's endpoint settings.
func (a Agent) Endpoint() Endpoint {
	return Endpoint{Provider: a.Provider, BaseURL: strings.TrimSpace(a.BaseURL), Models: a.Models}
}

// APIKeys are the API keys configured for the agents, by agent.
func (c *Config) APIKeys() (map[string]string, error) {
	keys := map[string]string{}
	if c == nil {
		return keys, nil
	}
	for agent := range c.Agents {
		key, err := c.APIKey(agent)
		if err != nil {
			return nil, err
		}
		if key != "" {
			keys[agent] = key
		}
	}
	return keys, nil
}

// ProjectKeys are the agents whose key, and what it is for, come from a
// project's settings rather than config.yaml (WithProjectAgents).
func (c *Config) ProjectKeys() map[string]bool {
	project := map[string]bool{}
	if c == nil {
		return project
	}
	for agent, entry := range c.Agents {
		if entry.FromProject() {
			project[agent] = true
		}
	}
	return project
}

// KeysInSandbox are the agents whose API key the config puts into the
// sandbox (key_proxy: false), by agent.
func (c *Config) KeysInSandbox() map[string]bool {
	keep := map[string]bool{}
	if c == nil {
		return keep
	}
	for agent, entry := range c.Agents {
		if entry.KeyProxy != nil && !*entry.KeyProxy {
			keep[agent] = true
		}
	}
	return keep
}

// IconsFolder is the icon gallery's folder on this computer, or "" when the
// config turns the gallery off.
func (c *Config) IconsFolder() string {
	if c == nil || c.Directory == "" || c.Icons.Folder == "off" {
		return ""
	}
	if c.Icons.Folder == "" {
		return filepath.Join(c.Directory, IconsFolder)
	}
	path := expandHome(c.Icons.Folder)
	if !filepath.IsAbs(path) {
		path = filepath.Join(c.Directory, path)
	}
	return path
}

// ImageGeneration is the configured image model, or nil when there is none.
func (c *Config) ImageGeneration() (*ImageGeneration, error) {
	if c == nil || c.Images.Provider == "" {
		return nil, nil
	}
	key, err := resolveKey(c.Path, c.Directory, "images", c.Images.APIKey, c.Images.APIKeyEnv, c.Images.APIKeyFile)
	if err != nil {
		return nil, err
	}
	if key == "" {
		return nil, fmt.Errorf("%s: images: needs one of api_key, api_key_env and api_key_file", c.Path)
	}
	return &ImageGeneration{Provider: c.Images.Provider, Model: c.Images.Model, Key: key}, nil
}

// resolveKey reads a key given inline, in a host environment variable, or in
// a private file (relative to directory); section names the entry of the file
// at path in errors.
func resolveKey(path, directory, section, inline, variable, file string) (string, error) {
	given := 0
	for _, set := range []bool{inline != "", variable != "", file != ""} {
		if set {
			given++
		}
	}
	switch {
	case given > 1:
		return "", fmt.Errorf("%s: %s has more than one of api_key, api_key_env and api_key_file", path, section)
	case inline != "":
		return inline, nil
	case variable != "":
		key := strings.TrimSpace(os.Getenv(variable))
		if key == "" {
			return "", fmt.Errorf("%s: %s.api_key_env names %s, which is not set in the environment codeflower runs in: "+
				"set it there (export %s=… in your shell, its startup file or the job's script), "+
				"or keep the key in a private file and name it with %s.api_key_file instead", path, section, variable, variable, section)
		}
		return key, nil
	case file != "":
		keyFile := expandHome(file)
		if !filepath.IsAbs(keyFile) {
			keyFile = filepath.Join(directory, keyFile)
		}
		if err := checkPrivate(keyFile, "an API key"); err != nil {
			return "", err
		}
		data, err := os.ReadFile(keyFile)
		if err != nil {
			return "", fmt.Errorf("%s: %s.api_key_file: %w", path, section, err)
		}
		key := strings.TrimSpace(string(data))
		if key == "" {
			return "", fmt.Errorf("%s is empty", keyFile)
		}
		return key, nil
	}
	return "", nil
}

// ProjectsDirectory is projects_dir, or "".
func (c *Config) ProjectsDirectory() string {
	return c.path(c.ProjectsDir)
}

// WorkspaceDirectory is workspace_dir, or "".
func (c *Config) WorkspaceDirectory() string {
	return c.path(c.WorkspaceDir)
}

// EnvDirectory is env_dir, or "".
func (c *Config) EnvDirectory() string {
	return c.path(c.EnvDir)
}

// ImageDirectory is image_dir, or "".
func (c *Config) ImageDirectory() string {
	return c.path(c.ImageDir)
}

// AgentsDirectory is agents_dir, with ~, $VARIABLES and a relative path
// resolved; "" when unset.
func (c *Config) AgentsDirectory() string {
	return c.path(c.AgentsDir)
}

// path expands ~ and $VARIABLES in a folder of the config; a relative one is
// in the config directory.
func (c *Config) path(value string) string {
	if value == "" {
		return ""
	}
	value = expandHome(os.ExpandEnv(value))
	if !filepath.IsAbs(value) && c.Directory != "" {
		value = filepath.Join(c.Directory, value)
	}
	return filepath.Clean(value)
}

func expandHome(value string) string {
	if value == "~" || strings.HasPrefix(value, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return home + value[1:]
		}
	}
	return value
}
