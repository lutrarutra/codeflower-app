package sandbox

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

func TestWorkspaceParts(t *testing.T) {
	workspace := t.TempDir()
	writeFile(t, filepath.Join(workspace, ExportIgnoreFile), "secrets/\n*.key\n!public.key\n")
	writeFile(t, filepath.Join(workspace, ".gitignore"), "/cache-*\n*.csv\n")
	rules := readWorkspaceRules(workspace, 100)
	for _, test := range []struct {
		path string
		size int64
		want string
	}{
		{"scripts/01_qc.py", 10, PartCode},
		{"scripts/config.yaml", 10, PartCode},
		{"AGENTS.md", 10, PartCode},
		{"roots/idea.md", 10, PartCode},
		{"scripts/big.bin", 101, PartData},
		{"figures/umap.png", 1000, PartResults},
		{"results/table.tsv", 10, PartResults},
		{"reports/study.html", 10, PartResults},
		{"data/counts.h5ad", 10, PartData},
		{"logs/run.log", 10, PartData},
		{"results", 10, PartResults},
		{".git/objects/pack/pack-1.pack", 5000, PartCode},
		{"scripts/__pycache__/x.pyc", 10, partNever},
		{".snakemake/log/x", 10, partNever},
		{"secrets/token", 10, partNever},
		{"scripts/id.key", 10, partNever},
		{"scripts/public.key", 10, PartCode},
		{"scripts/table.csv", 10, PartData},
		{"cache-1/x", 10, PartData},
		{"scripts/cache-1/x", 10, PartCode},
		{".data.codeflower-partial/x", 10, partNever},
	} {
		if got := rules.filePart(test.path, test.size); got != test.want {
			t.Errorf("filePart(%q, %d) = %q, want %q", test.path, test.size, got, test.want)
		}
	}
}

func TestIgnorePatterns(t *testing.T) {
	for _, test := range []struct {
		pattern, path string
		folder, want  bool
	}{
		{"*.h5ad", "a/b/x.h5ad", false, true},
		{"build/", "build", true, true},
		{"build/", "build", false, false},
		{"build/", "src/build/x.o", false, true},
		{"/top.txt", "top.txt", false, true},
		{"/top.txt", "sub/top.txt", false, false},
		{"docs/*.md", "docs/a.md", false, true},
		{"docs/*.md", "x/docs/a.md", false, false},
		{"**/tmp", "a/b/tmp", true, true},
		{"a/**/z", "a/z", false, true},
		{"a/**/z", "a/b/c/z", false, true},
		{"# comment", "# comment", false, false},
	} {
		list := ignoreList{}
		if pattern, ok := parseIgnorePattern(test.pattern); ok {
			list = append(list, pattern)
		}
		if got := list.matches(test.path, test.folder); got != test.want {
			t.Errorf("%q matches %q (folder %v) = %v, want %v", test.pattern, test.path, test.folder, got, test.want)
		}
	}
}

func TestPortableSettingsLeaveSecretsAndPaths(t *testing.T) {
	var settings Settings
	err := yaml.Unmarshal([]byte(`
image: ghcr.io/lutrarutra/codeflower-sandbox:0.50.0
input: [/Users/me/data/study42]
bind: [/Users/me/.ssh:/root/.ssh]
env: [TOKEN=secret]
engine_args: --gpus all
cpus: 8
isolate_network: true
key: abc
agents:
  claude:
    model: opus
    api_key_file: ~/.keys/anthropic
  codex:
    base_url: https://llm.example
`), &settings)
	if err != nil {
		t.Fatal(err)
	}
	settings.Agents = agentsNode(t, settings)
	portable, leftOut := portableSettings(settings)
	data, err := yaml.Marshal(portable)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for _, gone := range []string{".ssh", "secret", "gpus", "abc", "api_key_file", "anthropic", "base_url", "/Users/me"} {
		if strings.Contains(text, gone) {
			t.Errorf("the portable settings hold %q:\n%s", gone, text)
		}
	}
	for _, kept := range []string{"codeflower-sandbox:0.50.0", "cpus: 8", "isolate_network: true", "model: opus"} {
		if !strings.Contains(text, kept) {
			t.Errorf("the portable settings lack %q:\n%s", kept, text)
		}
	}
	for _, want := range []string{"bind", "env", "engine_args", "agents.claude.api_key_file", "agents.codex.base_url"} {
		if !strings.Contains(strings.Join(leftOut, ","), want) {
			t.Errorf("left out %v, want %s named", leftOut, want)
		}
	}
}

// agentsNode is the agents: entry as ReadSettings keeps it.
func agentsNode(t *testing.T, settings Settings) yaml.Node {
	t.Helper()
	data, err := yaml.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "p.sandbox.yaml")
	writeFile(t, file, string(data))
	read, err := ReadSettings(file)
	if err != nil {
		t.Fatal(err)
	}
	return read.Agents
}

// noEngines makes export and import find no container engine.
func noEngines(t *testing.T) {
	t.Helper()
	saved := detectEngines
	detectEngines = func(context.Context) []EngineStatus { return nil }
	t.Cleanup(func() { detectEngines = saved })
}

// exportFixture is a project with a bit of everything, and its settings.
func exportFixture(t *testing.T) Project {
	t.Helper()
	state, err := PrepareState(filepath.Join(t.TempDir(), "projects", "study42"))
	if err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(state, "workspace")
	writeFile(t, filepath.Join(workspace, "scripts", "01_qc.py"), "print('qc')\n")
	writeFile(t, filepath.Join(workspace, "scripts", "huge.bin"), strings.Repeat("x", 2000))
	writeFile(t, filepath.Join(workspace, "figures", "umap.png"), "png")
	writeFile(t, filepath.Join(workspace, "data", "counts.h5ad"), "h5ad")
	writeFile(t, filepath.Join(workspace, "secret.txt"), "do not export")
	writeFile(t, filepath.Join(workspace, ExportIgnoreFile), "secret.txt\n")
	if err := os.Symlink("/etc/passwd", filepath.Join(workspace, "scripts", "link")); err != nil {
		t.Fatal(err)
	}
	old := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(workspace, "scripts", "01_qc.py"), old, old); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(state, "harness", "claude", ".credentials.json"), "login")
	writeFile(t, filepath.Join(state, "sessions", "claude-1", "meta.json"), "{}")
	writeFile(t, filepath.Join(state, "env", "exports", "venv-requirements.txt"), "six==1.16.0\n")
	writeFile(t, filepath.Join(state, "env", "exports", "exported-at"), "2026-12-01T00:00:00Z\n")
	writeFile(t, filepath.Join(state, "env", "exports", "restore.log"), "this computer's")
	writeFile(t, filepath.Join(state, "plugins", "plugins.json"), `{"plugins":{}}`)
	writeFile(t, filepath.Join(state, "env", "venv", "lib", "python3.14", "site-packages", "six.py"), "six")
	if err := os.Symlink("/opt/conda/bin/python3", filepath.Join(state, "env", "venv", "python")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(state, "env", "venv", "lib", "python3.14", "site-packages", "six.py"),
		filepath.Join(state, "env", "venv", "six-copy.py")); err != nil {
		t.Fatal(err)
	}
	input := filepath.Join(t.TempDir(), "study42-raw")
	writeFile(t, filepath.Join(input, "sample.csv"), "a,b\n")
	settings := Settings{Engine: "docker", Inputs: []string{input}, Binds: []string{"/Users/me/.ssh:/root/.ssh"}, Port: 4242}
	if err := settings.Renew(); err != nil {
		t.Fatal(err)
	}
	if err := WriteSettings(SettingsFile(state), "study42", settings); err != nil {
		t.Fatal(err)
	}
	writeFile(t, DefaultAllowlist(state), "@pypi\n")
	project, err := OpenProject(state, "")
	if err != nil {
		t.Fatal(err)
	}
	return project
}

func exportArchive(t *testing.T, project Project, options ExportOptions) ([]byte, ExportSummary) {
	t.Helper()
	var archive bytes.Buffer
	options.SizeLimit = 1000
	summary, err := ExportProject(context.Background(), project, &archive, options, io.Discard, nil)
	if err != nil {
		t.Fatal(err)
	}
	return archive.Bytes(), summary
}

func archiveNames(t *testing.T, archive []byte) []string {
	t.Helper()
	decompressed, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	reader := tar.NewReader(decompressed)
	var names []string
	for {
		header, err := reader.Next()
		if err == io.EOF {
			return names
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, header.Name)
	}
}

func TestExportTakesCodeAndRecipeOnly(t *testing.T) {
	noEngines(t)
	project := exportFixture(t)
	archive, summary := exportArchive(t, project, ExportOptions{})
	names := strings.Join(archiveNames(t, archive), "\n")
	if !strings.HasPrefix(names, ExportManifestName+"\n") || !strings.HasSuffix(names, exportSumsName) {
		t.Errorf("the manifest must come first and the checksums last:\n%s", names)
	}
	for _, want := range []string{"project/workspace/scripts/01_qc.py", "project/workspace/" + ExportIgnoreFile,
		"project/env/exports/venv-requirements.txt", "project/plugins/plugins.json", exportSettingsName, exportAllowlistName} {
		if !strings.Contains(names, want) {
			t.Errorf("the export lacks %s:\n%s", want, names)
		}
	}
	for _, gone := range []string{"huge.bin", "umap.png", "counts.h5ad", "secret.txt", "credentials", "sessions",
		"restore.log", "scripts/link", "env/venv", "inputs/"} {
		if strings.Contains(names, gone) {
			t.Errorf("the export holds %s:\n%s", gone, names)
		}
	}
	if len(summary.Large) != 1 || summary.Large[0].Path != "scripts/huge.bin" {
		t.Errorf("large files left out = %v, want scripts/huge.bin", summary.Large)
	}
	if len(summary.Links) != 1 || summary.Links[0] != "workspace/scripts/link" {
		t.Errorf("links left out = %v", summary.Links)
	}
	if summary.Manifest.Project != "study42" || summary.Manifest.Folders["input"][0] != "study42-raw" ||
		strings.Join(summary.Manifest.AgentsUsed, ",") != "claude" {
		t.Errorf("manifest = %+v", summary.Manifest)
	}
	if !strings.Contains(strings.Join(summary.SettingsLeftOut, ","), "bind") {
		t.Errorf("settings left out = %v, want bind named", summary.SettingsLeftOut)
	}
}

func TestExportDryRunListsEverythingAndWritesNothing(t *testing.T) {
	noEngines(t)
	project := exportFixture(t)
	var archive bytes.Buffer
	summary, err := ExportProject(context.Background(), project, &archive, ExportOptions{DryRun: true, SizeLimit: 1000}, io.Discard, nil)
	if err != nil {
		t.Fatal(err)
	}
	if archive.Len() != 0 {
		t.Errorf("a dry run wrote %d bytes", archive.Len())
	}
	parts := map[string]string{}
	for _, file := range summary.Files {
		parts[file.Path] = fmt.Sprintf("%s %v", file.Part, file.Included)
	}
	for path, want := range map[string]string{"scripts/01_qc.py": "code true", "scripts/huge.bin": "data false",
		"figures/umap.png": "results false", "data/counts.h5ad": "data false"} {
		if parts[path] != want {
			t.Errorf("%s: %q, want %q", path, parts[path], want)
		}
	}
	if _, ok := parts["secret.txt"]; ok {
		t.Error("the dry run lists a file .codeflowerignore names")
	}
}

func TestExportSaysWhatItDoesBeforeTheArchive(t *testing.T) {
	noEngines(t)
	project := exportFixture(t)

	// Without a terminal, a line as each step starts.
	var log bytes.Buffer
	if _, err := ExportProject(context.Background(), project, io.Discard, ExportOptions{Refresh: true, SizeLimit: 1000}, &log, nil); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Looking through the workspace", "Looking for the project's image", "Writing the archive"} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("log %q does not say %q", log.String(), want)
		}
	}

	// With a terminal, the steps go to its progress line, not the log.
	log.Reset()
	options := ExportOptions{DryRun: true, SizeLimit: 1000}
	if _, err := ExportProject(context.Background(), project, io.Discard, options, &log, func(ProgressReport) {}); err != nil {
		t.Fatal(err)
	}
	if log.Len() != 0 {
		t.Errorf("with progress the log has %q", log.String())
	}

	// The walk for what stays behind counts every file it looks at, left out
	// or not, and stops with Ctrl+C.
	root := project.workspaceRoot()
	rules := readWorkspaceRules(root, 1000)
	m := &meter{}
	m.phase("Looking through")
	if _, err := workspaceMissing(context.Background(), root, rules, options.includes, m); err != nil {
		t.Fatal(err)
	}
	if files := m.files.Load(); files < int64(len(exportFixtureFiles(t, root))) {
		t.Errorf("counted %d files, want every one", files)
	}
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := workspaceMissing(stopped, root, rules, options.includes, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("a stopped walk: %v", err)
	}
}

// exportFixtureFiles lists the regular files below root.
func exportFixtureFiles(t *testing.T, root string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && entry.Type().IsRegular() {
			files = append(files, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestExportImportRoundTrip(t *testing.T) {
	noEngines(t)
	project := exportFixture(t)
	original, _ := ReadSettings(project.Settings())
	archive, _ := exportArchive(t, project, ExportOptions{Results: true, Data: true, Inputs: true})
	target := filepath.Join(t.TempDir(), "elsewhere", "study42")
	result, err := ImportProject(context.Background(), bytes.NewReader(archive), ImportOptions{Target: target}, nil)
	if err != nil {
		t.Fatal(err)
	}
	state := result.Project.State
	workspace := filepath.Join(state, "workspace")
	for path, want := range map[string]string{"scripts/01_qc.py": "print('qc')\n", "figures/umap.png": "png",
		"data/counts.h5ad": "h5ad", "scripts/huge.bin": strings.Repeat("x", 2000)} {
		data, err := os.ReadFile(filepath.Join(workspace, path))
		if err != nil || string(data) != want {
			t.Errorf("%s = %q, %v; want %q", path, data, err, want)
		}
	}
	info, err := os.Stat(filepath.Join(workspace, "scripts", "01_qc.py"))
	if err != nil || !info.ModTime().Equal(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)) {
		t.Errorf("modification time not kept: %v", info.ModTime())
	}
	for _, gone := range []string{filepath.Join(workspace, "secret.txt"), filepath.Join(state, "harness", "claude", ".credentials.json"),
		filepath.Join(state, "sessions", "claude-1")} {
		if exists(gone) {
			t.Errorf("%s came along", gone)
		}
	}
	if !exists(filepath.Join(state, "env", "exports", "venv-requirements.txt")) || !exists(filepath.Join(state, "plugins", "plugins.json")) {
		t.Error("the recipe or the plugins did not come along")
	}
	if !exists(filepath.Join(workspace, ImportNote)) || !exists(DefaultAllowlist(state)) {
		t.Error("no import note or allowlist")
	}
	if !exists(filepath.Join(state+".inputs", "study42-raw", "sample.csv")) {
		t.Error("the input folder did not come along")
	}
	settings, err := ReadSettings(SettingsFile(state))
	if err != nil {
		t.Fatal(err)
	}
	if settings.Key == "" || settings.Key == original.Key || settings.Port != 0 || len(settings.Binds) != 0 || settings.Engine != "" {
		t.Errorf("settings = %+v", settings)
	}
	if len(settings.Inputs) != 1 || settings.Inputs[0] != filepath.Join(state+".inputs", "study42-raw") {
		t.Errorf("inputs = %v", settings.Inputs)
	}
	if result.Environment != ImportedNotRestored && result.Environment != ImportedSnapshot {
		t.Errorf("environment = %q", result.Environment)
	}
	if staging := filepath.Join(filepath.Dir(state), ".study42"+importStagingSuffix); exists(staging) {
		t.Error("the staging folder is left")
	}
}

// unpackSnapshot sets whether the reader unpacks the archive's installed
// environment, as on Linux and macOS (true) or on Windows (false).
func unpackSnapshot(t *testing.T, unpack bool) {
	previous := skipSnapshot
	skipSnapshot = !unpack
	t.Cleanup(func() { skipSnapshot = previous })
}

func TestImportKeepsSnapshotLinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows leaves the snapshot out (TestImportRebuildsWhereTheSnapshotsLinksWouldNotWork)")
	}
	noEngines(t)
	project := exportFixture(t)
	archive, _ := exportArchive(t, project, ExportOptions{Env: true})
	target := filepath.Join(t.TempDir(), "study42")
	result, err := ImportProject(context.Background(), bytes.NewReader(archive), ImportOptions{Target: target}, nil)
	if err != nil {
		t.Fatal(err)
	}
	venv := filepath.Join(result.Project.State, "env", "venv")
	if link, err := os.Readlink(filepath.Join(venv, "python")); err != nil || link != "/opt/conda/bin/python3" {
		t.Errorf("link = %q, %v", link, err)
	}
	first, err1 := os.Stat(filepath.Join(venv, "lib", "python3.14", "site-packages", "six.py"))
	second, err2 := os.Stat(filepath.Join(venv, "six-copy.py"))
	if err1 != nil || err2 != nil || !os.SameFile(first, second) {
		t.Errorf("the hard link is not kept: %v %v", err1, err2)
	}
	if result.Environment != ImportedSnapshot {
		t.Errorf("environment = %q, want the snapshot", result.Environment)
	}
}

func TestImportRebuildsWhereTheSnapshotsLinksWouldNotWork(t *testing.T) {
	noEngines(t)
	unpackSnapshot(t, false)
	project := exportFixture(t)
	archive, _ := exportArchive(t, project, ExportOptions{Env: true})
	target := filepath.Join(t.TempDir(), "study42")
	result, err := ImportProject(context.Background(), bytes.NewReader(archive), ImportOptions{Target: target}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(result.Project.State, "env", "venv", "six-copy.py")) {
		t.Error("the snapshot was unpacked")
	}
	if !exists(filepath.Join(result.Project.State, "env", "exports")) {
		t.Error("the recipe is missing")
	}
	if result.Environment == ImportedSnapshot {
		t.Errorf("environment = %q, want it rebuilt or not restored", result.Environment)
	}
	if !strings.Contains(strings.Join(result.Warnings, "\n"), "not unpacked on Windows") {
		t.Errorf("warnings = %q", result.Warnings)
	}

	// A left-out file is still checked against its checksum.
	damaged := rewriteEntry(t, archive, "project/env/venv/lib/python3.14/site-packages/six.py", "sax")
	if _, err := ImportProject(context.Background(), bytes.NewReader(damaged), ImportOptions{Target: filepath.Join(t.TempDir(), "p")}, nil); err == nil ||
		!strings.Contains(err.Error(), "checksum") {
		t.Errorf("damaged snapshot: %v", err)
	}
}

// rewriteEntry is archive with the file name's content replaced, its checksum not.
func rewriteEntry(t *testing.T, archive []byte, name, content string) []byte {
	t.Helper()
	decompressed, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	reader := tar.NewReader(decompressed)
	var buffer bytes.Buffer
	compressed := gzip.NewWriter(&buffer)
	writer := tar.NewWriter(compressed)
	found := false
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		if header.Name == name {
			data, found = []byte(content), true
			header.Size = int64(len(data))
		}
		if err := writer.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if !found {
		t.Fatalf("the archive has no %s", name)
	}
	writer.Close()
	compressed.Close()
	return buffer.Bytes()
}

func TestImportIntoEnvAndWorkspaceFolders(t *testing.T) {
	noEngines(t)
	unpackSnapshot(t, true)
	project := exportFixture(t)
	archive, _ := exportArchive(t, project, ExportOptions{Env: true})
	root := t.TempDir()
	result, err := ImportProject(context.Background(), bytes.NewReader(archive), ImportOptions{Target: filepath.Join(root, "p", "study42"),
		EnvDir: filepath.Join(root, "env"), WorkspaceDir: filepath.Join(root, "ws")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(root, "ws", "study42", "scripts", "01_qc.py")) {
		t.Error("the workspace is not in the workspace folder")
	}
	if !exists(filepath.Join(root, "env", "study42", "env", "venv", "six-copy.py")) {
		t.Error("the environment is not in the env folder")
	}
	settings, err := ReadSettings(SettingsFile(result.Project.State))
	if err != nil || settings.EnvDir == "" || settings.WorkspaceDir == "" {
		t.Errorf("settings = %+v, %v", settings, err)
	}
}

// craftedArchive writes an export by hand, with a valid manifest and
// checksums unless the entries say otherwise.
func craftedArchive(t *testing.T, entries []*tar.Header, contents map[string]string, badSum bool) []byte {
	t.Helper()
	var buffer bytes.Buffer
	compressed := gzip.NewWriter(&buffer)
	writer := tar.NewWriter(compressed)
	sums := map[string]string{}
	add := func(header *tar.Header, content string) {
		header.Size = int64(len(content))
		if header.Typeflag == 0 {
			header.Typeflag = tar.TypeReg
		}
		if header.Mode == 0 {
			header.Mode = 0o600
		}
		if err := writer.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
		if header.Typeflag == tar.TypeReg {
			sum := sha256.Sum256([]byte(content))
			sums[header.Name] = hex.EncodeToString(sum[:])
		}
	}
	manifest, _ := json.Marshal(ExportManifest{Format: ExportFormat, Project: "evil", Parts: []string{PartCode},
		Platform: "linux/" + runtime.GOARCH})
	add(&tar.Header{Name: ExportManifestName}, string(manifest))
	add(&tar.Header{Name: exportSettingsName}, "image: \"\"\n")
	for _, header := range entries {
		add(header, contents[header.Name])
	}
	var list strings.Builder
	for name, sum := range sums {
		if badSum {
			sum = strings.Repeat("0", 64)
		}
		fmt.Fprintf(&list, "%s  %s\n", sum, name)
	}
	add(&tar.Header{Name: exportSumsName}, list.String())
	writer.Close()
	compressed.Close()
	return buffer.Bytes()
}

func TestImportRefusesUnsafeArchives(t *testing.T) {
	noEngines(t)
	// The reader's checks, as where it unpacks the installed environment.
	unpackSnapshot(t, true)
	for _, test := range []struct {
		name    string
		entries []*tar.Header
		badSum  bool
		want    string
	}{
		{"escaping path", []*tar.Header{{Name: "project/../../evil"}}, false, "leaves its folder"},
		{"absolute path", []*tar.Header{{Name: "/etc/evil"}}, false, "leaves its folder"},
		{"outside the parts", []*tar.Header{{Name: "evil.sh"}}, false, "not part of an export"},
		{"link in the workspace", []*tar.Header{{Name: "project/workspace/x", Typeflag: tar.TypeSymlink, Linkname: "/etc"}}, false, "only the environment"},
		{"writing through a link", []*tar.Header{
			{Name: "project/env/venv/lib", Typeflag: tar.TypeSymlink, Linkname: "/tmp"},
			{Name: "project/env/venv/lib/evil"}}, false, "link or a file"},
		{"device", []*tar.Header{{Name: "project/workspace/dev", Typeflag: tar.TypeChar}}, false, "not a file"},
		{"bad checksum", []*tar.Header{{Name: "project/workspace/a.py"}}, true, "checksum"},
	} {
		t.Run(test.name, func(t *testing.T) {
			archive := craftedArchive(t, test.entries, map[string]string{}, test.badSum)
			target := filepath.Join(t.TempDir(), "p")
			_, err := ImportProject(context.Background(), bytes.NewReader(archive), ImportOptions{Target: target}, nil)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("err = %v, want %q", err, test.want)
			}
			if exists(target) || exists(SettingsFile(target)) {
				t.Error("a failed import left a project")
			}
			entries, _ := os.ReadDir(filepath.Dir(target))
			if len(entries) != 0 {
				t.Errorf("a failed import left %v", entries)
			}
		})
	}
}

func TestImportRefusesAnExistingProject(t *testing.T) {
	noEngines(t)
	project := exportFixture(t)
	archive, _ := exportArchive(t, project, ExportOptions{})
	_, err := ImportProject(context.Background(), bytes.NewReader(archive), ImportOptions{Target: project.State}, nil)
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("err = %v", err)
	}
}

func TestStoppedImportLeavesNothing(t *testing.T) {
	noEngines(t)
	project := exportFixture(t)
	archive, _ := exportArchive(t, project, ExportOptions{Results: true})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	target := filepath.Join(t.TempDir(), "p")
	if _, err := ImportProject(ctx, bytes.NewReader(archive), ImportOptions{Target: target}, nil); err == nil {
		t.Fatal("a stopped import succeeded")
	}
	entries, _ := os.ReadDir(filepath.Dir(target))
	if len(entries) != 0 {
		t.Errorf("a stopped import left %v", entries)
	}
}

func TestReadExportManifest(t *testing.T) {
	noEngines(t)
	project := exportFixture(t)
	archive, _ := exportArchive(t, project, ExportOptions{})
	file := filepath.Join(t.TempDir(), "x"+ExportSuffix)
	writeFile(t, file, string(archive))
	manifest, err := ReadExportManifest(file)
	if err != nil || manifest.Project != "study42" || manifest.Format != ExportFormat {
		t.Fatalf("manifest = %+v, %v", manifest, err)
	}
	writeFile(t, file, "not an archive")
	if _, err := ReadExportManifest(file); err == nil {
		t.Fatal("read a manifest from a file that is not an export")
	}
}

func TestExportListsWhatStaysWithHowToGetIt(t *testing.T) {
	noEngines(t)
	project := exportFixture(t)
	workspace := filepath.Join(project.State, "workspace")
	writeFile(t, filepath.Join(workspace, "scripts", "__pycache__", "x.pyc"), "cache")
	writeFile(t, filepath.Join(workspace, ExportNote), "# Notes\n\n| Path | How |\n|---|---|\n| `figures/` | not read: outside the markers |\n\n"+
		exportNoteBegin+"\n| Path | Size | Why | How to get it |\n|---|---|---|---|\n"+
		"| `data/` | 4 B | data | made by `scripts/01_qc.py` \\| from the input |\n"+
		"| `data/counts.h5ad` | 4 B | data | downloaded by `scripts/00_get.py`. |\n"+
		"| `scripts/huge.bin` | 2.0 kB | size |  |\n"+
		"| `/data/input/study42-raw/` | | input | ? download it from GEO |\n"+exportNoteEnd+"\n")
	_, summary := exportArchive(t, project, ExportOptions{})
	if !summary.HasNote {
		t.Error("EXPORT.md not seen")
	}
	got := map[string]ExportMissing{}
	for _, entry := range summary.Manifest.Missing {
		got[entry.Path] = entry
	}
	want := map[string]ExportMissing{
		"data/":                    {Path: "data/", Part: PartData, Reason: ReasonData, Files: 1, Bytes: 4, How: "made by `scripts/01_qc.py` | from the input; `data/counts.h5ad`: downloaded by `scripts/00_get.py`"},
		"figures/":                 {Path: "figures/", Part: PartResults, Reason: ReasonResults, Files: 1, Bytes: 3},
		"scripts/huge.bin":         {Path: "scripts/huge.bin", Part: PartData, Reason: ReasonSize, Files: 1, Bytes: 2000},
		"secret.txt":               {Path: "secret.txt", Reason: ReasonIgnored, Files: 1, Bytes: 13},
		"/data/input/study42-raw/": {Path: "/data/input/study42-raw/", Part: PartInputs, Reason: ReasonInput, How: "? download it from GEO"},
	}
	if len(got) != len(want) {
		t.Errorf("missing = %+v", summary.Manifest.Missing)
	}
	for path, entry := range want {
		if got[path] != entry {
			t.Errorf("%s = %+v, want %+v", path, got[path], entry)
		}
	}

	archive, _ := exportArchive(t, project, ExportOptions{Results: true})
	result, err := ImportProject(context.Background(), bytes.NewReader(archive), ImportOptions{Target: filepath.Join(t.TempDir(), "p")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	note, err := os.ReadFile(filepath.Join(result.Project.State, "workspace", ImportNote))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"Read `EXPORT.md` next",
		"- `data/` (4 B): data, not exported (--with-data). How to get it: made by `scripts/01_qc.py` | from the input; `data/counts.h5ad`: downloaded by `scripts/00_get.py`.",
		"- `scripts/huge.bin` (2.0 kB): over the size limit, so data, not exported (--with-data). How to get it: not written down",
		"- `/data/input/study42-raw/`: input folder, not exported (--with-inputs). How to get it: ? download it from GEO."} {
		if !strings.Contains(string(note), line) {
			t.Errorf("import note lacks %q:\n%s", line, note)
		}
	}
	if strings.Contains(string(note), "figures/") {
		t.Errorf("figures came along, but the note lists them:\n%s", note)
	}
}

func TestNothingStartsOnAProjectBeingImported(t *testing.T) {
	noEngines(t)
	project := exportFixture(t)
	archive, _ := exportArchive(t, project, ExportOptions{})
	target := filepath.Join(t.TempDir(), "projects", "copy")
	result, err := ImportProject(context.Background(), bytes.NewReader(archive), ImportOptions{Target: target}, nil)
	if err != nil {
		t.Fatal(err)
	}
	state := result.Project.State
	if exists(importStaging(state)) {
		t.Fatal("a finished import left its staging folder")
	}
	if _, err := PrepareState(state); err != nil {
		t.Fatalf("a finished import: %v", err)
	}

	// An import still running (this process wrote the marker).
	staging := importStaging(state)
	if err := os.Mkdir(staging, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeImportMarker(staging); err != nil {
		t.Fatal(err)
	}
	for what, err := range map[string]error{
		"start": func() error { _, err := PrepareState(state); return err }(),
		"open":  func() error { _, err := OpenProject(state, ""); return err }(),
	} {
		if err == nil || !strings.Contains(err.Error(), "still being imported") {
			t.Errorf("%s while importing: %v", what, err)
		}
	}
	other := filepath.Join(filepath.Dir(state), "other")
	if err := os.Mkdir(importStaging(other), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeImportMarker(importStaging(other)); err != nil {
		t.Fatal(err)
	}
	if _, err := ImportProject(context.Background(), bytes.NewReader(archive), ImportOptions{Target: other}, nil); err == nil ||
		!strings.Contains(err.Error(), "another import") {
		t.Errorf("a second import of one name: %v", err)
	}
	if !exists(filepath.Join(importStaging(other), importMarker)) {
		t.Error("a second import removed the first one's staging folder")
	}

	// An import that died: no sandbox starts, but the project can be removed.
	data, _ := json.Marshal(importOwner{PID: 1 << 30})
	if err := os.WriteFile(filepath.Join(staging, importMarker), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareState(state); err == nil || !strings.Contains(err.Error(), "did not finish") {
		t.Errorf("start after a failed import: %v", err)
	}
	if _, err := OpenProject(state, ""); err != nil {
		t.Errorf("open after a failed import: %v", err)
	}
}
