package sandbox

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"codeflower-app/internal/agents"
)

// The agents a sandbox runs, all from outside the image. The image
// pins each one's version in a label (codeflower.agent.<id>) and carries the
// installer, codeflower-agents, which installs it into the agent store,
// AgentStoreTarget/<id>/<version>-linux-<arch>/; the image's paths to each
// agent are links into the store. The app keeps the store in
// AgentsDirectory, mounts it read-only into every sandbox and installs into
// it by running codeflower-agents in a short container of the same image with
// the folder writable (InstallAgents): at `codeflower pull`, at a sandbox's
// start, with `codeflower agents install`, and when a window asks a running
// sandbox for an agent (the agents spool), which then sees it at once.
// Images without codeflower.agent-store have Codex, OpenCode and Copilot
// inside, and Claude Code and Antigravity bound in one by one (claude.go,
// antigravity.go).
const (
	AgentStoreLabel  = "codeflower.agent-store"
	agentLabelPrefix = "codeflower.agent."
	// AgentStoreTarget is where every sandbox mounts AgentsDirectory.
	AgentStoreTarget = "/opt/codeflower/agent-store"
	agentInstaller   = "/opt/codeflower/bin/codeflower-agents"
	// agentVersionFile marks a finished install, written last.
	agentVersionFile = "VERSION"
	// agentUsedSuffix marks when a sandbox last mounted a version (prune).
	agentUsedSuffix = ".used"
)

// The config's agents_dir and install_agents (SetAgentSettings).
var (
	configAgentsDir     atomic.Pointer[string]
	configInstallAgents atomic.Pointer[[]string]
)

// SetAgentSettings sets the config's agents_dir (the agents folder when
// $CODEFLOWER_AGENTS_DIR is not set; empty for neither) and install_agents.
func SetAgentSettings(directory string, install []string) {
	configAgentsDir.Store(&directory)
	list := slices.Clone(install)
	configInstallAgents.Store(&list)
}

// AgentsDirectory holds the agents the sandboxes run from outside the image:
// $CODEFLOWER_AGENTS_DIR, else the config's agents_dir, else agents next to
// the image folder (~/codeflower/agents).
func AgentsDirectory() string {
	if directory := os.Getenv("CODEFLOWER_AGENTS_DIR"); directory != "" {
		return expandHome(directory)
	}
	if directory := configAgentsDir.Load(); directory != nil && *directory != "" {
		return *directory
	}
	return filepath.Join(filepath.Dir(ImageDirectory()), "agents")
}

// ListedAgents is the config's install_agents.
func ListedAgents() []string {
	if list := configInstallAgents.Load(); list != nil {
		return slices.Clone(*list)
	}
	return nil
}

// ImagePins is what an image says of the agents it runs from the store.
type ImagePins struct {
	// Store: the image runs its agents from the agent store.
	Store bool
	// Versions are the pinned versions, by agent id.
	Versions map[string]string
}

// IDs are the pinned agents, in the agents' order.
func (p ImagePins) IDs() []string {
	var ids []string
	for _, id := range agents.IDs() {
		if p.Versions[id] != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

// folders are the store's folders of the pinned versions, installed or not.
func (pins ImagePins) folders() []string {
	if !pins.Store {
		return nil
	}
	var folders []string
	for id, version := range pins.Versions {
		folders = append(folders, AgentFolder(id, version))
	}
	slices.Sort(folders)
	return folders
}

func imagePins(labels map[string]string) ImagePins {
	pins := ImagePins{Store: labels[AgentStoreLabel] == "1", Versions: map[string]string{}}
	if !pins.Store {
		return pins
	}
	for name, value := range labels {
		id, ok := strings.CutPrefix(name, agentLabelPrefix)
		if ok && !strings.Contains(id, ".") && agentVersion.MatchString(value) {
			pins.Versions[id] = value
		}
	}
	return pins
}

// agentVersion is what a pinned version may be: it names a folder.
var agentVersion = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+_-]*$`)

// ImageAgentPins reads a resolved image's agent pins.
func ImageAgentPins(ctx context.Context, engine EngineStatus, image string) (ImagePins, error) {
	labels, err := imageLabels(ctx, engine, image)
	if err != nil {
		return ImagePins{}, fmt.Errorf("could not read the labels of %s: %w", image, err)
	}
	return imagePins(labels), nil
}

// agentPlatform is the store's platform: the engines run images of the
// machine's own architecture.
func agentPlatform() string {
	return "linux-" + runtime.GOARCH
}

// AgentFolder is where a version of an agent is installed.
func AgentFolder(id, version string) string {
	return filepath.Join(AgentsDirectory(), id, version+"-"+agentPlatform())
}

// AgentInstalled says whether a version of an agent is installed. A Claude
// Code folder the app downloaded before the image installed agents is taken
// over as the image's installer would: the SDK's link to the runtime's
// modules, then VERSION. Not on Windows, where Go writes the link's "/" as
// "\" and the sandbox could not follow it: there the installer, which runs in
// the sandbox's image, takes it over when it installs the agent.
func AgentInstalled(id, version string) bool {
	folder := AgentFolder(id, version)
	if _, err := os.Stat(filepath.Join(folder, agentVersionFile)); err == nil {
		return true
	}
	return id == claudeAgent && runtime.GOOS != "windows" && adoptClaude(folder, version)
}

// runtimeModules is the image's node_modules, as the sandbox sees it.
const runtimeModules = "/opt/codeflower/runtime/node_modules"

func adoptClaude(folder, version string) bool {
	if !claudeInstalled(folder) {
		return false
	}
	link := filepath.Join(folder, "sdk", "node_modules")
	if target, err := os.Readlink(link); err != nil || target != runtimeModules {
		_ = os.RemoveAll(link)
		if err := os.Symlink(runtimeModules, link); err != nil && !errors.Is(err, fs.ErrExist) {
			return false
		}
	}
	return os.WriteFile(filepath.Join(folder, agentVersionFile), []byte(version+"\n"), 0o644) == nil
}

// AgentVersion is one installed (or partly there) version of an agent.
type AgentVersion struct {
	Agent   string
	Folder  string // its name: VERSION-PLATFORM
	Version string
	Path    string
	// Complete: its install finished (VERSION is there).
	Complete bool
	// Used is when a sandbox last mounted it; zero for never.
	Used time.Time
	// Changed is its folder's time, for versions never used.
	Changed time.Time
}

// InstalledAgentVersions lists the versions of each agent in AgentsDirectory,
// of this machine's platform, without installs in progress.
func InstalledAgentVersions() ([]AgentVersion, error) {
	root := AgentsDirectory()
	entries, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	suffix := "-" + agentPlatform()
	var versions []AgentVersion
	for _, agent := range entries {
		if !agent.IsDir() || !knownAgentID(agent.Name()) {
			continue
		}
		folders, err := os.ReadDir(filepath.Join(root, agent.Name()))
		if err != nil {
			continue
		}
		for _, folder := range folders {
			name := folder.Name()
			version, ok := strings.CutSuffix(name, suffix)
			if !folder.IsDir() || !ok || strings.HasPrefix(name, ".") {
				continue
			}
			path := filepath.Join(root, agent.Name(), name)
			entry := AgentVersion{Agent: agent.Name(), Folder: name, Version: version, Path: path}
			_, statErr := os.Stat(filepath.Join(path, agentVersionFile))
			entry.Complete = statErr == nil
			// The app's own downloads from before (Claude Code's layout).
			if !entry.Complete && agent.Name() == claudeAgent && claudeInstalled(path) {
				entry.Complete = true
			}
			if info, err := os.Stat(path + agentUsedSuffix); err == nil {
				entry.Used = info.ModTime()
			}
			if info, err := folder.Info(); err == nil {
				entry.Changed = info.ModTime()
			}
			versions = append(versions, entry)
		}
	}
	sort.Slice(versions, func(i, j int) bool {
		if versions[i].Agent != versions[j].Agent {
			return agentOrder(versions[i].Agent) < agentOrder(versions[j].Agent)
		}
		return versions[i].Folder < versions[j].Folder
	})
	return versions, nil
}

func knownAgentID(id string) bool {
	_, ok := agents.Get(id)
	return ok
}

func agentOrder(id string) int {
	return slices.Index(agents.IDs(), id)
}

// WantedAgents are the agents of pins that pull and a sandbox's start keep
// installed: those install_agents lists, and every one with any version in
// AgentsDirectory (installed with `codeflower agents install` or from a
// window), until `codeflower agents remove`.
func WantedAgents(pins ImagePins) []string {
	listed := ListedAgents()
	present := map[string]bool{}
	if versions, err := InstalledAgentVersions(); err == nil {
		for _, version := range versions {
			present[version.Agent] = true
		}
	}
	var wanted []string
	for _, id := range pins.IDs() {
		if slices.Contains(listed, id) || present[id] {
			wanted = append(wanted, id)
		}
	}
	return wanted
}

// AgentProgress hears an install's progress: bytes received of total (0
// while unknown).
type AgentProgress func(id string, received, total int64)

// InstallAgents installs the pinned versions of ids that are not installed,
// with the image's codeflower-agents in a short container of the image that
// has AgentsDirectory writable. Each version's lock keeps installs (several
// jobs starting on a cluster, a window's request) and removals apart. The
// error names each agent that failed.
func InstallAgents(ctx context.Context, engine EngineStatus, image string, pins ImagePins, ids []string, progress AgentProgress, out io.Writer) error {
	if out == nil {
		out = io.Discard
	}
	var missing []string
	for _, id := range ids {
		if pins.Versions[id] == "" {
			return fmt.Errorf("the sandbox image does not run %s from the agent store", id)
		}
		if !AgentInstalled(id, pins.Versions[id]) {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	var unlocks []func()
	defer func() {
		for _, unlock := range unlocks {
			unlock()
		}
	}()
	var todo []string
	for _, id := range missing {
		folder := AgentFolder(id, pins.Versions[id])
		if err := os.MkdirAll(filepath.Dir(folder), 0o755); err != nil {
			return fmt.Errorf("could not create the agents folder %s: %w", AgentsDirectory(), err)
		}
		unlock, err := lockFile(folder + ".lock")
		if err != nil {
			return err
		}
		unlocks = append(unlocks, unlock)
		// Another process may have installed it while we waited.
		if !AgentInstalled(id, pins.Versions[id]) {
			todo = append(todo, id)
		}
	}
	if len(todo) == 0 {
		return nil
	}
	for _, id := range todo {
		fmt.Fprintf(out, "Installing %s %s (%s) into %s…\n", agentName(id), pins.Versions[id], agentPlatform(), AgentsDirectory())
	}
	return runInstaller(ctx, engine, image, todo, progress, out)
}

func agentName(id string) string {
	if descriptor, ok := agents.Get(id); ok && descriptor.Name != "" {
		return descriptor.Name
	}
	return id
}

// installerVariables are the host's that reach the installer: proxies, and a
// registry mirror.
var installerVariables = []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "NO_PROXY", "no_proxy", "CODEFLOWER_NPM_REGISTRY"}

// runInstallerContainer runs the installer; tests replace it.
var runInstallerContainer = runContainer

func runInstaller(ctx context.Context, engine EngineStatus, image string, ids []string, progress AgentProgress, out io.Writer) error {
	state, err := privateTemp("codeflower-agents-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(state)
	env := map[string]string{}
	for _, name := range installerVariables {
		if value := os.Getenv(name); value != "" {
			env[name] = value
		}
	}
	reader, writer := io.Pipe()
	results := map[string]string{}
	var mutex sync.Mutex
	done := make(chan struct{})
	go func() {
		defer close(done)
		scanner := bufio.NewScanner(reader)
		reported := map[string]int64{}
		for scanner.Scan() {
			kind, rest, _ := strings.Cut(scanner.Text(), " ")
			id, detail, _ := strings.Cut(rest, " ")
			switch kind {
			case "progress":
				receivedText, totalText, _ := strings.Cut(detail, " ")
				received, _ := strconv.ParseInt(receivedText, 10, 64)
				total, _ := strconv.ParseInt(totalText, 10, 64)
				if progress != nil {
					progress(id, received, total)
				} else if total > 0 && received*10/total > reported[id] {
					reported[id] = received * 10 / total
					fmt.Fprintf(out, "  %-12s %3d%% of %d MB\n", id, received*100/total, total>>20)
				} else if total <= 0 && received/(10<<20) > reported[id] {
					// A size not known ahead (dsh's packages): every 10 MB.
					reported[id] = received / (10 << 20)
					fmt.Fprintf(out, "  %-12s %d MB\n", id, received>>20)
				}
			case "done":
				mutex.Lock()
				results[id] = ""
				mutex.Unlock()
				fmt.Fprintf(out, "  %-12s installed\n", id)
			case "error":
				mutex.Lock()
				results[id] = detail
				mutex.Unlock()
			}
		}
		_, _ = io.Copy(io.Discard, reader)
	}()
	var errorOutput strings.Builder
	command := append([]string{agentInstaller, "install"}, ids...)
	command = append(command, "--progress", "--store", AgentStoreTarget)
	code, err := runInstallerContainer(ctx, engine, containerSpec{
		name:    "codeflower-agents-" + NewInstanceID(),
		image:   image,
		state:   state,
		binds:   []Bind{{Source: AgentsDirectory(), Target: AgentStoreTarget}},
		env:     env,
		command: command,
		stdout:  writer,
		stderr:  &limitedWriter{builder: &errorOutput, limit: 4000},
	})
	writer.Close()
	<-done
	var problems []error
	for _, id := range ids {
		message, ok := results[id]
		switch {
		case ok && message == "":
		case ok:
			problems = append(problems, fmt.Errorf("%s: %s", agentName(id), message))
		default:
			detail := strings.TrimSpace(errorOutput.String())
			if err != nil {
				detail = err.Error()
			} else if detail == "" {
				detail = fmt.Sprintf("the installer exited with %d", code)
			}
			problems = append(problems, fmt.Errorf("%s: %s", agentName(id), detail))
		}
	}
	return errors.Join(problems...)
}

// limitedWriter keeps the start of what is written, up to limit bytes.
type limitedWriter struct {
	builder *strings.Builder
	limit   int
}

func (w *limitedWriter) Write(data []byte) (int, error) {
	if room := w.limit - w.builder.Len(); room > 0 {
		w.builder.Write(data[:min(room, len(data))])
	}
	return len(data), nil
}

// touchAgentUsed records that a sandbox mounts these versions now.
func touchAgentUsed(pins ImagePins, ids []string) {
	now := time.Now()
	for _, id := range ids {
		version := pins.Versions[id]
		if version == "" || !AgentInstalled(id, version) {
			continue
		}
		path := AgentFolder(id, version) + agentUsedSuffix
		if err := os.Chtimes(path, now, now); err != nil {
			if file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
				file.Close()
			}
		}
	}
}

// agentStoreBinds mount the agents folder into a sandbox, read-only.
func agentStoreBinds() ([]Bind, error) {
	directory := AgentsDirectory()
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return nil, fmt.Errorf("could not create the agents folder %s: %w", directory, err)
	}
	return []Bind{{Source: directory, Target: AgentStoreTarget, ReadOnly: true}}, nil
}

// storeAgentBinds installs what the worker needs of an image that runs its
// agents from the store, and mounts the store. A sandbox for windows waits for
// the wanted agents (WantedAgents) whose pinned version is missing, and starts
// without those that fail; the others stay installable from its windows. A
// task, terminal UI or fetch run installs its one agent if wanted, and fails
// without it.
func (w Worker) storeAgentBinds(ctx context.Context, pins ImagePins) ([]Bind, error) {
	binds, err := agentStoreBinds()
	if err != nil {
		return nil, err
	}
	run := w.agentsRun()
	wanted := WantedAgents(pins)
	if agent := w.oneAgent(); agent != "" {
		version := pins.Versions[agent]
		if version != "" && !AgentInstalled(agent, version) {
			if !slices.Contains(wanted, agent) {
				return nil, fmt.Errorf("%s is not installed: run `codeflower agents add %s` (installed at the next start) or `codeflower agents install %s`",
					agentName(agent), agent, agent)
			}
			if err := InstallAgents(ctx, w.Engine, w.Image, pins, []string{agent}, nil, w.Stderr); err != nil {
				return nil, fmt.Errorf("%w\nWithout internet access here (as on many compute nodes), run `codeflower agents install %s` once where there is", err, agent)
			}
		}
		touchAgentUsed(pins, run)
		return binds, nil
	}
	var install []string
	for _, id := range wanted {
		if slices.Contains(run, id) && !AgentInstalled(id, pins.Versions[id]) {
			install = append(install, id)
		}
	}
	if len(install) > 0 {
		if err := InstallAgents(ctx, w.Engine, w.Image, pins, install, nil, w.Stderr); err != nil {
			fmt.Fprintf(w.Stderr, "  agents   %v\n  Without internet access here (as on many compute nodes), run `codeflower pull` once where there is.\n",
				strings.ReplaceAll(err.Error(), "\n", "\n           "))
		}
	}
	touchAgentUsed(pins, run)
	return binds, nil
}

// NoAgentsHint is what pull says when it installs no agent.
const NoAgentsHint = "No agents are installed: the sandbox image has none.\n" +
	"To have one installed at the next start: `codeflower agents add claude` (dsh, claude, codex, opencode, copilot, antigravity, pi).\n" +
	"To install it now: `codeflower agents install claude`. Or press Install in a sandbox's window.\n"

// pullStoreAgents installs the wanted agents' versions an image pins, as
// `codeflower pull` does, and says how much older versions take.
func pullStoreAgents(ctx context.Context, engine EngineStatus, image string, pins ImagePins, out io.Writer) error {
	wanted := WantedAgents(pins)
	if len(wanted) == 0 {
		fmt.Fprint(out, NoAgentsHint)
		return nil
	}
	err := InstallAgents(ctx, engine, image, pins, wanted, nil, out)
	for _, id := range wanted {
		if AgentInstalled(id, pins.Versions[id]) {
			fmt.Fprintf(out, "%s %s is ready in %s.\n", agentName(id), pins.Versions[id], AgentFolder(id, pins.Versions[id]))
		}
	}
	if versions, listErr := InstalledAgentVersions(); listErr == nil {
		var paths []string
		for _, version := range versions {
			if pins.Versions[version.Agent] != version.Version {
				paths = append(paths, version.Path)
			}
		}
		if len(paths) > 0 {
			size, _ := diskUsage(paths...)
			fmt.Fprintf(out, "Other agent versions take %s in %s: `codeflower agents prune` removes those no image needs.\n",
				FormatBytes(size), AgentsDirectory())
		}
	}
	return err
}

// agentKeepUsed is how long a version a sandbox mounted stays, whatever the
// images: a job on another machine sharing the folder may still use it.
const agentKeepUsed = 7 * 24 * time.Hour

// AgentReview is an installed version of an agent, and whether it is needed.
type AgentReview struct {
	AgentVersion
	Size int64
	// Images are the kept images that pin it.
	Images []string
	// Running are the running sandboxes whose image pins it.
	Running []string
	// Unused: no kept image pins it, nothing runs it, and no sandbox mounted
	// it in the last agentKeepUsed.
	Unused bool
	Reason string
}

// ReviewAgents reviews the installed agent versions against the images kept
// (images: names the engine knows, as ReviewImages and the config give them).
func ReviewAgents(ctx context.Context, engine EngineStatus, images []string) ([]AgentReview, error) {
	versions, err := InstalledAgentVersions()
	if err != nil {
		return nil, err
	}
	pinnedBy := map[string][]string{}
	seen := map[string]bool{}
	for _, image := range images {
		resolved, err := ResolveImage(image, engine.Name)
		if err != nil || seen[resolved] {
			continue
		}
		seen[resolved] = true
		labels, err := imageLabels(ctx, engine, resolved)
		if err != nil {
			continue
		}
		pins := imagePins(labels)
		if !pins.Store {
			pins.Versions = map[string]string{}
			if version := labels[ClaudeVersionLabel]; version != "" {
				pins.Versions[claudeAgent] = version
			}
			if version := labels[AntigravityVersionLabel]; version != "" {
				pins.Versions[antigravityAgent] = version
			}
		}
		for id, version := range pins.Versions {
			key := id + "/" + version
			pinnedBy[key] = append(pinnedBy[key], PublishedName(image))
		}
	}
	// By the folders each running sandbox mounts: one whose image was
	// rebuilt since, or that uses another agents folder, keeps its own.
	runningBy := map[string][]string{}
	for _, running := range ListRunning() {
		for _, folder := range running.AgentFolders {
			runningBy[folder] = append(runningBy[folder], running.Project)
		}
	}
	now := time.Now()
	var reviews []AgentReview
	for _, version := range versions {
		review := AgentReview{AgentVersion: version}
		review.Size, _ = diskUsage(version.Path)
		key := version.Agent + "/" + version.Version
		review.Images = pinnedBy[key]
		review.Running = runningBy[version.Path]
		switch {
		case len(review.Running) > 0:
			review.Reason = "a running sandbox uses it (" + strings.Join(review.Running, ", ") + ")"
		case len(review.Images) > 0:
			review.Reason = "image " + strings.Join(review.Images, ", ")
		case !version.Used.IsZero() && now.Sub(version.Used) < agentKeepUsed:
			review.Reason = "used " + agoText(now.Sub(version.Used))
		case version.Used.IsZero() && now.Sub(version.Changed) < agentKeepUsed && version.Complete:
			review.Reason = "installed " + agoText(now.Sub(version.Changed))
		case !version.Complete:
			review.Unused, review.Reason = true, "an install that did not finish"
		default:
			review.Unused, review.Reason = true, "no kept image needs it"
		}
		reviews = append(reviews, review)
	}
	return reviews, nil
}

func agoText(duration time.Duration) string {
	switch {
	case duration < time.Hour:
		return "less than an hour ago"
	case duration < 48*time.Hour:
		return fmt.Sprintf("%d hours ago", int(duration.Hours()))
	default:
		return fmt.Sprintf("%d days ago", int(duration.Hours()/24))
	}
}

// RemoveAgentVersion deletes an installed version of an agent, under its lock
// so that no install runs into it.
func RemoveAgentVersion(version AgentVersion) error {
	unlock, err := lockFile(version.Path + ".lock")
	if err != nil {
		return err
	}
	defer unlock()
	if err := removeTree(version.Path); err != nil {
		return err
	}
	os.Remove(version.Path + agentUsedSuffix)
	os.Remove(version.Path + ".lock")
	// The agent's folder, once it holds nothing more.
	os.Remove(filepath.Dir(version.Path))
	return nil
}
