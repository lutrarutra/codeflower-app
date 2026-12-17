package sandbox

import (
	"bufio"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// ExportNote is the agent's note on the project for whoever imports it,
// at the workspace's top (code part, so it always goes along). The
// codeflower-export-check command keeps a table in it, between
// exportNoteBegin and exportNoteEnd, of what an export leaves out and how
// to get each back; the agent fills in the how.
const (
	ExportNote      = "EXPORT.md"
	exportNoteBegin = "<!-- codeflower-export-check: begin -->"
	exportNoteEnd   = "<!-- codeflower-export-check: end -->"
)

// ExportMissing is a file or folder of the project an archive leaves out:
// why (Reason*), and how to get it back as the project's EXPORT.md says.
// Folders end with "/"; input folders are /data/input/NAME/.
type ExportMissing struct {
	Path   string `json:"path"`
	Part   string `json:"part,omitempty"`
	Reason string `json:"reason"`
	// Files and Bytes count a folder's files (input folders are not
	// counted: they may be huge, and are the user's).
	Files int    `json:"files,omitempty"`
	Bytes int64  `json:"bytes,omitempty"`
	How   string `json:"how,omitempty"`
}

// workspaceMissing lists what of the workspace an export with these parts
// leaves out: a folder whose name decides its part as one entry, other
// files one by one. Caches are not listed. It counts the files it looks at
// into m (when not nil): on a slow file system a big workspace takes
// minutes.
func workspaceMissing(ctx context.Context, root string, rules workspaceRules, included func(string) bool, m *meter) ([]ExportMissing, error) {
	var missing []ExportMissing
	err := filepath.WalkDir(root, func(full string, entry fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if full == root {
				return nil
			}
			return err
		}
		relative, _ := filepath.Rel(root, full)
		relative = filepath.ToSlash(relative)
		if relative == "." {
			return nil
		}
		if entry.IsDir() {
			part, reason, ok := rules.folderRule(relative)
			if !ok || part != partNever && included(part) {
				return nil
			}
			if reason == reasonCache {
				return filepath.SkipDir
			}
			// An empty folder has nothing to get back.
			files, bytes, err := folderUsage(ctx, full, m)
			if err != nil {
				return err
			}
			if files > 0 {
				missing = append(missing, ExportMissing{Path: relative + "/", Part: part, Reason: reason,
					Files: files, Bytes: bytes})
			}
			return filepath.SkipDir
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		m.add(info.Size())
		part, reason := rules.fileRule(relative, info.Size())
		if reason == reasonCache || part != partNever && included(part) {
			return nil
		}
		missing = append(missing, ExportMissing{Path: relative, Part: part, Reason: reason, Files: 1, Bytes: info.Size()})
		return nil
	})
	return missing, err
}

// folderUsage counts a folder's regular files and their bytes, also into
// m; only a stopped ctx is an error.
func folderUsage(ctx context.Context, folder string, m *meter) (files int, bytes int64, err error) {
	err = filepath.WalkDir(folder, func(_ string, entry fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil || !entry.Type().IsRegular() {
			return nil
		}
		if info, err := entry.Info(); err == nil {
			files++
			bytes += info.Size()
			m.add(info.Size())
		}
		return nil
	})
	return files, bytes, err
}

// exportNotes reads the how column of the table in the workspace's
// EXPORT.md, by path: the first cell is the path in backticks, the last
// the how. Rows outside the markers are the agent's own and not read.
func exportNotes(workspace string) map[string]string {
	file, err := os.Open(filepath.Join(workspace, ExportNote))
	if err != nil {
		return nil
	}
	defer file.Close()
	notes := map[string]string{}
	inside := false
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		switch {
		case line == exportNoteBegin:
			inside = true
			continue
		case line == exportNoteEnd:
			inside = false
			continue
		}
		if !inside || !strings.HasPrefix(line, "|") {
			continue
		}
		cells := tableCells(line)
		if len(cells) < 2 {
			continue
		}
		path := strings.Trim(cells[0], "`")
		if path == cells[0] || path == "" {
			continue // The header, the rule, or no path.
		}
		if how := cells[len(cells)-1]; how != "" {
			notes[path] = how
		}
	}
	return notes
}

// tableCells splits a Markdown table row on its unescaped bars.
func tableCells(row string) []string {
	row = strings.TrimSuffix(strings.TrimPrefix(row, "|"), "|")
	var cells []string
	var cell strings.Builder
	for index := 0; index < len(row); index++ {
		switch {
		case row[index] == '\\' && index+1 < len(row) && row[index+1] == '|':
			cell.WriteByte('|')
			index++
		case row[index] == '|':
			cells = append(cells, strings.TrimSpace(cell.String()))
			cell.Reset()
		default:
			cell.WriteByte(row[index])
		}
	}
	return append(cells, strings.TrimSpace(cell.String()))
}

// howFor is what the notes say about getting path back: its own row, else
// the row of the nearest folder above it; for a folder, followed by the
// rows of what is in it ("`data/raw/`: …").
func howFor(notes map[string]string, path string) string {
	how, ok := notes[path]
	if !ok {
		best := ""
		for folder := range notes {
			if strings.HasSuffix(folder, "/") && strings.HasPrefix(path, folder) && len(folder) > len(best) {
				best = folder
			}
		}
		how = notes[best]
	}
	if !strings.HasSuffix(path, "/") {
		return how
	}
	var inside []string
	for row := range notes {
		if row != path && strings.HasPrefix(row, path) {
			inside = append(inside, row)
		}
	}
	slices.Sort(inside)
	parts := []string{}
	if how != "" {
		parts = append(parts, strings.TrimSuffix(how, "."))
	}
	for _, row := range inside {
		parts = append(parts, "`"+row+"`: "+strings.TrimSuffix(notes[row], "."))
	}
	return strings.Join(parts, "; ")
}

// reasonText says why a missing entry was left out, and the flag that
// takes it along.
func reasonText(reason string) string {
	switch reason {
	case ReasonResults:
		return "results, not exported (--with-results)"
	case ReasonData:
		return "data, not exported (--with-data)"
	case ReasonSize:
		return "over the size limit, so data, not exported (--with-data)"
	case ReasonGitignore:
		return ".gitignore names it, so data, not exported (--with-data)"
	case ReasonIgnored:
		return ".codeflowerignore names it: never exported"
	case ReasonInput:
		return "input folder, not exported (--with-inputs)"
	}
	return reason
}

// sizeText writes a size in decimal units, as the export's messages do:
// 950 B, 3.5 kB, 6.3 GB.
func sizeText(size int64) string {
	if size < 1000 {
		return fmt.Sprintf("%d B", size)
	}
	value := float64(size)
	for _, unit := range []string{"kB", "MB", "GB", "TB"} {
		value /= 1000
		if value < 1000 || unit == "TB" {
			return fmt.Sprintf("%.1f %s", value, unit)
		}
	}
	return ""
}
