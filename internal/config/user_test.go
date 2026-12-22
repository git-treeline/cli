package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/git-treeline/cli/internal/platform"
)

func TestUserConfig_Defaults(t *testing.T) {
	uc := LoadUserConfig("/nonexistent/config.json")
	if uc.PortBase() != 3002 {
		t.Errorf("expected 3002, got %d", uc.PortBase())
	}
	if uc.PortIncrement() != 2 {
		t.Errorf("expected 2, got %d", uc.PortIncrement())
	}
	if uc.RedisStrategy() != "prefixed" {
		t.Errorf("expected prefixed, got %s", uc.RedisStrategy())
	}
	if uc.RedisURL() != "redis://localhost:6379" {
		t.Errorf("expected redis://localhost:6379, got %s", uc.RedisURL())
	}
}

func TestUserConfig_CustomValues(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	_ = os.WriteFile(path, []byte(`{"port":{"base":4000,"increment":20}}`), 0o644)

	uc := LoadUserConfig(path)
	if uc.PortBase() != 4000 {
		t.Errorf("expected 4000, got %d", uc.PortBase())
	}
	if uc.PortIncrement() != 20 {
		t.Errorf("expected 20, got %d", uc.PortIncrement())
	}
	if uc.RedisStrategy() != "prefixed" {
		t.Errorf("expected prefixed default, got %s", uc.RedisStrategy())
	}
}

func TestUserConfig_Init(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "config.json")
	uc := LoadUserConfig(path)

	if uc.Exists() {
		t.Error("expected Exists() to be false before init")
	}
	if err := uc.Init(); err != nil {
		t.Fatal(err)
	}
	if !uc.Exists() {
		t.Error("expected Exists() to be true after init")
	}
	if got := uc.RouterDomain(); got != "prt.dev" {
		t.Errorf("expected init to pin prt.dev, got %s", got)
	}
	if !uc.HasExplicitRouterDomain() {
		t.Error("expected init to write an explicit router.domain")
	}

	reloaded := LoadUserConfig(path)
	if got := reloaded.RouterDomain(); got != "prt.dev" {
		t.Errorf("expected reloaded init config to keep prt.dev, got %s", got)
	}
	if !reloaded.HasExplicitRouterDomain() {
		t.Error("expected reloaded init config to keep explicit router.domain")
	}
}

func TestRouterDomain_ExplicitValue(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	_ = os.WriteFile(path, []byte(`{"router":{"domain":"custom.dev"}}`), 0o644)

	uc := LoadUserConfig(path)
	if got := uc.RouterDomain(); got != "custom.dev" {
		t.Errorf("expected custom.dev, got %s", got)
	}
}

func TestValidatedRouterDomain_RejectsManuallyEditedInvalidValue(t *testing.T) {
	for _, raw := range []string{
		"{\"router\":{\"domain\":\"com\"}}",
		"{\"router\":{\"domain\":123}}",
		"{\"router\":{\"domain\":\"\"}}",
	} {
		path := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		uc := LoadUserConfig(path)
		if _, err := uc.ValidatedRouterDomain(); err == nil {
			t.Fatalf("expected manually edited invalid config to be rejected: %s", raw)
		}
	}
}

func TestRouterDomain_ExistingConfigNoDomain(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	_ = os.WriteFile(path, []byte(`{"port":{"base":3002}}`), 0o644)

	uc := LoadUserConfig(path)
	if got := uc.RouterDomain(); got != "localhost" {
		t.Errorf("expected localhost for pre-upgrade config, got %s", got)
	}
}

func TestRouterDomain_NoConfigFile(t *testing.T) {
	uc := LoadUserConfig("/nonexistent/path/config.json")
	if got := uc.RouterDomain(); got != "prt.dev" {
		t.Errorf("expected prt.dev for fresh machine, got %s", got)
	}
}

func TestHasExplicitRouterDomain(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	_ = os.WriteFile(path, []byte(`{"router":{"domain":"localhost"}}`), 0o644)
	uc := LoadUserConfig(path)
	if !uc.HasExplicitRouterDomain() {
		t.Error("expected true when domain is set")
	}

	path2 := filepath.Join(dir, "config2.json")
	_ = os.WriteFile(path2, []byte(`{}`), 0o644)
	uc2 := LoadUserConfig(path2)
	if uc2.HasExplicitRouterDomain() {
		t.Error("expected false when domain is absent")
	}
}

func TestRouterMode_DefaultPrompt(t *testing.T) {
	uc := LoadUserConfig("/nonexistent/path/config.json")
	if got := uc.RouterMode(); got != RouterModePrompt {
		t.Fatalf("expected %q, got %q", RouterModePrompt, got)
	}
}

func TestRouterMode_WarningsDoesNotChangeMode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	_ = os.WriteFile(path, []byte(`{"warnings":{"router":false}}`), 0o644)

	uc := LoadUserConfig(path)
	if got := uc.RouterMode(); got != RouterModePrompt {
		t.Fatalf("expected %q, got %q", RouterModePrompt, got)
	}
	if uc.RouterWarningsEnabled() {
		t.Fatal("expected warnings.router=false to suppress prompts without changing mode")
	}
}

func TestUserConfig_SetRouterMode(t *testing.T) {
	uc := LoadUserConfig(filepath.Join(t.TempDir(), "config.json"))
	uc.SetRouterMode(RouterModeEnabled)
	if got := uc.RouterMode(); got != RouterModeEnabled {
		t.Fatalf("expected %q, got %q", RouterModeEnabled, got)
	}
	if !uc.RouterWarningsEnabled() {
		t.Fatal("expected router warnings enabled outside disabled mode")
	}

	uc.SetRouterMode(RouterModeDisabled)
	if got := uc.RouterMode(); got != RouterModeDisabled {
		t.Fatalf("expected %q, got %q", RouterModeDisabled, got)
	}
	if uc.RouterWarningsEnabled() {
		t.Fatal("expected router warnings disabled in disabled mode")
	}
}

func TestUserConfig_Get_TopLevel(t *testing.T) {
	uc := LoadUserConfig("/nonexistent/config.json")
	val := uc.Get("port")
	m, ok := val.(map[string]any)
	if !ok {
		t.Fatalf("expected map, got %T", val)
	}
	if m["base"] != float64(3002) {
		t.Errorf("expected 3002, got %v", m["base"])
	}
}

func TestUserConfig_Get_Nested(t *testing.T) {
	uc := LoadUserConfig("/nonexistent/config.json")
	val := uc.Get("port.base")
	if val != float64(3002) {
		t.Errorf("expected 3002, got %v", val)
	}
}

func TestUserConfig_Get_Missing(t *testing.T) {
	uc := LoadUserConfig("/nonexistent/config.json")
	if uc.Get("nonexistent.key") != nil {
		t.Error("expected nil for missing key")
	}
}

func TestUserConfig_Set_Existing(t *testing.T) {
	uc := LoadUserConfig("/nonexistent/config.json")
	uc.Set("port.base", float64(5000))
	if uc.PortBase() != 5000 {
		t.Errorf("expected 5000, got %d", uc.PortBase())
	}
}

func TestUserConfig_Set_NewNestedKey(t *testing.T) {
	uc := LoadUserConfig("/nonexistent/config.json")
	uc.Set("custom.nested.value", "hello")
	val := uc.Get("custom.nested.value")
	if val != "hello" {
		t.Errorf("expected hello, got %v", val)
	}
}

func TestUserConfig_EditorTheme_ProjectLevel(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	_ = os.WriteFile(path, []byte(`{"editor":{"themes":{"myapp":"Monokai"}}}`), 0o644)

	uc := LoadUserConfig(path)
	if uc.EditorTheme("myapp", "main") != "Monokai" {
		t.Errorf("expected Monokai, got %s", uc.EditorTheme("myapp", "main"))
	}
	if uc.EditorTheme("other", "main") != "" {
		t.Errorf("expected empty for unknown project, got %s", uc.EditorTheme("other", "main"))
	}
}

func TestUserConfig_EditorTheme_BranchLevel(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	_ = os.WriteFile(path, []byte(`{"editor":{"themes":{"myapp":"Monokai","myapp/staging":"GitHub Dark"}}}`), 0o644)

	uc := LoadUserConfig(path)
	if uc.EditorTheme("myapp", "staging") != "GitHub Dark" {
		t.Errorf("expected branch-level override, got %s", uc.EditorTheme("myapp", "staging"))
	}
	if uc.EditorTheme("myapp", "main") != "Monokai" {
		t.Errorf("expected project-level fallback, got %s", uc.EditorTheme("myapp", "main"))
	}
}

func TestUserConfig_EditorColor(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	_ = os.WriteFile(path, []byte(`{"editor":{"colors":{"myapp":"#1a5276","myapp/staging":"#7b241c"}}}`), 0o644)

	uc := LoadUserConfig(path)
	if uc.EditorColor("myapp", "staging") != "#7b241c" {
		t.Errorf("expected branch override, got %s", uc.EditorColor("myapp", "staging"))
	}
	if uc.EditorColor("myapp", "main") != "#1a5276" {
		t.Errorf("expected project fallback, got %s", uc.EditorColor("myapp", "main"))
	}
	if uc.EditorColor("myapp", "") != "#1a5276" {
		t.Errorf("expected project-level with empty branch, got %s", uc.EditorColor("myapp", ""))
	}
}

func TestUserConfig_EditorOverrides_Empty(t *testing.T) {
	uc := LoadUserConfig("/nonexistent/config.json")
	if uc.EditorTheme("any", "branch") != "" {
		t.Error("expected empty theme from default config")
	}
	if uc.EditorColor("any", "branch") != "" {
		t.Error("expected empty color from default config")
	}
}

func TestUserConfig_EditorName_Empty(t *testing.T) {
	uc := LoadUserConfig("/nonexistent/config.json")
	if uc.EditorName() != "" {
		t.Errorf("expected empty editor name, got %s", uc.EditorName())
	}
}

func TestUserConfig_EditorName_SetAndReload(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")

	uc := LoadUserConfig(path)
	uc.SetEditorName("cursor")
	if err := uc.Save(); err != nil {
		t.Fatal(err)
	}

	reloaded := LoadUserConfig(path)
	if reloaded.EditorName() != "cursor" {
		t.Errorf("expected cursor, got %s", reloaded.EditorName())
	}
}

func TestUserConfig_EditorName_DoesNotClobberOtherEditorSettings(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	_ = os.WriteFile(path, []byte(`{"editor":{"themes":{"myapp":"Monokai"}}}`), 0o644)

	uc := LoadUserConfig(path)
	uc.SetEditorName("vscode")
	if err := uc.Save(); err != nil {
		t.Fatal(err)
	}

	reloaded := LoadUserConfig(path)
	if reloaded.EditorName() != "vscode" {
		t.Errorf("expected vscode, got %s", reloaded.EditorName())
	}
	if reloaded.EditorTheme("myapp", "") != "Monokai" {
		t.Errorf("theme clobbered: got %s", reloaded.EditorTheme("myapp", ""))
	}
}

func TestUserConfig_PortReservations_Empty(t *testing.T) {
	uc := LoadUserConfig("/nonexistent/config.json")
	if r := uc.PortReservations(); r != nil {
		t.Errorf("expected nil, got %v", r)
	}
}

func TestUserConfig_PortReservations_Valid(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	_ = os.WriteFile(path, []byte(`{"port":{"base":3000,"increment":10,"reservations":{"myapp":4000,"other":5000}}}`), 0o644)

	uc := LoadUserConfig(path)
	r := uc.PortReservations()
	if r == nil {
		t.Fatal("expected non-nil reservations")
	}
	if r["myapp"] != 4000 {
		t.Errorf("expected myapp=4000, got %d", r["myapp"])
	}
	if r["other"] != 5000 {
		t.Errorf("expected other=5000, got %d", r["other"])
	}
}

func TestUserConfig_PortReservations_SkipsNonFloat(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	_ = os.WriteFile(path, []byte(`{"port":{"reservations":{"a":4000,"b":"not-a-number"}}}`), 0o644)

	uc := LoadUserConfig(path)
	r := uc.PortReservations()
	if len(r) != 1 {
		t.Errorf("expected 1 entry (skipping string), got %d: %v", len(r), r)
	}
}

func TestUserConfig_ReservedPorts_Empty(t *testing.T) {
	uc := LoadUserConfig("/nonexistent/config.json")
	if r := uc.ReservedPorts(); r != nil {
		t.Errorf("expected nil, got %v", r)
	}
}

func TestUserConfig_ReservedPorts_CoversFullRange(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	_ = os.WriteFile(path, []byte(`{"port":{"increment":3,"reservations":{"a":5000}}}`), 0o644)

	uc := LoadUserConfig(path)
	r := uc.ReservedPorts()
	for i := range 3 {
		if !r[5000+i] {
			t.Errorf("expected port %d to be reserved", 5000+i)
		}
	}
	if r[5003] {
		t.Error("port 5003 should not be reserved")
	}
}

func TestUserConfig_RouterPort_Default(t *testing.T) {
	uc := LoadUserConfig("/nonexistent/config.json")
	if uc.RouterPort() != 3001 {
		t.Errorf("expected 3001, got %d", uc.RouterPort())
	}
}

func TestUserConfig_RouterPort_Custom(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	_ = os.WriteFile(path, []byte(`{"router":{"port":8443}}`), 0o644)

	uc := LoadUserConfig(path)
	if uc.RouterPort() != 8443 {
		t.Errorf("expected 8443, got %d", uc.RouterPort())
	}
}

func TestUserConfig_TunnelDefault_Empty(t *testing.T) {
	uc := LoadUserConfig("/nonexistent/config.json")
	if uc.TunnelDefault() != "" {
		t.Errorf("expected empty, got %s", uc.TunnelDefault())
	}
}

func TestUserConfig_TunnelName_Empty(t *testing.T) {
	uc := LoadUserConfig("/nonexistent/config.json")
	if uc.TunnelName("") != "" {
		t.Errorf("expected empty, got %s", uc.TunnelName(""))
	}
}

func TestUserConfig_TunnelName_Override(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	_ = os.WriteFile(path, []byte(`{"tunnel":{"default":"gtl","tunnels":{"gtl":{"domain":"myteam.dev"}}}}`), 0o644)

	uc := LoadUserConfig(path)
	if uc.TunnelName("") != "gtl" {
		t.Errorf("expected gtl from default, got %s", uc.TunnelName(""))
	}
	if uc.TunnelName("other") != "other" {
		t.Errorf("expected override to win, got %s", uc.TunnelName("other"))
	}
}

func TestUserConfig_TunnelDomain_Empty(t *testing.T) {
	uc := LoadUserConfig("/nonexistent/config.json")
	if uc.TunnelDomain("") != "" {
		t.Errorf("expected empty, got %s", uc.TunnelDomain(""))
	}
}

func TestUserConfig_TunnelDomain_NewFormat(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	_ = os.WriteFile(path, []byte(`{"tunnel":{"default":"gtl","tunnels":{"gtl":{"domain":"myteam.dev"},"gtl-personal":{"domain":"personal.dev"}}}}`), 0o644)

	uc := LoadUserConfig(path)
	if uc.TunnelDomain("") != "myteam.dev" {
		t.Errorf("expected myteam.dev from default, got %s", uc.TunnelDomain(""))
	}
	if uc.TunnelDomain("gtl-personal") != "personal.dev" {
		t.Errorf("expected personal.dev from override, got %s", uc.TunnelDomain("gtl-personal"))
	}
	if uc.TunnelDomain("nonexistent") != "" {
		t.Errorf("expected empty for unknown tunnel, got %s", uc.TunnelDomain("nonexistent"))
	}
}

func TestUserConfig_TunnelConfigs(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	_ = os.WriteFile(path, []byte(`{"tunnel":{"default":"gtl","tunnels":{"gtl":{"domain":"myteam.dev"},"gtl-personal":{"domain":"personal.dev"}}}}`), 0o644)

	uc := LoadUserConfig(path)
	configs := uc.TunnelConfigs()
	if len(configs) != 2 {
		t.Fatalf("expected 2 configs, got %d", len(configs))
	}
	if configs["gtl"] != "myteam.dev" {
		t.Errorf("expected myteam.dev, got %s", configs["gtl"])
	}
	if configs["gtl-personal"] != "personal.dev" {
		t.Errorf("expected personal.dev, got %s", configs["gtl-personal"])
	}
}

func TestUserConfig_TunnelConfigs_Empty(t *testing.T) {
	uc := LoadUserConfig("/nonexistent/config.json")
	if configs := uc.TunnelConfigs(); configs != nil {
		t.Errorf("expected nil, got %v", configs)
	}
}

func TestUserConfig_DeleteTunnel_NonDefault(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	_ = os.WriteFile(path, []byte(`{"tunnel":{"default":"gtl","tunnels":{"gtl":{"domain":"myteam.dev"},"gtl-personal":{"domain":"personal.dev"}}}}`), 0o644)

	uc := LoadUserConfig(path)
	newDefault := uc.DeleteTunnel("gtl-personal")
	if err := uc.Save(); err != nil {
		t.Fatal(err)
	}

	if newDefault != "gtl" {
		t.Errorf("expected default unchanged as 'gtl', got %q", newDefault)
	}
	reloaded := LoadUserConfig(path)
	if len(reloaded.TunnelConfigs()) != 1 {
		t.Errorf("expected 1 tunnel remaining, got %d", len(reloaded.TunnelConfigs()))
	}
	if reloaded.TunnelDomain("gtl-personal") != "" {
		t.Error("expected deleted tunnel to be gone")
	}
}

func TestUserConfig_DeleteTunnel_Default_PromotesAnother(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	_ = os.WriteFile(path, []byte(`{"tunnel":{"default":"gtl","tunnels":{"gtl":{"domain":"myteam.dev"},"gtl-personal":{"domain":"personal.dev"}}}}`), 0o644)

	uc := LoadUserConfig(path)
	newDefault := uc.DeleteTunnel("gtl")
	if err := uc.Save(); err != nil {
		t.Fatal(err)
	}

	if newDefault != "gtl-personal" {
		t.Errorf("expected promoted default 'gtl-personal', got %q", newDefault)
	}
	reloaded := LoadUserConfig(path)
	if reloaded.TunnelDefault() != "gtl-personal" {
		t.Errorf("expected persisted default 'gtl-personal', got %q", reloaded.TunnelDefault())
	}
}

func TestUserConfig_DeleteTunnel_LastOne(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	_ = os.WriteFile(path, []byte(`{"tunnel":{"default":"gtl","tunnels":{"gtl":{"domain":"myteam.dev"}}}}`), 0o644)

	uc := LoadUserConfig(path)
	newDefault := uc.DeleteTunnel("gtl")
	if err := uc.Save(); err != nil {
		t.Fatal(err)
	}

	if newDefault != "" {
		t.Errorf("expected empty default, got %q", newDefault)
	}
	reloaded := LoadUserConfig(path)
	if reloaded.TunnelDefault() != "" {
		t.Errorf("expected empty default after reload, got %q", reloaded.TunnelDefault())
	}
	if len(reloaded.TunnelConfigs()) != 0 {
		t.Errorf("expected 0 tunnels, got %d", len(reloaded.TunnelConfigs()))
	}
}

func TestUserConfig_DeleteTunnel_Nonexistent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	_ = os.WriteFile(path, []byte(`{"tunnel":{"default":"gtl","tunnels":{"gtl":{"domain":"myteam.dev"}}}}`), 0o644)

	uc := LoadUserConfig(path)
	newDefault := uc.DeleteTunnel("nope")
	if newDefault != "gtl" {
		t.Errorf("expected default unchanged, got %q", newDefault)
	}
	if len(uc.TunnelConfigs()) != 1 {
		t.Errorf("expected 1 tunnel unchanged, got %d", len(uc.TunnelConfigs()))
	}
}

// --- Migration from legacy tunnel config ---

func TestUserConfig_TunnelMigration_LegacyFormat(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	_ = os.WriteFile(path, []byte(`{"tunnel":{"name":"gtl","domain":"myteam.dev"}}`), 0o644)

	uc := LoadUserConfig(path)
	if uc.TunnelDefault() != "gtl" {
		t.Errorf("expected migrated default 'gtl', got %q", uc.TunnelDefault())
	}
	if uc.TunnelName("") != "gtl" {
		t.Errorf("expected migrated name 'gtl', got %q", uc.TunnelName(""))
	}
	if uc.TunnelDomain("") != "myteam.dev" {
		t.Errorf("expected migrated domain 'myteam.dev', got %q", uc.TunnelDomain(""))
	}
	configs := uc.TunnelConfigs()
	if len(configs) != 1 {
		t.Fatalf("expected 1 migrated config, got %d", len(configs))
	}
}

func TestUserConfig_TunnelMigration_PersistsOnSave(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	_ = os.WriteFile(path, []byte(`{"tunnel":{"name":"gtl","domain":"myteam.dev"}}`), 0o644)

	uc := LoadUserConfig(path)
	if err := uc.Save(); err != nil {
		t.Fatal(err)
	}

	reloaded := LoadUserConfig(path)
	if reloaded.TunnelDefault() != "gtl" {
		t.Errorf("expected default preserved after save, got %q", reloaded.TunnelDefault())
	}
	if reloaded.TunnelDomain("") != "myteam.dev" {
		t.Errorf("expected domain preserved after save, got %q", reloaded.TunnelDomain(""))
	}
	// Legacy keys should be gone
	if reloaded.Get("tunnel.name") != nil {
		t.Error("expected legacy tunnel.name to be removed after save")
	}
	if reloaded.Get("tunnel.domain") != nil {
		t.Error("expected legacy tunnel.domain to be removed after save")
	}
}

func TestUserConfig_TunnelMigration_NameOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	_ = os.WriteFile(path, []byte(`{"tunnel":{"name":"gtl"}}`), 0o644)

	uc := LoadUserConfig(path)
	if uc.TunnelDefault() != "gtl" {
		t.Errorf("expected migrated default, got %q", uc.TunnelDefault())
	}
	if uc.TunnelDomain("") != "" {
		t.Errorf("expected empty domain, got %q", uc.TunnelDomain(""))
	}
}

func TestUserConfig_TunnelMigration_NoopIfAlreadyNew(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	_ = os.WriteFile(path, []byte(`{"tunnel":{"default":"gtl","tunnels":{"gtl":{"domain":"myteam.dev"}}}}`), 0o644)

	uc := LoadUserConfig(path)
	if uc.TunnelDomain("") != "myteam.dev" {
		t.Errorf("expected myteam.dev, got %q", uc.TunnelDomain(""))
	}
}

func TestUserConfig_RouterDomain_Default(t *testing.T) {
	uc := LoadUserConfig(filepath.Join(t.TempDir(), "config.json"))
	if uc.RouterDomain() != "prt.dev" {
		t.Errorf("expected default domain 'prt.dev', got %q", uc.RouterDomain())
	}
}

func TestUserConfig_RouterDomain_Custom(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	_ = os.WriteFile(path, []byte(`{"router":{"domain":"test"}}`), 0o644)
	uc := LoadUserConfig(path)
	if uc.RouterDomain() != "test" {
		t.Errorf("expected 'test', got %q", uc.RouterDomain())
	}
}

func TestUserConfig_RouterAliases(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	_ = os.WriteFile(path, []byte(`{"router":{"aliases":{"grafana":3100,"pgweb":8082}}}`), 0o644)
	uc := LoadUserConfig(path)
	aliases := uc.RouterAliases()
	if aliases["grafana"] != 3100 {
		t.Errorf("expected grafana=3100, got %d", aliases["grafana"])
	}
	if aliases["pgweb"] != 8082 {
		t.Errorf("expected pgweb=8082, got %d", aliases["pgweb"])
	}
}

func TestUserConfig_RouterWarningsEnabled_Default(t *testing.T) {
	uc := LoadUserConfig(filepath.Join(t.TempDir(), "config.json"))
	if !uc.RouterWarningsEnabled() {
		t.Error("expected router warnings enabled by default")
	}
}

func TestUserConfig_RouterWarningsEnabled_Disabled(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	_ = os.WriteFile(path, []byte(`{"warnings":{"router":false}}`), 0o644)
	uc := LoadUserConfig(path)
	if uc.RouterWarningsEnabled() {
		t.Error("expected router warnings disabled")
	}
}

func TestUserConfig_ReviewSkipSwitchConfirm_Default(t *testing.T) {
	uc := LoadUserConfig(filepath.Join(t.TempDir(), "config.json"))
	if uc.ReviewSkipSwitchConfirm() {
		t.Error("expected default false (prompt shown)")
	}
}

func TestUserConfig_ReviewSkipSwitchConfirm_Enabled(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	_ = os.WriteFile(path, []byte(`{"review":{"skip_switch_confirm":true}}`), 0o644)
	uc := LoadUserConfig(path)
	if !uc.ReviewSkipSwitchConfirm() {
		t.Error("expected true when review.skip_switch_confirm is set")
	}
}

func TestUserConfig_WorktreePathTemplate_Default(t *testing.T) {
	uc := LoadUserConfig("/nonexistent/config.json")
	if uc.WorktreePathTemplate() != "" {
		t.Errorf("expected empty default, got %q", uc.WorktreePathTemplate())
	}
}

func TestUserConfig_WorktreePathTemplate_Custom(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	_ = os.WriteFile(path, []byte(`{"worktree":{"path":".worktrees/{branch}"}}`), 0o644)

	uc := LoadUserConfig(path)
	if uc.WorktreePathTemplate() != ".worktrees/{branch}" {
		t.Errorf("expected .worktrees/{branch}, got %q", uc.WorktreePathTemplate())
	}
}

func TestUserConfig_ResolveWorktreePath_NoTemplate(t *testing.T) {
	uc := LoadUserConfig("/nonexistent/config.json")
	if p := uc.ResolveWorktreePath("/repo", "myapp", "feat"); p != "" {
		t.Errorf("expected empty when no template, got %q", p)
	}
}

func TestUserConfig_ResolveWorktreePath_Relative(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	_ = os.WriteFile(path, []byte(`{"worktree":{"path":".worktrees/{branch}"}}`), 0o644)

	uc := LoadUserConfig(path)
	result := uc.ResolveWorktreePath("/home/dev/myapp", "myapp", "feature-x")
	if result != "/home/dev/myapp/.worktrees/feature-x" {
		t.Errorf("expected /home/dev/myapp/.worktrees/feature-x, got %q", result)
	}
}

func TestUserConfig_ResolveWorktreePath_WithProject(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	_ = os.WriteFile(path, []byte(`{"worktree":{"path":"../{project}-worktrees/{branch}"}}`), 0o644)

	uc := LoadUserConfig(path)
	result := uc.ResolveWorktreePath("/home/dev/myapp", "myapp", "feat")
	if result != "/home/dev/myapp-worktrees/feat" {
		t.Errorf("expected /home/dev/myapp-worktrees/feat, got %q", result)
	}
}

func TestUserConfig_ResolveWorktreePath_Absolute(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	_ = os.WriteFile(path, []byte(`{"worktree":{"path":"/tmp/worktrees/{project}/{branch}"}}`), 0o644)

	uc := LoadUserConfig(path)
	result := uc.ResolveWorktreePath("/home/dev/myapp", "myapp", "feat")
	if result != "/tmp/worktrees/myapp/feat" {
		t.Errorf("expected /tmp/worktrees/myapp/feat, got %q", result)
	}
}

func TestUserConfig_RouterAliases_Empty(t *testing.T) {
	uc := LoadUserConfig(filepath.Join(t.TempDir(), "config.json"))
	if aliases := uc.RouterAliases(); len(aliases) != 0 {
		t.Errorf("expected no aliases, got %v", aliases)
	}
}

func TestUserConfig_Save_RoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")

	uc := LoadUserConfig(path)
	uc.Set("port.base", float64(4000))
	if err := uc.Save(); err != nil {
		t.Fatal(err)
	}

	reloaded := LoadUserConfig(path)
	if reloaded.PortBase() != 4000 {
		t.Errorf("expected 4000 after reload, got %d", reloaded.PortBase())
	}
	if reloaded.PortIncrement() != 2 {
		t.Errorf("expected default increment 2 preserved, got %d", reloaded.PortIncrement())
	}
}

func TestUserConfig_SaveFilePermissions(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "gtl-data")
	path := filepath.Join(sub, "config.json")

	uc := LoadUserConfig(path)
	if err := uc.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}

	dirInfo, err := os.Stat(sub)
	if err != nil {
		t.Fatalf("stat dir: %v", err)
	}
	if got := dirInfo.Mode().Perm(); got != platform.DirMode {
		t.Errorf("config dir mode = %o, want %o", got, platform.DirMode)
	}

	fileInfo, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat file: %v", err)
	}
	if got := fileInfo.Mode().Perm(); got != platform.PrivateFileMode {
		t.Errorf("config file mode = %o, want %o", got, platform.PrivateFileMode)
	}
}

func TestMigrateProjectKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	uc := &UserConfig{
		Path: path,
		Data: map[string]any{
			"port": map[string]any{
				"reservations": map[string]any{
					"fitter":         float64(3000),
					"fitter/main":    float64(3000),
					"fitter/staging": float64(3010),
					"other":          float64(3100),
				},
			},
			"editor": map[string]any{
				"themes": map[string]any{
					"fitter":      "Solarized",
					"fitter/main": "Dark",
				},
				"colors": map[string]any{
					"other": "blue",
				},
			},
		},
	}

	migrated := uc.MigrateProjectKeys("fitter", "fitter_app")
	if migrated != 5 {
		t.Errorf("migrated = %d, want 5 (3 reservations + 2 themes)", migrated)
	}

	res := uc.PortReservations()
	if res["fitter_app"] != 3000 || res["fitter_app/main"] != 3000 || res["fitter_app/staging"] != 3010 {
		t.Errorf("port reservations not migrated: %#v", res)
	}
	if _, has := res["fitter"]; has {
		t.Error("old fitter port reservation still present")
	}
	if res["other"] != 3100 {
		t.Error("unrelated reservation lost")
	}

	themes, _ := Dig(uc.Data, "editor", "themes").(map[string]any)
	if themes["fitter_app"] != "Solarized" || themes["fitter_app/main"] != "Dark" {
		t.Errorf("themes not migrated: %#v", themes)
	}
	if _, has := themes["fitter"]; has {
		t.Error("old fitter theme still present")
	}

	colors, _ := Dig(uc.Data, "editor", "colors").(map[string]any)
	if colors["other"] != "blue" {
		t.Error("unrelated editor color lost")
	}
}

func TestMigrateProjectKeys_NoOpWhenSame(t *testing.T) {
	uc := &UserConfig{Data: map[string]any{
		"port": map[string]any{
			"reservations": map[string]any{"fitter": float64(3000)},
		},
	}}
	if got := uc.MigrateProjectKeys("fitter", "fitter"); got != 0 {
		t.Errorf("expected 0 migrations for same name, got %d", got)
	}
	if got := uc.MigrateProjectKeys("", "anything"); got != 0 {
		t.Errorf("expected 0 migrations for empty old name, got %d", got)
	}
}

func TestUserConfig_InitFilePermissions(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "gtl-data")
	path := filepath.Join(sub, "config.json")

	uc := &UserConfig{Path: path, Data: UserDefaults}
	if err := uc.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}

	fileInfo, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat file: %v", err)
	}
	if got := fileInfo.Mode().Perm(); got != platform.PrivateFileMode {
		t.Errorf("config file mode = %o, want %o", got, platform.PrivateFileMode)
	}
}

func TestUserConfig_CorruptRefusesSaveToAvoidDataLoss(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	original := []byte(`{"tunnel":{"tunnels":{"prod":{"domain":"x"}}}` + "\n") // truncated/corrupt JSON
	if err := os.WriteFile(path, original, 0o644); err != nil {
		t.Fatal(err)
	}

	uc := LoadUserConfig(path)
	if err := uc.Save(); err == nil {
		t.Error("expected Save to refuse overwriting a corrupt config, got nil")
	}

	// The user's real (corrupt) file must be left untouched, not replaced with defaults.
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(original) {
		t.Errorf("corrupt config was overwritten:\n got: %s\nwant: %s", after, original)
	}
}

func TestUserConfigLoadError(t *testing.T) {
	for _, kind := range []string{"missing", "valid", "malformed", "directory"} {
		t.Run(kind, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			switch kind {
			case "valid":
				if err := os.WriteFile(path, []byte(`{"router":{"port":43210}}`), 0600); err != nil {
					t.Fatal(err)
				}
			case "malformed":
				if err := os.WriteFile(path, []byte(`{`), 0600); err != nil {
					t.Fatal(err)
				}
			case "directory":
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			}
			uc := LoadUserConfig(path)
			bad := kind == "malformed" || kind == "directory"
			if (uc.LoadError() != nil) != bad {
				t.Fatalf("load error=%v", uc.LoadError())
			}
			if bad && uc.RouterPort() != 3001 {
				t.Fatal("ordinary default behavior changed")
			}
		})
	}
}

func TestResolveParallelWorkers(t *testing.T) {
	cases := []struct {
		raw    any
		cores  int
		want   int
		source string
	}{
		{nil, 18, 4, "auto"},
		{nil, 4, 2, "auto"},
		{nil, 1, 2, "auto"},
		{nil, 32, 8, "auto"},
		{"auto", 18, 4, "auto"},
		{"AUTO", 18, 4, "auto"},
		{"off", 18, 0, "off"},
		{float64(6), 18, 6, "set"},
		{"6", 18, 6, "set"},
		{float64(0), 18, 4, "auto"},
		{float64(-2), 18, 4, "auto"},
		{float64(2.5), 18, 4, "auto"},
		{"lots", 18, 4, "auto"},
	}
	for _, c := range cases {
		got, source := ResolveParallelWorkers(c.raw, c.cores)
		if got != c.want || source != c.source {
			t.Errorf("ResolveParallelWorkers(%v, %d) = %d (%s), want %d (%s)", c.raw, c.cores, got, source, c.want, c.source)
		}
	}
}

func TestValidParallelWorkers(t *testing.T) {
	for raw, want := range map[string]bool{"auto": true, "off": true, "4": true, "0": false, "-1": false, "2.5": false, "many": false} {
		if got := ValidParallelWorkers(raw); got != want {
			t.Errorf("ValidParallelWorkers(%q) = %v", raw, got)
		}
	}
}
