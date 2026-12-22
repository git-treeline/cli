package setup

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/git-treeline/cli/internal/config"
	"github.com/git-treeline/cli/internal/envparse"
)

// ParallelWorkersKey is the variable Rails' parallelize reads before its
// workers: argument, so setting it caps every repo's test runs without
// touching its test_helper.
const ParallelWorkersKey = "PARALLEL_WORKERS"

// addParallelWorkers adds the machine's test worker cap to vars, the
// managed variables about to be written to the env file named name under
// root. The repo wins when its env: template declares the key (vars already
// holds that value), and the worktree wins when the env file holds an
// assignment gtl did not write. With the cap off nothing is added, so a value
// gtl wrote before is removed by the managed writer like any dropped key.
func addParallelWorkers(vars map[string]string, pc *config.ProjectConfig, uc *config.UserConfig, root *os.Root, name, envPath string) {
	if uc == nil {
		return
	}
	if _, declared := pc.EnvTemplate()[ParallelWorkersKey]; declared {
		return
	}
	n, _ := uc.ParallelWorkers()
	if n == 0 || handWrittenEnvKey(root, name, envPath, ParallelWorkersKey) {
		return
	}
	vars[ParallelWorkersKey] = strconv.Itoa(n)
}

// handWrittenEnvKey reports whether the env file assigns key on a line gtl
// did not write: one whose exact text differs from the assignment gtl last
// recorded for the key, or any assignment when gtl recorded none. An
// unreadable file or state counts as hand-written, so gtl never shadows it.
func handWrittenEnvKey(root *os.Root, name, envPath, key string) bool {
	data, _, exists, err := readManagedEnvFile(root, name, envPath)
	if err != nil {
		return true
	}
	if !exists {
		return false
	}
	state, known, err := loadManagedEnvState(envPath)
	if err != nil {
		return true
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if _, lineKey, ok := envparse.Assignment(line); !ok || lineKey != key {
			continue
		}
		if !known || state.Assignments[key] != hashEnvAssignment(line) {
			return true
		}
	}
	return false
}

// ParallelWorkersManaged reports whether the PARALLEL_WORKERS assignment in a
// worktree's env file is the one gtl wrote.
func ParallelWorkersManaged(worktreePath string, pc *config.ProjectConfig) bool {
	root, err := openRoot(worktreePath, "env_file.path")
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	name, err := containedRootName(root, pc.EnvFileTarget(), "env_file.path", false)
	if err != nil {
		return false
	}
	envPath := filepath.Join(worktreePath, name)
	data, _, exists, err := readManagedEnvFile(root, name, envPath)
	if err != nil || !exists {
		return false
	}
	has := false
	for line := range strings.SplitSeq(string(data), "\n") {
		if _, key, ok := envparse.Assignment(strings.TrimSuffix(line, "\r")); ok && key == ParallelWorkersKey {
			has = true
		}
	}
	return has && !handWrittenEnvKey(root, name, envPath, ParallelWorkersKey)
}

// addParallelWorkersAt is addParallelWorkers for a worktree's configured env
// file. A file gtl cannot safely open adds nothing.
func addParallelWorkersAt(vars map[string]string, pc *config.ProjectConfig, uc *config.UserConfig, worktreePath string) {
	root, err := openRoot(worktreePath, "env_file.path")
	if err != nil {
		return
	}
	defer func() { _ = root.Close() }()
	name, err := containedRootName(root, pc.EnvFileTarget(), "env_file.path", false)
	if err != nil {
		return
	}
	addParallelWorkers(vars, pc, uc, root, name, filepath.Join(worktreePath, name))
}
