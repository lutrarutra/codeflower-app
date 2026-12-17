package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func write(t *testing.T, directory, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(directory, FileName), []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func TestMissingConfigGivesDefaults(t *testing.T) {
	loaded, err := Load(filepath.Join(t.TempDir(), "none"))
	if err != nil || loaded.Engine != "" || loaded.Agent("claude").Model != "" {
		t.Fatalf("got %+v, %v", loaded, err)
	}
	folders, missing := loaded.SkillFolders()
	if len(folders) != 0 || len(missing) != 0 {
		t.Fatalf("got %v %v", folders, missing)
	}
}

func TestLoadReadsAgents(t *testing.T) {
	directory := t.TempDir()
	write(t, directory, `
engine: podman
isolate_network: true
agents:
  claude: {model: opus, effort: high, options: {fast: "on"}}
`, 0o644)
	loaded, err := Load(directory)
	if err != nil {
		t.Fatal(err)
	}
	claude := loaded.Agent("claude")
	if loaded.Engine != "podman" || loaded.IsolateNetwork == nil || !*loaded.IsolateNetwork ||
		claude.Model != "opus" || claude.Effort != "high" || claude.Options["fast"] != "on" {
		t.Fatalf("got %+v", loaded)
	}
}

func TestLoadRejectsTyposAndUnknownAgents(t *testing.T) {
	for _, content := range []string{"engin: docker\n", "agents:\n  gemini: {model: x}\n"} {
		directory := t.TempDir()
		write(t, directory, content, 0o600)
		if _, err := Load(directory); err == nil {
			t.Fatalf("accepted %q", content)
		}
	}
}

func TestEndpoints(t *testing.T) {
	directory := t.TempDir()
	write(t, directory, `
agents:
  opencode: {provider: openrouter, api_key_env: OPENROUTER_API_KEY}
  dsh: {base_url: " http://llm.cluster:8000/v1 ", models: [qwen3-coder]}
  claude: {model: opus}
`, 0o644)
	loaded, err := Load(directory)
	if err != nil {
		t.Fatal(err)
	}
	endpoints := loaded.Endpoints()
	if len(endpoints) != 2 || endpoints["opencode"].Provider != "openrouter" ||
		endpoints["dsh"].BaseURL != "http://llm.cluster:8000/v1" || len(endpoints["dsh"].Models) != 1 {
		t.Fatalf("got %+v", endpoints)
	}
	for content, want := range map[string]string{
		"agents:\n  claude: {provider: anthropic}\n":                              "has one provider",
		"agents:\n  codex: {base_url: https://x.example/v1}\n":                    "takes no endpoint",
		"agents:\n  dsh: {base_url: llm.cluster/v1}\n":                            "not an http(s) URL",
		"agents:\n  dsh: {base_url: \"https://u:p@x.example/v1\"}\n":              "not an http(s) URL",
		"agents:\n  dsh: {models: [a]}\n":                                         "only with base_url",
		"agents:\n  opencode: {provider: \"open router\"}\n":                      "not a provider name",
		"agents:\n  opencode: {base_url: https://x.example/v1, models: [\"\"]}\n": "not a model name",
		"agents:\n  copilot: {provider: deepseek}\n":                              "Copilot knows anthropic, openai, openrouter",
		"agents:\n  pi: {provider: mistral}\n":                                    "Pi knows anthropic, deepseek, google, openai, openrouter",
		"agents:\n  pi: {provider: openrouter, models: [a]}\n":                    "only with base_url",
		"agents:\n  opencode: {provider: openrouter, models: [a]}\n":              "only with base_url",
	} {
		write(t, directory, content, 0o600)
		if _, err := Load(directory); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", content, err, want)
		}
	}
}

// Copilot's provider models: what it offers, and where new chats start
// without a GitHub sign-in.
func TestCopilotTakesAProvidersModels(t *testing.T) {
	directory := t.TempDir()
	write(t, directory, "agents:\n  copilot: {provider: openrouter, models: [openrouter/free]}\n", 0o644)
	loaded, err := Load(directory)
	if err != nil {
		t.Fatal(err)
	}
	if got := loaded.Endpoints()["copilot"]; got.Provider != "openrouter" || len(got.Models) != 1 || got.Models[0] != "openrouter/free" {
		t.Fatalf("got %+v", got)
	}
}

func TestTelemetryOnlyForAgentsThatSendIt(t *testing.T) {
	directory := t.TempDir()
	write(t, directory, "agents:\n  antigravity: {telemetry: true}\n", 0o644)
	loaded, err := Load(directory)
	if err != nil {
		t.Fatal(err)
	}
	if got := loaded.Telemetry(); len(got) != 1 || got[0] != "antigravity" {
		t.Fatalf("telemetry %v", got)
	}
	write(t, directory, "agents:\n  antigravity: {telemetry: false}\n", 0o644)
	if loaded, err := Load(directory); err != nil || len(loaded.Telemetry()) != 0 {
		t.Fatalf("telemetry false: %v, %v", loaded.Telemetry(), err)
	}
	write(t, directory, "agents:\n  claude: {telemetry: true}\n", 0o644)
	if _, err := Load(directory); err == nil || !strings.Contains(err.Error(), "agents.claude.telemetry") {
		t.Fatalf("claude telemetry: %v", err)
	}
	if got := (*Config)(nil).Telemetry(); len(got) != 0 {
		t.Fatalf("nil config: %v", got)
	}
}

func TestInlineKeyNeedsPrivateFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no file modes")
	}
	directory := t.TempDir()
	write(t, directory, "agents:\n  dsh: {api_key: secret}\n", 0o644)
	if err := os.Chmod(filepath.Join(directory, FileName), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(directory); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Fatalf("got %v", err)
	}
	if err := os.Chmod(filepath.Join(directory, FileName), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(directory)
	if err != nil {
		t.Fatal(err)
	}
	if key, err := loaded.APIKey("dsh"); err != nil || key != "secret" {
		t.Fatalf("got %q, %v", key, err)
	}
}

func TestAPIKeySources(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("CF_TEST_KEY", " from-env \n")
	keyFile := filepath.Join(directory, "key")
	if err := os.WriteFile(keyFile, []byte("from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	write(t, directory, "agents:\n  claude: {api_key_env: CF_TEST_KEY}\n  codex: {api_key_file: key}\n  dsh: {api_key_env: CF_TEST_KEY, api_key_file: key}\n", 0o644)
	loaded, err := Load(directory)
	if err != nil {
		t.Fatal(err)
	}
	if key, _ := loaded.APIKey("claude"); key != "from-env" {
		t.Fatalf("env: %q", key)
	}
	if key, _ := loaded.APIKey("codex"); key != "from-file" {
		t.Fatalf("file: %q", key)
	}
	if _, err := loaded.APIKey("dsh"); err == nil {
		t.Fatal("accepted two key sources")
	}
}

func TestCopilotGitHubToken(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("CF_TEST_GITHUB", "ghp_classic")
	write(t, directory, "agents:\n  copilot: {api_key_env: CF_TEST_GITHUB}\n", 0o644)
	loaded, err := Load(directory)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := loaded.APIKey("copilot"); err == nil || !strings.Contains(err.Error(), "fine-grained") {
		t.Fatalf("classic token: %v", err)
	}
	if _, err := loaded.APIKeys(); err == nil {
		t.Fatal("APIKeys took a classic token")
	}
	t.Setenv("CF_TEST_GITHUB", "github_pat_fine")
	if key, err := loaded.APIKey("copilot"); err != nil || key != "github_pat_fine" {
		t.Fatalf("fine-grained: %q, %v", key, err)
	}
	if !IsGitHubToken("copilot", loaded.Agent("copilot").Endpoint()) || IsGitHubToken("opencode", Endpoint{}) {
		t.Fatal("IsGitHubToken")
	}
	// A key for a provider is that provider's, whatever it looks like.
	t.Setenv("CF_TEST_GITHUB", "ghp_not_github")
	write(t, directory, "agents:\n  copilot: {provider: openai, api_key_env: CF_TEST_GITHUB}\n", 0o644)
	if loaded, err = Load(directory); err != nil {
		t.Fatal(err)
	}
	if key, err := loaded.APIKey("copilot"); err != nil || key != "ghp_not_github" {
		t.Fatalf("provider key: %q, %v", key, err)
	}
	if IsGitHubToken("copilot", loaded.Agent("copilot").Endpoint()) {
		t.Fatal("a provider's key is not a GitHub token")
	}
}

func TestSkillFolders(t *testing.T) {
	directory := t.TempDir()
	extra := filepath.Join(t.TempDir(), "extra")
	absent := filepath.Join(t.TempDir(), "absent")
	os.Mkdir(extra, 0o755)
	os.Mkdir(filepath.Join(directory, SkillsFolder), 0o755)
	write(t, directory, "skills: ["+extra+", "+absent+"]\n", 0o644)
	loaded, err := Load(directory)
	if err != nil {
		t.Fatal(err)
	}
	folders, missing := loaded.SkillFolders()
	if len(folders) != 2 || folders[0] != filepath.Join(directory, SkillsFolder) || folders[1] != extra ||
		len(missing) != 1 || missing[0] != absent {
		t.Fatalf("got %v, missing %v", folders, missing)
	}
}

func TestProjectsAndEnvDirectories(t *testing.T) {
	directory := t.TempDir()
	home, _ := os.UserHomeDir()
	scratch := filepath.Join(t.TempDir(), "scratch")
	t.Setenv("CODEFLOWER_TEST_SCRATCH", scratch)
	write(t, directory, "projects_dir: ~/cf\nenv_dir: $CODEFLOWER_TEST_SCRATCH/cf\n", 0o644)
	loaded, err := Load(directory)
	if err != nil {
		t.Fatal(err)
	}
	if got := loaded.ProjectsDirectory(); got != filepath.Join(home, "cf") {
		t.Errorf("projects_dir: %s", got)
	}
	if got := loaded.EnvDirectory(); got != filepath.Join(scratch, "cf") {
		t.Errorf("env_dir: %s", got)
	}

	write(t, directory, "env_dir: envs\n", 0o644)
	if loaded, err = Load(directory); err != nil {
		t.Fatal(err)
	}
	if loaded.ProjectsDirectory() != "" || loaded.EnvDirectory() != filepath.Join(directory, "envs") {
		t.Fatalf("got %q %q", loaded.ProjectsDirectory(), loaded.EnvDirectory())
	}
}

func TestIconsFolder(t *testing.T) {
	directory := t.TempDir()
	loaded, err := Load(directory)
	if err != nil {
		t.Fatal(err)
	}
	if got := loaded.IconsFolder(); got != filepath.Join(directory, IconsFolder) {
		t.Fatalf("default: %q", got)
	}
	write(t, directory, "icons: {folder: gallery}\n", 0o644)
	if loaded, _ = Load(directory); loaded.IconsFolder() != filepath.Join(directory, "gallery") {
		t.Fatalf("relative: %q", loaded.IconsFolder())
	}
	write(t, directory, "icons: {folder: \"off\"}\n", 0o644)
	if loaded, _ = Load(directory); loaded.IconsFolder() != "" {
		t.Fatalf("off: %q", loaded.IconsFolder())
	}
	if (&Config{}).IconsFolder() != "" {
		t.Fatal("a config without a directory has no gallery")
	}
}

func TestImageGeneration(t *testing.T) {
	directory := t.TempDir()
	loaded, err := Load(directory)
	if err != nil {
		t.Fatal(err)
	}
	if images, err := loaded.ImageGeneration(); images != nil || err != nil {
		t.Fatalf("none configured: %+v, %v", images, err)
	}
	t.Setenv("CF_TEST_IMAGE_KEY", "sk-image")
	write(t, directory, "images: {provider: openai, model: gpt-image-2, api_key_env: CF_TEST_IMAGE_KEY}\n", 0o644)
	if loaded, err = Load(directory); err != nil {
		t.Fatal(err)
	}
	images, err := loaded.ImageGeneration()
	if err != nil || *images != (ImageGeneration{Provider: "openai", Model: "gpt-image-2", Key: "sk-image"}) {
		t.Fatalf("got %+v, %v", images, err)
	}
	write(t, directory, "images: {provider: google}\n", 0o644)
	if loaded, err = Load(directory); err != nil {
		t.Fatal(err)
	}
	if _, err := loaded.ImageGeneration(); err == nil || !strings.Contains(err.Error(), "needs one of api_key") {
		t.Fatalf("no key: %v", err)
	}
	for _, content := range []string{"images: {provider: midjourney}\n", "images: {model: x}\n"} {
		write(t, directory, content, 0o644)
		if _, err := Load(directory); err == nil {
			t.Fatalf("accepted %q", content)
		}
	}
	if runtime.GOOS != "windows" {
		write(t, directory, "images: {provider: openai, api_key: secret}\n", 0o644)
		if err := os.Chmod(filepath.Join(directory, FileName), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(directory); err == nil || !strings.Contains(err.Error(), "chmod 600") {
			t.Fatalf("an inline image key in a readable file: %v", err)
		}
	}
}

func TestMCPServers(t *testing.T) {
	directory := t.TempDir()
	write(t, directory, `mcp_servers:
  docs: {url: "https://mcp.example.org/mcp"}
  files: {command: files-mcp, args: [--root, /workspace]}
`, 0o644)
	loaded, err := Load(directory)
	if err != nil {
		t.Fatal(err)
	}
	servers := loaded.MCPServers()
	if len(servers) != 2 || servers[0].Name != "docs" || servers[0].Host() != "mcp.example.org" ||
		servers[1].Name != "files" || servers[1].Host() != "" || len(servers[1].Args) != 2 {
		t.Fatalf("got %+v", servers)
	}

	for content, want := range map[string]string{
		"mcp_servers:\n  has space: {command: x}\n":                   "names are 1 to 32",
		"mcp_servers:\n  a: {}\n":                                     "either a command or a url",
		"mcp_servers:\n  a: {command: x, url: https://x}\n":           "either a command or a url",
		"mcp_servers:\n  a: {command: x, transport: sse}\n":           "for a url",
		"mcp_servers:\n  a: {url: https://x, args: [y]}\n":            "for a command",
		"mcp_servers:\n  a: {url: https://x, transport: websocket}\n": "http or sse",
		"mcp_servers:\n  a: {url: ftp://x}\n":                         "http or https",
		"mcp_servers:\n  a: {command: x, cwd: /tmp}\n":                "field cwd not found",
	} {
		write(t, directory, content, 0o600)
		if _, err := Load(directory); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want %q", content, err, want)
		}
	}
}

func TestMCPSecretsNeedPrivateFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no file modes")
	}
	directory := t.TempDir()
	write(t, directory, "mcp_servers:\n  docs: {url: \"https://x\", headers: {Authorization: Bearer t}}\n", 0o644)
	if err := os.Chmod(filepath.Join(directory, FileName), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(directory); err == nil || !strings.Contains(err.Error(), "MCP server env or headers") {
		t.Fatalf("got %v", err)
	}
	if err := os.Chmod(filepath.Join(directory, FileName), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(directory); err != nil {
		t.Fatal(err)
	}
}

func TestJobsConfig(t *testing.T) {
	write := func(content string) (*Config, error) {
		directory := t.TempDir()
		if err := os.WriteFile(filepath.Join(directory, FileName), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(directory)
	}
	loaded, err := write(`jobs:
  scheduler: cluster
  approve: never
  queues:
    - {name: shortq, time: 12h, description: ordinary jobs}
  schedulers:
    cluster:
      extends: slurm
      pass_env: [SLURM_JOB_ID]
`)
	if err != nil {
		t.Fatal(err)
	}
	profile, found, err := loaded.SchedulerProfile("cluster")
	if err != nil || !found || profile.Extends != "slurm" || loaded.Jobs.Queues[0].Time != "12h" {
		t.Fatalf("%+v %v %v", profile, found, err)
	}
	for _, bad := range []string{
		"jobs:\n  approve: sometimes\n",
		"jobs:\n  on_stop: pause\n",
		"jobs:\n  schedulers:\n    auto: {}\n",
		"jobs:\n  queues:\n    - {name: a}\n    - {name: a}\n",
		"jobs:\n  extra: [\"a\\nb\"]\n",
		"jobs:\n  schedulers:\n    x: {script: a, unknown: b}\n",
	} {
		if _, err := write(bad); err == nil {
			t.Errorf("%q should fail", bad)
		}
	}
	directory := t.TempDir()
	os.MkdirAll(filepath.Join(directory, SchedulersFolder), 0o755)
	os.WriteFile(filepath.Join(directory, SchedulersFolder, "mine.yaml"), []byte("extends: pbs\n"), 0o644)
	loaded, _ = Load(directory)
	if profile, found, err := loaded.SchedulerProfile("mine"); !found || err != nil || profile.Extends != "pbs" {
		t.Fatalf("a profile file: %+v %v %v", profile, found, err)
	}
}

func TestAProjectsAgentsTakeThePlaceOfTheConfigs(t *testing.T) {
	directory := t.TempDir()
	write(t, directory, `agents:
  opencode:
    provider: openrouter
    api_key: sk-or-config
    model: openrouter/a
    effort: high
    options: {speed: fast, mode: build}
  codex:
    api_key: sk-config
`, 0o600)
	loaded, err := Load(directory)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LAB_OPENCODE_KEY", "sk-lab")
	settings := filepath.Join(t.TempDir(), "lab.sandbox.yaml")
	merged, err := loaded.WithProjectAgents(settings, map[string]Agent{
		// A key with its own endpoint: none of the config's endpoint stays.
		"opencode":    {BaseURL: "https://llm.lab.example/v1", APIKeyEnv: "LAB_OPENCODE_KEY", Options: map[string]string{"mode": "plan"}},
		"antigravity": {Effort: "low"},
	})
	if err != nil {
		t.Fatal(err)
	}
	opencode := merged.Agent("opencode")
	if opencode.Provider != "" || opencode.BaseURL != "https://llm.lab.example/v1" || opencode.APIKey != "" || !opencode.FromProject() {
		t.Fatalf("the key and what it is for come together: %+v", opencode)
	}
	if opencode.Model != "openrouter/a" || opencode.Effort != "high" || opencode.Options["speed"] != "fast" || opencode.Options["mode"] != "plan" {
		t.Fatalf("model, effort and options are replaced one by one: %+v", opencode)
	}
	keys, err := merged.APIKeys()
	if err != nil || keys["opencode"] != "sk-lab" || keys["codex"] != "sk-config" {
		t.Fatalf("keys %v %v", keys, err)
	}
	if !merged.ProjectKeys()["opencode"] || merged.ProjectKeys()["codex"] || merged.ProjectKeys()["antigravity"] {
		t.Fatalf("project keys %v", merged.ProjectKeys())
	}
	if merged.Agent("antigravity").Effort != "low" || merged.Agent("antigravity").FromProject() {
		t.Fatalf("an entry without a key: %+v", merged.Agent("antigravity"))
	}
	// The config itself is unchanged.
	if loaded.Agent("opencode").Provider != "openrouter" || loaded.Agent("opencode").Options["mode"] != "build" || len(loaded.Agents) != 2 {
		t.Fatalf("config changed: %+v", loaded.Agents)
	}
	// A key only in the project, and none at all.
	if same, err := loaded.WithProjectAgents(settings, nil); err != nil || same != loaded {
		t.Fatalf("no entries: %v %v", same, err)
	}
	if merged, err := (*Config)(nil).WithProjectAgents(settings, map[string]Agent{"claude": {APIKeyEnv: "LAB_OPENCODE_KEY"}}); err != nil ||
		merged.Agent("claude").APIKeyEnv != "LAB_OPENCODE_KEY" {
		t.Fatalf("without a config: %v %v", merged, err)
	}
}

func TestAProjectsAgentsAreCheckedAsTheConfigsAre(t *testing.T) {
	settings := filepath.Join(t.TempDir(), "lab.sandbox.yaml")
	if err := os.WriteFile(settings, []byte("agents: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []struct {
		entries map[string]Agent
		want    string
	}{
		{map[string]Agent{"gemini": {}}, `unknown agent "gemini"`},
		{map[string]Agent{"claude": {BaseURL: "https://x/v1"}}, "takes no endpoint"},
		{map[string]Agent{"codex": {Telemetry: new(bool)}}, "has no telemetry"},
	} {
		if _, err := (&Config{}).WithProjectAgents(settings, bad.entries); err == nil || !strings.Contains(err.Error(), bad.want) || !strings.Contains(err.Error(), settings) {
			t.Errorf("%v: %v", bad.entries, err)
		}
	}
	if runtime.GOOS != "windows" {
		if _, err := (&Config{}).WithProjectAgents(settings, map[string]Agent{"claude": {APIKey: "sk-ant-x"}}); err == nil || !strings.Contains(err.Error(), "chmod 600") {
			t.Errorf("an inline key in a readable file: %v", err)
		}
	}
	// A relative key file is next to the settings file, and errors name it.
	if err := os.WriteFile(filepath.Join(filepath.Dir(settings), "gemini.key"), []byte("AIza-lab\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	merged, err := (&Config{Path: "/config/config.yaml", Directory: "/config"}).WithProjectAgents(settings, map[string]Agent{
		"antigravity": {APIKeyFile: "gemini.key"},
		"claude":      {APIKeyEnv: "UNSET_LAB_VARIABLE"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if key, err := merged.APIKey("antigravity"); err != nil || key != "AIza-lab" {
		t.Fatalf("key file %q %v", key, err)
	}
	if _, err := merged.APIKey("claude"); err == nil || !strings.Contains(err.Error(), settings) {
		t.Fatalf("unset variable: %v", err)
	}
}

func TestChatMessagesOnUnlessTurnedOff(t *testing.T) {
	directory := t.TempDir()
	write(t, directory, "engine: docker\n", 0o644)
	loaded, err := Load(directory)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.ChatMessagesOff() {
		t.Fatal("chat messages are on by default")
	}
	write(t, directory, "chat_messages: false\n", 0o644)
	if loaded, err = Load(directory); err != nil || !loaded.ChatMessagesOff() {
		t.Fatalf("chat_messages: false: %v, %v", loaded.ChatMessagesOff(), err)
	}
	write(t, directory, "chat_messages: true\n", 0o644)
	if loaded, err = Load(directory); err != nil || loaded.ChatMessagesOff() {
		t.Fatalf("chat_messages: true: %v", err)
	}
	if (*Config)(nil).ChatMessagesOff() {
		t.Fatal("nil config")
	}
}
