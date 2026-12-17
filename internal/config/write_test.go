package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestSetTunnelKeepsTheRestOfTheFileAndItsComments(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, FileName)
	original := "# my settings\nengine: docker # the one I have\nclient:\n  tray: false\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SetTunnel(directory, "https://tunnel.example.org", true); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	text := string(data)
	for _, want := range []string{"# my settings", "engine: docker # the one I have", "tray: false", "url: https://tunnel.example.org", "eu_only: true"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in:\n%s", want, text)
		}
	}
	// Windows has no Unix permissions to keep.
	if info, _ := os.Stat(path); runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("permissions changed to %v", info.Mode().Perm())
	}
	loaded, err := Load(directory)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Tunnel.EUOnly == nil || !*loaded.Tunnel.EUOnly || loaded.Tunnel.URL != "https://tunnel.example.org" {
		t.Fatalf("loaded %+v", loaded.Tunnel)
	}

	// Answering again changes the answer, and an empty url keeps the url.
	if err := SetTunnel(directory, "", false); err != nil {
		t.Fatal(err)
	}
	loaded, _ = Load(directory)
	if *loaded.Tunnel.EUOnly || loaded.Tunnel.URL != "https://tunnel.example.org" {
		t.Fatalf("loaded %+v", loaded.Tunnel)
	}
}

func TestSetTunnelCreatesTheFile(t *testing.T) {
	directory := t.TempDir()
	if err := SetTunnel(directory, "", false); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(directory)
	if err != nil || loaded.Tunnel.EUOnly == nil || *loaded.Tunnel.EUOnly {
		t.Fatalf("loaded %+v, %v", loaded.Tunnel, err)
	}
}

func TestInstallAgentsAreAddedAndRemovedKeepingTheFile(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, FileName)
	original := "# my settings\nengine: docker # the one I have\ninstall_agents:\n  - claude # mine\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	added, err := AddInstallAgents(directory, []string{"claude", "codex"})
	if err != nil || strings.Join(added, ",") != "codex" {
		t.Fatalf("added %v, %v", added, err)
	}
	loaded, err := Load(directory)
	if err != nil || strings.Join(loaded.InstallAgents, ",") != "claude,codex" {
		t.Fatalf("loaded %v, %v", loaded.InstallAgents, err)
	}
	data, _ := os.ReadFile(path)
	for _, want := range []string{"# my settings", "engine: docker # the one I have", "- claude # mine", "- codex"} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("missing %q in:\n%s", want, data)
		}
	}
	removed, err := RemoveInstallAgents(directory, []string{"claude", "opencode"})
	if err != nil || strings.Join(removed, ",") != "claude" {
		t.Fatalf("removed %v, %v", removed, err)
	}
	loaded, _ = Load(directory)
	if strings.Join(loaded.InstallAgents, ",") != "codex" {
		t.Fatalf("loaded %v", loaded.InstallAgents)
	}
}

func TestInstallAgentsCreatesAListAndRemovingFromNoFileWritesNone(t *testing.T) {
	directory := t.TempDir()
	if removed, err := RemoveInstallAgents(directory, []string{"codex"}); err != nil || removed != nil {
		t.Fatalf("removed %v, %v", removed, err)
	}
	if _, err := os.Stat(filepath.Join(directory, FileName)); err == nil {
		t.Fatal("removing from no file wrote one")
	}
	if _, err := AddInstallAgents(directory, []string{"copilot"}); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(directory, FileName))
	if strings.TrimSpace(string(data)) != "install_agents: [copilot]" {
		t.Fatalf("wrote %q", data)
	}
}

func TestInstallAgentsAndAgentsDirAreRead(t *testing.T) {
	directory := t.TempDir()
	write := func(text string) {
		if err := os.WriteFile(filepath.Join(directory, FileName), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("agents_dir: shared/agents\ninstall_agents: [claude, dsh]\n")
	loaded, err := Load(directory)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.AgentsDirectory() != filepath.Join(directory, "shared", "agents") {
		t.Fatalf("agents dir %q", loaded.AgentsDirectory())
	}
	write("install_agents: [cluade]\n")
	if _, err := Load(directory); err == nil || !strings.Contains(err.Error(), `unknown agent "cluade" under install_agents`) {
		t.Fatalf("err %v", err)
	}
}
