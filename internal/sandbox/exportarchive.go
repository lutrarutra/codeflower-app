package sandbox

import (
	"archive/tar"
	"bufio"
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
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"
)

// An exported project is a gzipped tar: the manifest first, then the
// portable settings, the allowlist, the project's files under project/ (its
// workspace at project/workspace/ wherever the project keeps it), the
// input folders under inputs/NAME/, and SHA256SUMS of every file last. The
// image and the agents are never in it: the manifest names the image.
const (
	ExportFormat        = 1
	ExportManifestName  = "codeflower-export.json"
	exportSettingsName  = "settings.yaml"
	exportAllowlistName = "allowlist"
	exportSumsName      = "SHA256SUMS"
	exportProjectPrefix = "project/"
	exportInputsPrefix  = "inputs/"
	// ExportSuffix ends the file names export chooses.
	ExportSuffix = ".codeflower.tar.gz"
)

// ExportManifest describes an exported project.
type ExportManifest struct {
	Format  int    `json:"format"`
	App     string `json:"app"`
	Created string `json:"created"`
	Project string `json:"project"`
	// Image is the image the project ran with: Name as its settings give it
	// (empty: the published image of the app that exported it, Tag).
	Image ExportImage `json:"image"`
	// Platform is the exporting computer's, linux/<arch>: what an
	// environment snapshot runs on.
	Platform string `json:"platform"`
	// AgentPins are the agents' versions the image pins (information only:
	// agents are installed on the target, never exported). AgentsUsed are
	// the agents the project's chats ran.
	AgentPins  map[string]string `json:"agent_pins,omitempty"`
	AgentsUsed []string          `json:"agents_used,omitempty"`
	// Parts are what the archive holds: code always, then results, data,
	// env and inputs as asked for.
	Parts     []string `json:"parts"`
	SizeLimit int64    `json:"size_limit"`
	// Folders are the names of the folders the project mounted, by kind
	// (input, output, code, skills): the paths are this computer's.
	Folders     map[string][]string `json:"folders,omitempty"`
	Environment ExportEnvironment   `json:"environment"`
	// Missing is what the archive leaves out of the workspace and the input
	// folders: why, and how to get it back (the project's EXPORT.md).
	Missing []ExportMissing `json:"missing,omitempty"`
}

// ExportImage names the image an export was made with.
type ExportImage struct {
	Name string `json:"name,omitempty"`
	Tag  string `json:"tag,omitempty"`
	ImageIdentity
}

// ExportEnvironment says how current the recipe in env/exports is.
type ExportEnvironment struct {
	// Recipe: the project has a recipe (env/exports) at all.
	Recipe     bool   `json:"recipe"`
	ExportedAt string `json:"exported_at,omitempty"`
	// Refreshed: export wrote the recipe just now. Stale: the environment
	// changed after the recipe was written.
	Refreshed bool `json:"refreshed"`
	Stale     bool `json:"stale,omitempty"`
}

// Has says whether the archive holds a part.
func (m ExportManifest) Has(part string) bool {
	for _, have := range m.Parts {
		if have == part {
			return true
		}
	}
	return false
}

// exportWriter writes an export, hashing each file for SHA256SUMS. A dry
// one writes nothing and only counts.
type exportWriter struct {
	ctx   context.Context
	tar   *tar.Writer
	gzip  *gzip.Writer
	dry   bool
	meter *meter
	sums  map[string]string
	// links maps a file with several hard links to the name it went in
	// under first.
	links map[[2]uint64]string
}

func newExportWriter(ctx context.Context, out io.Writer, dry bool, m *meter) *exportWriter {
	writer := &exportWriter{ctx: ctx, dry: dry, meter: m, sums: map[string]string{}, links: map[[2]uint64]string{}}
	if !dry {
		writer.gzip = gzip.NewWriter(out)
		writer.tar = tar.NewWriter(writer.gzip)
	}
	return writer
}

func exportHeader(name string, info fs.FileInfo) *tar.Header {
	return &tar.Header{Name: name, Mode: int64(info.Mode().Perm()), ModTime: info.ModTime().Truncate(time.Second),
		Format: tar.FormatPAX}
}

// addData adds a file the export makes, such as the manifest.
func (w *exportWriter) addData(name string, data []byte) error {
	sum := sha256.Sum256(data)
	w.sums[name] = hex.EncodeToString(sum[:])
	if w.dry {
		return nil
	}
	header := &tar.Header{Name: name, Mode: 0o600, Size: int64(len(data)), ModTime: time.Now().Truncate(time.Second),
		Typeflag: tar.TypeReg, Format: tar.FormatPAX}
	if err := w.tar.WriteHeader(header); err != nil {
		return err
	}
	_, err := w.tar.Write(data)
	return err
}

// addFolder adds a folder, so that empty ones and their modes go along.
func (w *exportWriter) addFolder(name string, info fs.FileInfo) error {
	if w.dry {
		return nil
	}
	header := exportHeader(strings.TrimSuffix(name, "/")+"/", info)
	header.Typeflag = tar.TypeDir
	return w.tar.WriteHeader(header)
}

// addLink adds a symbolic link as it is, never what it points to.
func (w *exportWriter) addLink(name, source string, info fs.FileInfo) error {
	target, err := os.Readlink(source)
	if err != nil {
		return err
	}
	w.meter.files.Add(1)
	if w.dry {
		return nil
	}
	header := exportHeader(name, info)
	header.Typeflag = tar.TypeSymlink
	header.Linkname = target
	return w.tar.WriteHeader(header)
}

// addFile adds a regular file; a further hard link of one already added
// goes in as a link to it when links is set.
func (w *exportWriter) addFile(name, source string, info fs.FileInfo, links bool) error {
	if err := w.ctx.Err(); err != nil {
		return err
	}
	w.meter.files.Add(1)
	if links {
		if _, key, linked := usage(info); linked {
			if first, ok := w.links[key]; ok {
				if w.dry {
					return nil
				}
				header := exportHeader(name, info)
				header.Typeflag = tar.TypeLink
				header.Linkname = first
				return w.tar.WriteHeader(header)
			}
			w.links[key] = name
		}
	}
	w.meter.bytes.Add(info.Size())
	if w.dry {
		return nil
	}
	file, err := os.Open(source)
	if err != nil {
		return err
	}
	defer file.Close()
	header := exportHeader(name, info)
	header.Typeflag = tar.TypeReg
	header.Size = info.Size()
	if err := w.tar.WriteHeader(header); err != nil {
		return err
	}
	hash := sha256.New()
	written, err := io.Copy(io.MultiWriter(w.tar, hash, meterWriter{w.meter}), io.LimitReader(file, info.Size()))
	if err != nil {
		return err
	}
	if written != info.Size() {
		return fmt.Errorf("%s changed while it was exported", source)
	}
	w.sums[name] = hex.EncodeToString(hash.Sum(nil))
	return nil
}

// meterWriter counts the bytes written, for the speed.
type meterWriter struct{ meter *meter }

func (m meterWriter) Write(data []byte) (int, error) {
	m.meter.written.Add(int64(len(data)))
	return len(data), nil
}

// close writes SHA256SUMS and ends the archive.
func (w *exportWriter) close() error {
	if w.dry {
		return nil
	}
	names := make([]string, 0, len(w.sums))
	for name := range w.sums {
		names = append(names, name)
	}
	sort.Strings(names)
	var sums strings.Builder
	for _, name := range names {
		fmt.Fprintf(&sums, "%s  %s\n", w.sums[name], name)
	}
	header := &tar.Header{Name: exportSumsName, Mode: 0o600, Size: int64(sums.Len()), ModTime: time.Now().Truncate(time.Second),
		Typeflag: tar.TypeReg, Format: tar.FormatPAX}
	if err := w.tar.WriteHeader(header); err != nil {
		return err
	}
	if _, err := io.WriteString(w.tar, sums.String()); err != nil {
		return err
	}
	if err := w.tar.Close(); err != nil {
		return err
	}
	return w.gzip.Close()
}

// ErrNotExport means a file is not an exported project.
var ErrNotExport = errors.New("not an exported code flower project")

// exportUnpacked is what unpackExport read besides the files.
type exportUnpacked struct {
	Manifest ExportManifest
	Settings []byte
	// Allowlist is nil when the archive has none.
	Allowlist []byte
	// SnapshotLeftOut: the archive's installed environment was checked but
	// not unpacked, as on Windows (skipSnapshot).
	SnapshotLeftOut bool
}

// skipSnapshot says whether the reader leaves out the archive's installed
// environment (--with-env). On Windows its links would point to \opt\…,
// which does not exist in the sandbox (Go writes a link's "/" as "\"), and
// making links may need privileges the user lacks: the import rebuilds the
// environment from its recipe instead.
var skipSnapshot = runtime.GOOS == "windows"

// inSnapshot says whether an entry is in one of env/'s snapshot folders.
func inSnapshot(relative string) bool {
	rest, ok := strings.CutPrefix(relative, exportProjectPrefix+"env/")
	if !ok {
		return false
	}
	first, _, _ := strings.Cut(rest, "/")
	return slices.Contains(envSnapshotFolders, first)
}

// unpackExport unpacks an export into the empty folder staging: its
// project/ and inputs/ entries at those paths there. It never writes
// outside staging, nor through a link: symbolic links are allowed only in
// the environment (project/env/, whose venvs and conda environments link
// into the image), and are made, never followed. Every file is checked
// against SHA256SUMS, which must list exactly the files the archive holds.
func unpackExport(ctx context.Context, archive io.Reader, staging string, m *meter, check func(ExportManifest) error) (exportUnpacked, error) {
	var unpacked exportUnpacked
	decompressed, err := gzip.NewReader(bufio.NewReaderSize(archive, 1<<20))
	if err != nil {
		return unpacked, fmt.Errorf("%w: %v", ErrNotExport, err)
	}
	defer decompressed.Close()
	reader := tar.NewReader(decompressed)
	header, err := reader.Next()
	if err != nil || header.Name != ExportManifestName || header.Size > 1<<20 {
		return unpacked, ErrNotExport
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		return unpacked, err
	}
	if err := json.Unmarshal(data, &unpacked.Manifest); err != nil {
		return unpacked, fmt.Errorf("%w: its manifest: %v", ErrNotExport, err)
	}
	if unpacked.Manifest.Format != ExportFormat {
		return unpacked, fmt.Errorf("the archive is in export format %d; this app reads format %d: update the app (codeflower update)",
			unpacked.Manifest.Format, ExportFormat)
	}
	if check != nil {
		if err := check(unpacked.Manifest); err != nil {
			return unpacked, err
		}
	}
	hashes := map[string]string{ExportManifestName: hashBytes(data)}
	var sums []byte
	type folderTime struct {
		path string
		time time.Time
	}
	var folders []folderTime
	for {
		if err := ctx.Err(); err != nil {
			return unpacked, err
		}
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return unpacked, fmt.Errorf("the archive is damaged: %w", err)
		}
		name := header.Name
		switch name {
		case exportSettingsName, exportAllowlistName:
			if header.Size > 1<<20 {
				return unpacked, fmt.Errorf("the archive's %s is too large", name)
			}
			data, err := io.ReadAll(reader)
			if err != nil {
				return unpacked, err
			}
			hashes[name] = hashBytes(data)
			if name == exportSettingsName {
				unpacked.Settings = data
			} else {
				unpacked.Allowlist = data
			}
			continue
		case exportSumsName:
			if sums, err = io.ReadAll(io.LimitReader(reader, 1<<30)); err != nil {
				return unpacked, err
			}
			continue
		}
		relative, err := exportEntryPath(name)
		if err != nil {
			return unpacked, err
		}
		target := filepath.Join(staging, filepath.FromSlash(relative))
		mode := os.FileMode(header.Mode).Perm()
		if skipSnapshot && inSnapshot(relative) {
			// Checked against its checksum, but not written.
			unpacked.SnapshotLeftOut = true
			if header.Typeflag == tar.TypeReg {
				hash := sha256.New()
				read, err := io.Copy(io.MultiWriter(hash, meterWriter{m}), reader)
				if err != nil {
					return unpacked, err
				}
				if read != header.Size {
					return unpacked, fmt.Errorf("the archive is damaged: %s is short", header.Name)
				}
				hashes[name] = hex.EncodeToString(hash.Sum(nil))
			}
			continue
		}
		if err := safeParents(staging, relative); err != nil {
			return unpacked, err
		}
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.Mkdir(target, mode|0o700); err != nil && !errors.Is(err, fs.ErrExist) {
				return unpacked, err
			}
			if info, err := os.Lstat(target); err != nil || !info.IsDir() {
				return unpacked, fmt.Errorf("the archive's %s is not a folder", name)
			}
			folders = append(folders, folderTime{target, header.ModTime})
		case tar.TypeReg:
			hash, err := writeEntry(target, reader, header, mode, m)
			if err != nil {
				return unpacked, err
			}
			hashes[name] = hash
		case tar.TypeSymlink:
			if !strings.HasPrefix(relative, exportProjectPrefix+"env/") {
				return unpacked, fmt.Errorf("the archive's %s is a link, which only the environment may hold", name)
			}
			if err := os.Symlink(header.Linkname, target); err != nil {
				return unpacked, err
			}
			m.files.Add(1)
		case tar.TypeLink:
			linked, err := exportEntryPath(header.Linkname)
			if err != nil {
				return unpacked, err
			}
			if err := safeParents(staging, linked); err != nil {
				return unpacked, err
			}
			source := filepath.Join(staging, filepath.FromSlash(linked))
			if info, err := os.Lstat(source); err != nil || !info.Mode().IsRegular() {
				return unpacked, fmt.Errorf("the archive's %s links to %s, which it does not hold before it", name, header.Linkname)
			}
			if err := os.Link(source, target); err != nil {
				return unpacked, err
			}
			m.files.Add(1)
		default:
			return unpacked, fmt.Errorf("the archive's %s is not a file, folder or link", name)
		}
	}
	if sums == nil {
		return unpacked, errors.New("the archive is incomplete: it ends before its checksums (SHA256SUMS)")
	}
	listed := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(sums)), "\n") {
		sum, name, ok := strings.Cut(line, "  ")
		if !ok {
			return unpacked, fmt.Errorf("the archive's checksums are damaged: %q", line)
		}
		listed[name] = sum
	}
	for name, hash := range hashes {
		if listed[name] != hash {
			return unpacked, fmt.Errorf("the archive is damaged: %s does not match its checksum", name)
		}
	}
	for name := range listed {
		if _, ok := hashes[name]; !ok {
			return unpacked, fmt.Errorf("the archive is incomplete: %s is missing", name)
		}
	}
	// Last, as writing into a folder changes its time.
	for index := len(folders) - 1; index >= 0; index-- {
		_ = os.Chtimes(folders[index].path, folders[index].time, folders[index].time)
	}
	return unpacked, nil
}

// ReadExportManifest reads only the manifest of an exported project.
func ReadExportManifest(file string) (ExportManifest, error) {
	var manifest ExportManifest
	opened, err := os.Open(file)
	if err != nil {
		return manifest, err
	}
	defer opened.Close()
	decompressed, err := gzip.NewReader(opened)
	if err != nil {
		return manifest, fmt.Errorf("%s: %w", file, ErrNotExport)
	}
	reader := tar.NewReader(decompressed)
	header, err := reader.Next()
	if err != nil || header.Name != ExportManifestName || header.Size > 1<<20 {
		return manifest, fmt.Errorf("%s: %w", file, ErrNotExport)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		return manifest, err
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return manifest, fmt.Errorf("%s: %w", file, ErrNotExport)
	}
	return manifest, nil
}

// exportEntryPath checks an entry's name: a clean, relative path under
// project/ or inputs/.
func exportEntryPath(name string) (string, error) {
	cleaned := path.Clean(strings.TrimSuffix(name, "/"))
	if name == "" || strings.Contains(name, `\`) || path.IsAbs(name) || !filepath.IsLocal(filepath.FromSlash(cleaned)) ||
		cleaned != strings.TrimSuffix(name, "/") {
		return "", fmt.Errorf("the archive holds %q, a path that leaves its folder", name)
	}
	if !strings.HasPrefix(cleaned+"/", exportProjectPrefix) && !strings.HasPrefix(cleaned+"/", exportInputsPrefix) {
		return "", fmt.Errorf("the archive holds %q, which is not part of an export", name)
	}
	return cleaned, nil
}

// safeParents makes the folders of relative below root, refusing a link
// among them, so nothing is written through one.
func safeParents(root, relative string) error {
	current := root
	parts := strings.Split(relative, "/")
	for _, part := range parts[:len(parts)-1] {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if errors.Is(err, fs.ErrNotExist) {
			if err := os.Mkdir(current, 0o700); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("the archive writes into %s, which is a link or a file", relative)
		}
	}
	// A name already there (twice in the archive) fails when it is created
	// (O_EXCL, Symlink, Link), or is checked to be a folder.
	return nil
}

// writeEntry writes a regular file of the archive, new, and returns its
// sha256.
func writeEntry(target string, reader io.Reader, header *tar.Header, mode os.FileMode, m *meter) (string, error) {
	file, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode|0o600)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	written, err := io.Copy(io.MultiWriter(file, hash, meterWriter{m}), reader)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", err
	}
	if written != header.Size {
		return "", fmt.Errorf("the archive is damaged: %s is short", header.Name)
	}
	m.files.Add(1)
	m.bytes.Add(written)
	if err := os.Chmod(target, mode); err != nil {
		return "", err
	}
	_ = os.Chtimes(target, header.ModTime, header.ModTime)
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func hashBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
