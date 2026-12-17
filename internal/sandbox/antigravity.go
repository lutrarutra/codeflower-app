package sandbox

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

// Antigravity CLI is not in the sandbox image either: Google's terms do not
// allow passing it on. The image names a release in its labels: the version,
// and for each platform the archive's URL and sha512. The app downloads it
// once per machine into AntigravityDirectory, checks the hash, and binds the
// program into every worker that runs Antigravity.
const (
	AntigravityVersionLabel = "codeflower.antigravity-cli"
	// AntigravityTarget holds the program, at AntigravityTarget/antigravity
	// (the `launch` of the agent's descriptor), and its VERSION.
	AntigravityTarget = "/opt/codeflower/agents/antigravity"
	antigravityAgent  = "antigravity"
	antigravityBinary = "antigravity"
)

// AntigravityRelease is one platform's archive of an Antigravity CLI release.
type AntigravityRelease struct {
	Version string
	URL     string
	SHA512  string
}

var (
	antigravityVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	antigravityArchive = regexp.MustCompile(`^(https://\S+) sha512:([0-9a-f]{128})$`)
)

// antigravityPlatform is the sandbox's platform in the label's name: the
// engines run images of the machine's own architecture.
func antigravityPlatform() string {
	return "linux-" + runtime.GOARCH
}

// ImageAntigravity is the Antigravity release a resolved image names for this
// machine; nil for an image without the labels.
func ImageAntigravity(ctx context.Context, engine EngineStatus, image string) (*AntigravityRelease, error) {
	labels, err := imageLabels(ctx, engine, image)
	if err != nil {
		return nil, fmt.Errorf("could not read the labels of %s: %w", image, err)
	}
	return antigravityRelease(labels)
}

func antigravityRelease(labels map[string]string) (*AntigravityRelease, error) {
	version := labels[AntigravityVersionLabel]
	if version == "" {
		return nil, nil
	}
	if !antigravityVersion.MatchString(version) {
		return nil, fmt.Errorf("the image names Antigravity %q, which is not a version", version)
	}
	name := AntigravityVersionLabel + "." + antigravityPlatform()
	match := antigravityArchive.FindStringSubmatch(labels[name])
	if match == nil {
		return nil, fmt.Errorf("the image has no Antigravity %s for %s (label %s)", version, antigravityPlatform(), name)
	}
	return &AntigravityRelease{Version: version, URL: match[1], SHA512: match[2]}, nil
}

// AntigravityDirectory is where a version of Antigravity is kept: the
// program as antigravity, and VERSION.
func AntigravityDirectory(version string) string {
	return filepath.Join(AgentsDirectory(), antigravityAgent, version+"-"+antigravityPlatform())
}

func antigravityInstalled(directory string) bool {
	_, binaryErr := os.Stat(filepath.Join(directory, antigravityBinary))
	_, versionErr := os.Stat(filepath.Join(directory, "VERSION"))
	return binaryErr == nil && versionErr == nil
}

// EnsureAntigravity downloads a release of Antigravity unless it is there
// already, and returns its directory. As with Claude Code, jobs that start at
// once wait for one download, and nobody sees a partial one.
func EnsureAntigravity(ctx context.Context, release AntigravityRelease, out io.Writer) (string, error) {
	directory := AntigravityDirectory(release.Version)
	if antigravityInstalled(directory) {
		return directory, nil
	}
	if err := os.MkdirAll(filepath.Dir(directory), 0o755); err != nil {
		return "", err
	}
	unlock, err := lockFile(directory + ".lock")
	if err != nil {
		return "", err
	}
	defer unlock()
	if antigravityInstalled(directory) {
		return directory, nil
	}
	fmt.Fprintf(out, "Downloading Antigravity CLI %s (%s) from Google, once…\n", release.Version, antigravityPlatform())
	temporary := directory + "." + strconv.Itoa(os.Getpid()) + ".tmp"
	os.RemoveAll(temporary)
	defer os.RemoveAll(temporary)
	if err := os.MkdirAll(temporary, 0o755); err != nil {
		return "", err
	}
	file, err := os.CreateTemp("", "codeflower-antigravity-*.tar.gz")
	if err != nil {
		return "", err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	digest := sha512.New()
	size, err := download(ctx, release.URL, io.MultiWriter(file, digest))
	if err != nil {
		return "", fmt.Errorf("Antigravity %s: %w", release.Version, err)
	}
	if hex.EncodeToString(digest.Sum(nil)) != release.SHA512 {
		return "", fmt.Errorf("Antigravity %s: the download does not match the image's sha512", release.Version)
	}
	fmt.Fprintf(out, "  antigravity %s (%d MB)\n", release.Version, size>>20)
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	if err := unpackProgram(file, antigravityBinary, filepath.Join(temporary, antigravityBinary)); err != nil {
		return "", fmt.Errorf("Antigravity %s: %w", release.Version, err)
	}
	if err := os.WriteFile(filepath.Join(temporary, "VERSION"), []byte(release.Version+"\n"), 0o644); err != nil {
		return "", err
	}
	os.RemoveAll(directory)
	if err := os.Rename(temporary, directory); err != nil {
		return "", err
	}
	fmt.Fprintf(out, "  Saved %s\n", directory)
	return directory, nil
}

// unpackProgram writes the regular file called name, at the archive's top,
// to target, executable; nothing else of the archive.
func unpackProgram(archive io.Reader, name, target string) error {
	compressed, err := gzip.NewReader(archive)
	if err != nil {
		return err
	}
	entries := tar.NewReader(compressed)
	for {
		header, err := entries.Next()
		if err == io.EOF {
			return fmt.Errorf("the archive has no %s", name)
		}
		if err != nil {
			return err
		}
		if header.Typeflag != tar.TypeReg || strings.TrimPrefix(path.Clean(header.Name), "./") != name {
			continue
		}
		file, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
		if err != nil {
			return err
		}
		_, err = io.Copy(file, entries)
		if closeErr := file.Close(); err == nil {
			err = closeErr
		}
		return err
	}
}

// AntigravityBinds mount a downloaded Antigravity into a worker, read-only.
func AntigravityBinds(directory string) []Bind {
	return []Bind{{Source: directory, Target: AntigravityTarget, ReadOnly: true}}
}

// antigravityBinds installs the Antigravity the worker's image names and
// mounts it, as claudeBinds does for Claude Code.
func (w Worker) antigravityBinds(ctx context.Context) ([]Bind, error) {
	if !slices.Contains(w.agentsRun(), antigravityAgent) {
		return nil, nil
	}
	release, err := ImageAntigravity(ctx, w.Engine, w.Image)
	if err != nil || release == nil {
		if err != nil && w.oneAgent() != antigravityAgent {
			fmt.Fprintf(w.Stderr, "  antigravity   %v\n", err)
			return nil, nil
		}
		return nil, err
	}
	directory, err := EnsureAntigravity(ctx, *release, w.Stderr)
	if err != nil {
		err = fmt.Errorf("Antigravity %s is not in %s and could not be downloaded: %w\n"+
			"Without internet access here (as on many compute nodes), run `codeflower pull` once where there is",
			release.Version, AgentsDirectory(), err)
		if w.oneAgent() == antigravityAgent {
			return nil, err
		}
		fmt.Fprintf(w.Stderr, "  antigravity   %v\n", err)
		return nil, nil
	}
	return AntigravityBinds(directory), nil
}

// downloadedAgentBinds are the binds of the agents the app downloads (Claude
// Code, Antigravity) that the worker runs.
func (w Worker) downloadedAgentBinds(ctx context.Context) ([]Bind, error) {
	claude, err := w.claudeBinds(ctx)
	if err != nil {
		return nil, err
	}
	antigravity, err := w.antigravityBinds(ctx)
	if err != nil {
		return nil, err
	}
	return append(claude, antigravity...), nil
}

// PullAgents downloads the agents a resolved image needs and the app keeps
// outside it (Claude Code, Antigravity), as `codeflower pull` and the app's
// page do, so a later start needs no internet for them.
func PullAgents(ctx context.Context, engine EngineStatus, image string, out io.Writer) error {
	pins, err := ImageAgentPins(ctx, engine, image)
	if err != nil {
		return err
	}
	if pins.Store {
		return pullStoreAgents(ctx, engine, image, pins, out)
	}
	var problems []error
	version, err := ImageClaudeVersion(ctx, engine, image)
	if err != nil {
		return err
	}
	if version != "" {
		if directory, err := EnsureClaude(ctx, version, out); err != nil {
			problems = append(problems, fmt.Errorf("could not download Claude Code %s: %w", version, err))
		} else {
			fmt.Fprintf(out, "Claude Code %s is ready in %s.\n", version, directory)
		}
	}
	release, err := ImageAntigravity(ctx, engine, image)
	if err != nil {
		problems = append(problems, err)
	} else if release != nil {
		if directory, err := EnsureAntigravity(ctx, *release, out); err != nil {
			problems = append(problems, fmt.Errorf("could not download Antigravity %s: %w", release.Version, err))
		} else {
			fmt.Fprintf(out, "Antigravity %s is ready in %s.\n", release.Version, directory)
		}
	}
	return errors.Join(problems...)
}
