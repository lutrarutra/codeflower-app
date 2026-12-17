package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"codeflower-app/internal/agents"
	"codeflower-app/internal/config"
	"codeflower-app/internal/sandbox"
)

func agentsCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "agents",
		Short: "Install, list and remove the agents the sandboxes run",
		Long: `Install, list and remove the agents the sandboxes run. The agents (dsh,
claude, codex, opencode, copilot, antigravity, pi) are not in the sandbox image:
it names the version of each it runs, and its
installer puts that version into the agents folder (agents_dir in the config,
or $CODEFLOWER_AGENTS_DIR; now ` + sandbox.AgentsDirectory() + `), which every
sandbox mounts read-only.

"codeflower pull" and each sandbox's start install the versions the image
needs of the agents install_agents in the config lists, and of every agent
already in the folder. A sandbox's windows can install one too (Install), and
it is there at once. On a cluster, install on the login node: compute nodes
often have no internet access.

Each update leaves the older versions behind: "codeflower agents prune" (and
"codeflower images prune") removes those no kept image needs.`,
		Example: `  codeflower agents list
  codeflower agents add claude codex
  codeflower agents install copilot
  codeflower agents remove opencode
  codeflower agents prune --dry-run`,
		Args: cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			return command.Help()
		},
	}
	command.AddCommand(agentsListCommand(), agentsAddCommand(), agentsInstallCommand(), agentsRemoveCommand(), agentsPruneCommand())
	return command
}

// agentsOptions are the flags of `codeflower agents`: the engine and the
// image whose versions count, and the config.
type agentsOptions struct {
	imagesOptions
	image, imageTag string
}

func (options *agentsOptions) addFlags(command *cobra.Command, withImage bool) {
	options.imagesOptions.addFlags(command)
	if withImage {
		command.Flags().StringVar(&options.image, "image", os.Getenv("CODEFLOWER_IMAGE"),
			"sandbox image whose agent versions to install (or set $CODEFLOWER_IMAGE; default: the config's image, else "+sandbox.DefaultImage+")")
		addImageTagFlag(command, &options.imageTag)
	}
}

// load reads the config and applies its folders.
func (options *agentsOptions) load() (*config.Config, error) {
	loaded, err := options.loadConfig()
	if err != nil {
		return nil, err
	}
	sandbox.SetImageDir(loaded.ImageDirectory())
	sandbox.SetAgentSettings(loaded.AgentsDirectory(), loaded.InstallAgents)
	return loaded, nil
}

// engine is the engine the flags, else the config, choose.
func (options *agentsOptions) chooseEngine(command *cobra.Command, loaded *config.Config) (sandbox.EngineStatus, error) {
	if !command.Flags().Changed("engine") && os.Getenv("CODEFLOWER_ENGINE") == "" && loaded.Engine != "" {
		options.engine = loaded.Engine
	}
	if options.engine != "auto" && sandbox.EngineLabel(options.engine) == options.engine {
		return sandbox.EngineStatus{}, fmt.Errorf("--engine must be auto, %s", strings.Join(sandbox.EngineNames, ", "))
	}
	engine, err := sandbox.ChooseEngine(sandbox.DetectEngines(command.Context()), options.engine, "")
	if err != nil {
		return engine, engineMissing(os.Stderr, engine, err)
	}
	return engine, nil
}

// pins reads the agent versions the chosen image needs.
func (options *agentsOptions) pins(command *cobra.Command, loaded *config.Config, engine sandbox.EngineStatus) (string, sandbox.ImagePins, error) {
	image := options.image
	if image == "" && options.imageTag == "" {
		image = loaded.Image
	}
	image, err := imageName(image, options.imageTag)
	if err != nil {
		return "", sandbox.ImagePins{}, err
	}
	resolved, err := sandbox.ResolveImage(sandbox.PublishedName(image), engine.Name)
	if err != nil {
		return "", sandbox.ImagePins{}, err
	}
	pins, err := sandbox.ImageAgentPins(command.Context(), engine, resolved)
	if err != nil {
		return resolved, pins, fmt.Errorf("%w\nDownload it first with `codeflower pull`", err)
	}
	if !pins.Store {
		return resolved, pins, fmt.Errorf("%s has its agents inside: update it with `codeflower pull`", resolved)
	}
	return resolved, pins, nil
}

// checkAgentIDs refuses ids that are no agent.
func checkAgentIDs(ids []string) error {
	for _, id := range ids {
		if _, ok := agents.Get(id); !ok {
			return fmt.Errorf("unknown agent %q: use %s", id, strings.Join(storeAgentIDs(), ", "))
		}
	}
	return nil
}

func storeAgentIDs() []string { return agents.IDs() }

func agentsListCommand() *cobra.Command {
	var options agentsOptions
	command := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List the agents, the versions installed and whether each is still needed",
		Args:    cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			loaded, err := options.load()
			if err != nil {
				return err
			}
			engine, err := options.chooseEngine(command, loaded)
			if err != nil {
				return err
			}
			out := command.OutOrStdout()
			image, pins, pinsErr := options.pins(command, loaded, engine)
			wanted := sandbox.WantedAgents(pins)
			table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(table, "AGENT\tIMAGE NEEDS\tINSTALLED\tKEPT CURRENT")
			for _, id := range storeAgentIDs() {
				version := pins.Versions[id]
				needs, installed := "-", "-"
				if version != "" {
					needs = version
					installed = "no"
					if sandbox.AgentInstalled(id, version) {
						installed = "yes"
					}
				}
				kept := "no"
				switch {
				case slices.Contains(loaded.InstallAgents, id):
					kept = "yes (install_agents)"
				case slices.Contains(wanted, id):
					kept = "yes (installed before)"
				}
				fmt.Fprintf(table, "%s\t%s\t%s\t%s\n", id, needs, installed, kept)
			}
			if err := table.Flush(); err != nil {
				return err
			}
			if pinsErr != nil {
				fmt.Fprintf(out, "\n%v\n", pinsErr)
			} else {
				fmt.Fprintf(out, "\nThe versions %s needs.\n", image)
			}
			reviews, err := sandbox.ReviewAgents(command.Context(), engine, keptImages(command, &options.imagesOptions, loaded, engine))
			if err != nil {
				return err
			}
			if len(reviews) == 0 {
				fmt.Fprintf(out, "No agent versions in %s.\n", sandbox.AgentsDirectory())
				return nil
			}
			fmt.Fprintf(out, "\nIn %s:\n", sandbox.AgentsDirectory())
			if err := writeAgentReviews(out, reviews, true); err != nil {
				return err
			}
			if unused := unusedAgents(reviews); len(unused) > 0 {
				fmt.Fprintf(out, "\n%d unused (%s): remove them with: codeflower agents prune\n", len(unused), formatSize(agentsSize(unused)))
			}
			return nil
		},
	}
	options.addFlags(command, true)
	return command
}

func agentsAddCommand() *cobra.Command {
	var options agentsOptions
	command := &cobra.Command{
		Use:   "add AGENT...",
		Short: "Have agents installed with the image (install_agents in the config)",
		Long: `Add agents to install_agents in the config: "codeflower pull" and the next
sandbox's start install the version the image needs, and keep doing so after
each update. Nothing is downloaded now; "codeflower agents install" does that.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(command *cobra.Command, ids []string) error {
			if err := checkAgentIDs(ids); err != nil {
				return err
			}
			directory := config.Directory(options.config)
			if _, err := config.Load(directory); err != nil {
				return err
			}
			added, err := config.AddInstallAgents(directory, ids)
			if err != nil {
				return err
			}
			out := command.OutOrStdout()
			file := filepath.Join(directory, config.FileName)
			for _, id := range ids {
				if slices.Contains(added, id) {
					fmt.Fprintf(out, "Added %s to install_agents in %s.\n", id, file)
				} else {
					fmt.Fprintf(out, "%s is already in install_agents.\n", id)
				}
			}
			fmt.Fprintf(out, "The next sandbox start or `codeflower pull` installs them (`codeflower agents install %s` installs them now).\n", strings.Join(ids, " "))
			return nil
		},
	}
	command.Flags().StringVar(&options.config, "config", "", "config directory with config.yaml (or set $CODEFLOWER_CONFIG; default ~/.codeflower)")
	return command
}

func agentsInstallCommand() *cobra.Command {
	var options agentsOptions
	command := &cobra.Command{
		Use:   "install [AGENT...]",
		Short: "Install the versions of agents the image needs, now",
		Long: `Install the versions of the agents the sandbox image needs into the agents
folder, with the image's installer in a short container. Without agents named,
those pull keeps current: install_agents, and every agent already in the
folder. An installed agent is kept current from then on, until "codeflower
agents remove". Run it where there is internet access (on a cluster, the login
node); sandboxes on the machines that share the folder then have it.`,
		Args: cobra.ArbitraryArgs,
		RunE: func(command *cobra.Command, ids []string) error {
			if slices.Contains(ids, "all") {
				ids = storeAgentIDs()
			}
			if err := checkAgentIDs(ids); err != nil {
				return err
			}
			loaded, err := options.load()
			if err != nil {
				return err
			}
			engine, err := options.chooseEngine(command, loaded)
			if err != nil {
				return err
			}
			image, pins, err := options.pins(command, loaded, engine)
			if err != nil {
				return err
			}
			if len(ids) == 0 {
				ids = sandbox.WantedAgents(pins)
				if len(ids) == 0 {
					fmt.Fprint(os.Stderr, sandbox.NoAgentsHint)
					return nil
				}
			}
			for _, id := range ids {
				if pins.Versions[id] == "" {
					return fmt.Errorf("%s does not run %s", image, id)
				}
			}
			ctx, stop := interruptible()
			defer stop()
			err = sandbox.InstallAgents(ctx, engine, image, pins, ids, nil, os.Stderr)
			out := command.OutOrStdout()
			for _, id := range ids {
				if sandbox.AgentInstalled(id, pins.Versions[id]) {
					fmt.Fprintf(out, "%s %s is installed in %s.\n", id, pins.Versions[id], sandbox.AgentFolder(id, pins.Versions[id]))
				}
			}
			return err
		},
	}
	options.addFlags(command, true)
	return command
}

func agentsRemoveCommand() *cobra.Command {
	var options agentsOptions
	var yes bool
	command := &cobra.Command{
		Use:   "remove AGENT...",
		Short: "Remove agents: every version of them, and from install_agents",
		Long: `Remove agents: take them out of install_agents in the config and delete every
version of them in the agents folder, also those images still need, so that
pull and sandboxes no longer install them. Sandboxes running one lose it; it
asks first, unless --yes is given. "codeflower agents install" (or Install in
a window) brings an agent back.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(command *cobra.Command, ids []string) error {
			if err := checkAgentIDs(ids); err != nil {
				return err
			}
			loaded, err := options.load()
			if err != nil {
				return err
			}
			engine, err := options.chooseEngine(command, loaded)
			if err != nil {
				return err
			}
			reviews, err := sandbox.ReviewAgents(command.Context(), engine, nil)
			if err != nil {
				return err
			}
			reviews = slices.DeleteFunc(reviews, func(review sandbox.AgentReview) bool { return !slices.Contains(ids, review.Agent) })
			out := command.OutOrStdout()
			listed := slices.ContainsFunc(ids, func(id string) bool { return slices.Contains(loaded.InstallAgents, id) })
			if len(reviews) == 0 && !listed {
				fmt.Fprintf(out, "%s: not installed, and not in install_agents.\n", strings.Join(ids, ", "))
				return nil
			}
			if len(reviews) > 0 {
				fmt.Fprintf(out, "Versions to delete from %s:\n", sandbox.AgentsDirectory())
				if err := writeAgentReviews(out, reviews, false); err != nil {
					return err
				}
				var running []string
				for _, review := range reviews {
					running = append(running, review.Running...)
				}
				if len(running) > 0 {
					slices.Sort(running)
					fmt.Fprintf(out, "Running sandboxes use them (%s): their chats with them stop working until they are installed again.\n",
						strings.Join(slices.Compact(running), ", "))
				}
			}
			if !yes {
				if !interactive() {
					return errors.New("give --yes to remove them without asking")
				}
				if !confirm(os.Stdin, os.Stderr, fmt.Sprintf("Remove %s (%s)?", strings.Join(ids, ", "), formatSize(agentsSize(reviews)))) {
					return errors.New("nothing was removed")
				}
			}
			removed, err := config.RemoveInstallAgents(config.Directory(options.config), ids)
			if err != nil {
				return err
			}
			for _, id := range removed {
				fmt.Fprintf(out, "Took %s out of install_agents.\n", id)
			}
			return removeAgentVersions(out, reviews)
		},
	}
	options.addFlags(command, false)
	command.Flags().BoolVarP(&yes, "yes", "y", false, "remove without asking")
	return command
}

func agentsPruneCommand() *cobra.Command {
	var options agentsOptions
	var yes, dryRun bool
	command := &cobra.Command{
		Use:   "prune",
		Short: "Remove the agent versions no longer needed",
		Long: `Remove the agent versions no longer needed: those no kept sandbox image (see
"codeflower images") needs, which no sandbox mounted in the last 7 days (a
machine sharing the folder may still use one) and none running uses, and
installs that did not finish. It shows them and asks first, unless --yes is given.`,
		Args: cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			loaded, err := options.load()
			if err != nil {
				return err
			}
			engine, err := options.chooseEngine(command, loaded)
			if err != nil {
				return err
			}
			return pruneAgents(command, &options.imagesOptions, loaded, engine, yes, dryRun)
		},
	}
	options.addFlags(command, false)
	command.Flags().BoolVarP(&yes, "yes", "y", false, "remove without asking")
	command.Flags().BoolVar(&dryRun, "dry-run", false, "only show what would be removed")
	return command
}

// pruneAgents removes the unused agent versions (agents prune, and images
// prune after the images).
func pruneAgents(command *cobra.Command, options *imagesOptions, loaded *config.Config, engine sandbox.EngineStatus, yes, dryRun bool) error {
	reviews, err := sandbox.ReviewAgents(command.Context(), engine, keptImages(command, options, loaded, engine))
	if err != nil {
		return err
	}
	out := command.OutOrStdout()
	unused := unusedAgents(reviews)
	if len(unused) == 0 {
		fmt.Fprintf(out, "No unused agent versions in %s.\n", sandbox.AgentsDirectory())
		return nil
	}
	fmt.Fprintf(out, "Unused agent versions in %s:\n", sandbox.AgentsDirectory())
	if err := writeAgentReviews(out, unused, false); err != nil {
		return err
	}
	size := formatSize(agentsSize(unused))
	if dryRun {
		fmt.Fprintf(out, "\nRemoving them would free %s: run without --dry-run to remove them.\n", size)
		return nil
	}
	if !yes {
		if !interactive() {
			return errors.New("give --yes to remove them without asking")
		}
		if !confirm(os.Stdin, os.Stderr, fmt.Sprintf("Remove these %d agent versions (%s)?", len(unused), size)) {
			return errors.New("no agent versions were removed")
		}
	}
	return removeAgentVersions(out, unused)
}

func removeAgentVersions(out io.Writer, reviews []sandbox.AgentReview) error {
	failed := 0
	for _, review := range reviews {
		if err := sandbox.RemoveAgentVersion(review.AgentVersion); err != nil {
			fmt.Fprintf(os.Stderr, "Could not remove %s %s: %v\n", review.Agent, review.Version, err)
			failed++
			continue
		}
		fmt.Fprintf(out, "Removed %s %s\n", review.Agent, review.Version)
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d agent versions were not removed", failed, len(reviews))
	}
	return nil
}

// keptImages are the images whose agent versions stay: those images prune
// keeps, the ones the config and projects choose, and the app's release.
func keptImages(command *cobra.Command, options *imagesOptions, loaded *config.Config, engine sandbox.EngineStatus) []string {
	if options.projectsDir == "" {
		options.projectsDir = projectsDirectory(loaded)
	}
	chosen := chosenImages(loaded, options.projectsDir)
	images := []string{sandbox.DefaultImage}
	for name := range chosen {
		images = append(images, name)
	}
	if reviews, err := sandbox.ReviewImages(command.Context(), engine, chosen); err == nil {
		for _, review := range reviews {
			if !review.Unused && !review.Archive {
				images = append(images, review.Ref)
			}
		}
	}
	slices.Sort(images)
	return slices.Compact(images)
}

func unusedAgents(reviews []sandbox.AgentReview) []sandbox.AgentReview {
	return slices.DeleteFunc(slices.Clone(reviews), func(review sandbox.AgentReview) bool { return !review.Unused })
}

func agentsSize(reviews []sandbox.AgentReview) int64 {
	var total int64
	for _, review := range reviews {
		total += review.Size
	}
	return total
}

// writeAgentReviews writes the reviewed versions as a table; withState adds
// whether each one is kept.
func writeAgentReviews(out io.Writer, reviews []sandbox.AgentReview, withState bool) error {
	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	header := "AGENT\tVERSION\tSIZE\tLAST USED\t"
	if withState {
		header += "STATE\t"
	}
	fmt.Fprintln(table, header+"WHY")
	for _, review := range reviews {
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t", review.Agent, review.Version, formatSize(review.Size), formatTime(review.Used))
		if withState {
			state := "kept"
			if review.Unused {
				state = "unused"
			}
			fmt.Fprintf(table, "%s\t", state)
		}
		fmt.Fprintln(table, review.Reason)
	}
	return table.Flush()
}

// confirm asks a yes-or-no question, no by default.
func confirm(in io.Reader, out io.Writer, question string) bool {
	fmt.Fprintf(out, "%s [y/N] ", question)
	line, _ := bufio.NewReader(in).ReadString('\n')
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes"
}
