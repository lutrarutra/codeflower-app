package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func storePins(versions map[string]string) ImagePins {
	return ImagePins{Store: true, Versions: versions}
}

// fakeInstaller stands in for the installer's container: it writes each
// agent's folder into the store it was given and reports as codeflower-agents does.
func fakeInstaller(t *testing.T, fail map[string]string) *[][]string {
	t.Helper()
	var calls [][]string
	var mutex sync.Mutex
	previous := runInstallerContainer
	runInstallerContainer = func(_ context.Context, _ EngineStatus, spec containerSpec) (int, error) {
		mutex.Lock()
		calls = append(calls, spec.command)
		mutex.Unlock()
		if len(spec.binds) != 1 || spec.binds[0].Target != AgentStoreTarget || spec.binds[0].ReadOnly {
			t.Errorf("binds %+v", spec.binds)
		}
		if spec.binds[0].Source != AgentsDirectory() {
			t.Errorf("store %s, want %s", spec.binds[0].Source, AgentsDirectory())
		}
		failed := false
		for _, id := range spec.command[2:] {
			if strings.HasPrefix(id, "--") {
				break
			}
			if message, ok := fail[id]; ok {
				fmt.Fprintf(spec.stdout, "error %s %s\n", id, message)
				failed = true
				continue
			}
			fmt.Fprintf(spec.stdout, "progress %s 50 100\n", id)
			version := "1.0.0"
			folder := filepath.Join(spec.binds[0].Source, id, version+"-"+agentPlatform())
			os.MkdirAll(folder, 0o755)
			os.WriteFile(filepath.Join(folder, agentVersionFile), []byte(version+"\n"), 0o644)
			fmt.Fprintf(spec.stdout, "done %s %s-%s\n", id, version, agentPlatform())
		}
		if failed {
			return 1, nil
		}
		return 0, nil
	}
	t.Cleanup(func() { runInstallerContainer = previous })
	return &calls
}

func agentsFolder(t *testing.T) string {
	t.Helper()
	directory := t.TempDir()
	t.Setenv("CODEFLOWER_AGENTS_DIR", directory)
	SetAgentSettings("", nil)
	t.Cleanup(func() { SetAgentSettings("", nil) })
	return directory
}

func installVersion(t *testing.T, id, version string) string {
	t.Helper()
	folder := AgentFolder(id, version)
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, agentVersionFile), []byte(version+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return folder
}

func TestImagePinsComeFromTheStoreLabels(t *testing.T) {
	pins := imagePins(map[string]string{
		AgentStoreLabel:               "1",
		"codeflower.agent.claude":     "0.3.341",
		"codeflower.agent.codex":      "0.177.4",
		"codeflower.agent.bad":        "../etc",
		"codeflower.agent.x.y":        "1",
		"codeflower.claude-agent-sdk": "0.3.1",
	})
	if !pins.Store || len(pins.Versions) != 2 || pins.Versions["claude"] != "0.3.341" || pins.Versions["codex"] != "0.177.4" {
		t.Fatalf("pins %+v", pins)
	}
	if got := strings.Join(pins.IDs(), ","); got != "claude,codex" {
		t.Fatalf("ids %s", got)
	}
	// Older images: their agents are inside, or bound in one by one.
	if older := imagePins(map[string]string{"codeflower.claude-agent-sdk": "0.3.1"}); older.Store || len(older.Versions) != 0 {
		t.Fatalf("older %+v", older)
	}
}

func TestTheAgentsFolderIsTheVariableTheConfigOrNextToTheImages(t *testing.T) {
	t.Setenv("CODEFLOWER_AGENTS_DIR", "")
	t.Setenv("CODEFLOWER_IMAGE_DIR", "/scratch/me/images")
	SetAgentSettings("", nil)
	t.Cleanup(func() { SetAgentSettings("", nil) })
	if got := AgentsDirectory(); got != filepath.FromSlash("/scratch/me/agents") {
		t.Fatalf("default %s", got)
	}
	SetAgentSettings("/shared/agents", []string{"codex"})
	if got := AgentsDirectory(); got != "/shared/agents" {
		t.Fatalf("config %s", got)
	}
	t.Setenv("CODEFLOWER_AGENTS_DIR", "/env/agents")
	if got := AgentsDirectory(); got != "/env/agents" {
		t.Fatalf("variable %s", got)
	}
}

func TestTheWantedAgentsAreTheListedAndThoseInstalledBefore(t *testing.T) {
	agentsFolder(t)
	pins := storePins(map[string]string{"claude": "2.0.0", "codex": "1.0.0", "copilot": "1.0.0", "opencode": "1.0.0"})
	if wanted := WantedAgents(pins); len(wanted) != 0 {
		t.Fatalf("wanted %v", wanted)
	}
	SetAgentSettings("", []string{"codex", "antigravity"})
	// An older version of Claude Code counts: it is kept current.
	installVersion(t, "claude", "1.0.0")
	// A folder from an install that did not finish counts too; other platforms' do not.
	os.MkdirAll(AgentFolder("copilot", "0.9.0"), 0o755)
	os.MkdirAll(filepath.Join(AgentsDirectory(), "opencode", "1.0.0-linux-other"), 0o755)
	if got := strings.Join(WantedAgents(pins), ","); got != "claude,codex,copilot" {
		t.Fatalf("wanted %s", got)
	}
}

func TestInstallAgentsRunsTheImagesInstallerForWhatIsMissing(t *testing.T) {
	agentsFolder(t)
	calls := fakeInstaller(t, map[string]string{"copilot": "the download failed"})
	pins := storePins(map[string]string{"claude": "1.0.0", "codex": "1.0.0", "copilot": "1.0.0"})
	installVersion(t, "claude", "1.0.0")

	var heard []string
	err := InstallAgents(context.Background(), EngineStatus{Name: EngineDocker}, "image", pins, []string{"claude", "codex", "copilot"},
		func(id string, received, total int64) {
			heard = append(heard, fmt.Sprintf("%s %d/%d", id, received, total))
		}, nil)
	if err == nil || !strings.Contains(err.Error(), "Copilot: the download failed") || strings.Contains(err.Error(), "Codex") {
		t.Fatalf("err %v", err)
	}
	if len(*calls) != 1 || strings.Join((*calls)[0], " ") != agentInstaller+" install codex copilot --progress --store "+AgentStoreTarget {
		t.Fatalf("calls %v", *calls)
	}
	if strings.Join(heard, ",") != "codex 50/100" {
		t.Fatalf("heard %v", heard)
	}
	if !AgentInstalled("codex", "1.0.0") || AgentInstalled("copilot", "1.0.0") {
		t.Fatal("installed the wrong ones")
	}

	// Nothing missing: no container.
	if err := InstallAgents(context.Background(), EngineStatus{Name: EngineDocker}, "image", pins, []string{"claude", "codex"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 1 {
		t.Fatalf("ran again: %v", *calls)
	}
	if err := InstallAgents(context.Background(), EngineStatus{}, "image", pins, []string{"opencode"}, nil, nil); err == nil {
		t.Fatal("installed an agent the image does not pin")
	}
}

func TestAnInstallerThatDiesNamesWhatItSaid(t *testing.T) {
	agentsFolder(t)
	previous := runInstallerContainer
	runInstallerContainer = func(_ context.Context, _ EngineStatus, spec containerSpec) (int, error) {
		fmt.Fprint(spec.stderr, "codeflower-agents: cannot use the agent store: read-only")
		return 2, nil
	}
	t.Cleanup(func() { runInstallerContainer = previous })
	var out bytes.Buffer
	err := InstallAgents(context.Background(), EngineStatus{}, "image", storePins(map[string]string{"codex": "1.0.0"}), []string{"codex"}, nil, &out)
	if err == nil || !strings.Contains(err.Error(), "Codex: codeflower-agents: cannot use the agent store: read-only") {
		t.Fatalf("err %v", err)
	}
	if !strings.Contains(out.String(), "Installing Codex 1.0.0") {
		t.Fatalf("out %q", out.String())
	}
}

func TestASandboxStartsWithTheWantedAgentsAndARunNeedsItsOwn(t *testing.T) {
	agentsFolder(t)
	calls := fakeInstaller(t, map[string]string{"copilot": "no internet"})
	pins := storePins(map[string]string{"claude": "1.0.0", "codex": "1.0.0", "copilot": "1.0.0", "opencode": "1.0.0"})
	SetAgentSettings("", []string{"codex", "copilot"})
	var stderr bytes.Buffer
	worker := Worker{Engine: EngineStatus{Name: EngineDocker}, Image: "image", Stderr: &stderr}

	binds, err := worker.storeAgentBinds(context.Background(), pins)
	if err != nil {
		t.Fatal(err)
	}
	if len(binds) != 1 || binds[0].Source != AgentsDirectory() || binds[0].Target != AgentStoreTarget || !binds[0].ReadOnly {
		t.Fatalf("binds %+v", binds)
	}
	// It waited for codex and copilot, and starts without copilot, saying why.
	if len(*calls) != 1 || !slices.Equal((*calls)[0][2:4], []string{"codex", "copilot"}) {
		t.Fatalf("calls %v", *calls)
	}
	if !strings.Contains(stderr.String(), "no internet") || !strings.Contains(stderr.String(), "codeflower pull") {
		t.Fatalf("stderr %q", stderr.String())
	}
	if _, err := os.Stat(AgentFolder("codex", "1.0.0") + agentUsedSuffix); err != nil {
		t.Fatal("its use is not recorded")
	}

	// A task of an agent nobody wanted fails with what to do.
	task := Worker{Engine: worker.Engine, Image: "image", Stderr: &stderr, Task: "t", Agent: "opencode"}
	if _, err := task.storeAgentBinds(context.Background(), pins); err == nil || !strings.Contains(err.Error(), "codeflower agents add opencode") {
		t.Fatalf("err %v", err)
	}
	// One that is wanted is installed first; one that fails stops the run.
	SetAgentSettings("", []string{"opencode", "copilot"})
	if _, err := task.storeAgentBinds(context.Background(), pins); err != nil || !AgentInstalled("opencode", "1.0.0") {
		t.Fatalf("err %v", err)
	}
	task.Agent = "copilot"
	if _, err := task.storeAgentBinds(context.Background(), pins); err == nil || !strings.Contains(err.Error(), "codeflower agents install copilot") {
		t.Fatalf("err %v", err)
	}
}

func TestAWindowsRequestInstallsTheAgentWithProgress(t *testing.T) {
	spool := t.TempDir()
	pins := storePins(map[string]string{"codex": "1.0.0"})
	release := make(chan struct{})
	var installs [][]string
	var mutex sync.Mutex
	install := func(_ context.Context, ids []string, progress AgentProgress) error {
		mutex.Lock()
		installs = append(installs, ids)
		mutex.Unlock()
		progress("codex", 100, 100)
		<-release
		return nil
	}
	stop, err := serveAgentsSpool(spool, pins, install, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	request := func(id string) {
		os.WriteFile(filepath.Join(spool, "requests", id+".json"), []byte(`{"agent":"`+id+`"}`), 0o600)
	}
	read := func(id string) AgentInstallStatus {
		var status AgentInstallStatus
		data, _ := os.ReadFile(filepath.Join(spool, "status", id+".json"))
		json.Unmarshal(data, &status)
		return status
	}
	waitFor := func(id string, check func(AgentInstallStatus) bool) AgentInstallStatus {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if status := read(id); check(status) {
				return status
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("%s: status %+v", id, read(id))
		return AgentInstallStatus{}
	}
	request("codex")
	waitFor("codex", func(status AgentInstallStatus) bool { return status.Received == 100 && status.Total == 100 })
	// Asking again while it installs does not start a second.
	request("codex")
	time.Sleep(2 * agentsSpoolPoll)
	close(release)
	waitFor("codex", func(status AgentInstallStatus) bool { return status.State == "done" })
	mutex.Lock()
	if len(installs) != 1 {
		t.Fatalf("installs %v", installs)
	}
	mutex.Unlock()

	request("opencode")
	if status := waitFor("opencode", func(status AgentInstallStatus) bool { return status.State == "error" }); !strings.Contains(status.Message, "does not install opencode") {
		t.Fatalf("status %+v", status)
	}
}

func TestAFailedInstallTellsTheWindowWhatToDo(t *testing.T) {
	spool := t.TempDir()
	stop, err := serveAgentsSpool(spool, storePins(map[string]string{"copilot": "1.0.0"}),
		func(context.Context, []string, AgentProgress) error { return errors.New("Copilot: no route to host") }, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	os.WriteFile(filepath.Join(spool, "requests", "copilot.json"), []byte(`{}`), 0o600)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		data, _ := os.ReadFile(filepath.Join(spool, "status", "copilot.json"))
		var status AgentInstallStatus
		json.Unmarshal(data, &status)
		if status.State == "error" {
			if status.Message != "no route to host (without internet access here, run `codeflower agents install copilot` where there is)" {
				t.Fatalf("message %q", status.Message)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("no error status")
}

func TestReviewKeepsWhatImagesNeedOrWasUsedRecently(t *testing.T) {
	agentsFolder(t)
	previous := RunningDirectory
	RunningDirectory = func() string { return t.TempDir() }
	t.Cleanup(func() { RunningDirectory = previous })
	old := time.Now().Add(-30 * 24 * time.Hour)
	recent := installVersion(t, "codex", "2.0.0")
	stale := installVersion(t, "codex", "1.0.0")
	os.Chtimes(stale, old, old)
	used := installVersion(t, "copilot", "1.0.0")
	os.Chtimes(used, old, old)
	os.WriteFile(used+agentUsedSuffix, nil, 0o644)
	unfinished := AgentFolder("opencode", "1.0.0")
	os.MkdirAll(unfinished, 0o755)
	os.Chtimes(unfinished, old, old)
	// Being installed right now: not listed at all.
	os.MkdirAll(AgentFolder("opencode", "1.0.0")+".123.tmp", 0o755)

	reviews, err := ReviewAgents(context.Background(), EngineStatus{Name: EngineDocker}, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]AgentReview{}
	for _, review := range reviews {
		got[review.Agent+" "+review.Version] = review
	}
	if len(got) != 4 {
		t.Fatalf("reviews %+v", reviews)
	}
	if review := got["codex 2.0.0"]; review.Unused || !strings.HasPrefix(review.Reason, "installed") || review.Path != recent {
		t.Fatalf("recent %+v", review)
	}
	if review := got["codex 1.0.0"]; !review.Unused || review.Reason != "no kept image needs it" {
		t.Fatalf("stale %+v", review)
	}
	if review := got["copilot 1.0.0"]; review.Unused || !strings.HasPrefix(review.Reason, "used") {
		t.Fatalf("used %+v", review)
	}
	if review := got["opencode 1.0.0"]; !review.Unused || review.Complete {
		t.Fatalf("unfinished %+v", review)
	}

	if err := RemoveAgentVersion(got["codex 1.0.0"].AgentVersion); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatal("not removed")
	}
	if _, err := os.Stat(recent); err != nil {
		t.Fatal("removed another version")
	}
}

func TestTheStoreFolderIsThisMachinesPlatform(t *testing.T) {
	agentsFolder(t)
	if got := filepath.Base(AgentFolder("codex", "1.2.3")); got != "1.2.3-linux-"+runtime.GOARCH {
		t.Fatalf("folder %s", got)
	}
}

func TestAgentInstalledTakesOverTheAppsOldClaudeFolders(t *testing.T) {
	t.Setenv("CODEFLOWER_AGENTS_DIR", t.TempDir())
	folder := AgentFolder("claude", "0.3.1")
	if AgentInstalled("claude", "0.3.1") {
		t.Fatal("installed without a folder")
	}
	if err := os.MkdirAll(filepath.Join(folder, "sdk"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(folder, "sdk", "package.json"), []byte("{}"), 0o644)
	if AgentInstalled("claude", "0.3.1") {
		t.Fatal("installed without its program")
	}
	os.WriteFile(filepath.Join(folder, "claude"), []byte("#!/bin/sh\n"), 0o755)
	if runtime.GOOS == "windows" {
		// Its link would not work in the sandbox: the installer takes it over.
		if AgentInstalled("claude", "0.3.1") {
			t.Fatal("taken over on Windows")
		}
		return
	}
	if !AgentInstalled("claude", "0.3.1") {
		t.Fatal("the old layout was not taken over")
	}
	if target, err := os.Readlink(filepath.Join(folder, "sdk", "node_modules")); err != nil || target != runtimeModules {
		t.Fatalf("link %q %v", target, err)
	}
	if data, _ := os.ReadFile(filepath.Join(folder, agentVersionFile)); string(data) != "0.3.1\n" {
		t.Fatalf("VERSION %q", data)
	}
	if !AgentInstalled("claude", "0.3.1") {
		t.Fatal("not installed the second time")
	}
}

func TestReviewKeepsTheFoldersRunningSandboxesMount(t *testing.T) {
	agentsFolder(t)
	previous := RunningDirectory
	running := t.TempDir()
	RunningDirectory = func() string { return running }
	t.Cleanup(func() { RunningDirectory = previous })
	old := time.Now().Add(-30 * 24 * time.Hour)
	mounted := installVersion(t, "codex", "1.0.0")
	os.Chtimes(mounted, old, old)
	other := installVersion(t, "copilot", "1.0.0")
	os.Chtimes(other, old, old)
	defer register(Running{ID: "a", Project: "here", PID: os.Getpid(), Started: time.Now(), AgentFolders: []string{mounted}})()
	// The same version in another agents folder is not this one.
	defer register(Running{ID: "b", Project: "elsewhere", PID: os.Getpid(), Started: time.Now(),
		AgentFolders: []string{filepath.Join(t.TempDir(), "copilot", filepath.Base(other))}})()

	reviews, err := ReviewAgents(context.Background(), EngineStatus{Name: EngineDocker}, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]AgentReview{}
	for _, review := range reviews {
		got[review.Agent] = review
	}
	if review := got["codex"]; review.Unused || review.Reason != "a running sandbox uses it (here)" {
		t.Fatalf("mounted %+v", review)
	}
	if review := got["copilot"]; !review.Unused {
		t.Fatalf("other %+v", review)
	}
}
