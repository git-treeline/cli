package config

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/git-treeline/cli/internal/platform"
	"github.com/git-treeline/cli/internal/routerdomain"
)

var UserDefaults = map[string]any{
	"port": map[string]any{
		"base":      float64(3002),
		"increment": float64(2),
	},
	"redis": map[string]any{
		"strategy":  "prefixed",
		"url":       "redis://localhost:6379",
		"databases": float64(DefaultRedisDatabases),
	},
	"router": map[string]any{
		"port": float64(3001),
	},
	"tunnel": map[string]any{},
}

const (
	RouterModePrompt   = "prompt"
	RouterModeDisabled = "disabled"
	RouterModeEnabled  = "enabled"
)

// DefaultRedisDatabases matches a stock Redis build (databases 16 → indices
// 0–15). db0 is reserved for the main/template worktree, leaving 1–15 for
// feature worktrees under the "database" strategy. Raise `databases` in
// redis.conf and mirror it via `gtl config set redis.databases N` to grow.
const DefaultRedisDatabases = 16

type UserConfig struct {
	Path    string
	Data    map[string]any
	loadErr error
}

// ValidateRouterDomain validates and canonicalizes a router.domain value.
func ValidateRouterDomain(value string) (string, error) {
	domain, err := routerdomain.Validate(value)
	if err != nil {
		return "", fmt.Errorf("invalid router.domain: %w", err)
	}
	return domain, nil
}

func LoadUserConfig(path string) *UserConfig {
	if path == "" {
		path = platform.ConfigFile()
	}

	uc := &UserConfig{Path: path}
	uc.Data = uc.load()
	return uc
}

func (uc *UserConfig) PortBase() int {
	v := Dig(uc.Data, "port", "base")
	if f, ok := v.(float64); ok {
		return int(f)
	}
	return 3002
}

func (uc *UserConfig) PortIncrement() int {
	v := Dig(uc.Data, "port", "increment")
	if f, ok := v.(float64); ok {
		return int(f)
	}
	return 2
}

func (uc *UserConfig) PortReservations() map[string]int {
	raw, ok := Dig(uc.Data, "port", "reservations").(map[string]any)
	if !ok {
		return nil
	}
	result := make(map[string]int, len(raw))
	for project, v := range raw {
		if f, ok := v.(float64); ok {
			result[project] = int(f)
		}
	}
	return result
}

// ReservedPorts returns all ports covered by reservations. Each reservation
// blocks a full increment-sized range so multi-port projects are protected.
func (uc *UserConfig) ReservedPorts() map[int]bool {
	reservations := uc.PortReservations()
	if len(reservations) == 0 {
		return nil
	}
	inc := uc.PortIncrement()
	set := make(map[int]bool, len(reservations)*inc)
	for _, base := range reservations {
		for i := range inc {
			set[base+i] = true
		}
	}
	return set
}

func (uc *UserConfig) RedisStrategy() string {
	v := Dig(uc.Data, "redis", "strategy")
	if s, ok := v.(string); ok {
		return s
	}
	return "prefixed"
}

func (uc *UserConfig) RedisURL() string {
	v := Dig(uc.Data, "redis", "url")
	if s, ok := v.(string); ok {
		return s
	}
	return "redis://localhost:6379"
}

// RedisEndpointDisplay removes all URL userinfo before a Redis endpoint is
// written to status output or an error. Invalid URLs are never echoed because
// parse errors can themselves contain the original credential-bearing input.
func RedisEndpointDisplay(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "<invalid Redis URL>"
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

// RedisDatabases returns the number of databases the target Redis is
// configured for (the `databases` directive in redis.conf). It bounds how
// many worktrees the "database" strategy can isolate: slots 1..N-1. Values
// below 2 (no room for a feature worktree beyond db0) fall back to the
// stock default.
func (uc *UserConfig) RedisDatabases() int {
	if f, ok := Dig(uc.Data, "redis", "databases").(float64); ok {
		if n := int(f); n >= 2 {
			return n
		}
	}
	return DefaultRedisDatabases
}

// ParallelWorkers resolves test.parallel_workers, the machine-wide cap on
// parallel test workers gtl writes into each worktree's environment as
// PARALLEL_WORKERS. It returns the worker count, 0 when the cap is off, and
// where it came from: "auto", "set" or "off".
func (uc *UserConfig) ParallelWorkers() (int, string) {
	return ResolveParallelWorkers(Dig(uc.Data, "test", "parallel_workers"), runtime.NumCPU())
}

// ResolveParallelWorkers is ParallelWorkers for a given raw value and
// logical CPU count. Absent, "auto" or an unusable value mean auto:
// max(2, cores/4), so the cap never resolves below 2.
func ResolveParallelWorkers(raw any, cores int) (int, string) {
	switch v := raw.(type) {
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "off":
			return 0, "off"
		case "auto", "":
		default:
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
				return n, "set"
			}
		}
	case float64:
		if v >= 1 && v == float64(int(v)) {
			return int(v), "set"
		}
	}
	return max(2, cores/4), "auto"
}

// ValidParallelWorkers reports whether raw is a value test.parallel_workers
// accepts: auto, off, or a positive integer.
func ValidParallelWorkers(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "auto", "off":
		return true
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	return err == nil && n > 0
}

// RouterPort returns the port the subdomain router listens on. Default 3001.
// Kept off 3000 so gtl proxy can still forward OAuth/webhook callbacks on :3000.
func (uc *UserConfig) RouterPort() int {
	v := Dig(uc.Data, "router", "port")
	if f, ok := v.(float64); ok {
		return int(f)
	}
	return 3001
}

// RouterDomain returns the base domain for local routing.
//
// Resolution order:
//  1. Explicit router.domain in config.json → use it
//  2. Config file exists but router.domain absent → "localhost" (pre-prt.dev install)
//  3. No config file at all → "prt.dev" (fresh machine)
//
// This prevents upgrading the CLI binary from silently changing the domain
// for users who never explicitly set it.
func (uc *UserConfig) RouterDomain() string {
	if v, ok := Dig(uc.Data, "router", "domain").(string); ok && v != "" {
		return v
	}
	if uc.Exists() {
		return "localhost"
	}
	return "prt.dev"
}

// ValidatedRouterDomain returns the canonical router domain after checking it
// is safe to use for CA constraints, SNI routing, and hosts-file entries.
// Callers performing those security-sensitive operations must use this method
// so invalid values introduced by manually editing config.json fail closed.
func (uc *UserConfig) ValidatedRouterDomain() (string, error) {
	if router, ok := uc.Data["router"].(map[string]any); ok {
		if value, exists := router["domain"]; exists {
			domain, ok := value.(string)
			if !ok {
				return "", fmt.Errorf("invalid router.domain: router domain must be a string")
			}
			return ValidateRouterDomain(domain)
		}
	}
	return ValidateRouterDomain(uc.RouterDomain())
}

// HasExplicitRouterDomain reports whether router.domain is set in config.json.
func (uc *UserConfig) HasExplicitRouterDomain() bool {
	v, ok := Dig(uc.Data, "router", "domain").(string)
	return ok && v != ""
}

// RouterMode returns the user's intent for the optional HTTPS router.
// prompt means offer setup during install, disabled means localhost-only,
// and enabled means install/repair the router when needed.
func (uc *UserConfig) RouterMode() string {
	if v, ok := Dig(uc.Data, "router", "mode").(string); ok {
		switch v {
		case RouterModePrompt, RouterModeDisabled, RouterModeEnabled:
			return v
		}
	}
	return RouterModePrompt
}

// SetRouterMode stores the user's router intent. Call Save() to persist.
func (uc *UserConfig) SetRouterMode(mode string) {
	switch mode {
	case RouterModePrompt, RouterModeDisabled, RouterModeEnabled:
		uc.Set("router.mode", mode)
		uc.Set("warnings.router", mode != RouterModeDisabled)
	}
}

// SafariWarningsEnabled returns whether to show Safari/hosts sync warnings.
// Default: true. Set warnings.safari: false to disable.
func (uc *UserConfig) SafariWarningsEnabled() bool {
	if v, ok := Dig(uc.Data, "warnings", "safari").(bool); ok {
		return v
	}
	return true
}

// RouterWarningsEnabled returns whether to show reminders about the optional
// local HTTPS router. Default: true. Set warnings.router: false to disable.
func (uc *UserConfig) RouterWarningsEnabled() bool {
	if uc.RouterMode() == RouterModeDisabled {
		return false
	}
	if v, ok := Dig(uc.Data, "warnings", "router").(bool); ok {
		return v
	}
	return true
}

// ReviewSkipSwitchConfirm returns whether `gtl review` should bypass the
// "Switch to PR #N (branch: ...)?" prompt when invoked from inside another
// worktree. Default: false. Set review.skip_switch_confirm: true to bypass.
func (uc *UserConfig) ReviewSkipSwitchConfirm() bool {
	if v, ok := Dig(uc.Data, "review", "skip_switch_confirm").(bool); ok {
		return v
	}
	return false
}

// RouterAliases returns static alias routes from the user config (e.g.
// {"grafana": 3100}). These are per-machine routes for personal services.
func (uc *UserConfig) RouterAliases() map[string]int {
	raw, ok := Dig(uc.Data, "router", "aliases").(map[string]any)
	if !ok {
		return nil
	}
	result := make(map[string]int, len(raw))
	for name, v := range raw {
		if f, ok := v.(float64); ok {
			result[name] = int(f)
		}
	}
	return result
}

// TunnelDefault returns the name of the default tunnel config, or "".
func (uc *UserConfig) TunnelDefault() string {
	if v, ok := Dig(uc.Data, "tunnel", "default").(string); ok {
		return v
	}
	return ""
}

// TunnelName resolves a tunnel name: returns override if non-empty, else the
// configured default. Used by cmd/tunnel and cmd/share to support --tunnel.
func (uc *UserConfig) TunnelName(override string) string {
	if override != "" {
		return override
	}
	return uc.TunnelDefault()
}

// TunnelDomain returns the domain for a tunnel. If override is non-empty it
// selects that tunnel config; otherwise the default is used.
func (uc *UserConfig) TunnelDomain(override string) string {
	name := uc.TunnelName(override)
	if name == "" {
		return ""
	}
	if v, ok := Dig(uc.Data, "tunnel", "tunnels", name, "domain").(string); ok {
		return v
	}
	return ""
}

// TunnelConfigs returns all configured tunnels as a map of name → domain.
func (uc *UserConfig) TunnelConfigs() map[string]string {
	raw, ok := Dig(uc.Data, "tunnel", "tunnels").(map[string]any)
	if !ok {
		return nil
	}
	result := make(map[string]string, len(raw))
	for name, v := range raw {
		if entry, ok := v.(map[string]any); ok {
			domain, _ := entry["domain"].(string)
			result[name] = domain
		}
	}
	return result
}

// DeleteTunnel removes a named tunnel from config. Returns the new default
// name (may be empty if no tunnels remain). Does not call Save().
func (uc *UserConfig) DeleteTunnel(name string) string {
	tunnels, ok := Dig(uc.Data, "tunnel", "tunnels").(map[string]any)
	if !ok {
		return uc.TunnelDefault()
	}
	delete(tunnels, name)

	if uc.TunnelDefault() != name {
		return uc.TunnelDefault()
	}
	newDefault := ""
	for remaining := range tunnels {
		newDefault = remaining
		break
	}
	uc.Set("tunnel.default", newDefault)
	return newDefault
}

// WorktreePathTemplate returns the configured worktree path template, or "".
// The template supports {project} and {branch} interpolation and is resolved
// relative to the main repo root. Example: ".worktrees/{branch}".
func (uc *UserConfig) WorktreePathTemplate() string {
	if v, ok := Dig(uc.Data, "worktree", "path").(string); ok {
		return v
	}
	return ""
}

// ResolveWorktreePath applies the worktree path template. Returns "" if no
// template is configured (caller should fall back to default behavior).
func (uc *UserConfig) ResolveWorktreePath(mainRepo, project, branch string) string {
	tmpl := uc.WorktreePathTemplate()
	if tmpl == "" {
		return ""
	}
	resolved := strings.NewReplacer(
		"{project}", project,
		"{branch}", branch,
	).Replace(tmpl)

	if filepath.IsAbs(resolved) {
		return resolved
	}
	return filepath.Join(mainRepo, resolved)
}

// EditorName returns the stored editor name (e.g. "cursor", "vscode"), or empty.
func (uc *UserConfig) EditorName() string {
	if v, ok := Dig(uc.Data, "editor", "name").(string); ok {
		return v
	}
	return ""
}

// SetEditorName stores the editor name in config. Call Save() to persist.
func (uc *UserConfig) SetEditorName(name string) {
	uc.Set("editor.name", name)
}

// EditorTheme returns a theme override for the given project or project/branch.
func (uc *UserConfig) EditorTheme(project, branch string) string {
	return uc.resolveEditorOverride("themes", project, branch)
}

// EditorColor returns a color override for the given project or project/branch.
func (uc *UserConfig) EditorColor(project, branch string) string {
	return uc.resolveEditorOverride("colors", project, branch)
}

// resolveEditorOverride looks up a value in editor.<key> by project/branch
// then project-only, matching the same precedence as port reservations.
func (uc *UserConfig) resolveEditorOverride(key, project, branch string) string {
	raw, ok := Dig(uc.Data, "editor", key).(map[string]any)
	if !ok {
		return ""
	}
	if branch != "" {
		if v, ok := raw[project+"/"+branch].(string); ok {
			return v
		}
	}
	if v, ok := raw[project].(string); ok {
		return v
	}
	return ""
}

// MigrateProjectKeys rewrites every config map key that's exactly oldName or
// is prefixed with "oldName/" so it uses newName instead. Targets the maps
// where project names appear as keys: port.reservations, editor.themes,
// editor.colors. Returns the number of keys rewritten. Caller must Save().
func (uc *UserConfig) MigrateProjectKeys(oldName, newName string) int {
	if oldName == "" || newName == "" || oldName == newName {
		return 0
	}
	targets := [][]string{
		{"port", "reservations"},
		{"editor", "themes"},
		{"editor", "colors"},
	}
	total := 0
	for _, path := range targets {
		raw, ok := Dig(uc.Data, path...).(map[string]any)
		if !ok {
			continue
		}
		for key, val := range raw {
			rewritten := ""
			switch {
			case key == oldName:
				rewritten = newName
			case strings.HasPrefix(key, oldName+"/"):
				rewritten = newName + key[len(oldName):]
			}
			if rewritten == "" {
				continue
			}
			delete(raw, key)
			raw[rewritten] = val
			total++
		}
	}
	return total
}

func (uc *UserConfig) Get(dottedKey string) any {
	keys := splitDotted(dottedKey)
	return Dig(uc.Data, keys...)
}

func (uc *UserConfig) Set(dottedKey string, value any) {
	keys := splitDotted(dottedKey)
	m := uc.Data
	for _, k := range keys[:len(keys)-1] {
		child, ok := m[k].(map[string]any)
		if !ok {
			child = make(map[string]any)
			m[k] = child
		}
		m = child
	}
	m[keys[len(keys)-1]] = value
}

func (uc *UserConfig) Save() error {
	if uc.loadErr != nil {
		return fmt.Errorf("refusing to overwrite %s: it failed to parse and saving would discard its contents: %w", uc.Path, uc.loadErr)
	}
	if err := os.MkdirAll(filepath.Dir(uc.Path), platform.DirMode); err != nil {
		return err
	}
	data, err := json.MarshalIndent(uc.Data, "", "  ")
	if err != nil {
		return err
	}
	return platform.AtomicWriteFile(uc.Path, append(data, '\n'), platform.PrivateFileMode)
}

func (uc *UserConfig) Exists() bool {
	_, err := os.Stat(uc.Path)
	return err == nil
}

// initDefaults returns the config shape written for brand-new user configs.
// Keep router.domain explicit here so new installs use the modern prt.dev
// default, while older configs that never set the key still preserve their
// legacy localhost behavior at load time.
func initDefaults() map[string]any {
	data := copyMap(UserDefaults)
	router, ok := data["router"].(map[string]any)
	if !ok {
		router = make(map[string]any)
		data["router"] = router
	}
	router["domain"] = "prt.dev"
	router["mode"] = RouterModePrompt
	return data
}

func (uc *UserConfig) Init() error {
	if err := os.MkdirAll(filepath.Dir(uc.Path), platform.DirMode); err != nil {
		return err
	}
	initial := initDefaults()
	data, err := json.MarshalIndent(initial, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(uc.Path, append(data, '\n'), platform.PrivateFileMode); err != nil {
		return err
	}
	uc.Data = initial
	return nil
}

var userKnownKeys = map[string]bool{
	"port": true, "redis": true, "router": true, "tunnel": true,
	"worktree": true, "editor": true, "warnings": true, "review": true,
	"test": true,
}

// LoadError reports a failure to read or parse user configuration.
func (uc *UserConfig) LoadError() error { return uc.loadErr }

func (uc *UserConfig) load() map[string]any {
	raw, err := os.ReadFile(uc.Path)
	if err != nil {
		if !os.IsNotExist(err) {
			uc.loadErr = fmt.Errorf("reading %s: %w", filepath.Base(uc.Path), err)
		}
		return copyMap(UserDefaults)
	}

	var userData map[string]any
	if err := json.Unmarshal(raw, &userData); err != nil {
		// The file exists but is corrupt. Record the failure so Save() refuses
		// to overwrite the user's real config (reservations, tunnels, editor
		// overrides) with laundered defaults. Run in defaults for this session.
		uc.loadErr = fmt.Errorf("parsing %s: %w", filepath.Base(uc.Path), err)
		return copyMap(UserDefaults)
	}

	WarnUnknownKeys(userData, userKnownKeys, filepath.Base(uc.Path))

	merged := DeepMerge(UserDefaults, userData)
	migrateTunnelConfig(merged)
	return merged
}

// migrateTunnelConfig converts the legacy flat tunnel config
// (tunnel.name + tunnel.domain) to the multi-tunnel format
// (tunnel.default + tunnel.tunnels map). No-op if already migrated.
func migrateTunnelConfig(data map[string]any) {
	tunnelData, ok := data["tunnel"].(map[string]any)
	if !ok {
		return
	}
	if _, hasTunnels := tunnelData["tunnels"]; hasTunnels {
		return
	}
	name, hasName := tunnelData["name"].(string)
	if !hasName || name == "" {
		return
	}
	domain, _ := tunnelData["domain"].(string)

	entry := map[string]any{}
	if domain != "" {
		entry["domain"] = domain
	}
	tunnelData["tunnels"] = map[string]any{name: entry}
	tunnelData["default"] = name
	delete(tunnelData, "name")
	delete(tunnelData, "domain")
}

func splitDotted(key string) []string {
	return strings.Split(key, ".")
}

// copyMap creates a deep copy of a map[string]any via JSON round-trip.
// Errors are ignored because Marshal/Unmarshal of map[string]any with
// primitive values (strings, floats, nested maps) cannot fail.
func copyMap(m map[string]any) map[string]any {
	data, _ := json.Marshal(m)
	var result map[string]any
	_ = json.Unmarshal(data, &result)
	return result
}
