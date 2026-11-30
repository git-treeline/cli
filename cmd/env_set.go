package cmd

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/git-treeline/cli/internal/config"
	"github.com/git-treeline/cli/internal/envparse"
	"github.com/git-treeline/cli/internal/setup"
	"github.com/git-treeline/cli/internal/worktree"
	"github.com/spf13/cobra"
)

var envSetSeed bool

func init() {
	envSetCmd.Flags().BoolVar(&envSetSeed, "seed", false, "Write to the file new worktrees are seeded from (main repo's env_file.seed_from, or .env) instead of this worktree's env file")
	envCmd.AddCommand(envSetCmd)
}

var envSetCmd = &cobra.Command{
	Use:   "set KEY=VALUE [KEY=VALUE ...]",
	Short: "Set values in this worktree's env file or the main repo's seed file",
	Long: `Set one or more KEY=VALUE assignments in an env file. An existing assignment
of the key is rewritten in place (an "export " prefix is kept, duplicates are
collapsed to one); otherwise the assignment is appended. Other lines are left
untouched, and the keys are never removed by 'gtl env sync'.

By default the target is this worktree's env file (env_file.path, default
.env.local), which must already exist — run 'gtl setup' first so it is
seeded. With --seed, the target is the file new worktrees are copied from:
the main repo's env_file.seed_from, or its .env when that does not exist.
Existing worktrees do not pick up seed changes.

Keys declared in the env: block of .treeline.yml are refused: Treeline
regenerates those on every start/sync, so a literal value would be
overwritten. Edit the template instead.`,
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

		vars, err := parseEnvAssignments(args)
		if err != nil {
			return cliErr(cmd, &CliError{Message: err.Error(), Hint: "Usage: gtl env set KEY=VALUE [KEY=VALUE ...]"})
		}
		keys := slices.Sorted(maps.Keys(vars))
		if managed := managedEnvKeys(pc.EnvTemplate(), keys); len(managed) > 0 {
			return cliErr(cmd, managedKeysError(managed, "Edit"))
		}

		dir, relative, field, err := resolveEnvEditTarget(absPath, pc, envSetSeed)
		if err != nil {
			return cliErr(cmd, err)
		}
		if !envSetSeed {
			if err := requireEnvFile(dir, relative); err != nil {
				return cliErr(cmd, err)
			}
		}

		if err := setup.SetEnvAssignments(dir, relative, field, vars); err != nil {
			return cliErr(cmd, &CliError{Message: fmt.Sprintf("Env set failed: %s", err)})
		}

		fmt.Printf("Set %s in %s\n", strings.Join(keys, ", "), filepath.Join(dir, relative))
		printSeedReminder(envSetSeed)
		return nil
	},
}

// resolveEnvEditTarget picks the file 'env set'/'env unset' edit: this
// worktree's env_file.path, or with seed the file new worktrees are copied
// from in the main repo.
func resolveEnvEditTarget(absPath string, pc *config.ProjectConfig, seed bool) (dir, relative, field string, err error) {
	if !seed {
		return absPath, pc.EnvFileTarget(), "env_file.path", nil
	}
	dir = worktree.DetectMainRepo(absPath)
	relative, err = setup.SeedEnvFile(dir, pc)
	return dir, relative, "env_file.seed_from", err
}

// requireEnvFile refuses to create a worktree's env file. 'gtl setup' seeds
// that file from the main repo only while it is absent, so creating it here
// would leave the worktree permanently without its seed values.
func requireEnvFile(dir, relative string) error {
	file, err := setup.OpenFileForRead(dir, relative, "env_file.path")
	if errors.Is(err, os.ErrNotExist) {
		return &CliError{
			Message: fmt.Sprintf("Env file does not exist: %s", filepath.Join(dir, relative)),
			Hint:    "Run 'gtl setup' to generate it, then set the value.",
		}
	}
	if err != nil {
		return err
	}
	return file.Close()
}

func printSeedReminder(seed bool) {
	if seed {
		fmt.Println("New worktrees inherit this on 'gtl new'. Existing worktrees are unchanged.")
	}
}

func managedKeysError(managed []string, remedy string) *CliError {
	return &CliError{
		Message: fmt.Sprintf("Managed by Treeline's env: template: %s", strings.Join(managed, ", ")),
		Hint:    fmt.Sprintf("%s the env: block in .treeline.yml and run 'gtl env sync' instead.", remedy),
	}
}

// parseEnvAssignments turns KEY=VALUE arguments into a map. The first '='
// splits key from value; the value is taken verbatim. A repeated key is an
// error so a typo cannot silently drop an assignment.
func parseEnvAssignments(args []string) (map[string]string, error) {
	vars := make(map[string]string, len(args))
	for _, arg := range args {
		key, value, ok := strings.Cut(arg, "=")
		if !ok {
			return nil, fmt.Errorf("expected KEY=VALUE, got %q", arg)
		}
		if !envparse.ValidKey(key) {
			return nil, fmt.Errorf("invalid env key %q", key)
		}
		if _, dup := vars[key]; dup {
			return nil, fmt.Errorf("key %s given more than once", key)
		}
		vars[key] = value
	}
	return vars, nil
}

// managedEnvKeys returns, sorted and without duplicates, the keys that the
// env: template declares.
func managedEnvKeys(tmpl map[string]string, keys []string) []string {
	var managed []string
	for _, key := range keys {
		if _, ok := tmpl[key]; ok && !slices.Contains(managed, key) {
			managed = append(managed, key)
		}
	}
	slices.Sort(managed)
	return managed
}
