package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/git-treeline/cli/internal/platform"
	"gopkg.in/yaml.v3"
)

const ProjectConfigFile = ".treeline.yml"

// identifierRe matches a valid SQL/redis-safe identifier: letter or underscore
// to start, then alphanumerics and underscores. The same rule applies to
// project names and database template names because they propagate into both.
var identifierRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// IsValidIdentifier reports whether s is a safe project / database identifier.
func IsValidIdentifier(s string) bool {
	return identifierRe.MatchString(s)
}

// SanitizeIdentifier converts an arbitrary string into a valid identifier by
// replacing runs of non-identifier characters with `_`, trimming leading and
// trailing underscores, and prefixing with `db_` when the result would start
// with a digit. Returns "app" for inputs that contain no usable characters.
func SanitizeIdentifier(s string) string {
	var b strings.Builder
	lastUnderscore := false
	for _, r := range s {
		valid := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_'
		if valid {
			b.WriteRune(r)
			lastUnderscore = r == '_'
			continue
		}
		if !lastUnderscore && b.Len() > 0 {
			b.WriteByte('_')
			lastUnderscore = true
		}
	}
	result := strings.Trim(b.String(), "_")
	if result == "" {
		return "app"
	}
	first := result[0]
	if first >= '0' && first <= '9' {
		return "db_" + result
	}
	return result
}

var ProjectDefaults = map[string]any{
	"port_count": 1,
	"env_file":   ".env.local",
	"database": map[string]any{
		"adapter":  "postgresql",
		"template": nil,
		"name":     "{template}_{worktree}",
	},
	"copy_files":    []any{},
	"env":           map[string]any{},
	"hooks":         map[string]any{},
	"commands":      map[string]any{},
	"editor":        map[string]any{},
	"merge_target":  "",
	"worktree_base": "",
}

type ProjectConfig struct {
	ProjectRoot string
	Data        map[string]any
	loadErr     error
	readOnly    bool
	quiet       bool
	// sawPatternKey records that the file on disk still spells the primary
	// database key as `pattern`, so migrateDatabaseName knows to rewrite it.
	sawPatternKey bool
}

func LoadProjectConfig(projectRoot string) *ProjectConfig {
	return loadProjectConfig(projectRoot, false)
}

// LoadProjectConfigReadOnly loads project configuration and applies legacy
// migrations in memory without rewriting the config file. Use it for previews
// so their reported configuration matches a normal load without changing disk.
func LoadProjectConfigReadOnly(projectRoot string) *ProjectConfig {
	return loadProjectConfig(projectRoot, true)
}

// LoadProjectConfigReadOnlyQuiet is for checked effects whose diagnostics must
// not echo configuration values. Migrations remain in memory only.
func LoadProjectConfigReadOnlyQuiet(projectRoot string) *ProjectConfig {
	return loadProjectConfigOptions(projectRoot, true, true)
}

func loadProjectConfig(projectRoot string, readOnly bool) *ProjectConfig {
	return loadProjectConfigOptions(projectRoot, readOnly, false)
}

func loadProjectConfigOptions(projectRoot string, readOnly, quiet bool) *ProjectConfig {
	pc := &ProjectConfig{ProjectRoot: projectRoot, readOnly: readOnly, quiet: quiet}
	pc.Data = pc.load()
	pc.migrateDatabaseName()
	pc.migrateDefaultBranch()
	pc.migrateCommands()
	pc.migrateEnvFile()
	pc.migrateEditor()
	pc.migratePortCount()
	return pc
}

func (pc *ProjectConfig) Project() string {
	if v, ok := pc.Data["project"].(string); ok && v != "" {
		return v
	}
	return SanitizeIdentifier(filepath.Base(pc.ProjectRoot))
}

// Validate checks that the loaded config has identifier-safe values for fields
// that propagate into databases, redis prefixes, and router keys. Returns nil
// when the config is safe to use, otherwise an error naming the offending
// field with a suggested replacement.
func (pc *ProjectConfig) Validate() error {
	if pc.loadErr != nil {
		return pc.loadErr
	}
	if v, ok := pc.Data["project"].(string); ok && v != "" {
		if !IsValidIdentifier(v) {
			return fmt.Errorf("project name %q in %s contains invalid characters; must match [a-zA-Z_][a-zA-Z0-9_]* (run `gtl rename %s` to fix)",
				v, ProjectConfigFile, SanitizeIdentifier(v))
		}
	}
	if t := pc.DatabaseTemplate(); t != "" {
		adapter := pc.DatabaseAdapter()
		if (adapter == "postgresql" || adapter == "mysql") && !IsValidIdentifier(t) {
			return fmt.Errorf("database.template %q in %s is not a valid %s identifier; must match [a-zA-Z_][a-zA-Z0-9_]* (suggested: %s)",
				t, ProjectConfigFile, adapter, SanitizeIdentifier(t))
		}
	}
	if raw := Dig(pc.Data, "database", "name"); raw != nil {
		p, ok := raw.(string)
		if !ok {
			return fmt.Errorf("database.name in %s must be a single database name pattern, not a list; declare auxiliary databases under `database.extra`",
				ProjectConfigFile)
		}
		if p == "" {
			return fmt.Errorf("database.name in %s is empty; it must name the worktree's database", ProjectConfigFile)
		}
		if strings.Contains(p, "{database}") || strings.Contains(p, "{database.name}") {
			return fmt.Errorf("database.name in %s uses {database}, but database.name is the field that mints it; the token is only valid in database.extra entries and env values",
				ProjectConfigFile)
		}
	}
	if err := validateProjectRelativePath("env_file.path", pc.EnvFileTarget()); err != nil {
		return err
	}
	if err := validateProjectRelativePath("env_file.seed_from", pc.EnvFileSource()); err != nil {
		return err
	}
	for i, path := range pc.CopyFiles() {
		if err := validateProjectRelativePath(fmt.Sprintf("copy_files[%d]", i), path); err != nil {
			return err
		}
	}
	if err := pc.validateDatabaseExtra(); err != nil {
		return err
	}
	if err := pc.validateRedis(); err != nil {
		return err
	}
	return pc.validateDottedReferences()
}

// validateRedis rejects a `redis` block Treeline cannot honor. A project
// declares a strategy because its app is only isolated under that one, so a
// misspelled key or value must stop setup instead of falling back to the
// machine default and sharing a database without saying so.
func (pc *ProjectConfig) validateRedis() error {
	raw, present := pc.Data["redis"]
	if !present || raw == nil {
		return nil
	}
	block, ok := raw.(map[string]any)
	if !ok {
		return fmt.Errorf("redis in %s must be a mapping with a `strategy` key", ProjectConfigFile)
	}
	for _, key := range sortedKeys(block) {
		if key != "strategy" {
			return fmt.Errorf("redis.%s in %s is not supported; the only project-level Redis setting is `strategy`", key, ProjectConfigFile)
		}
	}
	strategy, present := block["strategy"]
	if !present {
		return nil
	}
	s, ok := strategy.(string)
	if !ok || (s != "database" && s != "prefixed") {
		return fmt.Errorf("redis.strategy in %s must be \"database\" or \"prefixed\"", ProjectConfigFile)
	}
	if s != "database" {
		return nil
	}
	// A worktree under "database" holds a DB and no prefix, so the token would
	// render empty in every worktree of this project. A DB index does not scope
	// Redis pub/sub, so an app that namespaced its channels with the prefix
	// would lose that the moment the project declared "database".
	env := pc.EnvTemplate()
	for _, key := range sortedKeys(env) {
		if strings.Contains(env[key], "{redis_prefix}") {
			return fmt.Errorf("env.%s in %s uses {redis_prefix}, which is always empty under `redis.strategy: database`; namespace with {project} and {worktree} instead (a Redis DB does not scope pub/sub channels)",
				key, ProjectConfigFile)
		}
	}
	return nil
}

// RedisStrategy returns the Redis isolation strategy the project declares in
// .treeline.yml, or "" when it leaves the choice to the user config. A project
// declares one when its app only isolates one way: Sidekiq, for instance, has
// no key namespace, so it needs "database" whatever the machine default is.
func (pc *ProjectConfig) RedisStrategy() string {
	if s, ok := Dig(pc.Data, "redis", "strategy").(string); ok {
		return s
	}
	return ""
}

func validateProjectRelativePath(field, path string) error {
	if !filepath.IsLocal(path) || containsParentPathElement(path) {
		return fmt.Errorf("%s %q in %s must be a relative path within the project", field, path, ProjectConfigFile)
	}
	return nil
}

func containsParentPathElement(path string) bool {
	for _, part := range strings.FieldsFunc(path, func(r rune) bool {
		return r == '/' || r == '\\'
	}) {
		if part == ".." {
			return true
		}
	}
	return false
}

// extraKeyRe matches a valid database.extra map key: a lowercase identifier,
// the same shape treeline requires of every name it mints tokens from.
var extraKeyRe = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// IsValidExtraKey reports whether s can name a database.extra map entry.
func IsValidExtraKey(s string) bool {
	return extraKeyRe.MatchString(s)
}

// validateDatabaseExtra checks both accepted shapes of database.extra: the
// positional list and the named map. Anything else is a config error.
func (pc *ProjectConfig) validateDatabaseExtra() error {
	raw := Dig(pc.Data, "database", "extra")
	if raw == nil {
		return nil
	}
	switch entries := raw.(type) {
	case []any:
		for i, item := range entries {
			s, ok := item.(string)
			if !ok {
				return fmt.Errorf("database.extra entry %d in %s must be a database name pattern string", i+1, ProjectConfigFile)
			}
			if s == "" {
				return fmt.Errorf("database.extra entry %d in %s is empty; every entry must name a database", i+1, ProjectConfigFile)
			}
		}
	case map[string]any:
		for _, key := range sortedKeys(entries) {
			if !IsValidExtraKey(key) {
				return fmt.Errorf("database.extra key %q in %s is not a valid name; must match [a-z][a-z0-9_]* (suggested: %s)",
					key, ProjectConfigFile, strings.ToLower(SanitizeIdentifier(key)))
			}
			s, ok := entries[key].(string)
			if !ok {
				return fmt.Errorf("database.extra.%s in %s must be a database name pattern string", key, ProjectConfigFile)
			}
			if s == "" {
				return fmt.Errorf("database.extra.%s in %s is empty; every entry must name a database", key, ProjectConfigFile)
			}
		}
	default:
		return fmt.Errorf("database.extra in %s must be a list of database name patterns or a map of name: pattern entries", ProjectConfigFile)
	}
	return nil
}

// dottedDatabaseRe matches a dotted self-reference into the database block,
// e.g. {database.name} or {database.extra.test}. A dotted token is a path to
// a field in .treeline.yml, so an unresolvable one is a config bug rather than
// a value to pass through untouched.
var dottedDatabaseRe = regexp.MustCompile(`\{database\.[^}]*\}`)

// validateDottedReferences rejects dotted database tokens a site cannot
// resolve. Only fields the user authors mint dotted tokens, so both the set of
// defined paths and the set each site may reach are known at Validate() time.
//
// What a site may reference is narrower than what exists. Database names
// render independently of one another — the primary first, then every extra
// against that primary, in sorted-key order — so an extra can only reach
// {database.name}, and the primary can reach no database at all. env values
// render last, against the finished names, and may reference anything.
func (pc *ProjectConfig) validateDottedReferences() error {
	defined := map[string]bool{"{database.name}": true}
	for _, e := range pc.DatabaseExtras() {
		if e.Key != "" {
			defined["{database.extra."+e.Key+"}"] = true
		}
	}

	type site struct {
		where   string
		value   string
		allowed map[string]bool
		// why explains the narrower set, for the error a rejection produces.
		why string
	}

	// The primary is rendered before any extra exists; database.name's own
	// {database} / {database.name} self-reference is caught in Validate.
	sites := []site{{
		where:   "database.name",
		value:   stringAt(pc.Data, "database", "name"),
		allowed: map[string]bool{},
		why:     "database.name is rendered before the extras, so it cannot reference one",
	}}
	primaryOnly := map[string]bool{"{database.name}": true}
	for _, e := range pc.DatabaseExtras() {
		where := "database.extra"
		if e.Key != "" {
			where = "database.extra." + e.Key
		}
		sites = append(sites, site{
			where:   where,
			value:   e.Pattern,
			allowed: primaryOnly,
			why:     "each extra renders independently against the primary database, so only {database.name} may be referenced from an extra pattern",
		})
	}
	env, _ := pc.Data["env"].(map[string]any)
	for _, key := range sortedKeys(env) {
		if s, ok := env[key].(string); ok {
			sites = append(sites, site{where: "env." + key, value: s, allowed: defined})
		}
	}

	for _, s := range sites {
		for _, token := range dottedDatabaseRe.FindAllString(s.value, -1) {
			if s.allowed[token] {
				continue
			}
			if !defined[token] {
				return fmt.Errorf("%s in %s references %s, which names no field in this file; valid database references are %s",
					s.where, ProjectConfigFile, token, strings.Join(sortedKeys(defined), ", "))
			}
			return fmt.Errorf("%s in %s references %s, which it cannot resolve: %s",
				s.where, ProjectConfigFile, token, s.why)
		}
	}
	return nil
}

// stringAt returns the string at a config path, or "" when it is absent or
// another type — the callers that need the distinction check it themselves.
func stringAt(data map[string]any, path ...string) string {
	s, _ := Dig(data, path...).(string)
	return s
}

// sortedKeys returns a map's keys in sorted order, so validation errors and
// generated orderings never depend on Go's map iteration order.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func (pc *ProjectConfig) PortsNeeded() int {
	v := pc.Data["port_count"]
	switch n := v.(type) {
	case int:
		return n
	case float64:
		return int(n)
	}
	return 1
}

func (pc *ProjectConfig) DatabaseAdapter() string {
	if v, ok := Dig(pc.Data, "database", "adapter").(string); ok {
		return v
	}
	return "postgresql"
}

func (pc *ProjectConfig) DatabaseTemplate() string {
	v := Dig(pc.Data, "database", "template")
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// DatabaseConnArgs builds connection flag arguments for psql/createdb/dropdb
// from optional database.host, database.port, and database.user config values.
// Setting host: localhost forces TCP connections, which avoids Postgres.app's
// Unix socket authorization dialog when gtl is invoked from a native macOS app.
func (pc *ProjectConfig) DatabaseConnArgs() []string {
	var args []string
	if host, ok := Dig(pc.Data, "database", "host").(string); ok && host != "" {
		args = append(args, "-h", host)
	}
	switch p := Dig(pc.Data, "database", "port").(type) {
	case string:
		if p != "" {
			args = append(args, "-p", p)
		}
	case float64:
		if p != 0 {
			args = append(args, "-p", strconv.Itoa(int(p)))
		}
	case int:
		if p != 0 {
			args = append(args, "-p", strconv.Itoa(p))
		}
	}
	if user, ok := Dig(pc.Data, "database", "user").(string); ok && user != "" {
		args = append(args, "-U", user)
	}
	return args
}

// DatabaseExtra is one auxiliary database declared under database.extra. Key
// is the map-form name that mints {database.extra.<key>}; it is empty for
// list-form entries, which are addressed positionally as {database_N}.
type DatabaseExtra struct {
	Key     string
	Pattern string
}

// DatabaseExtras returns the auxiliary database declarations in the order
// their names are allocated: declaration order for the list form, sorted by
// key for the map form (YAML map order is not preserved, so sorted-by-key is
// the ordering contract the registry and drop paths rely on).
func (pc *ProjectConfig) DatabaseExtras() []DatabaseExtra {
	switch raw := Dig(pc.Data, "database", "extra").(type) {
	case []any:
		out := make([]DatabaseExtra, 0, len(raw))
		for _, item := range raw {
			// Empty strings are kept so they can't shift the {database_N}
			// tokens of the entries after them; non-string entries are skipped
			// here but Validate rejects both before any production path
			// reaches this.
			if s, ok := item.(string); ok {
				out = append(out, DatabaseExtra{Pattern: s})
			}
		}
		return out
	case map[string]any:
		out := make([]DatabaseExtra, 0, len(raw))
		for _, key := range sortedKeys(raw) {
			if s, ok := raw[key].(string); ok {
				out = append(out, DatabaseExtra{Key: key, Pattern: s})
			}
		}
		return out
	}
	return nil
}

// DatabaseExtraKeys returns the map-form extra keys in allocation order, or
// nil for a list-form (or absent) database.extra.
func (pc *ProjectConfig) DatabaseExtraKeys() []string {
	extras := pc.DatabaseExtras()
	keys := make([]string, 0, len(extras))
	for _, e := range extras {
		if e.Key == "" {
			return nil
		}
		keys = append(keys, e.Key)
	}
	if len(keys) == 0 {
		return nil
	}
	return keys
}

// DatabasePatterns returns the primary database naming pattern from
// database.name followed by the database.extra patterns, in allocation order.
// The primary is cloned from database.template; the extras name auxiliary
// databases that treeline allocates, tracks, and drops but never creates.
// Validate rejects the malformed entries this getter tolerates.
func (pc *ProjectConfig) DatabasePatterns() []string {
	primary := "{template}_{worktree}"
	if v, ok := Dig(pc.Data, "database", "name").(string); ok {
		primary = v
	} else if v, ok := Dig(pc.Data, "database", "pattern").(string); ok {
		// A config whose pattern → name migration could not write the file
		// still resolves through the legacy key.
		primary = v
	}

	extras := pc.DatabaseExtras()
	patterns := make([]string, 0, len(extras)+1)
	patterns = append(patterns, primary)
	for _, e := range extras {
		patterns = append(patterns, e.Pattern)
	}
	return patterns
}

// IsTemplateDatabase reports whether name is the configured template database.
// Sites that drop databases as a side effect consult this so the clone source
// is never destroyed except through an explicit command (`gtl db drop`).
func (pc *ProjectConfig) IsTemplateDatabase(name string) bool {
	t := pc.DatabaseTemplate()
	return t != "" && name == t
}

// DBSourceConfig is one configured remote source under database.sources.<env>.
type DBSourceConfig struct {
	Via string // "fly" | "heroku" | "env"
	App string // fly/heroku: app name
	Var string // fly/heroku: platform env var to read (default DATABASE_URL); env: local env var name
}

// DatabaseSourceSpec returns the configured source for a named env (e.g.
// "production"), and whether it exists.
func (pc *ProjectConfig) DatabaseSourceSpec(env string) (DBSourceConfig, bool) {
	raw, ok := Dig(pc.Data, "database", "sources", env).(map[string]any)
	if !ok {
		return DBSourceConfig{}, false
	}
	cfg := DBSourceConfig{}
	if v, ok := raw["via"].(string); ok {
		cfg.Via = v
	}
	if v, ok := raw["app"].(string); ok {
		cfg.App = v
	}
	if v, ok := raw["var"].(string); ok {
		cfg.Var = v
	}
	return cfg, true
}

// DatabaseSourceEnvs returns the configured source env names, sorted. Used to
// list available envs in error messages.
func (pc *ProjectConfig) DatabaseSourceEnvs() []string {
	raw, ok := Dig(pc.Data, "database", "sources").(map[string]any)
	if !ok {
		return nil
	}
	envs := make([]string, 0, len(raw))
	for k := range raw {
		envs = append(envs, k)
	}
	sort.Strings(envs)
	return envs
}

// DatabaseExtensionsRequire returns extensions to pre-create before a restore.
func (pc *ProjectConfig) DatabaseExtensionsRequire() []string {
	return pc.databaseStringList("extensions", "require")
}

// DatabaseExtensionsStrip returns extensions to comment out of the restore TOC.
func (pc *ProjectConfig) DatabaseExtensionsStrip() []string {
	return pc.databaseStringList("extensions", "strip")
}

func (pc *ProjectConfig) databaseStringList(keys ...string) []string {
	path := append([]string{"database"}, keys...)
	raw, ok := Dig(pc.Data, path...).([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// DatabaseSSLMode returns the explicit sslmode from config, or "" when unset.
// The dbsource layer applies the "require" default; returning "" here lets an
// sslmode embedded in a connection URL take effect when config doesn't override.
func (pc *ProjectConfig) DatabaseSSLMode() string {
	if v, ok := Dig(pc.Data, "database", "sslmode").(string); ok {
		return v
	}
	return ""
}

// HasEnvFileConfig returns true if the config explicitly declares an env_file block.
func (pc *ProjectConfig) HasEnvFileConfig() bool {
	_, ok := pc.Data["env_file"]
	return ok
}

func (pc *ProjectConfig) EnvFileTarget() string {
	if s, ok := pc.Data["env_file"].(string); ok {
		return s
	}
	if v, ok := Dig(pc.Data, "env_file", "path").(string); ok {
		return v
	}
	if v, ok := Dig(pc.Data, "env_file", "target").(string); ok {
		return v
	}
	return ".env.local"
}

func (pc *ProjectConfig) EnvFileSource() string {
	if s, ok := pc.Data["env_file"].(string); ok {
		return s
	}
	if v, ok := Dig(pc.Data, "env_file", "seed_from").(string); ok {
		return v
	}
	if v, ok := Dig(pc.Data, "env_file", "source").(string); ok {
		return v
	}
	return ".env.local"
}

func (pc *ProjectConfig) CopyFiles() []string {
	raw, ok := pc.Data["copy_files"].([]any)
	if !ok {
		return nil
	}
	result := make([]string, 0, len(raw))
	for _, v := range raw {
		if s, ok := v.(string); ok {
			result = append(result, s)
		}
	}
	return result
}

func (pc *ProjectConfig) EnvTemplate() map[string]string {
	raw, ok := pc.Data["env"].(map[string]any)
	if !ok {
		return nil
	}
	result := make(map[string]string, len(raw))
	for k, v := range raw {
		if s, ok := v.(string); ok {
			result[k] = s
		}
	}
	return result
}

// Hooks returns lifecycle hook commands keyed by hook name (pre_setup,
// post_setup, pre_release, post_release). Returns nil if no hooks are configured.
func (pc *ProjectConfig) Hooks() map[string][]string {
	raw, ok := pc.Data["hooks"].(map[string]any)
	if !ok {
		return nil
	}
	result := make(map[string][]string, len(raw))
	for name, v := range raw {
		if items, ok := v.([]any); ok {
			cmds := make([]string, 0, len(items))
			for _, item := range items {
				if s, ok := item.(string); ok {
					cmds = append(cmds, s)
				}
			}
			if len(cmds) > 0 {
				result[name] = cmds
			}
		}
	}
	return result
}

// StartHook defines a named hook activated via `gtl start --with <name>`
// or automatically on every fresh start when Auto is true.
// PreStart and PostStop each support a single string or an array of strings.
type StartHook struct {
	Auto     bool
	PreStart []string
	PostStop []string
}

// StartHooks returns named start-lifecycle hooks from the hooks: block.
// Only map-valued entries with pre_start/post_stop/auto keys are returned;
// array-valued entries (pre_setup, post_setup, etc.) are ignored.
func (pc *ProjectConfig) StartHooks() map[string]StartHook {
	raw, ok := pc.Data["hooks"].(map[string]any)
	if !ok {
		return nil
	}
	result := make(map[string]StartHook)
	for name, v := range raw {
		m, ok := v.(map[string]any)
		if !ok {
			continue
		}
		h := StartHook{}
		if b, ok := m["auto"].(bool); ok {
			h.Auto = b
		}
		h.PreStart = parseStringOrArray(m["pre_start"])
		h.PostStop = parseStringOrArray(m["post_stop"])
		if len(h.PreStart) > 0 || len(h.PostStop) > 0 {
			result[name] = h
		}
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

// parseStringOrArray accepts a string or []any and returns a []string.
func parseStringOrArray(v any) []string {
	if s, ok := v.(string); ok && s != "" {
		return []string{s}
	}
	if items, ok := v.([]any); ok {
		out := make([]string, 0, len(items))
		for _, item := range items {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func (pc *ProjectConfig) SetupCommands() []string {
	raw, ok := Dig(pc.Data, "commands", "setup").([]any)
	if !ok {
		return nil
	}
	result := make([]string, 0, len(raw))
	for _, v := range raw {
		if s, ok := v.(string); ok {
			result = append(result, s)
		}
	}
	return result
}

func (pc *ProjectConfig) Editor() map[string]string {
	raw, ok := pc.Data["editor"].(map[string]any)
	if !ok {
		return nil
	}
	result := make(map[string]string, len(raw))
	for k, v := range raw {
		if s, ok := v.(string); ok {
			result[k] = s
		}
	}
	// Support old vscode_title as fallback for title
	if result["title"] == "" {
		if vt := result["vscode_title"]; vt != "" {
			result["title"] = vt
		}
	}
	return result
}

// EditorTitle returns the editor title template, or empty if not configured.
func (pc *ProjectConfig) EditorTitle() string {
	e := pc.Editor()
	if e == nil {
		return ""
	}
	return e["title"]
}

// EditorColor returns the editor color setting ("auto", a hex string, or empty).
func (pc *ProjectConfig) EditorColor() string {
	e := pc.Editor()
	if e == nil {
		return ""
	}
	return e["color"]
}

// EditorTheme returns the editor theme override, or empty if not configured.
func (pc *ProjectConfig) EditorTheme() string {
	e := pc.Editor()
	if e == nil {
		return ""
	}
	return e["theme"]
}

// Aliases returns static alias routes from the project config (e.g.
// {"redis-ui": 8081}). These are team-shared routes for sidecars or
// services that manage their own ports.
func (pc *ProjectConfig) Aliases() map[string]int {
	raw, ok := pc.Data["aliases"].(map[string]any)
	if !ok {
		return nil
	}
	result := make(map[string]int, len(raw))
	for name, v := range raw {
		switch p := v.(type) {
		case int:
			result[name] = p
		case float64:
			result[name] = int(p)
		}
	}
	return result
}

// RelatedRepo is one structural sibling declared in .treeline.yml. Unlike a
// runtime edge (an ad-hoc branch-to-branch link stored in the registry), this
// is a durable, version-controlled topology fact: "every worktree of this repo
// relates to that repo." Type defaults to "related".
type RelatedRepo struct {
	Repo string
	Type string
}

// RelatedRepos returns structural sibling repos declared under related_repos.
// Each entry may be a bare "owner/name" string or a map with repo/type keys:
//
//	related_repos:
//	  - acme/web-server
//	  - repo: acme/mobile-app
//	    type: consumes-api
func (pc *ProjectConfig) RelatedRepos() []RelatedRepo {
	raw, ok := pc.Data["related_repos"].([]any)
	if !ok {
		return nil
	}
	var result []RelatedRepo
	for _, item := range raw {
		switch v := item.(type) {
		case string:
			if v != "" {
				result = append(result, RelatedRepo{Repo: v, Type: "related"})
			}
		case map[string]any:
			repo, _ := v["repo"].(string)
			if repo == "" {
				continue
			}
			typ, _ := v["type"].(string)
			if typ == "" {
				typ = "related"
			}
			result = append(result, RelatedRepo{Repo: repo, Type: typ})
		}
	}
	return result
}

func (pc *ProjectConfig) StartCommand() string {
	if v, ok := Dig(pc.Data, "commands", "start").(string); ok {
		return v
	}
	return ""
}

func (pc *ProjectConfig) MigrateCommand() string {
	if v, ok := Dig(pc.Data, "commands", "migrate").(string); ok {
		return v
	}
	return ""
}

// ProvisionConfig is the parsed provision: section — the declared, executable
// answer to "what must be true on a host before gtl setup can succeed for this
// repo." Present reports whether the section exists at all (absent = no-op).
type ProvisionConfig struct {
	Present  bool
	Apt      []string
	Services []string
	Database ProvisionDatabase
}

// ProvisionDatabase declares how to bring the template database into existence
// on a fresh host. Template defaults to the top-level database.template — the
// same database gtl clones worktree databases from — so provision creates THAT
// database rather than a parallel one. Source names a database.sources.<env>
// to hydrate from (preferred); Hydrate is a fallback shell command run in the
// repo dir to build+fill the template when no source is configured. Auto opts
// in to running source hydration automatically during worktree setup when the
// template is missing — off by default because pulling a remote dump is a
// surprising side effect of creating a worktree.
type ProvisionDatabase struct {
	Template string
	Source   string
	Hydrate  string
	Auto     bool
}

// Provision returns the parsed provision: section. The returned config's
// Database.Template falls back to the top-level database.template when the
// provision block doesn't override it, keeping a single source of truth for the
// name gtl clones worktree databases from.
func (pc *ProjectConfig) Provision() ProvisionConfig {
	raw, present := pc.Data["provision"].(map[string]any)
	cfg := ProvisionConfig{Present: pc.hasProvisionKey()}
	if !present {
		// Section present but not a map (or absent): still resolve the template
		// fallback so callers can provision a top-level template on its own.
		cfg.Database.Template = pc.DatabaseTemplate()
		return cfg
	}
	cfg.Apt = stringListFromAny(raw["apt"])
	cfg.Services = stringListFromAny(raw["services"])
	if db, ok := raw["database"].(map[string]any); ok {
		if t, ok := db["template"].(string); ok && t != "" {
			cfg.Database.Template = t
		}
		if s, ok := db["source"].(string); ok {
			cfg.Database.Source = s
		}
		if h, ok := db["hydrate"].(string); ok {
			cfg.Database.Hydrate = h
		}
		if b, ok := db["auto"].(bool); ok {
			cfg.Database.Auto = b
		}
	}
	if cfg.Database.Template == "" {
		cfg.Database.Template = pc.DatabaseTemplate()
	}
	return cfg
}

// hasProvisionKey reports whether the provision: key is present in the file at
// all — used to distinguish "nothing to provision" from a misconfigured block.
func (pc *ProjectConfig) hasProvisionKey() bool {
	_, ok := pc.Data["provision"]
	return ok
}

// stringListFromAny coerces a YAML sequence into a []string, dropping non-string
// entries. Returns nil for anything that isn't a sequence.
func stringListFromAny(v any) []string {
	raw, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

func (pc *ProjectConfig) DatabaseSyncOnCreate() bool {
	v, ok := Dig(pc.Data, "database", "sync_on_create").(bool)
	return ok && v
}

// MergeTarget returns the branch that prune --merged checks against.
func (pc *ProjectConfig) MergeTarget() string {
	if v, ok := pc.Data["merge_target"].(string); ok {
		return v
	}
	return ""
}

// WorktreeBase returns the default base branch new worktrees are created from
// when `gtl new` is invoked without an explicit --base. Empty means fall back
// to the current branch. This is the branch you start work from, distinct from
// merge_target (the branch you merge back into / prune against).
func (pc *ProjectConfig) WorktreeBase() string {
	if v, ok := pc.Data["worktree_base"].(string); ok {
		return v
	}
	return ""
}

func (pc *ProjectConfig) Exists() bool {
	_, err := os.Stat(pc.configPath())
	return err == nil
}

// SetProject writes the project name to .treeline.yml. If a project: line
// exists, it's replaced in place. Otherwise the field is prepended.
func (pc *ProjectConfig) SetProject(name string) error {
	path := pc.configPath()
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("reading %s: %w", path, err)
	}

	content := string(raw)
	newLine := fmt.Sprintf("project: %s", name)

	lines := strings.Split(content, "\n")
	found := false
	for i, line := range lines {
		if strings.HasPrefix(line, "project:") {
			lines[i] = newLine
			found = true
			break
		}
	}
	if !found {
		lines = append([]string{newLine}, lines...)
	}

	pc.Data["project"] = name
	return platform.AtomicWriteFile(path, []byte(strings.Join(lines, "\n")), 0o644)
}

// foldDatabasePatternKey moves database.pattern to database.name in a freshly
// parsed YAML tree, reporting whether the old key was present. An explicit
// `name` wins; the stale `pattern` is dropped either way so exactly one key
// names the primary database. Pure so the fold can be tested without a file.
func foldDatabasePatternKey(data map[string]any) bool {
	db, ok := data["database"].(map[string]any)
	if !ok {
		return false
	}
	old, hasOld := db["pattern"]
	if !hasOld {
		return false
	}
	if _, hasNew := db["name"]; !hasNew {
		db["name"] = old
	}
	delete(db, "pattern")
	return true
}

// migrateDatabaseName rewrites database.pattern → database.name in the YAML
// file when the old key is present. The in-memory fold already happened in
// load(); this only brings the file up to date. Idempotent: a config already
// using `name` never reaches the rewrite.
func (pc *ProjectConfig) migrateDatabaseName() {
	if !pc.sawPatternKey {
		return
	}
	pc.sawPatternKey = false
	if pc.readOnly {
		return
	}

	path := pc.configPath()
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	content := rewriteDatabasePatternKey(string(raw))
	if content == string(raw) {
		return
	}
	_ = platform.AtomicWriteFile(path, []byte(content), 0o644)
}

// rewriteDatabasePatternKey renames the `pattern:` key nested under the
// top-level `database:` block to `name:`, leaving any other `pattern:` key
// (e.g. inside an unrelated block) alone.
func rewriteDatabasePatternKey(content string) string {
	lines := strings.Split(content, "\n")
	inDatabase := false
	blockIndent := ""
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if line[0] != ' ' && line[0] != '\t' {
			inDatabase = strings.HasPrefix(line, "database:")
			blockIndent = ""
			continue
		}
		if !inDatabase {
			continue
		}
		indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
		if blockIndent == "" {
			blockIndent = indent
		}
		// Only the database block's own keys are renamed, never a key of a
		// nested block such as database.sources.<env>.
		if indent != blockIndent {
			continue
		}
		if strings.HasPrefix(trimmed, "pattern:") {
			lines[i] = indent + "name:" + strings.TrimPrefix(trimmed, "pattern:")
			break
		}
	}
	return strings.Join(lines, "\n")
}

// migrateDefaultBranch rewrites default_branch → merge_target in the YAML
// file if the old key is present. Runs once per load, idempotent.
func (pc *ProjectConfig) migrateDefaultBranch() {
	old, ok := pc.Data["default_branch"].(string)
	if !ok || old == "" {
		return
	}

	if mt, _ := pc.Data["merge_target"].(string); mt == "" {
		pc.Data["merge_target"] = old
	}
	delete(pc.Data, "default_branch")
	if pc.readOnly {
		return
	}

	path := pc.configPath()
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	content := strings.Replace(string(raw), "default_branch:", "merge_target:", 1)
	_ = platform.AtomicWriteFile(path, []byte(content), 0o644)
}

// migrateCommands rewrites setup_commands/start_command → commands.setup/start
// in the YAML file if old keys are present. Idempotent.
func (pc *ProjectConfig) migrateCommands() {
	setupCmds, hasSetup := pc.Data["setup_commands"]
	startCmd, hasStart := pc.Data["start_command"]
	if !hasSetup && !hasStart {
		return
	}

	cmds, _ := pc.Data["commands"].(map[string]any)
	if cmds == nil {
		cmds = map[string]any{}
	}

	if hasSetup {
		if _, exists := cmds["setup"]; !exists {
			cmds["setup"] = setupCmds
		}
		delete(pc.Data, "setup_commands")
	}
	if hasStart {
		if s, ok := startCmd.(string); ok && s != "" {
			if _, exists := cmds["start"]; !exists {
				cmds["start"] = s
			}
		}
		delete(pc.Data, "start_command")
	}
	pc.Data["commands"] = cmds
	if pc.readOnly {
		return
	}

	path := pc.configPath()
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	content := string(raw)

	if hasSetup {
		content = rewriteSetupCommands(content)
	}
	if hasStart {
		if s, ok := startCmd.(string); ok && s != "" {
			content = strings.Replace(content, "start_command: "+s, "", 1)
			content = strings.ReplaceAll(content, "\n\n\n", "\n\n")
		}
	}
	_ = platform.AtomicWriteFile(path, []byte(content), 0o644)
}

// rewriteSetupCommands converts the flat setup_commands key into a commands.setup block.
//
// Only the canonical two-space "  - item" layout is understood. If the block
// uses any other shape (inline list, 0- or 4-space items, nested content) the
// content is returned unchanged: stripping the header while leaving its items
// behind would produce invalid YAML, and the in-memory migration already
// covers the runtime behaviour.
func rewriteSetupCommands(content string) string {
	lines := strings.Split(content, "\n")
	var out []string
	inSetupCmds := false
	found := false
	var setupItems []string

	for _, line := range lines {
		if strings.HasPrefix(line, "setup_commands:") {
			inSetupCmds = true
			found = true
			continue
		}
		if inSetupCmds {
			if strings.HasPrefix(line, "  - ") {
				setupItems = append(setupItems, line)
				continue
			}
			// Anything indented or dash-led still belongs to the block but is
			// not in the shape we can move. A key or blank line ends the block.
			if strings.TrimSpace(line) != "" && (line[0] == ' ' || line[0] == '\t' || line[0] == '-') {
				return content
			}
			inSetupCmds = false
		}
		out = append(out, line)
	}

	if found && len(setupItems) == 0 {
		return content
	}
	if len(setupItems) > 0 {
		out = appendCommandsBlock(out, "setup", setupItems)
	}
	return strings.Join(out, "\n")
}

func appendCommandsBlock(lines []string, key string, items []string) []string {
	for i, line := range lines {
		if line == "commands:" {
			insert := []string{"  " + key + ":"}
			for _, item := range items {
				insert = append(insert, "  "+item)
			}
			result := make([]string, 0, len(lines)+len(insert))
			result = append(result, lines[:i+1]...)
			result = append(result, insert...)
			result = append(result, lines[i+1:]...)
			return result
		}
	}
	result := append(lines, "", "commands:", "  "+key+":")
	for _, item := range items {
		result = append(result, "  "+item)
	}
	return result
}

// migrateEnvFile rewrites env_file from the old target/source map form to the
// new string shorthand or path/seed_from map. Idempotent.
func (pc *ProjectConfig) migrateEnvFile() {
	m, ok := pc.Data["env_file"].(map[string]any)
	if !ok {
		return
	}
	target, _ := m["target"].(string)
	source, _ := m["source"].(string)
	if target == "" || m["path"] != nil {
		return
	}

	path := pc.configPath()
	raw, err := os.ReadFile(path)
	if err != nil {
		if pc.readOnly {
			pc.loadErr = err
		}
		return
	}
	content := string(raw)

	var newContent string
	if target == source || source == "" {
		newContent = rewriteEnvFileToSimple(content, target)
	} else {
		newContent = rewriteEnvFileToExtended(content, target, source)
	}

	if newContent == content {
		return
	}

	if target == source || source == "" {
		pc.Data["env_file"] = target
	} else {
		pc.Data["env_file"] = map[string]any{"path": target, "seed_from": source}
	}
	if !pc.readOnly {
		_ = platform.AtomicWriteFile(path, []byte(newContent), 0o644)
	}
}

// migrateEditor rewrites editor.vscode_title → editor.title in the YAML file
// and in-memory data. Idempotent.
func (pc *ProjectConfig) migrateEditor() {
	editorMap, ok := pc.Data["editor"].(map[string]any)
	if !ok {
		return
	}
	vt, hasOld := editorMap["vscode_title"].(string)
	_, hasNew := editorMap["title"].(string)
	if !hasOld || hasNew {
		return
	}

	editorMap["title"] = vt
	delete(editorMap, "vscode_title")
	if pc.readOnly {
		return
	}

	path := pc.configPath()
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	content := strings.Replace(string(raw), "vscode_title:", "title:", 1)
	_ = platform.AtomicWriteFile(path, []byte(content), 0o644)
}

func (pc *ProjectConfig) migratePortCount() {
	_, hasOld := pc.Data["ports_needed"]
	if !hasOld {
		return
	}
	path := pc.configPath()
	raw, err := os.ReadFile(path)
	if err != nil {
		if pc.readOnly {
			pc.loadErr = err
		}
		return
	}
	content := string(raw)

	if strings.Contains(content, "port_count:") {
		delete(pc.Data, "ports_needed")
		return
	}

	pc.Data["port_count"] = pc.Data["ports_needed"]
	delete(pc.Data, "ports_needed")

	if pc.readOnly {
		return
	}
	_, _ = fmt.Fprintf(os.Stderr, "Warning: ports_needed is deprecated, renamed to port_count in %s\n", path)
	content = strings.Replace(content, "ports_needed:", "port_count:", 1)
	_ = platform.AtomicWriteFile(path, []byte(content), 0o644)
}

// rewriteEnvFileToSimple collapses the block-style env_file to a single line.
func rewriteEnvFileToSimple(content, target string) string {
	return rewriteEnvFileBlock(content, fmt.Sprintf("env_file: %s", target))
}

// rewriteEnvFileToExtended renames target/source keys to path/seed_from.
func rewriteEnvFileToExtended(content, target, seedFrom string) string {
	replacement := fmt.Sprintf("env_file:\n  path: %s\n  seed_from: %s", target, seedFrom)
	return rewriteEnvFileBlock(content, replacement)
}

func rewriteEnvFileBlock(content, replacement string) string {
	lines := strings.Split(content, "\n")
	var out []string
	skip := false

	for _, line := range lines {
		if strings.TrimSpace(line) == "env_file:" {
			out = append(out, replacement)
			skip = true
			continue
		}
		if skip {
			if line == "" || (len(line) > 0 && line[0] != ' ' && line[0] != '\t') {
				skip = false
				out = append(out, line)
			}
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

func (pc *ProjectConfig) configPath() string {
	return filepath.Join(pc.ProjectRoot, ProjectConfigFile)
}

var projectKnownKeys = map[string]bool{
	"project": true, "port_count": true, "env_file": true, "database": true,
	"copy_files": true, "env": true, "hooks": true, "commands": true,
	"editor": true, "merge_target": true, "worktree_base": true,
	"aliases": true, "related_repos": true,
	"provision": true, "redis": true,
	// Legacy keys accepted during migration
	"default_branch": true, "setup_commands": true, "start_command": true,
	"ports_needed": true,
}

func (pc *ProjectConfig) load() map[string]any {
	raw, err := os.ReadFile(pc.configPath())
	if err != nil {
		// A missing config file is legitimate — fall back to defaults. Any
		// other read failure (permissions, I/O) is recorded so callers don't
		// treat an unreadable config as an empty one.
		if !os.IsNotExist(err) {
			pc.loadErr = fmt.Errorf("reading %s: %w", ProjectConfigFile, err)
		}
		return copyMap(ProjectDefaults)
	}

	var yamlData map[string]any
	if err := yaml.Unmarshal(raw, &yamlData); err != nil {
		// A syntax error must not silently degrade to defaults — that lets
		// Project() fall back to the directory name and can trigger data loss
		// downstream (e.g. a bogus project rename). Surface it via Validate().
		pc.loadErr = fmt.Errorf("parsing %s: %w", ProjectConfigFile, err)
		return copyMap(ProjectDefaults)
	}
	if yamlData == nil {
		return copyMap(ProjectDefaults)
	}

	if !pc.quiet {
		WarnUnknownKeys(yamlData, projectKnownKeys, ProjectConfigFile)
	}

	// Fold the legacy `pattern` key into `name` before the defaults are merged
	// in: the defaults supply `name`, so a post-merge fold could not tell a
	// user-authored name from the default one.
	pc.sawPatternKey = foldDatabasePatternKey(yamlData)

	return DeepMerge(ProjectDefaults, yamlData)
}

// LoadError reports a failure to read or parse the project config file. It is
// nil when the config loaded cleanly or was simply absent (defaults applied).
// Callers about to take a config-derived destructive action should consult it.
func (pc *ProjectConfig) LoadError() error {
	return pc.loadErr
}
