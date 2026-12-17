package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/docker/go-units"
	"github.com/spf13/cobra"

	"codeflower-app/internal/sandbox"
)

func projectsExportCommand(options *projectsOptions) *cobra.Command {
	var export sandbox.ExportOptions
	var noRefresh bool
	var sizeLimit string
	command := &cobra.Command{
		Use:   "export PROJECT [FILE|-]",
		Short: "Write a project's code and environment recipe to one file, to set it up on another computer",
		Long: `Write a project to one file (a .tar.gz), which "codeflower projects import"
makes into a project on another computer.

By default it holds the workspace's code and configs (scripts/, pipelines/,
roots/, plans/, AGENTS.md, … and any other file up to --size-limit) and the
recipe of the project's software environments, written again first in a
short container of the project's image when the engine has it here. The
other computer rebuilds the environments from that recipe.

Sign-ins, keys, chats, the sandbox image and the agents never go in: the
other computer downloads the image and the agents it names.

The workspace's folders say what is what, as the agent's instructions lay
them out: figures/, results/ and reports/ go in with --with-results; data/,
logs/ and files over --size-limit with --with-data. A .codeflowerignore file
at the workspace's top (gitignore syntax) names what never goes in; what the
workspace's .gitignore names counts as data.

FILE "-" writes to the standard output, e.g. to send it over ssh.`,
		Example: `  codeflower projects export study42
  codeflower projects export study42 --dry-run
  codeflower projects export study42 study42.codeflower.tar.gz --with-results
  codeflower projects export study42 - | ssh hpc codeflower projects import - study42`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(command *cobra.Command, args []string) error {
			if err := options.directories(); err != nil {
				return err
			}
			project, err := options.open(args[0])
			if err != nil {
				return err
			}
			if sizeLimit != "" {
				limit, err := units.RAMInBytes(sizeLimit)
				if err != nil || limit <= 0 {
					return fmt.Errorf("--size-limit must be a size, e.g. 10M or 1G")
				}
				export.SizeLimit = limit
			}
			export.Refresh = !noRefresh
			export.Engine = options.engine
			return runExport(command, project, args[1:], export)
		},
	}
	flags := command.Flags()
	flags.BoolVar(&export.Results, "with-results", false, "also the workspace's figures/, results/ and reports/")
	flags.BoolVar(&export.Data, "with-data", false, "also the workspace's data/, logs/ and files over --size-limit")
	flags.BoolVar(&export.Inputs, "with-inputs", false, "also the project's input folders (the user's own files, read-only in the sandbox)")
	flags.BoolVar(&export.Env, "with-env", false, "also the installed environments, used where the computer and image match "+
		"(else rebuilt from the recipe); needs the project's sandboxes stopped")
	flags.BoolVar(&noRefresh, "no-refresh", false, "keep the environment's recipe as the agent last wrote it")
	flags.StringVar(&sizeLimit, "size-limit", "10M", "largest file that counts as code; larger ones are data")
	flags.BoolVar(&export.DryRun, "dry-run", false, "list what would go in, and what not, and write nothing")
	flags.StringVar(&options.engine, "engine", "", "engine that refreshes the recipe: auto, "+strings.Join(sandbox.EngineNames, ", "))
	return command
}

// runExport writes the archive to its file (through FILE.part, renamed when
// complete) or the standard output, and says what went in.
func runExport(command *cobra.Command, project sandbox.Project, args []string, options sandbox.ExportOptions) error {
	report := command.ErrOrStderr()
	ctx, stop := interruptible()
	defer stop()
	if options.DryRun {
		progress, clear := projectProgress(os.Stderr, project.Name)
		summary, err := sandbox.ExportProject(ctx, project, io.Discard, options, report, progress)
		clear()
		if err != nil {
			return err
		}
		printDryRun(command.OutOrStdout(), summary)
		return nil
	}
	file := project.Name + "-" + time.Now().Format("20060102") + sandbox.ExportSuffix
	if len(args) == 1 {
		file = args[0]
	}
	var out io.Writer
	var finish func() error
	if file == "-" {
		if isTerminal(os.Stdout) {
			return errors.New("the export is binary: send the standard output to a file or a command, not the terminal")
		}
		out, finish = os.Stdout, func() error { return nil }
	} else {
		file = absolutePath(file)
		for _, folder := range []string{project.State, project.Workspace} {
			if folder != "" && (file == folder || strings.HasPrefix(file, folder+string(filepath.Separator))) {
				return fmt.Errorf("write the export outside the project (%s), or it would export itself", folder)
			}
		}
		if _, err := os.Stat(file); err == nil {
			return fmt.Errorf("%s already exists", file)
		}
		partial := file + ".part"
		created, err := os.OpenFile(partial, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		defer func() {
			created.Close()
			os.Remove(partial)
		}()
		out = created
		finish = func() error {
			if err := created.Close(); err != nil {
				return err
			}
			return os.Rename(partial, file)
		}
	}
	progress, clear := projectProgress(os.Stderr, project.Name)
	summary, err := sandbox.ExportProject(ctx, project, out, options, report, progress)
	clear()
	if err != nil {
		if ctx.Err() != nil {
			return errors.New("stopped; nothing was written")
		}
		return err
	}
	if err := finish(); err != nil {
		return err
	}
	for _, warning := range summary.Warnings {
		fmt.Fprintln(report, "Warning: "+warning)
	}
	printExportSummary(report, summary)
	if file != "-" {
		info, _ := os.Stat(file)
		size := int64(0)
		if info != nil {
			size = info.Size()
		}
		fmt.Fprintf(report, "Exported %s to %s (%s)\nOn the other computer: codeflower projects import %s\n",
			project.Name, file, humanBytes(size), filepath.Base(file))
	}
	return nil
}

var partNames = map[string]string{
	sandbox.PartCode:    "code and configs (with the environment's recipe)",
	sandbox.PartResults: "results (figures/, results/, reports/)",
	sandbox.PartData:    "data (data/, logs/, large files)",
	sandbox.PartEnv:     "installed environments",
	sandbox.PartInputs:  "input folders",
}

var partFlags = map[string]string{
	sandbox.PartResults: "--with-results", sandbox.PartData: "--with-data",
}

// printExportSummary says what went in and what was left out.
func printExportSummary(out io.Writer, summary sandbox.ExportSummary) {
	for _, part := range []string{sandbox.PartCode, sandbox.PartResults, sandbox.PartData, sandbox.PartEnv, sandbox.PartInputs} {
		if count := summary.Parts[part]; count != nil {
			fmt.Fprintf(out, "  %-52s %s files, %s\n", partNames[part], thousands(count.Files), humanBytes(count.Bytes))
		}
	}
	var left []string
	for _, part := range []string{sandbox.PartResults, sandbox.PartData} {
		if !summary.Manifest.Has(part) {
			left = append(left, strings.TrimPrefix(partFlags[part], "--with-"))
		}
	}
	if len(left) > 0 {
		fmt.Fprintf(out, "  Left out: %s (%s)\n", strings.Join(left, ", "),
			strings.Join(mapStrings(left, func(part string) string { return "--with-" + part }), ", "))
	}
	if len(summary.Large) > 0 {
		fmt.Fprintf(out, "  Left out for their size (move them to data/, or export --with-data):\n")
		for index, file := range summary.Large {
			if index == 10 {
				fmt.Fprintf(out, "    … and %d more\n", len(summary.Large)-10)
				break
			}
			fmt.Fprintf(out, "    %s (%s)\n", file.Path, humanBytes(file.Size))
		}
	}
	if len(summary.Links) > 0 {
		fmt.Fprintf(out, "  Left out, symbolic links: %s\n", strings.Join(firstOf(summary.Links, 5), ", "))
	}
	if len(summary.SettingsLeftOut) > 0 {
		fmt.Fprintf(out, "  Settings that stay on this computer: %s\n", strings.Join(summary.SettingsLeftOut, ", "))
	}
	environment := summary.Manifest.Environment
	switch {
	case environment.Refreshed:
		fmt.Fprintf(out, "  The environment's recipe was written just now.\n")
	case environment.ExportedAt != "":
		fmt.Fprintf(out, "  The environment's recipe is from %s.\n", environment.ExportedAt)
	case environment.Recipe:
		fmt.Fprintf(out, "  The environment's recipe goes as the agent last wrote it.\n")
	default:
		fmt.Fprintf(out, "  The project has no environment recipe: the other computer starts with an empty environment.\n")
	}
	printNoteHint(out, summary)
}

// printDryRun lists every file of the workspace by part, and what would go
// in.
func printDryRun(out io.Writer, summary sandbox.ExportSummary) {
	byPart := map[string][]sandbox.ExportFile{}
	for _, file := range summary.Files {
		byPart[file.Part] = append(byPart[file.Part], file)
	}
	for _, part := range []string{sandbox.PartCode, sandbox.PartResults, sandbox.PartData} {
		files := byPart[part]
		if len(files) == 0 {
			continue
		}
		sort.Slice(files, func(a, b int) bool { return files[a].Path < files[b].Path })
		included := summary.Manifest.Has(part)
		state := "goes in"
		if !included {
			state = "left out (" + partFlags[part] + ")"
		}
		var total int64
		for _, file := range files {
			total += file.Size
		}
		fmt.Fprintf(out, "%s: %s files, %s, %s\n", partNames[part], thousands(int64(len(files))), humanBytes(total), state)
		for _, file := range files {
			fmt.Fprintf(out, "  %s (%s)\n", file.Path, humanBytes(file.Size))
		}
	}
	for _, part := range []string{sandbox.PartEnv, sandbox.PartInputs} {
		if count := summary.Parts[part]; count != nil {
			fmt.Fprintf(out, "%s: %s files, %s, goes in\n", partNames[part], thousands(count.Files), humanBytes(count.Bytes))
		}
	}
	if len(summary.SettingsLeftOut) > 0 {
		fmt.Fprintf(out, "Settings that stay on this computer: %s\n", strings.Join(summary.SettingsLeftOut, ", "))
	}
	for _, warning := range summary.Warnings {
		fmt.Fprintln(out, "Warning: "+warning)
	}
	printNoteHint(out, summary)
}

// printNoteHint suggests asking the agent to check the project when it has
// not written down how to get back what an export leaves behind.
func printNoteHint(out io.Writer, summary sandbox.ExportSummary) {
	unexplained := 0
	for _, entry := range summary.Manifest.Missing {
		if entry.How == "" || strings.HasPrefix(entry.How, "?") {
			unexplained++
		}
	}
	switch {
	case !summary.HasNote:
		fmt.Fprintf(out, "  The workspace has no %s: ask the project's agent to check it before exporting "+
			"(\"check the project for export\", its codeflower-export-check skill). It sorts the files and writes down "+
			"how to get back what stays here.\n", sandbox.ExportNote)
	case unexplained > 0:
		fmt.Fprintf(out, "  %d of what stays here has no checked note in %s on how to get it back: ask the "+
			"project's agent to check it for export again.\n", unexplained, sandbox.ExportNote)
	}
}

func mapStrings(values []string, change func(string) string) []string {
	result := make([]string, len(values))
	for index, value := range values {
		result[index] = change(value)
	}
	return result
}

func firstOf(values []string, count int) []string {
	if len(values) <= count {
		return values
	}
	return append(append([]string{}, values[:count]...), fmt.Sprintf("… and %d more", len(values)-count))
}

func projectsImportCommand(options *projectsOptions) *cobra.Command {
	var folders sandbox.Folders
	var noRebuild bool
	command := &cobra.Command{
		Use:   "import FILE|- [NEW]",
		Short: "Make a project from one that \"codeflower projects export\" wrote",
		Long: `Make a new project from a file that "codeflower projects export" wrote on
another computer. NEW is a name in the projects directory, or a folder
elsewhere; without it, the exported project's name (needed with "-", which
reads the standard input).

The project gets its own key, and the settings the export carried (image,
network isolation, resources, the agents' models): never mounts, engine flags
or keys. Give the folders it should mount here as "codeflower sandbox" takes
them; the folders the project used there and that are not given are listed.
Input folders the export brought go next to the project (NEW.inputs/) and are
mounted.

The environment is rebuilt from its recipe in a short container of the
project's image (downloaded if needed), reaching only the package indexes
where the engine can restrict the network. An installed environment in the
export is used instead where this computer and image match it. The agent
finds what is left to do in the workspace's IMPORTED.md.

Sign-ins and agents are this computer's: sign in again, and on a cluster run
"codeflower pull" on the login node first, so offline compute nodes have the
image and the agents.`,
		Example: `  codeflower projects import study42-20261216.codeflower.tar.gz
  codeflower projects import study42.codeflower.tar.gz study42 -i ~/data/study42 -c ~/code/study42-lib
  ssh laptop codeflower projects export study42 - | codeflower projects import - study42`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(command *cobra.Command, args []string) error {
			if err := options.directories(); err != nil {
				return err
			}
			source := args[0]
			name := ""
			if len(args) == 2 {
				name = args[1]
			} else if source == "-" {
				return errors.New("give the new project's name when reading the standard input")
			} else {
				manifest, err := sandbox.ReadExportManifest(source)
				if err != nil {
					return err
				}
				name = manifest.Project
			}
			target, err := options.location(name)
			if err != nil {
				return err
			}
			return runImport(command, options, source, target, sandbox.ImportOptions{
				EnvDir: options.envDir, ConfiguredWorkspaceDir: options.configWorkspaceDir,
				WorkspaceDir: options.workspaceDir, Folders: folders, Engine: options.engine, Rebuild: !noRebuild,
			})
		},
	}
	flags := command.Flags()
	flags.StringArrayVarP(&folders.Inputs, "input", "i", nil, "folder to mount read-only at /data/input/NAME (repeatable)")
	flags.StringArrayVarP(&folders.Outputs, "output", "o", nil, "folder to mount read-write at /data/output/NAME (repeatable)")
	flags.StringArrayVarP(&folders.Code, "code", "c", nil, "repository or package to mount read-write at /data/code/NAME (repeatable)")
	flags.StringArrayVarP(&folders.Skills, "skills", "s", nil, "skills folder to mount read-only at /data/skills/NAME (repeatable)")
	flags.StringVar(&options.workspaceDir, "workspace-dir", "", "folder for the workspace, in a subfolder named after the project (or workspace_dir in the config)")
	flags.StringVar(&options.engine, "engine", "", "engine that rebuilds the environment: auto, "+strings.Join(sandbox.EngineNames, ", "))
	flags.BoolVar(&noRebuild, "no-rebuild", false, "leave the environment for the agent to rebuild (codeflower-env-restore)")
	return command
}

func runImport(command *cobra.Command, options *projectsOptions, source, target string, importOptions sandbox.ImportOptions) error {
	report := command.ErrOrStderr()
	var in io.Reader = os.Stdin
	if source != "-" {
		opened, err := os.Open(source)
		if err != nil {
			return err
		}
		defer opened.Close()
		in = opened
	}
	ctx, stop := interruptible()
	defer stop()
	importOptions.Target = target
	importOptions.Log = report
	progress, clear := projectProgress(os.Stderr, filepath.Base(target))
	result, err := sandbox.ImportProject(ctx, in, importOptions, progress)
	clear()
	if err != nil {
		if ctx.Err() != nil {
			return errors.New("stopped; no project was made")
		}
		return err
	}
	for _, warning := range result.Warnings {
		fmt.Fprintln(report, "Warning: "+warning)
	}
	out := command.OutOrStdout()
	manifest := result.Manifest
	fmt.Fprintf(out, "Imported %s (exported %s) as %s\n", manifest.Project, manifest.Created, result.Project.State)
	fmt.Fprintf(out, "  Environment: %s\n", result.Environment)
	if result.Inputs != "" {
		fmt.Fprintf(out, "  Input folders: %s\n", result.Inputs)
	}
	flagOf := map[string]string{"input": "-i", "output": "-o", "code": "-c", "skills": "-s"}
	var more []string
	for _, kind := range []string{"input", "output", "code", "skills"} {
		for _, name := range result.Missing[kind] {
			fmt.Fprintf(out, "  Not mounted: the %s folder %s\n", kind, name)
			more = append(more, flagOf[kind]+" DIR/"+name)
		}
	}
	if result.NeedsPull {
		fmt.Fprintf(out, "  The image or the agents it runs are not here yet: the first start downloads them, "+
			"or run codeflower pull now (on a cluster, on the login node).\n")
	}
	if len(manifest.AgentsUsed) > 0 {
		fmt.Fprintf(out, "  Its chats used %s: sign in again here; the chats themselves stayed behind.\n",
			strings.Join(mapStrings(manifest.AgentsUsed, sandbox.AgentLabel), ", "))
	}
	start := "codeflower sandbox --continue " + options.continueName(result.Project)
	if len(more) > 0 {
		start += " " + strings.Join(more, " ")
	}
	fmt.Fprintf(out, "Start it with: %s\n", start)
	return nil
}
