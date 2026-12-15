package sandbox

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"codeflower-app/internal/config"
)

func TestSettingsAreSavedPrivatelyAndReadBack(t *testing.T) {
	state := filepath.Join(t.TempDir(), "study42")
	path := SettingsFile(state)
	if path != state+".sandbox.yaml" {
		t.Fatalf("settings file %s", path)
	}
	if _, err := ReadSettings(path); !errors.Is(err, ErrNoSettings) {
		t.Fatalf("missing file: %v", err)
	}
	settings := Settings{Engine: "docker", Inputs: []string{"/data/a", "/data/b"}, Binds: []string{"/ref:/reference:ro"},
		IsolateNetwork: true, Port: 41234, Server: true}
	if err := settings.Renew(); err != nil {
		t.Fatal(err)
	}
	if err := WriteSettings(path, "study42", settings); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("mode %v %v", info, err)
		}
	}
	data, _ := os.ReadFile(path)
	text := string(data)
	for _, want := range []string{"--continue study42", "# Folders mounted read-only at /data/input/NAME.",
		"input:\n  - /data/a\n  - /data/b", "port: 41234", "certificate: |"} {
		if !strings.Contains(text, want) {
			t.Errorf("file lacks %q:\n%s", want, text)
		}
	}
	read, err := ReadSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	if read.Key != settings.Key || read.Port != 41234 || len(read.Inputs) != 2 || !read.IsolateNetwork || !read.Server {
		t.Fatalf("read %+v", read)
	}
	certificate, err := read.TLS()
	if err != nil || !ValidFingerprint(certificate.Fingerprint) {
		t.Fatalf("certificate %v %v", certificate.Fingerprint, err)
	}
}

func TestEditedSettingsAreRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "p.sandbox.yaml")
	edited := "# mine\nengine: apptainer\ninput:\n  - ~/data\noutput: []\nport: 0\n"
	if err := os.WriteFile(path, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	settings, err := ReadSettings(path)
	if err != nil || settings.Engine != "apptainer" || settings.Inputs[0] != "~/data" {
		t.Fatalf("%+v %v", settings, err)
	}
	if err := os.WriteFile(path, []byte("port: 70000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadSettings(path); err == nil || !strings.Contains(err.Error(), "port") {
		t.Fatalf("bad port: %v", err)
	}
	if err := os.WriteFile(path, []byte("input: [unclosed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadSettings(path); err == nil || errors.Is(err, ErrNoSettings) {
		t.Fatalf("broken YAML: %v", err)
	}
}

func TestACertificateMustMatchItsKey(t *testing.T) {
	one, _ := NewCertificate()
	other, _ := NewCertificate()
	loaded, err := LoadCertificate(one.CertPEM, one.KeyPEM)
	if err != nil || loaded.Fingerprint != one.Fingerprint {
		t.Fatalf("%v %v", loaded.Fingerprint, err)
	}
	if _, err := LoadCertificate(one.CertPEM, other.KeyPEM); err == nil {
		t.Fatal("a certificate with another's key loaded")
	}
}

func TestATakenPortIsReported(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	if err := CheckPort("127.0.0.1", port); err == nil || !strings.Contains(err.Error(), "taken") {
		t.Fatalf("taken port: %v", err)
	}
	free, _ := FreePort()
	if err := CheckPort("127.0.0.1", free); err != nil {
		t.Fatalf("free port: %v", err)
	}
}

func TestAProjectsOwnAgentsSettingsAreKeptAsWritten(t *testing.T) {
	state := filepath.Join(t.TempDir(), "lab")
	path := SettingsFile(state)
	// Without them, the file shows how to give them.
	if err := WriteSettings(path, "lab", Settings{Engine: "docker"}); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), "# agents:\n#   antigravity:\n#     api_key_env:") {
		t.Fatalf("no example:\n%s", data)
	}
	if loaded, err := ProjectConfig(nil, state); err != nil || loaded != nil {
		t.Fatalf("no agents: %v %v", loaded, err)
	}

	written := "engine: docker\nagents:\n  antigravity:\n    api_key_env: GEMINI_LAB   # the lab's key\n    effort: low\n"
	if err := os.WriteFile(path, []byte(written), 0o600); err != nil {
		t.Fatal(err)
	}
	settings, err := ReadSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	// Saved again, as each start does: the entries and their comments stay.
	settings.Port = 41234
	if err := WriteSettings(path, "lab", settings); err != nil {
		t.Fatal(err)
	}
	data, _ = os.ReadFile(path)
	text := string(data)
	for _, want := range []string{"api_key_env: GEMINI_LAB # the lab's key", "effort: low", "# This project's own settings of its agents"} {
		if !strings.Contains(text, want) {
			t.Errorf("file lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "#   antigravity:") {
		t.Errorf("the example stays beside the agents' own settings:\n%s", text)
	}
	t.Setenv("GEMINI_LAB", "AIza-lab")
	loaded, err := ProjectConfig(&config.Config{}, state)
	if err != nil {
		t.Fatal(err)
	}
	if key, err := loaded.APIKey("antigravity"); err != nil || key != "AIza-lab" || !loaded.ProjectKeys()["antigravity"] || loaded.Agent("antigravity").Effort != "low" {
		t.Fatalf("project config: %q %v %+v", key, err, loaded.Agent("antigravity"))
	}

	// A mistyped key is an error, not a key left out.
	if err := os.WriteFile(path, []byte("agents:\n  antigravity:\n    api_key_evn: GEMINI_LAB\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ProjectConfig(&config.Config{}, state); err == nil || !strings.Contains(err.Error(), "api_key_evn") || !strings.Contains(err.Error(), path) {
		t.Fatalf("typo: %v", err)
	}
}
