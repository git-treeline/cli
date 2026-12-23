package cmd

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/git-treeline/cli/internal/config"
	"github.com/git-treeline/cli/internal/confirm"
	"github.com/git-treeline/cli/internal/detect"
	"github.com/git-treeline/cli/internal/doctor"
	"github.com/git-treeline/cli/internal/editor"
	"github.com/git-treeline/cli/internal/platform"
	"github.com/git-treeline/cli/internal/proxy"
	"github.com/git-treeline/cli/internal/style"
	"github.com/git-treeline/cli/internal/templates"
	"github.com/git-treeline/cli/internal/worktree"
	"github.com/spf13/cobra"
)

var initProject string
var initTemplateDB string
var initSkipAgentConfig bool
var initRefreshAgentContext bool

func init() {
	initCmd.Flags().StringVar(&initProject, "project", "", "Project name")
	initCmd.Flags().StringVar(&initTemplateDB, "template-db", "", "Template database name for cloning")
	initCmd.Flags().BoolVar(&initSkipAgentConfig, "skip-agent-config", false, "Skip generating agent context files")
	initCmd.Flags().BoolVar(&initRefreshAgentContext, "refresh-agent-context", false, "Rewrite only gtl's section in AGENTS.md or CLAUDE.md, in a repo that already has .treeline.yml")
	initCmd.MarkFlagsMutuallyExclusive("skip-agent-config", "refresh-agent-context")
	rootCmd.AddCommand(initCmd)
}

var initCmd = &cobra.Command{
	Use:   "init",
	Short: "Generate a .treeline.yml config file for the current project",
	RunE: func(cmd *cobra.Command, args []string) error {
		cwd, err := os.Getwd()
		if err != nil {
			return fmt.Errorf("could not resolve current directory: %w", err)
		}
		worktreeRoot, err := resolveRepoRoot(cmd, cwd)
		if err != nil {
			return err
		}
		path := filepath.Join(worktreeRoot, config.ProjectConfigFile)
		if initRefreshAgentContext {
			return refreshAgentContext(cmd, worktreeRoot, path)
		}
		if _, err := os.Stat(path); err == nil {
			return cliErr(cmd, &CliError{
				Message: ".treeline.yml already exists.",
				Hint:    "Edit the existing file, or delete it and re-run 'gtl init'.",
			})
		}

		uc := config.LoadUserConfig("")
		if !uc.Exists() {
			if err := uc.Init(); err != nil {
				return err
			}
			fmt.Println(style.Actionf("Created user config at %s", platform.ConfigFile()))
		}

		detection := detect.Detect(worktreeRoot)
		detection.MergeTarget = worktree.DetectDefaultBranch(worktreeRoot)
		project := initProject
		if project == "" {
			project = defaultProjectName(worktreeRoot)
		}

		templateDB := initTemplateDB
		if templateDB == "" {
			templateDB = defaultTemplateDB(project, detection)
		}

		if len(detection.EnvFiles) > 1 {
			idx := confirm.Select(
				"Found multiple env files:",
				detection.EnvFiles, 0, nil,
			)
			detection.EnvFile = detection.EnvFiles[idx]
		} else if len(detection.EnvFiles) == 1 {
			if confirm.Prompt(fmt.Sprintf("Found %s — use as env file source?", detection.EnvFiles[0]), false, nil) {
				detection.EnvFile = detection.EnvFiles[0]
			} else {
				detection.HasEnvFile = false
				detection.EnvFile = ""
			}
		}

		content := templates.ForDetection(project, templateDB, detection)

		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			return err
		}

		msg := fmt.Sprintf("Created %s for project '%s'", config.ProjectConfigFile, project)
		if detection.Framework != "unknown" {
			msg += fmt.Sprintf(" (detected: %s)", detection.Framework)
		}
		fmt.Println(style.Actionf("%s", msg))

		if !initSkipAgentConfig {
			agentPath, err := templates.WriteAgentContext(worktreeRoot, project, detection)
			if err != nil {
				fmt.Fprintln(os.Stderr, style.Warnf("failed to write agent context: %s", err))
			} else if agentPath != "" {
				fmt.Println(style.Actionf("Agent context written to %s", agentPath))
			}
		}

		if uc.EditorName() == "" {
			if detected := editor.DetectEditor(); detected != "" {
				uc.SetEditorName(detected)
				if err := uc.Save(); err != nil {
					fmt.Fprintln(os.Stderr, style.Warnf("failed to save editor name: %s", err))
				} else if info := editor.LookupEditor(detected); info != nil {
					fmt.Println(style.Actionf("Detected editor: %s", info.Display))
				}
			}
		}

		hookPath, err := templates.InstallPostCheckoutHook(worktree.DetectMainRepo(worktreeRoot))
		if err != nil {
			fmt.Fprintln(os.Stderr, style.Warnf("failed to install hook: %s", err))
		} else if hookPath != "" {
			fmt.Println(style.Actionf("Hook installed at %s", hookPath))
		}

		diags := templates.Diagnose(detection)
		for _, d := range diags {
			fmt.Println()
			if d.Level == "warn" {
				fmt.Println(style.Warn.Render("Warning:"))
			}
			for _, line := range splitLines(d.Message) {
				fmt.Printf("  %s\n", line)
			}
		}

		base := uc.PortBase()
		routerPort := uc.RouterPort()
		switch doctor.ClassifyPortConfig(base, routerPort) {
		case "conflict":
			fmt.Println()
			fmt.Println(style.Warnf("port.base (%d) conflicts with router.port (%d).", base, routerPort))
			fmt.Println(style.Dimf("  The router needs its own port. Fix: gtl config set port.base %d", routerPort+1))
		case "common_dev_port":
			fmt.Println()
			fmt.Println(style.Warnf("port.base is %d — a common framework default.", base))
			fmt.Println(style.Dimf("  Port 3000 should stay free for the proxy so third-party services"))
			fmt.Println(style.Dimf("  (OAuth, Mapbox, Stripe) work across branches without reconfiguration."))
			fmt.Println(style.Dimf("  Port %d is the router. Default base is 3002.", routerPort))
			fmt.Println(style.Dimf("  Fix: gtl config set port.base 3002"))
			fmt.Println(style.Dimf("  See: https://git-treeline.dev/docs/port-preservation"))
		}

		fmt.Println()
		fmt.Println(style.Bold.Render("Next steps:"))
		if !proxy.IsCAInstalled() {
			fmt.Printf("  %s   HTTPS router (one-time, requires sudo)\n", style.Cmd("gtl serve install"))
		}
		fmt.Printf("  %s           Allocate ports for this worktree\n", style.Cmd("gtl setup"))

		openInEditor(path)
		return nil
	},
}

// refreshAgentContext rewrites gtl's agent section and writes nothing else:
// no .treeline.yml, no user config, no hook.
func refreshAgentContext(cmd *cobra.Command, worktreeRoot, configPath string) error {
	if _, err := os.Stat(configPath); err != nil {
		return cliErr(cmd, &CliError{
			Message: "No .treeline.yml here.",
			Hint:    "Run 'gtl init' to set the project up; it writes the agent section too.",
		})
	}
	pc := config.LoadProjectConfigReadOnly(worktreeRoot)
	if err := pc.LoadError(); err != nil {
		return err
	}
	det := detect.Detect(worktreeRoot)
	det.EnvFile = pc.EnvFileTarget()
	path, outcome, err := templates.RefreshAgentContext(worktreeRoot, det)
	if err != nil {
		return fmt.Errorf("refreshing agent context: %w", err)
	}
	switch outcome {
	case templates.RefreshUnchanged:
		fmt.Printf("Agent context in %s is current; nothing to change.\n", path)
	case templates.RefreshNewer:
		fmt.Printf("Agent context in %s was written by a newer gtl; left as is.\n", path)
	case templates.RefreshLegacyKept:
		fmt.Println(style.Actionf("Agent context added to %s", path))
		fmt.Println(style.Warnf("The old unmarked '## Git Treeline' section in %s was edited, so gtl left it. Delete it by hand.", path))
	default:
		fmt.Println(style.Actionf("Agent context written to %s", path))
	}
	return nil
}

func splitLines(s string) []string {
	return strings.Split(s, "\n")
}

// defaultTemplateDB returns the conventional development database name
// for the detected framework: {project}_dev for Phoenix, {project}_development
// for Rails and everything else.
func defaultTemplateDB(project string, det *detect.Result) string {
	if det != nil && det.DBTemplate != "" {
		return det.DBTemplate
	}
	dbProject := config.SanitizeIdentifier(project)
	if det != nil && det.Framework == "phoenix" {
		return dbProject + "_dev"
	}
	return dbProject + "_development"
}

func openInEditor(path string) {
	editor := os.Getenv("VISUAL")
	if editor == "" {
		editor = os.Getenv("EDITOR")
	}
	if editor == "" {
		return
	}
	cmd := exec.Command(editor, path)
	// Terminal editors (vim, nano) need the real terminal; without wired stdio
	// they get /dev/null and hang or fail immediately. Surface any error so a
	// misconfigured $EDITOR isn't swallowed silently.
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintln(os.Stderr, style.Warnf("could not open %s in editor (%s): %s", path, editor, err))
	}
}

// runInitForNew is called from gtl new when no .treeline.yml exists.
// It creates a minimal config without the full interactive flow.
func runInitForNew(mainRepo string, det *detect.Result) error {
	path := filepath.Join(mainRepo, config.ProjectConfigFile)

	// Double-check file doesn't exist (race protection)
	if _, err := os.Stat(path); err == nil {
		fmt.Println(style.Actionf("Found existing %s", config.ProjectConfigFile))
		return nil
	}

	project := defaultProjectName(mainRepo)
	det.MergeTarget = worktree.DetectDefaultBranch(mainRepo)
	templateDB := defaultTemplateDB(project, det)

	content := templates.ForDetection(project, templateDB, det)

	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		return err
	}

	msg := fmt.Sprintf("Created %s for project '%s'", config.ProjectConfigFile, project)
	if det.Framework != "unknown" {
		msg += fmt.Sprintf(" (detected: %s)", det.Framework)
	}
	fmt.Println(style.Actionf("%s", msg))
	return nil
}

// defaultProjectName derives a project name from the git remote first,
// then falls back to the directory basename. The result is sanitized to a
// valid identifier so it's safe to use in databases, redis prefixes, and
// router keys without further escaping.
func defaultProjectName(root string) string {
	if name := worktree.RepoNameFromRemote(root); name != "" {
		return config.SanitizeIdentifier(name)
	}
	return config.SanitizeIdentifier(filepath.Base(root))
}
