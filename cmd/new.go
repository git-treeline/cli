package cmd

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/git-treeline/cli/internal/config"
	"github.com/git-treeline/cli/internal/confirm"
	"github.com/git-treeline/cli/internal/detect"
	"github.com/git-treeline/cli/internal/format"
	"github.com/git-treeline/cli/internal/registry"
	"github.com/git-treeline/cli/internal/setup"
	"github.com/git-treeline/cli/internal/style"
	"github.com/git-treeline/cli/internal/worktree"
	"github.com/spf13/cobra"
)

var newBase string
var newPath string
var newStart bool
var newOpen bool
var newDryRun bool
var newForce bool
var newNoSetup bool
var newAllocateOnly bool
var newStrict bool

func init() {
	newCmd.Flags().StringVar(&newBase, "base", "", "Base branch for the new worktree (default: current branch)")
	newCmd.Flags().StringVar(&newPath, "path", "", "Custom worktree path (default: ../<project>-<branch>)")
	newCmd.Flags().BoolVar(&newStart, "start", false, "Run commands.start after setup")
	newCmd.Flags().BoolVar(&newOpen, "open", false, "Open the worktree in the browser after setup")
	newCmd.Flags().BoolVar(&newDryRun, "dry-run", false, "Print what would happen without making changes")
	newCmd.Flags().BoolVarP(&newForce, "force", "f", false, "Skip confirmation when creating from inside a worktree")
	newCmd.Flags().BoolVar(&newNoSetup, "no-setup", false, "Create the worktree only — skip allocation, env, and setup commands (run 'gtl setup' later)")
	newCmd.Flags().BoolVar(&newAllocateOnly, "allocate-only", false, "Create a fresh worktree and allocate resource metadata; defer environment and setup effects")
	newCmd.Flags().BoolVar(&newStrict, "strict", false, "Fail instead of continuing with a warning when the worktree database cannot be cloned")
	newCmd.MarkFlagsMutuallyExclusive("no-setup", "start")
	newCmd.MarkFlagsMutuallyExclusive("no-setup", "strict")
	newCmd.MarkFlagsMutuallyExclusive("no-setup", "open")
	for _, flag := range []string{"no-setup", "start", "open", "strict"} {
		newCmd.MarkFlagsMutuallyExclusive("allocate-only", flag)
	}
	newCmd.ValidArgsFunction = completeBranches
	rootCmd.AddCommand(newCmd)
}

var newCmd = &cobra.Command{
	Use:   "new <branch>",
	Short: "Create a worktree, allocate resources, and run setup",
	Long: `Create a new git worktree for the given branch, allocate ports/databases/Redis,
and run setup commands. Combines 'git worktree add' with 'gtl setup' in one step.

If the branch already exists locally or on origin, it is checked out.
Otherwise a new branch is created from --base, else worktree_base or merge_target
from .treeline.yml, else the current branch.

With --allocate-only, the destination must be new and .treeline.yml must exist.
Resource metadata is enrolled during creation. Complete setup with
gtl setup --complete-allocation <generation> to write the environment, copy files,
provision databases, and run setup hooks and commands.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		branch := args[0]

		cwd, err := os.Getwd()
		if err != nil {
			return fmt.Errorf("getting working directory: %w", err)
		}
		absPath, _ := filepath.Abs(cwd)
		mainRepo := worktree.DetectMainRepo(absPath)
		pc := config.LoadProjectConfigReadOnly(mainRepo)
		uc := config.LoadUserConfig("")
		var admission *creationAdmission
		if !newDryRun {
			admission, err = admitCreation(cmd.Context(), func() (creationSelection, error) {
				selected, err := discoverCreation(cwd, branch, false, func(source string, pc *config.ProjectConfig, uc *config.UserConfig) string {
					return resolveWorktreePath(newPath, source, pc.Project(), branch, uc)
				})
				if err == nil && newAllocateOnly {
					if selected.existing != "" {
						return selected, fmt.Errorf("--allocate-only requires a fresh worktree destination")
					}
					if _, statErr := os.Lstat(selected.target); statErr == nil || !os.IsNotExist(statErr) {
						return selected, fmt.Errorf("--allocate-only requires an absent worktree destination")
					}
				}
				return selected, err
			})
			if err != nil {
				return err
			}
			// Cleanup does not change the completed operation or its receipt.
			defer func() { _ = admission.locks.Close() }()
			mainRepo = admission.source
			if !newAllocateOnly {
				pc = config.LoadProjectConfig(mainRepo)
			} else {
				pc = config.LoadProjectConfigReadOnly(mainRepo)
			}
			uc = config.LoadUserConfig("")
		}

		if newAllocateOnly {
			if err := pc.LoadError(); err != nil {
				return err
			}
			if !pc.Exists() {
				return fmt.Errorf("--allocate-only requires .treeline.yml")
			}
			if err := pc.Validate(); err != nil {
				return err
			}
		}

		if isInWorktree(absPath, mainRepo) && !newForce && !newDryRun {
			wtPath := admission.target

			fmt.Println()
			fmt.Printf("You're in worktree '%s'. The new worktree will be created at:\n", filepath.Base(absPath))
			fmt.Printf("  %s\n\n", wtPath)
			fmt.Println("You'll need to open it separately in your editor.")
			if !confirm.Prompt("Continue?", false, nil) {
				return nil
			}
			fmt.Println()
		}

		// Zero-config: if no .treeline.yml, check if this is a server project
		if !pc.Exists() {
			if newDryRun {
				return printNewDryRun(branch, mainRepo, pc, uc, true)
			}
			det := detect.Detect(mainRepo)
			if det.IsServerFramework() {
				fmt.Printf("Detected: %s application\n", det.Framework)
				fmt.Println()
				fmt.Println("This project doesn't have a .treeline.yml yet.")
				if confirm.Prompt("Set up port allocation and server management?", true, nil) {
					fmt.Println()
					if err := runInitInteractive(mainRepo, det); err != nil {
						return err
					}
					pc = config.LoadProjectConfig(mainRepo)
					if err := admission.recheck(); err != nil {
						return err
					}
				} else {
					// User declined — create worktree only, no allocation
					return createWorktreeOnly(branch, pc, admission)
				}
			} else {
				// Not a server project — create worktree only, no allocation
				return createWorktreeOnly(branch, pc, admission)
			}
		}

		warnServeNotInstalled()

		projectName := pc.Project()
		if newDryRun {
			return printNewDryRun(branch, mainRepo, pc, uc, false)
		}
		if err := admission.recheck(); err != nil {
			return err
		}
		wtPath := admission.target

		if err := ensureGitignored(mainRepo, wtPath, os.Stdout); err != nil {
			return err
		}

		// If the branch is already in a worktree, ensure it has an allocation
		// and treat the command as resumable.
		if existingWT := admission.existing; existingWT != "" {
			fmt.Println(style.Actionf("Branch '%s' already checked out at %s", branch, existingWT))
			if newNoSetup {
				fmt.Printf("\n  cd %s\n", existingWT)
				return nil
			}
			alloc, err := ensureWorktreeAllocation(existingWT, mainRepo, uc, os.Stdout, newStrict)
			if err != nil {
				return cliErr(cmd, err)
			}

			if alloc != nil {
				ports := format.GetPorts(format.Allocation(alloc))
				fmt.Printf("  Path:     %s\n", existingWT)
				if len(ports) > 0 {
					fmt.Printf("  Port:     %s\n", format.JoinInts(ports, ", "))
					printLocalAndRouter(uc, projectName, branch, ports[0])
					maybeOpenInBrowser(newOpen, uc, ports[0], projectName, branch)
				}
			}

			if err := admission.retainForStart(newStart); err != nil {
				return err
			}
			if handled, err := maybeStartServer(newStart, pc, existingWT, admission.locks); handled {
				return err
			}

			fmt.Printf("\n  cd %s\n", existingWT)
			return nil
		}

		existing := worktree.BranchExists(branch)

		if existing {
			_ = worktree.Fetch("origin", branch) // non-fatal: branch may only exist locally
			fmt.Println(style.Actionf("Checking out existing branch '%s'", branch))
			if err := worktree.CreateWithOptions(wtPath, branch, false, "", worktree.CreateOptions{DeferSetup: true}); err != nil {
				return err
			}
		} else {
			base := resolveBase(pc)
			fmt.Println(style.Actionf("Creating branch '%s' from '%s'", branch, base))
			if err := worktree.CreateWithOptions(wtPath, branch, true, base, worktree.CreateOptions{DeferSetup: true}); err != nil {
				return err
			}
		}

		if newAllocateOnly {
			target, err := registry.CaptureReleaseTarget(wtPath)
			if err != nil {
				return err
			}
			s := setup.NewWithOptions(wtPath, mainRepo, uc, setup.Options{AllocateOnly: true})
			s.Allocator.FreshTarget, s.Allocator.FreshLocks = &target, admission.locks
			if _, err := s.Run(); err != nil {
				return err
			}
			fmt.Println(style.Actionf("Worktree created and resources allocated at %s", wtPath))
			allocation, err := s.Registry.FindForRelease(wtPath)
			if err != nil {
				return err
			}
			fmt.Println(style.Dimf("Run 'gtl setup --complete-allocation %s' to prepare the environment and dependencies.", registry.GetString(allocation, "allocation_generation")))
			return nil
		}

		if newNoSetup {
			fmt.Println(style.Actionf("Worktree created at %s", wtPath))
			fmt.Println(style.Dimf("Run 'gtl setup' to allocate ports and install dependencies."))
			fmt.Printf("\n  cd %s\n", wtPath)
			return nil
		}

		alloc, err := runSetupWithRollback(cmd, wtPath, mainRepo, uc, os.Stdout, newStrict, admission.locks)
		if err != nil {
			return err
		}

		maybeOpenInBrowser(newOpen, uc, alloc.Port, projectName, alloc.Branch)

		startConfig := config.LoadProjectConfig(wtPath)
		if err := admission.retainForStart(newStart); err != nil {
			return err
		}
		if handled, err := maybeStartServer(newStart, startConfig, wtPath, admission.locks); handled {
			return err
		}

		return nil
	},
}

func printNewDryRun(branch, mainRepo string, pc *config.ProjectConfig, uc *config.UserConfig, noConfig bool) error {
	wtPath := resolveWorktreePath(newPath, mainRepo, pc.Project(), branch, uc)
	if newAllocateOnly {
		if existing := worktree.FindWorktreeForBranch(branch); existing != "" {
			return fmt.Errorf("--allocate-only requires a fresh worktree destination")
		}
		if _, err := os.Lstat(wtPath); err == nil || !os.IsNotExist(err) {
			return fmt.Errorf("--allocate-only requires an absent worktree destination")
		}
		if err := validateManagedDevCreation(mainRepo, wtPath, branch); err != nil {
			return err
		}
	}
	if existingWT := worktree.FindWorktreeForBranch(branch); existingWT != "" {
		wtPath = existingWT
		fmt.Printf("[dry-run] Would reuse worktree for branch '%s'\n", branch)
	} else if worktree.BranchExists(branch) {
		fmt.Printf("[dry-run] Would check out existing branch '%s'\n", branch)
	} else {
		fmt.Printf("[dry-run] Would create new branch '%s' from %s\n", branch, resolveBase(pc))
	}
	fmt.Printf("[dry-run] Worktree path: %s\n", wtPath)
	if noConfig || newNoSetup {
		if noConfig {
			fmt.Println("[dry-run] No allocation (no .treeline.yml)")
		} else {
			fmt.Println("[dry-run] --no-setup: would skip gtl setup")
		}
		return nil
	}
	if newAllocateOnly {
		fmt.Println("[dry-run] Would allocate resource metadata; environment and setup effects deferred")
		return nil
	}
	fmt.Println("[dry-run] Would run: gtl setup")
	if newStart && pc.StartCommand() != "" {
		fmt.Printf("[dry-run] Would run: %s\n", pc.StartCommand())
	}
	return nil
}

// resolveBase picks the base branch for a new worktree: an explicit --base
// wins, then the repo's worktree_base config, then its merge_target config,
// then the current branch, then "main" as a last resort.
func resolveBase(pc *config.ProjectConfig) string {
	if newBase != "" {
		return newBase
	}
	if wb := pc.WorktreeBase(); wb != "" {
		return wb
	}
	if mt := pc.MergeTarget(); mt != "" {
		return mt
	}
	if cb := worktree.CurrentBranch("."); cb != "" {
		return cb
	}
	return "main"
}

func execInWorktree(dir, command string) error {
	cmd := exec.Command("sh", "-c", command)
	cmd.Dir = dir
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func completeBranches(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	return worktree.ListBranches(toComplete), cobra.ShellCompDirectiveNoFileComp
}

// createWorktreeOnly creates a worktree without any port/database allocation.
// Used for non-server projects or when user declines full setup.
func createWorktreeOnly(branch string, pc *config.ProjectConfig, admission *creationAdmission) error {
	if err := admission.recheck(); err != nil {
		return err
	}
	mainRepo, wtPath := admission.source, admission.target

	if existingWT := admission.existing; existingWT != "" {
		fmt.Println(style.Actionf("Branch '%s' already checked out at %s", branch, existingWT))
		fmt.Println()
		fmt.Printf("  cd %s\n", existingWT)
		return nil
	}

	if err := ensureGitignored(mainRepo, wtPath, os.Stdout); err != nil {
		return err
	}

	existing := worktree.BranchExists(branch)

	if existing {
		_ = worktree.Fetch("origin", branch)
		fmt.Println(style.Actionf("Checking out existing branch '%s'", branch))
		if err := worktree.CreateWithOptions(wtPath, branch, false, "", worktree.CreateOptions{DeferSetup: true}); err != nil {
			return err
		}
	} else {
		base := resolveBase(pc)
		fmt.Println(style.Actionf("Creating branch '%s' from '%s'", branch, base))
		if err := worktree.CreateWithOptions(wtPath, branch, true, base, worktree.CreateOptions{DeferSetup: true}); err != nil {
			return err
		}
	}

	fmt.Println(style.Actionf("Worktree created at %s", wtPath))
	fmt.Println()
	fmt.Printf("  cd %s\n", wtPath)
	return nil
}

// runInitInteractive runs the init flow to create .treeline.yml.
// This is a simplified version that just creates the config file.
func runInitInteractive(mainRepo string, det *detect.Result) error {
	return runInitForNew(mainRepo, det)
}
