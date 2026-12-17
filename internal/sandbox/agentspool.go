package sandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// A window asks a running sandbox for an agent it does not have: the bridge
// writes requests/ID.json into the sandbox's agents spool in the project, and
// the app installs the agent's pinned version (InstallAgents) and writes its
// progress to status/ID.json ({state: installing|done|error, received, total,
// message}). The sandbox mounts the agents folder, so the agent is there at
// once. As with the jobs spool, a folder works with every engine and system.
const (
	// AgentsSpoolVariable tells the bridge where its spool is.
	AgentsSpoolVariable = "CODEFLOWER_AGENTS_SPOOL"
	agentsSpoolPoll     = 500 * time.Millisecond
	// agentsStatusEvery is how often progress is written at most.
	agentsStatusEvery = 300 * time.Millisecond
)

// agentsSpoolDir is a sandbox's agents spool in its project.
func agentsSpoolDir(state, instance string) string {
	return filepath.Join(state, "run", "agents", instance)
}

// AgentInstallStatus is what status/ID.json says.
type AgentInstallStatus struct {
	State    string `json:"state"`
	Received int64  `json:"received,omitempty"`
	Total    int64  `json:"total,omitempty"`
	Message  string `json:"message,omitempty"`
}

// spoolInstaller installs agents for a sandbox's spool; tests replace it.
type spoolInstaller func(ctx context.Context, ids []string, progress AgentProgress) error

// startAgentsSpool serves a sandbox's install requests until stop is called.
func (w Worker) startAgentsSpool(instanceID string, values map[string]string, pins ImagePins) (stop func(), err error) {
	spool := agentsSpoolDir(w.State, instanceID)
	install := func(ctx context.Context, ids []string, progress AgentProgress) error {
		return InstallAgents(ctx, w.Engine, w.Image, pins, ids, progress, io.Discard)
	}
	stop, err = serveAgentsSpool(spool, pins, install, func(message string) { fmt.Fprintln(w.Stderr, message) })
	if err != nil {
		return nil, err
	}
	values[AgentsSpoolVariable] = ContainerState + "/run/agents/" + instanceID
	return stop, nil
}

func serveAgentsSpool(spool string, pins ImagePins, install spoolInstaller, log func(string)) (stop func(), err error) {
	for _, name := range []string{"requests", "status"} {
		if err := os.MkdirAll(filepath.Join(spool, name), 0o700); err != nil {
			return nil, fmt.Errorf("could not create the agents spool: %w", err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	var group sync.WaitGroup
	busy := map[string]bool{}
	var mutex sync.Mutex
	group.Add(1)
	go func() {
		defer group.Done()
		ticker := time.NewTicker(agentsSpoolPoll)
		defer ticker.Stop()
		for {
			entries, _ := os.ReadDir(filepath.Join(spool, "requests"))
			for _, entry := range entries {
				id, ok := strings.CutSuffix(entry.Name(), ".json")
				if !ok || strings.HasPrefix(id, ".") {
					continue
				}
				os.Remove(filepath.Join(spool, "requests", entry.Name()))
				status := statusWriter(filepath.Join(spool, "status", id+".json"))
				if pins.Versions[id] == "" {
					status(AgentInstallStatus{State: "error", Message: "the sandbox image does not install " + id})
					continue
				}
				mutex.Lock()
				already := busy[id]
				busy[id] = true
				mutex.Unlock()
				if already {
					continue
				}
				group.Add(1)
				go func() {
					defer group.Done()
					defer func() {
						mutex.Lock()
						delete(busy, id)
						mutex.Unlock()
					}()
					log(fmt.Sprintf("  agents   a window asked for %s %s: installing", agentName(id), pins.Versions[id]))
					status(AgentInstallStatus{State: "installing"})
					var last time.Time
					err := install(ctx, []string{id}, func(_ string, received, total int64) {
						if now := time.Now(); now.Sub(last) >= agentsStatusEvery || (total > 0 && received >= total) {
							last = now
							status(AgentInstallStatus{State: "installing", Received: received, Total: total})
						}
					})
					if err != nil {
						log(fmt.Sprintf("  agents   %v", err))
						status(AgentInstallStatus{State: "error", Message: installErrorMessage(err, id)})
						return
					}
					log(fmt.Sprintf("  agents   installed %s for the window", agentName(id)))
					status(AgentInstallStatus{State: "done"})
				}()
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return func() {
		cancel()
		group.Wait()
		os.RemoveAll(spool)
	}, nil
}

// installErrorMessage is an install's error for a window; one that looks like
// the network's says what to do where the machine has no internet access.
func installErrorMessage(err error, id string) string {
	message := err.Error()
	if prefix := agentName(id) + ": "; strings.HasPrefix(message, prefix) {
		message = strings.TrimPrefix(message, prefix)
	}
	if !networkError.MatchString(message) {
		return message
	}
	return message + fmt.Sprintf(" (without internet access here, run `codeflower agents install %s` where there is)", id)
}

// networkError is how Node's fetch and the installer word a download that
// could not reach its host.
var networkError = regexp.MustCompile(`(?i)fetch failed|getaddrinfo|ENOTFOUND|EAI_AGAIN|ECONNREFUSED|ECONNRESET|ETIMEDOUT|ENETUNREACH|EHOSTUNREACH|no route to host|network|nothing received for|terminated|certificate|socket hang up`)

// statusWriter writes a status file whole, so the bridge never reads half of one.
func statusWriter(path string) func(AgentInstallStatus) {
	return func(status AgentInstallStatus) {
		data, _ := json.Marshal(status)
		temporary := path + ".tmp"
		if os.WriteFile(temporary, data, 0o600) == nil {
			os.Rename(temporary, path)
		}
	}
}
