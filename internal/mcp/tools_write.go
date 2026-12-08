package mcp

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/git-treeline/cli/internal/allocator"
	"github.com/git-treeline/cli/internal/config"
	"github.com/git-treeline/cli/internal/format"
	"github.com/git-treeline/cli/internal/proxy"
	"github.com/git-treeline/cli/internal/service"
	"github.com/git-treeline/cli/internal/setup"
	"github.com/git-treeline/cli/internal/supervisor"
	"github.com/git-treeline/cli/internal/worktree"
	mcplib "github.com/mark3labs/mcp-go/mcp"
)

func handleConfigSet(_ context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	key, err := req.RequireString("key")
	if err != nil {
		return mcplib.NewToolResultError("key parameter is required"), nil
	}
	rawValue, err := req.RequireString("value")
	if err != nil {
		return mcplib.NewToolResultError("value parameter is required"), nil
	}
	if key == "router.domain" {
		domain, err := config.ValidateRouterDomain(rawValue)
		if err != nil {
			return mcplib.NewToolResultError(err.Error()), nil
		}
		rawValue = domain
	}

	// Parse value: numbers, booleans, then string (matches CLI behavior).
	var value any
	if n, parseErr := strconv.ParseFloat(rawValue, 64); parseErr == nil {
		value = n
	} else if rawValue == "true" {
		value = true
	} else if rawValue == "false" {
		value = false
	} else {
		value = rawValue
	}

	uc := config.LoadUserConfig("")
	uc.Set(key, value)
	if err := uc.Save(); err != nil {
		return mcplib.NewToolResultError(fmt.Sprintf("Failed to save config: %v", err)), nil
	}

	return jsonResult(map[string]any{
		"key":   key,
		"value": value,
		"path":  uc.Path,
	})
}

func handleLink(_ context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	absPath := resolvePath(req)
	args := req.GetArguments()
	project, _ := args["project"].(string)
	branch, _ := args["branch"].(string)

	reg := newRegistry()

	// No project → list active links.
	if project == "" {
		links := reg.GetLinks(absPath)
		if links == nil {
			links = map[string]string{}
		}
		return jsonResult(links)
	}

	if branch == "" {
		return mcplib.NewToolResultError("branch parameter is required when project is provided"), nil
	}

	alloc := reg.Find(absPath)
	if alloc == nil {
		return mcplib.NewToolResultError(fmt.Sprintf("No allocation found for %s. Run `gtl setup` first.", absPath)), nil
	}

	target := reg.FindProjectBranch(project, branch)
	if target == nil {
		return mcplib.NewToolResultError(fmt.Sprintf("No allocation for project %q on branch %q. Run 'gtl setup' in that worktree first.", project, branch)), nil
	}

	if err := reg.SetLink(absPath, project, branch); err != nil {
		return mcplib.NewToolResultError(fmt.Sprintf("Failed to set link: %v", err)), nil
	}

	uc := config.LoadUserConfig("")
	envVars, syncErr := setup.SyncRuntimeEnv(absPath, uc)
	envUpdated := syncErr == nil
	restarted := false
	var restartErr error
	if envUpdated {
		sockPath := supervisor.SocketPath(absPath)
		_, restartErr = supervisor.ConfigureAndSend(sockPath, "restart", envVars, runtimePort(absPath))
		restarted = restartErr == nil
	}

	result := map[string]any{
		"linked":      true,
		"project":     project,
		"branch":      branch,
		"env_updated": envUpdated,
		"restarted":   restarted,
	}
	if syncErr != nil {
		result["env_error"] = syncErr.Error()
	}
	if restartErr != nil {
		result["restart_error"] = restartErr.Error()
	}
	return jsonResult(result)
}

func handleUnlink(_ context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	project, err := req.RequireString("project")
	if err != nil {
		return mcplib.NewToolResultError("project parameter is required"), nil
	}

	absPath := resolvePath(req)
	reg := newRegistry()

	links := reg.GetLinks(absPath)
	if _, ok := links[project]; !ok {
		return mcplib.NewToolResultError(fmt.Sprintf("No active link for %q", project)), nil
	}

	if err := reg.RemoveLink(absPath, project); err != nil {
		return mcplib.NewToolResultError(fmt.Sprintf("Failed to remove link: %v", err)), nil
	}

	uc := config.LoadUserConfig("")
	envVars, syncErr := setup.SyncRuntimeEnv(absPath, uc)
	envUpdated := syncErr == nil
	restarted := false
	var restartErr error
	if envUpdated {
		sockPath := supervisor.SocketPath(absPath)
		_, restartErr = supervisor.ConfigureAndSend(sockPath, "restart", envVars, runtimePort(absPath))
		restarted = restartErr == nil
	}

	result := map[string]any{
		"unlinked":    true,
		"project":     project,
		"env_updated": envUpdated,
		"restarted":   restarted,
	}
	if syncErr != nil {
		result["env_error"] = syncErr.Error()
	}
	if restartErr != nil {
		result["restart_error"] = restartErr.Error()
	}
	return jsonResult(result)
}

func handleSetup(_ context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	absPath := resolvePath(req)
	args := req.GetArguments()
	mainRepo, _ := args["main_repo"].(string)
	dryRun, _ := args["dry_run"].(bool)

	uc := config.LoadUserConfig("")
	s := setup.NewWithOptions(absPath, mainRepo, uc, setup.Options{DryRun: dryRun})
	s.Log = io.Discard
	s.CommandOutput = os.Stderr

	alloc, err := s.Run()
	if err != nil {
		return setupErrorResult("Setup failed", err, s), nil
	}

	result := map[string]any{
		"worktree": alloc.Worktree,
		"project":  alloc.Project,
		"branch":   alloc.Branch,
		"dry_run":  dryRun,
	}
	if alloc.Port > 0 {
		result["ports"] = alloc.Ports
	}
	if db := alloc.PrimaryDatabase(); db != "" {
		result["database"] = db
	}
	addDBDegradation(result, s)
	addRedisMove(result, alloc, dryRun)

	return jsonResult(result)
}

// addRedisMove surfaces a worktree's move onto its own Redis database in a
// tool result. The setup log that carries the restart notice is discarded
// here, so this is the agent's only channel to learn that REDIS_URL changed
// under any dev server or worker still running on the old one. A dry run made
// no move, so it reports only that one would happen.
func addRedisMove(result map[string]any, alloc *allocator.Allocation, dryRun bool) {
	if !alloc.RedisMoved {
		return
	}
	result["redis_db"] = alloc.RedisDB
	if dryRun {
		result["redis_would_move"] = true
		return
	}
	result["redis_moved"] = true
	result["redis_warning"] = fmt.Sprintf("this worktree was moved onto its own Redis database (db %d) and REDIS_URL changed; restart its dev server and workers to pick it up", alloc.RedisDB)
}

// setupErrorResult builds an error tool result, appending the database
// degradation when setup recorded one — an empty database is very likely why
// the setup commands failed, and this is the agent's only channel to learn it
// — and a Redis move made before the failure.
func setupErrorResult(prefix string, err error, s *setup.Setup) *mcplib.CallToolResult {
	msg := fmt.Sprintf("%s: %v", prefix, err)
	if s.DBDegradation != nil {
		msg += " | " + s.DBDegradation.Message()
	}
	// A move made before the failure stands, and no later run will report it.
	if s.RedisMovedTo > 0 {
		msg += fmt.Sprintf(" | this worktree was moved onto its own Redis database (db %d); re-run setup, then restart its dev server and workers", s.RedisMovedTo)
	}
	return mcplib.NewToolResultError(msg)
}

// addDBDegradation surfaces a degraded database outcome in a tool result —
// setup's log goes to io.Discard here, so the payload is the only place an
// agent can see that the worktree's database is empty or absent.
func addDBDegradation(result map[string]any, s *setup.Setup) {
	if s.DBDegradation == nil {
		return
	}
	result["database_state"] = s.DBDegradation.State
	result["database_warning"] = s.DBDegradation.Message()
}

func handleNew(_ context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	branch, err := req.RequireString("branch")
	if err != nil {
		return mcplib.NewToolResultError("branch parameter is required"), nil
	}

	args := req.GetArguments()
	mainRepoArg, _ := args["path"].(string)
	base, _ := args["base"].(string)
	customWTPath, _ := args["worktree_path"].(string)
	dryRun, _ := args["dry_run"].(bool)
	wantOpen, _ := args["open"].(bool)

	mainRepo := mainRepoArg
	if mainRepo == "" {
		cwd, _ := os.Getwd()
		mainRepo, _ = filepath.Abs(cwd)
	}
	mainRepo = worktree.DetectMainRepo(mainRepo)

	pc := config.LoadProjectConfigReadOnly(mainRepo)
	uc := config.LoadUserConfig("")

	if !pc.Exists() {
		return mcplib.NewToolResultError(fmt.Sprintf(
			"No .treeline.yml found in %s. Run 'gtl init' first, or create the config manually.",
			mainRepo,
		)), nil
	}

	projectName := pc.Project()

	wtPath := customWTPath
	if wtPath == "" {
		wtPath = uc.ResolveWorktreePath(mainRepo, projectName, branch)
	}
	if wtPath == "" {
		wtPath = filepath.Join(filepath.Dir(mainRepo), fmt.Sprintf("%s-%s", projectName, branch))
	}
	if !filepath.IsAbs(wtPath) {
		wtPath = filepath.Join(mainRepo, wtPath)
	}

	// Check if branch is already in a worktree (resume case).
	if existingWT := worktree.FindWorktreeForBranchInRepo(mainRepo, branch); existingWT != "" {
		reg := newRegistry()
		alloc := reg.Find(existingWT)

		result := map[string]any{
			"worktree": existingWT,
			"branch":   branch,
			"project":  projectName,
			"resumed":  true,
		}

		if alloc == nil && !dryRun {
			s := setup.New(existingWT, mainRepo, uc)
			s.Log = io.Discard
			s.CommandOutput = os.Stderr
			if _, err := s.Run(); err != nil {
				return setupErrorResult("Setup failed for existing worktree", err, s), nil
			}
			addDBDegradation(result, s)
			reg = newRegistry()
			alloc = reg.Find(existingWT)
		}
		if alloc != nil {
			fa := format.Allocation(alloc)
			ports := format.GetPorts(fa)
			if len(ports) > 0 {
				result["ports"] = ports
				result["url"] = buildWorktreeURL(ports[0], projectName, branch, uc)
			}
		}
		return jsonResult(result)
	}

	if dryRun {
		existing := worktree.BranchExistsInRepo(mainRepo, branch)
		result := map[string]any{
			"dry_run":       true,
			"worktree_path": wtPath,
			"branch":        branch,
			"new_branch":    !existing,
		}
		if !existing {
			b := base
			if b == "" {
				b = "(current branch)"
			}
			result["base"] = b
		}
		return jsonResult(result)
	}

	mcpEnsureGitignored(mainRepo, wtPath)

	existing := worktree.BranchExistsInRepo(mainRepo, branch)
	if existing {
		_ = worktree.FetchInRepo(mainRepo, "origin", branch)
		if err := worktree.CreateInRepo(mainRepo, wtPath, branch, false, ""); err != nil {
			return mcplib.NewToolResultError(fmt.Sprintf("Failed to create worktree: %v", err)), nil
		}
	} else {
		if base == "" {
			base = worktree.CurrentBranch(mainRepo)
			if base == "" {
				base = "main"
			}
		}
		if err := worktree.CreateInRepo(mainRepo, wtPath, branch, true, base); err != nil {
			return mcplib.NewToolResultError(fmt.Sprintf("Failed to create worktree: %v", err)), nil
		}
	}

	s := setup.New(wtPath, mainRepo, uc)
	s.Log = io.Discard
	s.CommandOutput = os.Stderr
	alloc, err := s.Run()
	if err != nil {
		return setupErrorResult("Setup failed", err, s), nil
	}

	result := map[string]any{
		"worktree": wtPath,
		"branch":   branch,
		"project":  projectName,
	}
	if alloc.Port > 0 {
		result["ports"] = alloc.Ports
		result["url"] = buildWorktreeURL(alloc.Port, projectName, alloc.Branch, uc)
	}
	if db := alloc.PrimaryDatabase(); db != "" {
		result["database"] = db
	}
	addDBDegradation(result, s)
	if wantOpen {
		if url, ok := result["url"].(string); ok {
			result["open_url"] = url
		}
	}

	return jsonResult(result)
}

// buildWorktreeURL returns the best URL for a worktree — router URL if the
// HTTPS router is running, otherwise plain localhost.
func buildWorktreeURL(port int, project, branch string, uc *config.UserConfig) string {
	if service.IsRunning() {
		routeKey := proxy.RouteKey(project, branch)
		domain := uc.RouterDomain()
		if service.IsPortForwardConfigured() {
			return fmt.Sprintf("https://%s.%s", routeKey, domain)
		}
		return fmt.Sprintf("https://%s.%s:%d", routeKey, domain, uc.RouterPort())
	}
	return fmt.Sprintf("http://localhost:%d", port)
}

// mcpEnsureGitignored adds the worktree directory to .gitignore if it lives
// inside the repo root and isn't already ignored. Mirrors cmd/output.go logic.
func mcpEnsureGitignored(mainRepo, wtPath string) {
	absRepo, _ := filepath.Abs(mainRepo)
	absWT, _ := filepath.Abs(wtPath)

	rel, err := filepath.Rel(absRepo, absWT)
	if err != nil || strings.HasPrefix(rel, "..") {
		return
	}

	cmd := exec.Command("git", "check-ignore", "-q", absWT)
	cmd.Dir = mainRepo
	if cmd.Run() == nil {
		return
	}

	topLevel := strings.SplitN(rel, string(filepath.Separator), 2)[0]
	pattern := "/" + topLevel + "/"

	gitignorePath := filepath.Join(absRepo, ".gitignore")
	existing, _ := os.ReadFile(gitignorePath)
	if strings.Contains(string(existing), pattern) {
		return
	}

	entry := pattern + "\n"
	if len(existing) > 0 && !strings.HasSuffix(string(existing), "\n") {
		entry = "\n" + entry
	}
	_ = os.WriteFile(gitignorePath, append(existing, []byte(entry)...), 0o644)
}
