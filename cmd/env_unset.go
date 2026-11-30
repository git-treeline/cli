package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/git-treeline/cli/internal/config"
	"github.com/git-treeline/cli/internal/envparse"
	"github.com/git-treeline/cli/internal/setup"
	"github.com/spf13/cobra"
)

var envUnsetSeed bool

func init() {
	envUnsetCmd.Flags().BoolVar(&envUnsetSeed, "seed", false, "Remove from the file new worktrees are seeded from (main repo's env_file.seed_from, or .env) instead of this worktree's env file")
	envCmd.AddCommand(envUnsetCmd)
}

var envUnsetCmd = &cobra.Command{
	Use:   "unset KEY [KEY ...]",
	Short: "Remove keys from this worktree's env file or the main repo's seed file",
	Long: `Remove every assignment of each KEY from an env file, including
"export KEY=" lines. Other lines are left untouched. A key that is not
present is reported and ignored.

By default the target is this worktree's env file (env_file.path, default
.env.local). With --seed, the target is the file new worktrees are copied
from: the main repo's env_file.seed_from, or its .env when that does not
exist. Existing worktrees do not pick up seed changes.

Keys declared in the env: block of .treeline.yml are refused: Treeline
re-adds those on every start/sync. Remove them from the template instead.`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		absPath, _ := filepath.Abs(cwd)

		pc := config.LoadProjectConfig(absPath)
		if !pc.Exists() {
			return cliErr(cmd, errNoProjectConfig())
		}
		if err := pc.Validate(); err != nil {
			return cliErr(cmd, err)
		}

		for _, key := range args {
			if !envparse.ValidKey(key) {
				return cliErr(cmd, &CliError{Message: fmt.Sprintf("invalid env key %q", key), Hint: "Usage: gtl env unset KEY [KEY ...]"})
			}
		}
		if managed := managedEnvKeys(pc.EnvTemplate(), args); len(managed) > 0 {
			return cliErr(cmd, managedKeysError(managed, "Remove it from"))
		}

		dir, relative, field, err := resolveEnvEditTarget(absPath, pc, envUnsetSeed)
		if err != nil {
			return cliErr(cmd, err)
		}

		removed, err := setup.UnsetEnvAssignments(dir, relative, field, args)
		if err != nil {
			return cliErr(cmd, &CliError{Message: fmt.Sprintf("Env unset failed: %s", err)})
		}

		path := filepath.Join(dir, relative)
		if len(removed) > 0 {
			fmt.Printf("Unset %s in %s\n", strings.Join(removed, ", "), path)
		}
		if missing := missingKeys(args, removed); len(missing) > 0 {
			fmt.Printf("Not set in %s: %s\n", path, strings.Join(missing, ", "))
		}
		printSeedReminder(envUnsetSeed && len(removed) > 0)
		return nil
	},
}

// missingKeys returns the requested keys that were not removed, in request
// order and without duplicates.
func missingKeys(requested, removed []string) []string {
	seen := make(map[string]bool, len(removed))
	for _, key := range removed {
		seen[key] = true
	}
	var missing []string
	for _, key := range requested {
		if !seen[key] {
			seen[key] = true
			missing = append(missing, key)
		}
	}
	return missing
}
