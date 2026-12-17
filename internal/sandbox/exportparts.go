package sandbox

import (
	"bufio"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// The parts of an exported project (`codeflower projects export`). Code and
// the environment's recipe always go; the others only when asked for.
const (
	PartCode    = "code"
	PartResults = "results"
	PartData    = "data"
	PartEnv     = "env"
	PartInputs  = "inputs"
	// partNever is what no export takes: caches, and what
	// .codeflowerignore names.
	partNever = ""
)

// DefaultExportSizeLimit is the largest file the code part takes; a larger
// one is data, wherever it is.
const DefaultExportSizeLimit = 10 << 20

// The workspace's folders by part, as the agent's instructions (AGENTS.md)
// lay them out: scripts/ code and configs, data/ large data, figures/,
// results/ and reports/ what the user reads.
var (
	resultsFolders = []string{"figures", "results", "reports"}
	dataFolders    = []string{"data", "logs"}
	// neverNames are caches and tools' scratch, at any depth.
	neverNames = []string{".snakemake", "__pycache__", ".ipynb_checkpoints", ".pytest_cache", ".ruff_cache",
		".mypy_cache", ".venv", ".DS_Store", ".Rhistory", ".RData"}
)

// ExportIgnoreFile names, in gitignore syntax, what the workspace never
// exports; the workspace's .gitignore moves what it names to the data part.
const ExportIgnoreFile = ".codeflowerignore"

// workspaceRules says which part each file of a workspace belongs to.
type workspaceRules struct {
	never     ignoreList
	notCode   ignoreList
	sizeLimit int64
}

// readWorkspaceRules reads the ignore files at the workspace's top.
func readWorkspaceRules(workspace string, sizeLimit int64) workspaceRules {
	if sizeLimit <= 0 {
		sizeLimit = DefaultExportSizeLimit
	}
	return workspaceRules{
		never:     readIgnoreList(filepath.Join(workspace, ExportIgnoreFile)),
		notCode:   readIgnoreList(filepath.Join(workspace, ".gitignore")),
		sizeLimit: sizeLimit,
	}
}

// Why a file or folder is in the part it is in, for the files an export
// leaves out (ExportMissing.Reason).
const (
	ReasonResults   = "results"   // figures/, results/, reports/
	ReasonData      = "data"      // data/, logs/
	ReasonSize      = "size"      // over the size limit
	ReasonGitignore = "gitignore" // the workspace's .gitignore names it
	ReasonIgnored   = "ignored"   // .codeflowerignore names it
	ReasonInput     = "input"     // an input folder, not exported
	reasonCache     = "cache"     // a cache: never exported, never listed
	reasonCode      = ""
)

// folderPart is the part a folder (slash-separated, relative to the
// workspace) and everything in it belong to, when its name alone decides:
// ok false when its files decide one by one.
func (r workspaceRules) folderPart(relative string) (part string, ok bool) {
	part, _, ok = r.folderRule(relative)
	return part, ok
}

// folderRule is folderPart with the reason.
func (r workspaceRules) folderRule(relative string) (part, reason string, ok bool) {
	segments := strings.Split(relative, "/")
	for _, segment := range segments {
		if isNeverName(segment) {
			return partNever, reasonCache, true
		}
	}
	if r.never.matches(relative, true) {
		return partNever, ReasonIgnored, true
	}
	switch top := segments[0]; {
	case top == ".git":
		// The repository's history is code, whatever its size.
		return PartCode, reasonCode, true
	case slices.Contains(resultsFolders, top):
		return PartResults, ReasonResults, true
	case slices.Contains(dataFolders, top):
		return PartData, ReasonData, true
	}
	if r.notCode.matches(relative, true) {
		return PartData, ReasonGitignore, true
	}
	return "", "", false
}

// filePart is the part a file (slash-separated, relative to the workspace)
// of size bytes belongs to.
func (r workspaceRules) filePart(relative string, size int64) string {
	part, _ := r.fileRule(relative, size)
	return part
}

// fileRule is filePart with the reason.
func (r workspaceRules) fileRule(relative string, size int64) (part, reason string) {
	if folder := path.Dir(relative); folder != "." {
		if part, reason, ok := r.folderRule(folder); ok {
			return part, reason
		}
	}
	name := path.Base(relative)
	if isNeverName(name) {
		return partNever, reasonCache
	}
	if r.never.matches(relative, false) {
		return partNever, ReasonIgnored
	}
	if folder := path.Dir(relative); folder == "." && (slices.Contains(resultsFolders, name) || slices.Contains(dataFolders, name)) {
		// A file named like a folder of a part, at the top: its part.
		if slices.Contains(resultsFolders, name) {
			return PartResults, ReasonResults
		}
		return PartData, ReasonData
	}
	if r.notCode.matches(relative, false) {
		return PartData, ReasonGitignore
	}
	if size > r.sizeLimit {
		return PartData, ReasonSize
	}
	return PartCode, reasonCode
}

func isNeverName(name string) bool {
	return slices.Contains(neverNames, name) || strings.HasPrefix(name, ".") && strings.HasSuffix(name, ".codeflower-partial")
}

// ignoreList is the subset of gitignore that export reads: comments, `!`,
// a trailing `/` for folders only, a `/` before or inside a pattern to
// anchor it at the top, `*`, `?`, `[…]` and `**`.
type ignoreList []ignorePattern

type ignorePattern struct {
	segments   []string
	negate     bool
	folderOnly bool
	anchored   bool
}

func readIgnoreList(file string) ignoreList {
	opened, err := os.Open(file)
	if err != nil {
		return nil
	}
	defer opened.Close()
	var list ignoreList
	scanner := bufio.NewScanner(opened)
	for scanner.Scan() {
		if pattern, ok := parseIgnorePattern(scanner.Text()); ok {
			list = append(list, pattern)
		}
	}
	return list
}

func parseIgnorePattern(line string) (ignorePattern, bool) {
	line = strings.TrimRight(line, " \t\r")
	if line == "" || strings.HasPrefix(line, "#") {
		return ignorePattern{}, false
	}
	var pattern ignorePattern
	if strings.HasPrefix(line, "!") {
		pattern.negate = true
		line = line[1:]
	}
	line = strings.TrimPrefix(line, `\`)
	if strings.HasSuffix(line, "/") {
		pattern.folderOnly = true
		line = strings.TrimRight(line, "/")
	}
	if strings.HasPrefix(line, "/") {
		pattern.anchored = true
		line = strings.TrimLeft(line, "/")
	} else if strings.Contains(line, "/") {
		pattern.anchored = true
	}
	if line == "" {
		return ignorePattern{}, false
	}
	pattern.segments = strings.Split(line, "/")
	return pattern, true
}

// matches says whether the list names relative (slash-separated, from the
// top), a folder when folder: the last pattern that matches it or one of
// its folders decides, as in git.
func (l ignoreList) matches(relative string, folder bool) bool {
	segments := strings.Split(relative, "/")
	ignored := false
	for _, pattern := range l {
		if pattern.matchesAny(segments, folder) {
			ignored = !pattern.negate
		}
	}
	return ignored
}

// matchesAny matches the path or one of its folders.
func (p ignorePattern) matchesAny(segments []string, folder bool) bool {
	for end := len(segments); end >= 1; end-- {
		isFolder := folder || end < len(segments)
		if p.folderOnly && !isFolder {
			continue
		}
		if p.matchesPath(segments[:end]) {
			return true
		}
	}
	return false
}

func (p ignorePattern) matchesPath(segments []string) bool {
	if p.anchored {
		return matchSegments(p.segments, segments)
	}
	// An unanchored pattern is one name, matched at any depth.
	return len(segments) > 0 && matchSegment(p.segments[0], segments[len(segments)-1])
}

func matchSegments(pattern, segments []string) bool {
	if len(pattern) == 0 {
		return len(segments) == 0
	}
	if pattern[0] == "**" {
		for skip := 0; skip <= len(segments); skip++ {
			if matchSegments(pattern[1:], segments[skip:]) {
				return true
			}
		}
		return false
	}
	return len(segments) > 0 && matchSegment(pattern[0], segments[0]) && matchSegments(pattern[1:], segments[1:])
}

func matchSegment(pattern, name string) bool {
	matched, err := path.Match(pattern, name)
	return err == nil && matched
}
