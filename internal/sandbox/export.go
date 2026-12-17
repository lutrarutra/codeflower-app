package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"

	"codeflower-app/internal/agents"
)

// ExportOptions say what `codeflower projects export` takes besides the
// code and the environment's recipe.
type ExportOptions struct {
	Results, Data, Inputs, Env bool
	// Refresh runs codeflower-env-export in a short container of the
	// project's image first, when the engine has the image.
	Refresh bool
	// Engine is the engine asked for; empty: the project's, else any.
	Engine    string
	SizeLimit int64
	// DryRun writes nothing and lists every file, left out ones too.
	DryRun bool
}

// ExportCount is how many files and bytes a part has.
type ExportCount struct {
	Files, Bytes int64
}

// ExportFile is one workspace file of a dry run.
type ExportFile struct {
	Path     string
	Part     string
	Size     int64
	Included bool
}

// ExportSummary says what an export took and left out.
type ExportSummary struct {
	Manifest ExportManifest
	// Parts counts what went in, by part; LeftOut what did not, as far as
	// seen (a dry run sees everything; an export does not walk the folders
	// of parts it leaves out).
	Parts   map[string]*ExportCount
	LeftOut map[string]*ExportCount
	// Large are files of the code part's folders left out for their size.
	Large []ExportFile
	// Links are symbolic links in the workspace or input folders, which an
	// export leaves out.
	Links []string
	// HasNote: the workspace has the agent's EXPORT.md.
	HasNote bool
	// SettingsLeftOut are the settings this computer's alone, left out.
	SettingsLeftOut []string
	Warnings        []string
	Files           []ExportFile
}

// PortableSettings are the settings an export carries: none names a path,
// a secret or how this computer reaches the worker.
type PortableSettings struct {
	Image          string `yaml:"image,omitempty"`
	IsolateNetwork bool   `yaml:"isolate_network,omitempty"`
	CPUs           int    `yaml:"cpus,omitempty"`
	Memory         string `yaml:"memory,omitempty"`
	TimeLimit      string `yaml:"time_limit,omitempty"`
	// Agents are the project's agents' settings reduced to portableAgentKeys.
	Agents yaml.Node `yaml:"agents,omitempty"`
}

// portableAgentKeys are the keys of a project's agents: entries that go
// along; the others name keys and endpoints, which stay on this computer.
var portableAgentKeys = []string{"model", "effort", "options", "telemetry"}

// portableSettings reduces settings to what goes along, and names what
// stays.
func portableSettings(settings Settings) (PortableSettings, []string) {
	portable := PortableSettings{Image: settings.Image, IsolateNetwork: settings.IsolateNetwork, CPUs: settings.CPUs,
		Memory: settings.Memory, TimeLimit: settings.TimeLimit}
	var leftOut []string
	for key, set := range map[string]bool{
		"bind": len(settings.Binds) > 0, "env": len(settings.Env) > 0, "engine_args": settings.EngineArgs != "",
		"allowlist (a file named in the settings)": settings.Allowlist != "", "jobs": settings.Jobs != "",
		"forward_to": settings.ForwardTo != "", "advertise_host": settings.AdvertiseHost != "",
	} {
		if set {
			leftOut = append(leftOut, key)
		}
	}
	portable.Agents, leftOut = portableAgents(settings.Agents, leftOut)
	sort.Strings(leftOut)
	return portable, leftOut
}

// portableAgents keeps portableAgentKeys of each agent's entry.
func portableAgents(node yaml.Node, leftOut []string) (yaml.Node, []string) {
	if node.Kind != yaml.MappingNode {
		return yaml.Node{}, leftOut
	}
	kept := yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	for index := 0; index+1 < len(node.Content); index += 2 {
		name, entry := node.Content[index], node.Content[index+1]
		if entry.Kind != yaml.MappingNode {
			continue
		}
		reduced := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		for field := 0; field+1 < len(entry.Content); field += 2 {
			if slices.Contains(portableAgentKeys, entry.Content[field].Value) {
				reduced.Content = append(reduced.Content, entry.Content[field], entry.Content[field+1])
			} else {
				leftOut = append(leftOut, "agents."+name.Value+"."+entry.Content[field].Value)
			}
		}
		if len(reduced.Content) > 0 {
			kept.Content = append(kept.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: name.Value}, reduced)
		}
	}
	if len(kept.Content) == 0 {
		return yaml.Node{}, leftOut
	}
	return kept, leftOut
}

// envSnapshotFolders are the folders of env/ that --with-env takes: what
// the agent installed. env/exports goes in any case.
var envSnapshotFolders = []string{"venv", "venvs", "conda", "R", "renv", "npm", "cargo", "src"}

// exportsLeftOut are files in env/exports that belong to this computer.
var exportsLeftOut = []string{"restore.json", "restore.log"}

// workspaceRoot is where the project's workspace is on this computer.
func (p Project) workspaceRoot() string {
	if p.Workspace != "" {
		return p.Workspace
	}
	return filepath.Join(p.State, "workspace")
}

// envRoot is the folder whose env/ is the project's environment.
func (p Project) envRoot() string {
	if p.Env != "" {
		return p.Env
	}
	return p.State
}

// ExportProject writes the project as an archive to out (nothing with
// DryRun). Messages, such as the recipe's refresh, go to log.
func ExportProject(ctx context.Context, p Project, out io.Writer, options ExportOptions, log io.Writer, progress Progress) (ExportSummary, error) {
	summary := ExportSummary{Parts: map[string]*ExportCount{}, LeftOut: map[string]*ExportCount{}}
	if options.Env && !options.DryRun {
		if err := p.checkStopped("export the environment of"); err != nil {
			return summary, err
		}
		if err := p.checkNoActiveJobs("export the environment of"); err != nil {
			return summary, err
		}
	} else if running := p.Running(); len(running) > 0 {
		summary.Warnings = append(summary.Warnings, fmt.Sprintf("A sandbox uses the project (process %d): "+
			"files it writes meanwhile may be exported half written.", running[0].PID))
	}
	settings, err := ReadSettings(p.Settings())
	if err != nil && !errors.Is(err, ErrNoSettings) {
		return summary, err
	}
	if options.SizeLimit <= 0 {
		options.SizeLimit = DefaultExportSizeLimit
	}
	// Each step before the archive's files can take minutes on a big
	// workspace or a slow file system: the terminal shows which one runs
	// (counts or time), other outputs get a line as each starts.
	m, stop := newMeter(progress)
	defer stop()
	step := func(doing, line string) {
		m.phase(doing)
		if progress == nil {
			fmt.Fprintln(log, line)
		}
	}

	manifest := ExportManifest{Format: ExportFormat, App: AppVersion, Created: time.Now().UTC().Format(time.RFC3339),
		Project: p.Name, Platform: "linux/" + runtime.GOARCH, Parts: []string{PartCode}, SizeLimit: options.SizeLimit,
		Folders: map[string][]string{}}
	for part, wanted := range map[string]bool{PartResults: options.Results, PartData: options.Data, PartEnv: options.Env,
		PartInputs: options.Inputs} {
		if wanted {
			manifest.Parts = append(manifest.Parts, part)
		}
	}
	sort.Strings(manifest.Parts[1:])
	manifest.Image.Name = settings.Image
	if tag, ok := publishedTag(settings.Image); ok {
		manifest.Image.Tag = tag
	}
	for kind, folders := range map[string][]string{"input": settings.Inputs, "output": settings.Outputs,
		"code": settings.Code, "skills": settings.Skills} {
		for _, folder := range folders {
			manifest.Folders[kind] = append(manifest.Folders[kind], folderName(folder))
		}
	}
	manifest.AgentsUsed = agentsUsed(p.State)
	step("Looking through", "Looking through the workspace for what the export leaves out…")
	if manifest.Missing, err = exportMissing(ctx, p, settings, options, m); err != nil {
		return summary, err
	}
	if _, err := os.Stat(filepath.Join(p.workspaceRoot(), ExportNote)); err == nil {
		summary.HasNote = true
	}

	if !options.DryRun {
		refreshed, warning := refreshRecipe(ctx, p, settings, options, &manifest, step)
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		manifest.Environment.Refreshed = refreshed
		if warning != "" {
			summary.Warnings = append(summary.Warnings, warning)
		}
	}
	manifest.Environment.ExportedAt = recipeTime(p)
	manifest.Environment.Recipe = hasRecipe(p)
	if !manifest.Environment.Refreshed && recipeStale(p) {
		manifest.Environment.Stale = true
		summary.Warnings = append(summary.Warnings, "The environment changed after its recipe was written "+
			"(env/exports): start the sandbox and run codeflower-env-export, or export where the engine has the project's image.")
	}

	portable, leftOut := portableSettings(settings)
	summary.SettingsLeftOut = leftOut
	settingsYAML, err := yaml.Marshal(portable)
	if err != nil {
		return summary, err
	}
	manifestJSON, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return summary, err
	}
	summary.Manifest = manifest

	if options.DryRun {
		step("Listing", "Listing what goes where…")
	} else {
		step("Exporting", "Writing the archive…")
	}
	writer := newExportWriter(ctx, out, options.DryRun, m)
	if err := writer.addData(ExportManifestName, manifestJSON); err != nil {
		return summary, err
	}
	if err := writer.addData(exportSettingsName, settingsYAML); err != nil {
		return summary, err
	}
	if data, err := os.ReadFile(p.Allowlist()); err == nil {
		if err := writer.addData(exportAllowlistName, data); err != nil {
			return summary, err
		}
	}
	if err := exportWorkspace(writer, p, options, &summary); err != nil {
		return summary, err
	}
	if err := exportExports(writer, p, &summary); err != nil {
		return summary, err
	}
	if plugins := filepath.Join(p.State, "plugins", "plugins.json"); exists(plugins) {
		if err := exportTree(writer, plugins, exportProjectPrefix+"plugins/plugins.json", PartCode, false, &summary); err != nil {
			return summary, err
		}
	}
	if options.Env {
		for _, name := range envSnapshotFolders {
			source := filepath.Join(p.envRoot(), "env", name)
			if !exists(source) {
				continue
			}
			if err := exportTree(writer, source, exportProjectPrefix+"env/"+name, PartEnv, true, &summary); err != nil {
				return summary, err
			}
		}
	}
	if options.Inputs {
		seen := map[string]bool{}
		for _, folder := range settings.Inputs {
			name := folderName(folder)
			if seen[name] {
				summary.Warnings = append(summary.Warnings, fmt.Sprintf("Two input folders are named %s: only the first is exported.", name))
				continue
			}
			seen[name] = true
			source := expandHome(folder)
			if !isDirectory(source) {
				summary.Warnings = append(summary.Warnings, fmt.Sprintf("The input folder %s is not there: not exported.", source))
				continue
			}
			if err := exportTree(writer, source, exportInputsPrefix+name, PartInputs, false, &summary); err != nil {
				return summary, err
			}
		}
	}
	if err := writer.close(); err != nil {
		return summary, err
	}
	return summary, nil
}

// exportWorkspace adds the workspace's files of the parts asked for.
func exportWorkspace(writer *exportWriter, p Project, options ExportOptions, summary *ExportSummary) error {
	root := p.workspaceRoot()
	rules := readWorkspaceRules(root, options.SizeLimit)
	included := options.includes
	leave := func(part string, size int64) {
		count := summary.LeftOut[part]
		if count == nil {
			count = &ExportCount{}
			summary.LeftOut[part] = count
		}
		count.Files++
		count.Bytes += size
	}
	return filepath.WalkDir(root, func(full string, entry fs.DirEntry, err error) error {
		if err != nil {
			if full == root {
				return nil // A project that never started has no workspace.
			}
			return err
		}
		relative, _ := filepath.Rel(root, full)
		relative = filepath.ToSlash(relative)
		name := exportProjectPrefix + "workspace"
		if relative != "." {
			name += "/" + relative
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		switch {
		case entry.IsDir():
			if relative != "." {
				if part, ok := rules.folderPart(relative); ok && (part == partNever || !included(part) && !options.DryRun) {
					return filepath.SkipDir
				} else if ok && !included(part) {
					return nil // A dry run counts what it leaves out.
				}
			}
			return writer.addFolder(name, info)
		case info.Mode()&fs.ModeSymlink != 0:
			summary.Links = append(summary.Links, "workspace/"+relative)
			return nil
		case !info.Mode().IsRegular():
			return nil
		}
		part := rules.filePart(relative, info.Size())
		if part == partNever {
			return nil
		}
		file := ExportFile{Path: relative, Part: part, Size: info.Size(), Included: included(part)}
		if options.DryRun {
			summary.Files = append(summary.Files, file)
		}
		if !file.Included {
			leave(part, info.Size())
			if part == PartData && info.Size() > rules.sizeLimit {
				if folderPart, ok := rules.folderPart(filepathDir(relative)); !ok || folderPart != PartData {
					summary.Large = append(summary.Large, file)
				}
			}
			return nil
		}
		summary.count(part, info.Size())
		return writer.addFile(name, full, info, false)
	})
}

// includes says whether an export with these options takes a part of the
// workspace.
func (o ExportOptions) includes(part string) bool {
	switch part {
	case PartCode:
		return true
	case PartResults:
		return o.Results
	case PartData:
		return o.Data
	}
	return false
}

// exportMissing lists what the export leaves out of the workspace and the
// input folders, with how to get each back from the workspace's EXPORT.md.
func exportMissing(ctx context.Context, p Project, settings Settings, options ExportOptions, m *meter) ([]ExportMissing, error) {
	root := p.workspaceRoot()
	missing, err := workspaceMissing(ctx, root, readWorkspaceRules(root, options.SizeLimit), options.includes, m)
	if err != nil {
		return nil, err
	}
	if !options.Inputs {
		for _, folder := range settings.Inputs {
			missing = append(missing, ExportMissing{Path: "/data/input/" + folderName(folder) + "/", Part: PartInputs,
				Reason: ReasonInput})
		}
	}
	notes := exportNotes(root)
	for index := range missing {
		missing[index].How = howFor(notes, missing[index].Path)
	}
	return missing, nil
}

func filepathDir(relative string) string {
	if index := strings.LastIndex(relative, "/"); index >= 0 {
		return relative[:index]
	}
	return "."
}

func (s *ExportSummary) count(part string, size int64) {
	count := s.Parts[part]
	if count == nil {
		count = &ExportCount{}
		s.Parts[part] = count
	}
	count.Files++
	count.Bytes += size
}

// exportExports adds the environment's recipe, which is always in the
// project (an env folder mounts it back).
func exportExports(writer *exportWriter, p Project, summary *ExportSummary) error {
	root := filepath.Join(p.State, "env", "exports")
	entries, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if slices.Contains(exportsLeftOut, entry.Name()) || !entry.Type().IsRegular() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		summary.count(PartCode, info.Size())
		if err := writer.addFile(exportProjectPrefix+"env/exports/"+entry.Name(), filepath.Join(root, entry.Name()), info, false); err != nil {
			return err
		}
	}
	return nil
}

// exportTree adds a file or a folder with everything in it. With links,
// symbolic links go in as they are and hard links as links; without, they
// are left out and named in the summary.
func exportTree(writer *exportWriter, source, name, part string, links bool, summary *ExportSummary) error {
	return filepath.WalkDir(source, func(full string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, _ := filepath.Rel(source, full)
		target := name
		if relative != "." {
			target += "/" + filepath.ToSlash(relative)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		switch {
		case entry.IsDir():
			return writer.addFolder(target, info)
		case info.Mode()&fs.ModeSymlink != 0:
			if links {
				return writer.addLink(target, full, info)
			}
			summary.Links = append(summary.Links, strings.TrimPrefix(target, exportProjectPrefix))
			return nil
		case !info.Mode().IsRegular():
			return nil
		}
		summary.count(part, info.Size())
		return writer.addFile(target, full, info, links)
	})
}

// agentsUsed are the agents of the project's chats (sessions/<agent>-<id>).
func agentsUsed(state string) []string {
	entries, _ := os.ReadDir(filepath.Join(state, "sessions"))
	var used []string
	for _, id := range agents.IDs() {
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), id+"-") {
				used = append(used, id)
				break
			}
		}
	}
	return used
}

// detectEngines finds the engines for export and import; tests replace it.
var detectEngines = DetectEngines

// refreshCommand writes the recipe in an image with or without
// codeflower-env-export's environment.json: older images have the script
// too.
const refreshCommand = ". /opt/codeflower/lib/env-setup.sh && exec /opt/codeflower/bin/codeflower-env-export"

// refreshRecipe writes the environment's recipe again in a short container
// of the project's image, without network or agents, when the engine has
// that image; it never downloads one. It also records the image's identity
// and agent pins in the manifest. It says whether it refreshed the recipe,
// and why not when it was asked to. step says what it does as it starts.
func refreshRecipe(ctx context.Context, p Project, settings Settings, options ExportOptions, manifest *ExportManifest, step func(doing, line string)) (bool, string) {
	requested := options.Engine
	if requested == "" {
		requested = settings.Engine
	}
	notRefreshed := func(reason string) (bool, string) {
		if !options.Refresh {
			return false, ""
		}
		return false, "The environment's recipe was not refreshed (" + reason + "): it is as the agent last wrote it."
	}
	step("Looking for the image of", "Looking for the project's image…")
	engine, err := ChooseEngine(detectEngines(ctx), requested, settings.Image)
	if err != nil {
		return notRefreshed(err.Error())
	}
	if err := CheckImage(ctx, engine, settings.Image); err != nil {
		return notRefreshed(engine.Label + " does not have the project's image " + PublishedName(settings.Image) + " here")
	}
	image, err := ResolveImage(settings.Image, engine.Name)
	if err != nil {
		return notRefreshed(err.Error())
	}
	if identity, err := IdentifyImage(ctx, engine, image); err == nil {
		manifest.Image.ImageIdentity = identity
	}
	if pins, err := ImageAgentPins(ctx, engine, image); err == nil && len(pins.Versions) > 0 {
		manifest.AgentPins = pins.Versions
	}
	if !options.Refresh {
		return false, ""
	}
	step("Writing the environment's recipe of", fmt.Sprintf("Writing the environment's recipe with %s (on a big "+
		"environment or a slow file system this takes minutes)…", engine.Label))
	values := ContainerEnvironment()
	values["CODEFLOWER_ENGINE"] = engine.Name
	values["CODEFLOWER_NETWORK"] = "isolated"
	manifest.Image.ImageIdentity.Environment(values)
	var output bytes.Buffer
	captured := &limitedBuffer{mutex: &sync.Mutex{}, buffer: &output, limit: 64 << 10}
	code, err := runContainer(ctx, engine, containerSpec{
		name: "codeflower-export-" + randomID()[:12], image: image, state: p.State,
		binds: EnvBinds(p.Env, p.State), env: values, noNetwork: true,
		command: []string{"/bin/sh", "-c", refreshCommand},
		stdout:  captured, stderr: captured,
	})
	if err != nil {
		return notRefreshed(err.Error())
	}
	if code != 0 {
		return notRefreshed(fmt.Sprintf("exit status %d: %s", code, lastLines(strings.TrimSpace(captured.String()), 10)))
	}
	return true, ""
}

// limitedBuffer keeps the last limit bytes written; stdout and stderr may
// share one.
type limitedBuffer struct {
	mutex  *sync.Mutex
	buffer *bytes.Buffer
	limit  int
}

func (l *limitedBuffer) Write(data []byte) (int, error) {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	l.buffer.Write(data)
	if extra := l.buffer.Len() - l.limit; extra > 0 {
		l.buffer.Next(extra)
	}
	return len(data), nil
}

func (l *limitedBuffer) String() string {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	return l.buffer.String()
}

func lastLines(text string, count int) string {
	lines := strings.Split(text, "\n")
	if len(lines) > count {
		lines = lines[len(lines)-count:]
	}
	return strings.Join(lines, "\n")
}

// recipeTime is when the recipe was last written, as it says.
func recipeTime(p Project) string {
	data, err := os.ReadFile(filepath.Join(p.State, "env", "exports", "exported-at"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// hasRecipe says whether the project has a recipe of its environment.
func hasRecipe(p Project) bool {
	entries, _ := os.ReadDir(filepath.Join(p.State, "env", "exports"))
	for _, entry := range entries {
		if !slices.Contains(exportsLeftOut, entry.Name()) {
			return true
		}
	}
	return false
}

// recipeStale says whether the environment has changed since its recipe was
// written: a package folder newer than exported-at.
func recipeStale(p Project) bool {
	stamp, err := os.Stat(filepath.Join(p.State, "env", "exports", "exported-at"))
	env := filepath.Join(p.envRoot(), "env")
	var newest time.Time
	for _, pattern := range []string{"venv/lib/python*/site-packages", "venvs/*/lib/python*/site-packages",
		"conda/*/conda-meta", "R/*"} {
		matches, _ := filepath.Glob(filepath.Join(env, pattern))
		for _, match := range matches {
			if filepath.Base(match) == "renv-cache" {
				continue
			}
			if info, err := os.Stat(match); err == nil && info.ModTime().After(newest) {
				newest = info.ModTime()
			}
		}
	}
	if newest.IsZero() {
		return false
	}
	return err != nil || newest.After(stamp.ModTime())
}
