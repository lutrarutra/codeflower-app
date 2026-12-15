package sandbox

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha512"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

// antigravityArchiveOf packs files as Google's archive does: the program at
// its top, here with other entries around it.
func antigravityArchiveOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buffer bytes.Buffer
	compressed := gzip.NewWriter(&buffer)
	archive := tar.NewWriter(compressed)
	for name, content := range files {
		if err := archive.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		archive.Write([]byte(content))
	}
	archive.WriteHeader(&tar.Header{Name: "antigravity-link", Linkname: "/etc/passwd", Typeflag: tar.TypeSymlink})
	archive.Close()
	compressed.Close()
	return buffer.Bytes()
}

// fakeAntigravity serves an archive and returns the release that names it;
// corrupt serves bytes that do not match its hash.
func fakeAntigravity(t *testing.T, archive []byte, corrupt bool) (AntigravityRelease, *atomic.Int32) {
	t.Helper()
	var downloads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downloads.Add(1)
		if corrupt {
			w.Write(append([]byte{0}, archive...))
			return
		}
		w.Write(archive)
	}))
	t.Cleanup(server.Close)
	t.Setenv("CODEFLOWER_AGENTS_DIR", t.TempDir())
	sum := sha512.Sum512(archive)
	return AntigravityRelease{Version: "1.5.30", URL: server.URL + "/cli.tar.gz", SHA512: hex.EncodeToString(sum[:])}, &downloads
}

func TestAntigravityReleaseComesFromTheImagesLabels(t *testing.T) {
	sum := strings.Repeat("ab", 64)
	labels := map[string]string{
		AntigravityVersionLabel:                              "1.5.30",
		AntigravityVersionLabel + ".linux-" + runtime.GOARCH: "https://storage.googleapis.com/x/cli.tar.gz sha512:" + sum,
	}
	release, err := antigravityRelease(labels)
	if err != nil || release == nil || *release != (AntigravityRelease{"1.5.30", "https://storage.googleapis.com/x/cli.tar.gz", sum}) {
		t.Fatalf("release = %+v, %v", release, err)
	}
	if release, err := antigravityRelease(map[string]string{}); release != nil || err != nil {
		t.Fatalf("an image without the labels: %+v, %v", release, err)
	}
	for _, broken := range []map[string]string{
		{AntigravityVersionLabel: "1.5.30"},
		{AntigravityVersionLabel: "1.5.30", AntigravityVersionLabel + ".linux-" + runtime.GOARCH: "http://insecure/cli.tar.gz sha512:" + sum},
		{AntigravityVersionLabel: "1.5.30", AntigravityVersionLabel + ".linux-" + runtime.GOARCH: "https://x/cli.tar.gz sha512:short"},
		{AntigravityVersionLabel: "../1", AntigravityVersionLabel + ".linux-" + runtime.GOARCH: "https://x/cli.tar.gz sha512:" + sum},
	} {
		if release, err := antigravityRelease(broken); err == nil {
			t.Fatalf("%v gave %+v", broken, release)
		}
	}
}

func TestEnsureAntigravityDownloadsOnceAndBindsOnlyTheProgram(t *testing.T) {
	release, downloads := fakeAntigravity(t, antigravityArchiveOf(t, map[string]string{
		"antigravity":    "#!/bin/sh\n",
		"../escape":      "outside",
		"docs/README.md": "other",
	}), false)
	directory, err := EnsureAntigravity(context.Background(), release, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if directory != filepath.Join(AgentsDirectory(), "antigravity", "1.5.30-linux-"+runtime.GOARCH) {
		t.Fatalf("directory = %s", directory)
	}
	info, err := os.Stat(filepath.Join(directory, "antigravity"))
	if err != nil || runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("antigravity is not an executable: %v %v", info, err)
	}
	if data, err := os.ReadFile(filepath.Join(directory, "VERSION")); err != nil || string(data) != "1.5.30\n" {
		t.Fatalf("VERSION = %q, %v", data, err)
	}
	entries, _ := os.ReadDir(directory)
	if len(entries) != 2 {
		t.Fatalf("more than the program and its VERSION: %v", entries)
	}
	if _, err := EnsureAntigravity(context.Background(), release, io.Discard); err != nil || downloads.Load() != 1 {
		t.Fatalf("a second call downloaded again (%d downloads), %v", downloads.Load(), err)
	}
	binds := AntigravityBinds(directory)
	if len(binds) != 1 || binds[0].Target != AntigravityTarget || binds[0].Source != directory || !binds[0].ReadOnly {
		t.Fatalf("binds = %+v", binds)
	}
}

func TestEnsureAntigravityRejectsADownloadThatDoesNotMatchItsHash(t *testing.T) {
	release, _ := fakeAntigravity(t, antigravityArchiveOf(t, map[string]string{"antigravity": "x"}), true)
	_, err := EnsureAntigravity(context.Background(), release, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "sha512") {
		t.Fatalf("err = %v", err)
	}
	if antigravityInstalled(AntigravityDirectory("1.5.30")) {
		t.Fatal("a rejected download was installed")
	}
}

func TestEnsureAntigravityRejectsAnArchiveWithoutTheProgram(t *testing.T) {
	release, _ := fakeAntigravity(t, antigravityArchiveOf(t, map[string]string{"bin/antigravity": "x"}), false)
	if _, err := EnsureAntigravity(context.Background(), release, io.Discard); err == nil || !strings.Contains(err.Error(), "no antigravity") {
		t.Fatalf("err = %v", err)
	}
}

func TestTasksOfOtherAgentsNeedNoAntigravity(t *testing.T) {
	binds, err := Worker{Agent: "codex", Task: "task-1"}.antigravityBinds(context.Background())
	if err != nil || binds != nil {
		t.Fatalf("binds = %v, %v", binds, err)
	}
}

func TestASandboxStartsWithoutAntigravityWhenItCannotBeDownloaded(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a shell script as the engine")
	}
	directory := t.TempDir()
	t.Setenv("CODEFLOWER_AGENTS_DIR", directory)
	engine := filepath.Join(directory, "podman")
	// An image that names a release at an address nothing answers.
	script := "#!/bin/sh\necho '{\"codeflower.antigravity-cli\":\"1.5.30\",\"codeflower.antigravity-cli.linux-" + runtime.GOARCH +
		"\":\"https://127.0.0.1:9/cli.tar.gz sha512:" + strings.Repeat("ab", 64) + "\"}'\n"
	if err := os.WriteFile(engine, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	var log strings.Builder
	worker := Worker{Engine: EngineStatus{Name: EnginePodman, Executable: engine}, Image: "image", Stderr: &log}
	if binds, err := worker.antigravityBinds(context.Background()); err != nil || binds != nil {
		t.Fatalf("a sandbox for windows: binds = %v, %v", binds, err)
	}
	if !strings.Contains(log.String(), "could not be downloaded") {
		t.Fatalf("logged %q", log.String())
	}
	task := worker
	task.Agent, task.Task = "antigravity", "task-1"
	if _, err := task.antigravityBinds(context.Background()); err == nil {
		t.Fatal("an Antigravity task started without Antigravity")
	}
}
