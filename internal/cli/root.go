package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/spf13/cobra"

	"codeflower-app/internal/config"
	"codeflower-app/internal/sandbox"
)

// Version is set at build time with -ldflags.
var Version = "dev"

type commonOptions struct {
	project string
	state   string
	// projectsDir and envDir are --projects-dir and --env-dir, else the
	// config's projects_dir and env_dir (useDirectories).
	projectsDir string
	envDir      string
	// envDirSaved says a project's saved settings chose envDir, even none:
	// the config's env_dir does not replace it.
	envDirSaved bool
	// workspaceDir is --workspace-dir, and configWorkspaceDir the config's
	// workspace_dir: the one only chooses for new projects
	// (sandbox.ChooseWorkspace).
	workspaceDir       string
	configWorkspaceDir string
	image              string
	// imageTag picks a build of the published image instead of --image.
	imageTag string
	engine   string
	config   string
}

// ProjectsDirectory holds projects started by name (--project, or the GUI).
func ProjectsDirectory() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "codeflower-projects"
	}
	return filepath.Join(home, "codeflower", "projects")
}

func addCommonFlags(command *cobra.Command, options *commonOptions) {
	defaultEngine := os.Getenv("CODEFLOWER_ENGINE")
	if defaultEngine == "" {
		defaultEngine = "auto"
	}
	command.Flags().StringVarP(&options.project, "project", "p", "default",
		"project name: its sessions, logins and workspace live in "+filepath.Join(ProjectsDirectory(), "NAME"))
	command.Flags().StringVar(&options.state, "state", "", "project directory, instead of --project (created with owner-only permissions)")
	addDirectoryFlags(command, options)
	command.Flags().StringVar(&options.image, "image", os.Getenv("CODEFLOWER_IMAGE"),
		"sandbox image: a Docker/Podman image name, or an Apptainer .sif file (or set $CODEFLOWER_IMAGE; default "+sandbox.DefaultImage+", downloaded on first use)")
	addImageTagFlag(command, &options.imageTag)
	command.Flags().StringVar(&options.engine, "engine", defaultEngine,
		"container engine: auto, docker, podman, or apptainer (or set $CODEFLOWER_ENGINE)")
	command.Flags().StringVar(&options.config, "config", "",
		"config directory with config.yaml and skills (or set $CODEFLOWER_CONFIG; default ~/.codeflower)")
}

// projectsDirectory is the config's projects_dir, else the default.
func projectsDirectory(loaded *config.Config) string {
	if projects := loaded.ProjectsDirectory(); projects != "" {
		return projects
	}
	return ProjectsDirectory()
}

func addDirectoryFlags(command *cobra.Command, options *commonOptions) {
	addProjectsDirFlag(command, options)
	command.Flags().StringVar(&options.envDir, "env-dir", "",
		"folder for what the projects can download or rebuild (software environments, caches, the chats' browsers), e.g. on scratch, in a subfolder per project "+
			"(or env_dir in the config; default: in the project)")
	command.Flags().StringVar(&options.workspaceDir, "workspace-dir", "",
		"folder for a new project's workspace (the agent's scripts, downloads and results), e.g. on group storage, in a subfolder per project; "+
			"a project keeps where its workspace is, and codeflower projects move-workspace moves it "+
			"(or workspace_dir in the config; default: in the project)")
}

func addProjectsDirFlag(command *cobra.Command, options *commonOptions) {
	command.Flags().StringVar(&options.projectsDir, "projects-dir", "",
		"folder of the projects started with --project (or projects_dir in the config; default "+ProjectsDirectory()+")")
}

func addImageTagFlag(command *cobra.Command, tag *string) {
	command.Flags().StringVar(tag, "image-tag", os.Getenv("CODEFLOWER_IMAGE_TAG"),
		"build of the published image to use instead of "+sandbox.DefaultImageTag+", the release this app is made for: latest, another release (0.2.1, or 0.2 for its newest patch) or a commit (sha-abc1234) (or set $CODEFLOWER_IMAGE_TAG)")
}

// imageName combines --image and --image-tag into the image to use; empty
// means the default published image.
func imageName(image, tag string) (string, error) {
	if tag == "" {
		return image, nil
	}
	if image != "" {
		return "", fmt.Errorf("--image and --image-tag (or $CODEFLOWER_IMAGE and $CODEFLOWER_IMAGE_TAG) cannot be used together")
	}
	return sandbox.PublishedImage(tag)
}

// loadConfig reads the config directory (--config, $CODEFLOWER_CONFIG or ~/.codeflower).
func (options commonOptions) loadConfig() (*config.Config, error) {
	return config.Load(config.Directory(options.config))
}

// useDirectories takes the config's projects_dir and env_dir for what
// --projects-dir and --env-dir did not set.
func (options *commonOptions) useDirectories(loaded *config.Config) {
	if options.projectsDir == "" {
		options.projectsDir = loaded.ProjectsDirectory()
	}
	if options.envDir == "" && !options.envDirSaved {
		options.envDir = loaded.EnvDirectory()
	}
	options.configWorkspaceDir = loaded.WorkspaceDirectory()
}

func (options commonOptions) validate() error {
	if options.engine != "auto" && sandbox.EngineLabel(options.engine) == options.engine {
		return fmt.Errorf("--engine must be auto, %s", strings.Join(sandbox.EngineNames, ", "))
	}
	if options.state == "" && !validProjectName(options.project) {
		return fmt.Errorf("--project must be a simple name (letters, digits, '-', '_' and '.'), or use --state DIR")
	}
	return nil
}

func validProjectName(name string) bool {
	if name == "" || name == "." || name == ".." || len(name) > 100 {
		return false
	}
	for _, c := range name {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

func (options commonOptions) stateDirectory() string {
	if options.state != "" {
		return options.state
	}
	projects := options.projectsDir
	if projects == "" {
		projects = ProjectsDirectory()
	}
	return filepath.Join(projects, options.project)
}

// envDirectory is the project's folder in --env-dir, or "" for none.
func (options commonOptions) envDirectory(state string) string {
	if options.envDir == "" {
		return ""
	}
	return sandbox.EnvFolder(options.envDir, state)
}

// exitError carries the sandbox's exit code through cobra.
type exitError struct{ code int }

func (e exitError) Error() string { return fmt.Sprintf("exit status %d", e.code) }

// startedFromDesktop guesses that the binary was double-clicked rather than
// typed in a terminal, so it opens the window instead of printing help: no
// arguments, and no terminal, a console of its own (Windows), or a local Mac
// (Finder runs programs in a new Terminal window).
func startedFromDesktop(args []string) bool {
	if len(args) > 0 {
		return false
	}
	if ownConsole() {
		return true
	}
	if runtime.GOOS == "darwin" && os.Getenv("SSH_CONNECTION") == "" {
		return true
	}
	info, err := os.Stdout.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice == 0 && !interactive()
}

// NewRootCommand builds the command tree; cmd/gendocs writes the docs' CLI
// reference from it.
func NewRootCommand() *cobra.Command {
	sandbox.AppVersion = Version
	root := &cobra.Command{
		Use:   "codeflower",
		Short: "Start code flower sandboxes for Claude Code, Codex, DeepSeek Harness, OpenCode, Antigravity, or Copilot",
		Long: `Start code flower sandboxes for Claude Code, Codex, DeepSeek Harness, OpenCode, Antigravity, or Copilot.

Run "codeflower sandbox" for a sandbox to work with from VS Code,
"codeflower run TASK" to start an initial task in a session you can continue
there, or "codeflower task" to let the agent work on a task by itself.
"codeflower sandbox --continue PROJECT" starts a project again as it last
started, and "codeflower projects" lists and manages projects.

New to the command line? Run "codeflower client" for a window that starts a
sandbox with a few clicks, or connects to one running elsewhere. Run
"codeflower check" to see whether this machine can run sandboxes.`,
		Version:       Version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	// --update is what "codeflower update" was up to v0.13.0, kept for scripts and habits.
	update := root.Flags().Bool("update", false, "download the latest release and replace this program with it")
	_ = root.Flags().MarkHidden("update")
	root.RunE = func(command *cobra.Command, _ []string) error {
		if !*update {
			return command.Help()
		}
		u, err := newUpdater(os.Stdout)
		if err != nil {
			return err
		}
		return u.run(command.Context())
	}
	root.AddCommand(sandboxCommand(), runCommand(), taskCommand(), tuiCommand(), attachCommand(), chatsCommand(), terminalsCommand(),
		pluginsCommand(), projectsCommand(), jobsCommand(), jobRunCommand(), pullCommand(), imagesCommand(), agentsCommand(), checkCommand(), reproduceCommand(), auditCommand(), clientCommand(), tunnelCommand(), updateCommand())
	return root
}

// Execute runs the command line and returns the process exit code.
func Execute() int {
	root := NewRootCommand()
	// Cobra would otherwise exit with "This is a command line tool" when
	// Explorer starts the program, before the window below can open.
	cobra.MousetrapHelpText = ""
	if startedFromDesktop(os.Args[1:]) {
		root.SetArgs([]string{"client", "--desktop"})
	}
	if err := root.Execute(); err != nil {
		if exit, ok := err.(exitError); ok {
			return exit.code
		}
		fmt.Fprintf(os.Stderr, "codeflower: %v\n", err)
		return 1
	}
	return 0
}
