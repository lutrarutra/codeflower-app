package sandbox

import (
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
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// ImportOptions say where `codeflower projects import` puts a project and
// how it sets it up.
type ImportOptions struct {
	// Target is the new project's folder.
	Target string
	// EnvDir is the env directory (--env-dir, or the config's); empty: the
	// environment is in the project.
	EnvDir string
	// ConfiguredWorkspaceDir is the config's workspace_dir and
	// WorkspaceDir --workspace-dir, as for a new project (ChooseWorkspace).
	ConfiguredWorkspaceDir, WorkspaceDir string
	// Folders are this computer's folders for the project to mount, as
	// `codeflower sandbox` takes them.
	Folders Folders
	// Engine is the engine asked for; empty: any.
	Engine string
	// Rebuild restores the environment from its recipe unless a snapshot in
	// the archive fits.
	Rebuild bool
	// Log hears what the import does that takes a while.
	Log io.Writer
}

// Environment states of an imported project.
const (
	ImportedSnapshot      = "snapshot"
	ImportedRestored      = "restored"
	ImportedPartly        = "partly restored"
	ImportedNotRestored   = "not restored"
	ImportedNoEnvironment = "no environment"
)

// ImportResult says what an import made and what is left to do.
type ImportResult struct {
	Project  Project
	Manifest ExportManifest
	// Environment is how the environment came to be (Imported…).
	Environment string
	// Missing are the folders the project mounted where it was exported, by
	// kind, that this import was not given.
	Missing map[string][]string
	// Inputs is where the archive's input folders went, if it had any.
	Inputs   string
	Warnings []string
	// NeedsPull: the image or agents the project needs are not on this
	// computer yet; `codeflower pull` gets them.
	NeedsPull bool
}

// importStagingSuffix names the hidden folder an import unpacks into. It
// stays next to the project until the import is complete, with
// importMarker in it.
const (
	importStagingSuffix = ".codeflower-import"
	importMarker        = "importing.json"
)

// importStaging is the hidden folder next to the project at state an import
// works in.
func importStaging(state string) string {
	return filepath.Join(filepath.Dir(state), "."+filepath.Base(state)+importStagingSuffix)
}

type importOwner struct {
	PID  int    `json:"pid"`
	Host string `json:"host"`
}

func writeImportMarker(staging string) error {
	host, _ := os.Hostname()
	data, err := json.Marshal(importOwner{PID: os.Getpid(), Host: host})
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(staging, importMarker), data, 0o600)
}

// importRunning says whether an import is working on the project at state:
// its staging folder is there and the process that wrote it runs (or runs
// on another computer, where this one cannot tell). left says a staging
// folder is there at all.
func importRunning(state string) (running bool, left bool, owner importOwner) {
	staging := importStaging(state)
	if !isDirectory(staging) {
		return false, false, owner
	}
	data, err := os.ReadFile(filepath.Join(staging, importMarker))
	if err != nil || json.Unmarshal(data, &owner) != nil || owner.PID <= 0 {
		return false, true, owner
	}
	if host, _ := os.Hostname(); owner.Host != "" && owner.Host != host {
		return true, true, owner
	}
	return ProcessAlive(owner.PID), true, owner
}

// CheckNotImporting refuses a project an import is still making, or one an
// import left half made: nothing may start on it. state is the project's
// folder, made or not yet.
func CheckNotImporting(state string) error {
	running, left, owner := importRunning(state)
	switch {
	case running:
		where := fmt.Sprintf("process %d", owner.PID)
		if host, _ := os.Hostname(); owner.Host != "" && owner.Host != host {
			where += " on " + owner.Host
		}
		return fmt.Errorf("%s is still being imported (%s): start it once the import has finished",
			filepath.Base(state), where)
	case left && exists(state):
		return fmt.Errorf("an import of %s did not finish, so the project may be incomplete: remove it "+
			"(codeflower projects remove) and import it again, or remove %s to use it as it is",
			filepath.Base(state), importStaging(state))
	case left:
		return fmt.Errorf("an import of %s did not finish and left %s: remove that folder first",
			filepath.Base(state), importStaging(state))
	}
	return nil
}

// ImportProject makes a new project from an exported one. Everything is
// unpacked into a hidden folder next to Target first; a failure, or ctx
// stopping it, removes that, so there is never half a project.
func ImportProject(ctx context.Context, archive io.Reader, options ImportOptions, progress Progress) (ImportResult, error) {
	var result ImportResult
	if options.Log == nil {
		options.Log = io.Discard
	}
	target, err := filepath.Abs(expandHome(options.Target))
	if err != nil {
		return result, err
	}
	if exists(target) || exists(SettingsFile(target)) {
		return result, fmt.Errorf("%s already exists, and an import never changes it: give the new project another "+
			"name (codeflower projects import FILE NEW), or remove that one first", target)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return result, err
	}
	if parent, err := filepath.EvalSymlinks(filepath.Dir(target)); err == nil {
		target = filepath.Join(parent, filepath.Base(target))
	}
	staging := importStaging(target)
	if running, _, owner := importRunning(target); running {
		return result, fmt.Errorf("another import (process %d) is making %s", owner.PID, target)
	}
	if exists(staging) {
		if err := removeTree(staging); err != nil {
			return result, fmt.Errorf("an earlier import left %s, which could not be removed: %w", staging, err)
		}
	}
	if err := os.Mkdir(staging, 0o700); err != nil {
		return result, err
	}
	// Who is importing, so that nothing starts on the project meanwhile
	// (CheckNotImporting).
	if err := writeImportMarker(staging); err != nil {
		removeTree(staging)
		return result, err
	}
	// Until the end, every failure takes back what the import made.
	var made []string
	done := false
	defer func() {
		if done {
			return
		}
		for index := len(made) - 1; index >= 0; index-- {
			if info, err := os.Lstat(made[index]); err == nil && info.IsDir() {
				removeTree(made[index])
			} else {
				os.Remove(made[index])
			}
		}
		// Last, as its marker keeps sandboxes off the project until then.
		removeTree(staging)
	}()

	m, stop := newMeter(progress)
	m.phase("Unpacking")
	unpacked, err := unpackExport(ctx, archive, staging, m, nil)
	stop()
	if err != nil {
		return result, err
	}
	manifest := unpacked.Manifest
	result.Manifest = manifest
	if unpacked.SnapshotLeftOut {
		result.Warnings = append(result.Warnings, "The archive's environment is not unpacked on Windows, where its links "+
			"would not work in the sandbox: it is rebuilt from its recipe instead.")
	}
	var portable PortableSettings
	if err := yaml.Unmarshal(unpacked.Settings, &portable); err != nil {
		return result, fmt.Errorf("the archive's settings: %w", err)
	}
	portable.Agents, _ = portableAgents(portable.Agents, nil)

	// The project.
	project := filepath.Join(staging, "project")
	if err := os.MkdirAll(project, 0o700); err != nil {
		return result, err
	}
	if err := os.Rename(project, target); err != nil {
		return result, err
	}
	made = append(made, target)
	state, err := prepareState(target)
	if err != nil {
		return result, err
	}
	snapshot := manifest.Has(PartEnv) && hasSnapshot(state)
	var env string
	if options.EnvDir != "" {
		folder := EnvFolder(expandHome(options.EnvDir), state)
		if exists(folder) {
			return result, fmt.Errorf("the env folder %s already exists", folder)
		}
		if env, err = PrepareEnv(folder, state); err != nil {
			return result, err
		}
		made = append(made, env)
		if snapshot {
			if err := moveSnapshot(ctx, state, env); err != nil {
				return result, err
			}
		}
	}
	// The workspace, where a new project's goes.
	moved := filepath.Join(staging, "workspace")
	if err := os.Rename(filepath.Join(state, "workspace"), moved); err != nil {
		return result, err
	}
	if err := os.Mkdir(filepath.Join(state, "workspace"), 0o700); err != nil {
		return result, err
	}
	made = append(made, SettingsFile(state)) // ChooseWorkspace may write it.
	workspaceDir, workspace, err := ChooseWorkspace(state, env, true, options.ConfiguredWorkspaceDir, options.WorkspaceDir)
	if err != nil {
		return result, err
	}
	if workspace == "" {
		workspace = filepath.Join(state, "workspace")
	} else {
		made = append(made, workspace)
	}
	if err := moveContents(ctx, moved, workspace); err != nil {
		return result, err
	}
	result.Project = Project{Name: filepath.Base(state), State: state, Env: env}
	if workspaceDir != "" {
		result.Project.Workspace = workspace
	}

	// Input folders the archive brought: next to the project, mounted as
	// the project's input folders.
	folders := options.Folders
	if inputs := filepath.Join(staging, "inputs"); manifest.Has(PartInputs) && isDirectory(inputs) {
		result.Inputs = state + ".inputs"
		if exists(result.Inputs) {
			return result, fmt.Errorf("%s already exists", result.Inputs)
		}
		if err := os.Rename(inputs, result.Inputs); err != nil {
			return result, err
		}
		made = append(made, result.Inputs)
		entries, _ := os.ReadDir(result.Inputs)
		for _, entry := range entries {
			name := filepath.Join(result.Inputs, entry.Name())
			if entry.IsDir() && !slices.ContainsFunc(folders.Inputs, func(given string) bool { return folderName(given) == entry.Name() }) {
				folders.Inputs = append(folders.Inputs, name)
			}
		}
	}
	result.Missing = missingFolders(manifest.Folders, folders)

	// The settings: only what an export may carry, with a new key.
	settings, err := ReadSettings(SettingsFile(state))
	if err != nil && !errors.Is(err, ErrNoSettings) {
		return result, err
	}
	settings.Image = portable.Image
	settings.IsolateNetwork = portable.IsolateNetwork
	settings.CPUs, settings.Memory, settings.TimeLimit = portable.CPUs, portable.Memory, portable.TimeLimit
	settings.Agents = portable.Agents
	settings.Inputs, settings.Outputs, settings.Code, settings.Skills = absolutes(folders.Inputs), absolutes(folders.Outputs),
		absolutes(folders.Code), absolutes(folders.Skills)
	settings.EnvDir = options.EnvDir
	settings.Engine = options.Engine
	if err := settings.Renew(); err != nil {
		return result, err
	}
	if err := WriteSettings(SettingsFile(state), filepath.Base(state), settings); err != nil {
		return result, err
	}
	if unpacked.Allowlist != nil {
		made = append(made, DefaultAllowlist(state))
		if err := writePrivately(DefaultAllowlist(state), unpacked.Allowlist); err != nil {
			return result, err
		}
	}

	// The environment.
	result.Environment, err = importEnvironment(ctx, &result, settings, snapshot, workspace, options)
	if err != nil {
		return result, err
	}
	if err := writeImportNote(workspace, result); err != nil {
		return result, err
	}
	removeTree(staging)
	done = true
	return result, nil
}

// hasSnapshot says whether the project holds an installed environment.
func hasSnapshot(state string) bool {
	for _, name := range envSnapshotFolders {
		if exists(filepath.Join(state, "env", name)) {
			return true
		}
	}
	return false
}

// moveSnapshot moves the unpacked environment into the env folder.
func moveSnapshot(ctx context.Context, state, env string) error {
	for _, name := range envSnapshotFolders {
		source := filepath.Join(state, "env", name)
		if !exists(source) {
			continue
		}
		if err := moveFolder(ctx, source, filepath.Join(env, "env", name)); err != nil {
			return err
		}
	}
	return nil
}

// removeSnapshot removes the unpacked environment, which does not fit here.
func removeSnapshot(env string) error {
	for _, name := range envSnapshotFolders {
		if err := removeTree(filepath.Join(env, "env", name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// moveFolder renames source to target, or copies it there and removes it
// when they are on different file systems.
func moveFolder(ctx context.Context, source, target string) error {
	if err := os.Rename(source, target); err == nil {
		return nil
	}
	m, stop := newMeter(nil)
	defer stop()
	if err := m.work(ctx).copy(source, target, nil); err != nil {
		return err
	}
	return removeTree(source)
}

// moveContents moves what is in the folder source into the folder target.
func moveContents(ctx context.Context, source, target string) error {
	entries, err := os.ReadDir(source)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := moveFolder(ctx, filepath.Join(source, entry.Name()), filepath.Join(target, entry.Name())); err != nil {
			return err
		}
	}
	info, err := os.Stat(source)
	if err == nil {
		_ = os.Chtimes(target, info.ModTime(), info.ModTime())
	}
	return nil
}

// missingFolders are the names of folders the exported project mounted
// that none of folders is named.
func missingFolders(exported map[string][]string, folders Folders) map[string][]string {
	given := map[string][]string{"input": folders.Inputs, "output": folders.Outputs, "code": folders.Code, "skills": folders.Skills}
	missing := map[string][]string{}
	for kind, names := range exported {
		for _, name := range names {
			if !slices.ContainsFunc(given[kind], func(folder string) bool { return folderName(folder) == name }) {
				missing[kind] = append(missing[kind], name)
			}
		}
	}
	return missing
}

func absolutes(folders []string) []string {
	var result []string
	for _, folder := range folders {
		result = append(result, absolutePath(folder))
	}
	return result
}

func absolutePath(folder string) string {
	absolute, err := filepath.Abs(expandHome(folder))
	if err != nil {
		return folder
	}
	return absolute
}

// restoreCommand restores the environment from its recipe; status 127
// says the image predates codeflower-env-restore.
const restoreCommand = "[ -x /opt/codeflower/bin/codeflower-env-restore ] || exit 127; " +
	". /opt/codeflower/lib/env-setup.sh && exec /opt/codeflower/bin/codeflower-env-restore"

// importEnvironment keeps a snapshot that fits this computer and the
// project's image, and otherwise restores the environment from its recipe
// in a short container of that image, without agents.
func importEnvironment(ctx context.Context, result *ImportResult, settings Settings, snapshot bool, workspace string, options ImportOptions) (string, error) {
	project := result.Project
	manifest := result.Manifest
	hasRecipe := exists(filepath.Join(project.State, "env", "exports"))
	if !snapshot && !hasRecipe {
		return ImportedNoEnvironment, nil
	}
	if !snapshot && !options.Rebuild {
		return ImportedNotRestored, nil
	}
	engine, engineErr := ChooseEngine(detectEngines(ctx), options.Engine, settings.Image)
	image := ""
	var imageErr error
	if engineErr == nil {
		if IsPublished(settings.Image) && options.Rebuild {
			imageErr = EnsureImage(ctx, engine, settings.Image, options.Log)
		} else {
			imageErr = CheckImage(ctx, engine, settings.Image)
		}
		if imageErr == nil {
			image, imageErr = ResolveImage(settings.Image, engine.Name)
		}
	}
	if imageErr != nil || engineErr != nil {
		result.NeedsPull = IsPublished(settings.Image)
	} else if pins, err := ImageAgentPins(ctx, engine, image); err == nil {
		for _, id := range manifest.AgentsUsed {
			if version := pins.Versions[id]; version != "" && !AgentInstalled(id, version) {
				result.NeedsPull = true
			}
		}
	}

	if snapshot {
		platform := "linux/" + runtime.GOARCH
		switch {
		case manifest.Platform != platform:
			result.Warnings = append(result.Warnings, fmt.Sprintf("The archive's environment was installed on %s, "+
				"this computer is %s: it is rebuilt from its recipe instead.", manifest.Platform, platform))
		case image == "":
			result.Warnings = append(result.Warnings, "The archive's environment is kept, but could not be checked "+
				"against the project's image, which is not here: if packages fail to load, run codeflower-env-restore in the sandbox.")
			return ImportedSnapshot, nil
		default:
			identity, err := IdentifyImage(ctx, engine, image)
			if err == nil && sameIdentity(manifest.Image.ImageIdentity, identity) {
				return ImportedSnapshot, nil
			}
			result.Warnings = append(result.Warnings, "The archive's environment was installed for another image than "+
				"the one the project runs here: it is rebuilt from its recipe instead.")
		}
		if err := removeSnapshot(project.envRoot()); err != nil {
			return "", err
		}
	}
	if !options.Rebuild || !hasRecipe {
		return ImportedNotRestored, nil
	}
	switch {
	case engineErr != nil:
		result.Warnings = append(result.Warnings, "The environment was not restored: "+engineErr.Error()+".")
		return ImportedNotRestored, nil
	case imageErr != nil:
		result.Warnings = append(result.Warnings, "The environment was not restored: the project's image "+
			PublishedName(settings.Image)+" is not here ("+imageErr.Error()+").")
		return ImportedNotRestored, nil
	}

	fmt.Fprintf(options.Log, "Restoring the environment from its recipe with %s (this can take a while)…\n", engine.Label)
	logFile, err := os.OpenFile(filepath.Join(project.State, "env", "exports", "restore.log"), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	defer logFile.Close()
	values := ContainerEnvironment()
	values["CODEFLOWER_ENGINE"] = engine.Name
	if identity, err := IdentifyImage(ctx, engine, image); err == nil {
		identity.Environment(values)
	}
	code, err := (Folders{Code: settings.Code}).Binds(nil)
	if err != nil {
		return "", err
	}
	binds := append(ProjectBinds(project.Env, project.Workspace, project.State), code...)
	spec := containerSpec{name: "codeflower-import-" + randomID()[:12], image: image, state: project.State, binds: binds,
		env: values, command: []string{"/bin/sh", "-c", restoreCommand},
		stdout: io.MultiWriter(logFile, prefixLines(options.Log, "  ")), stderr: io.MultiWriter(logFile, prefixLines(options.Log, "  "))}
	cleanup, warning, err := restoreNetwork(ctx, engine, image, &spec, nil)
	if err != nil {
		return "", err
	}
	defer cleanup()
	if warning != "" {
		result.Warnings = append(result.Warnings, warning)
	}
	status, err := runContainer(ctx, engine, spec)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		result.Warnings = append(result.Warnings, "The environment was not restored: "+err.Error()+".")
		return ImportedNotRestored, nil
	}
	switch status {
	case 0:
		return ImportedRestored, nil
	case 127:
		result.Warnings = append(result.Warnings, "The environment was not restored: the project's image "+
			PublishedName(settings.Image)+" predates codeflower-env-restore; the agent can install from the recipe instead.")
		return ImportedNotRestored, nil
	}
	result.Warnings = append(result.Warnings, "Parts of the environment were not restored: see "+
		filepath.Join(project.State, "env", "exports", "restore.log")+".")
	return ImportedPartly, nil
}

// sameIdentity says whether two identities name one image: by digest when
// both have one, else by ID.
func sameIdentity(want, got ImageIdentity) bool {
	if want.Digest != "" && got.Digest != "" {
		return want.Digest == got.Digest
	}
	return want.ID != "" && want.ID == got.ID
}

// prefixLines indents each line written to out.
func prefixLines(out io.Writer, prefix string) io.Writer {
	return &linePrefixer{out: out, prefix: prefix, start: true}
}

type linePrefixer struct {
	out    io.Writer
	prefix string
	start  bool
}

func (l *linePrefixer) Write(data []byte) (int, error) {
	var text strings.Builder
	for _, char := range string(data) {
		if l.start {
			text.WriteString(l.prefix)
		}
		text.WriteRune(char)
		l.start = char == '\n'
	}
	_, err := io.WriteString(l.out, text.String())
	return len(data), err
}

// ImportNote is the file an import leaves in the workspace for the agent,
// which AGENTS.md tells to read it first.
const ImportNote = "IMPORTED.md"

// writeImportNote tells the agent where the project came from and what is
// left to do.
// missingSection lists in IMPORTED.md what the archive left out, why, and
// how to get it back.
func missingSection(missing []ExportMissing) string {
	const most = 200
	var section strings.Builder
	section.WriteString("## Missing files\n\nWhat the export left out, why, and how to get it back. A how that starts " +
		"with `?` is a guess: check it.\n\n")
	for index, entry := range missing {
		if index == most {
			fmt.Fprintf(&section, "- … and %d more\n", len(missing)-most)
			break
		}
		fmt.Fprintf(&section, "- `%s`", entry.Path)
		switch {
		case entry.Files > 1:
			fmt.Fprintf(&section, " (%d files, %s)", entry.Files, sizeText(entry.Bytes))
		case entry.Files == 1:
			fmt.Fprintf(&section, " (%s)", sizeText(entry.Bytes))
		}
		fmt.Fprintf(&section, ": %s.", reasonText(entry.Reason))
		if entry.How != "" {
			fmt.Fprintf(&section, " How to get it: %s", strings.TrimSuffix(entry.How, ".")+".")
		} else {
			section.WriteString(" How to get it: not written down; look for the script that makes it, or ask the user.")
		}
		section.WriteString("\n")
	}
	return section.String() + "\n"
}

func writeImportNote(workspace string, result ImportResult) error {
	manifest := result.Manifest
	var note strings.Builder
	fmt.Fprintf(&note, "# This project was imported\n\n")
	fmt.Fprintf(&note, "It was exported from another computer (project %s, %s) and imported here on %s.\n\n",
		manifest.Project, manifest.Created, time.Now().UTC().Format("2006-01-02"))
	note.WriteString("What came along: the code and configs")
	for _, part := range []struct{ part, text string }{{PartResults, "figures, results and reports"},
		{PartData, "the data (data/, logs/)"}, {PartEnv, "the installed environment"}, {PartInputs, "the input folders"}} {
		if manifest.Has(part.part) {
			note.WriteString(", " + part.text)
		}
	}
	note.WriteString(". Sign-ins, keys and chats never come along.\n\n")
	if _, err := os.Stat(filepath.Join(workspace, ExportNote)); err == nil {
		fmt.Fprintf(&note, "Read `%s` next: the notes the project's agent left for whoever imports it (inputs, how to "+
			"rerun, results to expect). Keep it, and keep it current.\n\n", ExportNote)
	}
	var left []string
	// An archive that lists what it left out says it file by file, below.
	if !manifest.Has(PartResults) && len(manifest.Missing) == 0 {
		left = append(left, "- Figures, results and reports were left out: rerun the scripts in `scripts/` that make "+
			"what the user needs, once the data is there.")
	}
	if !manifest.Has(PartData) && len(manifest.Missing) == 0 {
		left = append(left, "- `data/` and `logs/` were left out: scripts that read from `data/` need it downloaded or "+
			"made again (look for the step that downloads or prepares it).")
	}
	for _, kind := range []string{"input", "output", "code", "skills"} {
		if names := result.Missing[kind]; len(names) > 0 {
			left = append(left, fmt.Sprintf("- The project used %s folders not mounted here: %s. Ask the user to start "+
				"the sandbox with them (`--%s DIR`).", kind, strings.Join(names, ", "), map[string]string{
				"input": "input", "output": "output", "code": "code", "skills": "skills"}[kind]))
		}
	}
	switch result.Environment {
	case ImportedSnapshot:
		left = append(left, "- The environment came installed. If a package fails to load, run `codeflower-env-restore`.")
	case ImportedRestored:
		left = append(left, "- The environment was rebuilt from its recipe (`/codeflower-state/env/exports`). Check "+
			"that the scripts run.")
	case ImportedPartly:
		left = append(left, "- Parts of the environment could not be rebuilt from its recipe: see "+
			"`/codeflower-state/env/exports/restore.json` and `restore.log`. Install what is missing, then run "+
			"`codeflower-env-export`.")
	case ImportedNotRestored:
		left = append(left, "- The environment is not installed yet. Run `codeflower-env-restore` (it rebuilds it from "+
			"`/codeflower-state/env/exports`), fix what fails, then run `codeflower-env-export`.")
	}
	if len(left) > 0 {
		note.WriteString("## Left to do\n\n" + strings.Join(left, "\n") + "\n\n")
	}
	if len(manifest.Missing) > 0 {
		note.WriteString(missingSection(manifest.Missing))
	}
	note.WriteString("Tell the user briefly what is left, do it as far as you can, then delete this file.\n")
	return os.WriteFile(filepath.Join(workspace, ImportNote), []byte(note.String()), 0o600)
}
