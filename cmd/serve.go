package cmd

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"github.com/git-treeline/cli/internal/config"
	"github.com/git-treeline/cli/internal/confirm"
	"github.com/git-treeline/cli/internal/proxy"
	"github.com/git-treeline/cli/internal/registry"
	"github.com/git-treeline/cli/internal/service"
	"github.com/git-treeline/cli/internal/style"
	"github.com/spf13/cobra"
)

func routeHostnames(baseDomain string) []string {
	reg := registry.New("")
	allocs := reg.Allocations()
	var hostnames []string
	for _, a := range allocs {
		project, _ := a["project"].(string)
		branch, _ := a["branch"].(string)
		if project == "" {
			continue
		}
		key := proxy.RouteKey(project, branch)
		hostnames = append(hostnames, key+"."+baseDomain)
	}
	return hostnames
}

func init() {
	serveCmd.AddCommand(serveInstallCmd)
	serveCmd.AddCommand(serveUninstallCmd)
	serveRestartCmd.Flags().BoolVar(&serveRestartReloadPF, "pf", false, "Also reload pf rules (port forwarding)")
	serveRestartCmd.Flags().BoolVar(&serveRestartIfInstalled, "if-installed", false, "No-op if the router service is not installed for this user")
	serveCmd.AddCommand(serveRestartCmd)
	serveCmd.AddCommand(serveReloadPFCmd)
	serveCmd.AddCommand(serveStatusCmd)
	serveLogsCmd.Flags().BoolVarP(&serveLogsFollow, "follow", "f", false, "Follow the log output (tail -f / journalctl -f)")
	serveCmd.AddCommand(serveLogsCmd)
	serveCmd.AddCommand(serveRunCmd)
	serveHostsCmd.AddCommand(serveHostsSyncCmd)
	serveHostsCmd.AddCommand(serveHostsCleanCmd)
	serveCmd.AddCommand(serveHostsCmd)
	serveAliasCmd.Flags().BoolVar(&serveAliasRemove, "remove", false, "Remove the named alias")
	serveCmd.AddCommand(serveAliasCmd)
	rootCmd.AddCommand(serveCmd)
}

var (
	serveRestartReloadPF    bool
	serveRestartIfInstalled bool
)

var serveRestartCmd = &cobra.Command{
	Use:   "restart",
	Short: "Restart the router daemon (kickstart)",
	Long: `Restart the running router so it picks up changes such as a Homebrew
upgrade of the gtl binary. Cheaper and faster than 'gtl serve install' —
no sudo, no plist rewrite, no pf reload.

Pass --pf to also reload port-forwarding rules (useful after a reboot
that dropped them).

Pass --if-installed to no-op when the router service has not been
installed for the current user (intended for tooling integrations like
the Homebrew post_install hook — bouncing something that doesn't exist
should not be an error).`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
			if serveRestartIfInstalled {
				// Tooling-friendly no-op on unsupported platforms.
				return nil
			}
			return cliErr(cmd, &CliError{
				Message: fmt.Sprintf("gtl serve restart requires macOS or Linux (detected %s).", runtime.GOOS),
			})
		}
		if serveRestartIfInstalled && !service.IsInstalled() {
			fmt.Println(style.Dimf("Router service not installed for this user — skipping restart."))
			return nil
		}
		fmt.Println(style.Actionf("Restarting router service..."))
		routerPort := config.LoadUserConfig("").RouterPort()
		// Tooling callers (Homebrew post_install) should fail fast rather
		// than block the package manager on a genuinely broken start.
		wait := service.DefaultReadyTimeout
		if serveRestartIfInstalled {
			wait = service.HookReadyTimeout
		}
		if err := service.Bounce(routerPort, wait); err != nil {
			return cliErr(cmd, &CliError{
				Message: fmt.Sprintf("Could not restart router: %v", err),
				Hint:    "If this persists, run 'gtl serve install' for a full reset.",
			})
		}
		fmt.Println(style.Dimf("Router restarted and responding (running %s).", Version))

		if serveRestartReloadPF {
			fmt.Println(style.Actionf("Reloading pf rules..."))
			if err := service.ReloadPortForward(); err != nil {
				return cliErr(cmd, &CliError{
					Message: fmt.Sprintf("Could not reload pf: %v", err),
					Hint:    "Run 'gtl serve install' to repair the pf configuration.",
				})
			}
			fmt.Println(style.Dimf("pf rules reloaded."))
		} else if runtime.GOOS == "darwin" {
			// A restart is the first thing users reach for when clean URLs
			// stop working — but it cannot fix a pf.conf that a macOS
			// update reverted. Surface that state instead of reporting an
			// all-clear that leaves port 443 dead.
			if st := service.CheckPortForward(routerPort); st.ConfReverted {
				fmt.Println(style.Warnf("Port forwarding is broken: %s", st.Detail))
			}
		}
		return nil
	},
}

var serveCmd = &cobra.Command{
	Use:   "serve",
	Short: "Local HTTPS subdomain router for worktree access",
	Long: `Starts a local HTTPS subdomain router that maps {project}-{branch}.{domain}
to the correct worktree port. Routes are derived from the git-treeline registry.
Default domain is prt.dev (configurable via router.domain).

When run without a subcommand, starts in foreground mode (useful for testing).
Use 'gtl serve install' to run as a persistent system service.

Related commands:
  gtl proxy     Forward a single port (e.g. OAuth callbacks on :3000)
  gtl tunnel    Public HTTPS tunneling via Cloudflare`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runRouter()
	},
}

var serveInstallCmd = &cobra.Command{
	Use:   "install",
	Short: "Install the router as a system service with HTTPS",
	Long: `One-time setup that generates HTTPS certificates, trusts them in your
system keychain, sets up port forwarding, and installs a background service.

Requires sudo for two things (explained before each prompt):
  - Trusting the CA so browsers accept https://*.{domain}
  - Redirecting port 443 → the router so URLs need no port number

After install, access worktrees at https://{project}-{branch}.{domain}`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
			return cliErr(cmd, &CliError{
				Message: fmt.Sprintf("gtl serve requires macOS or Linux (detected %s).", runtime.GOOS),
				Hint:    "Windows support via WSL2 is planned.",
			})
		}

		uc := config.LoadUserConfig("")
		if err := runServeInstall(uc); err != nil {
			return err
		}
		if issues := routerInstallIssues(); len(issues) > 0 {
			return fmt.Errorf("HTTPS router install incomplete: missing %s", strings.Join(issues, ", "))
		}

		domain := uc.RouterDomain()
		fmt.Println()
		fmt.Println(style.Actionf("Router running."))
		fmt.Printf("  Status: %s\n", style.Cmd("gtl serve status"))
		// On Linux, only advertise the clean (port-less) URL when :443 is
		// actually answering — otherwise show the honest port-URL so we never
		// claim a redirect that isn't live. macOS keeps the clean URL.
		if runtime.GOOS == "linux" && !port443Reachable() {
			fmt.Printf("  URL:    %s\n", style.Link(fmt.Sprintf("https://{project}-{branch}.%s:%d", domain, uc.RouterPort())))
		} else {
			fmt.Printf("  URL:    %s\n", style.Link(fmt.Sprintf("https://{project}-{branch}.%s", domain)))
		}
		return nil
	},
}

var serveUninstallCmd = &cobra.Command{
	Use:   "uninstall",
	Short: "Stop and remove the router, CA trust, and port forwarding",
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := service.Uninstall(); err != nil {
			return err
		}
		fmt.Println("Router service removed.")

		if service.IsPortForwardConfigured() {
			if err := service.UninstallPortForward(); err != nil {
				fmt.Fprintln(os.Stderr, style.Warnf("could not remove port forwarding: %v", err))
			} else {
				fmt.Println("Port forwarding removed.")
			}
		}

		if service.IsPfReloadDaemonInstalled() {
			if err := service.UninstallPfReloadDaemon(); err != nil {
				fmt.Fprintln(os.Stderr, style.Warnf("could not remove boot-time pf reloader: %v", err))
			} else {
				fmt.Println("Boot-time pf reloader removed.")
			}
		}

		if err := proxy.UntrustCA(); err != nil {
			fmt.Fprintln(os.Stderr, style.Warnf("could not remove CA trust: %v", err))
		} else {
			fmt.Println("CA trust removed.")
		}

		if err := service.CleanHosts(); err != nil {
			fmt.Fprintln(os.Stderr, style.Warnf("could not clean hosts file: %v", err))
		} else if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
			fmt.Println("Hosts entries removed.")
		}
		return nil
	},
}

var serveStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show router service status and active routes",
	RunE: func(cmd *cobra.Command, args []string) error {
		uc := config.LoadUserConfig("")
		port := uc.RouterPort()
		domain, err := uc.ValidatedRouterDomain()
		if err != nil {
			return err
		}
		pfStatus := service.CheckPortForward(port)
		caInstalled := proxy.IsCAInstalled()

		if service.IsRunning() {
			fmt.Printf("Router: running on port %d (HTTPS)\n", port)
			warnRouterVersionMismatch()
		} else {
			fmt.Printf("Router: not running (port %d configured)\n", port)
		}

		if caInstalled {
			fmt.Println("CA: installed")
		} else {
			fmt.Println("CA: not installed (run 'gtl serve install')")
		}

		fmt.Println(formatPortForwardStatus(pfStatus, port))

		reg := registry.New("")
		router := proxy.NewRouter(port, reg).
			WithBaseDomain(domain).
			WithAliases(func() map[string]int { return config.LoadUserConfig("").RouterAliases() }).
			WithAliases(projectAliases(reg))
		router.Refresh()
		if caInstalled {
			router.WithTLS()
		}
		routes := router.Routes()

		if len(routes) == 0 {
			fmt.Println("No active routes.")
			return nil
		}

		scheme := "https"
		if !caInstalled {
			scheme = "http"
		}

		fmt.Printf("\nRoutes (%d):\n", len(routes))
		for _, key := range sortedRouteKeys(routes) {
			if pfStatus.ConfiguredOnDisk {
				fmt.Printf("  %s://%s.%s → :%d\n", scheme, key, domain, routes[key])
			} else {
				fmt.Printf("  %s://%s.%s:%d → :%d\n", scheme, key, domain, port, routes[key])
			}
		}

		if runtime.GOOS == "darwin" && uc.SafariWarningsEnabled() {
			hostnames := routeHostnames(domain)
			if service.NeedsHostsSync(hostnames) {
				fmt.Println()
				fmt.Fprintln(os.Stderr, style.Warnf("Safari may not resolve some routes (hosts file out of date)."))
				fmt.Fprintln(os.Stderr, style.Dimf("  Run: gtl serve hosts sync"))
				fmt.Fprintln(os.Stderr, style.Dimf("  Or disable: gtl config set warnings.safari false"))
			}
		} else if runtime.GOOS == "linux" && domain != "localhost" {
			// A custom TLD (non-.localhost) needs /etc/hosts entries on Linux
			// too — the router's new worktree hostnames won't resolve
			// otherwise, and previously no warning was shown at all.
			hostnames := routeHostnames(domain)
			if service.NeedsHostsSync(hostnames) {
				fmt.Println()
				fmt.Fprintln(os.Stderr, style.Warnf("Some routes may not resolve (/etc/hosts out of date for .%s).", domain))
				fmt.Fprintln(os.Stderr, style.Dimf("  Run: gtl serve hosts sync"))
			}
		}

		return nil
	},
}

var serveLogsFollow bool

var serveLogsCmd = &cobra.Command{
	Use:   "logs",
	Short: "Print or tail the router's log",
	Long: `Show the router daemon's operational log (startup, route refreshes,
shutdown). On macOS this reads ~/Library/Logs/git-treeline/router.{log,err};
on Linux it reads the systemd journal for the router unit.

Pass --follow/-f to stream new lines as they arrive (Ctrl+C to stop).`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
			return cliErr(cmd, &CliError{
				Message: fmt.Sprintf("gtl serve logs requires macOS or Linux (detected %s).", runtime.GOOS),
			})
		}
		return runServeLogs(cmd, serveLogsFollow)
	},
}

// runServeLogs streams the router's log to stdout. macOS logs are plain files
// captured by launchd (router.log/router.err); Linux logs live in the systemd
// journal. --follow maps to `tail -F` / `journalctl -f`; otherwise we show a
// recent tail so the command returns promptly.
func runServeLogs(cmd *cobra.Command, follow bool) error {
	if runtime.GOOS == "darwin" {
		stdout, stderr := service.RouterLogFiles()
		if !fileExists(stdout) && !fileExists(stderr) {
			return cliErr(cmd, &CliError{
				Message: "No router logs found yet.",
				Hint:    "Start the router with 'gtl serve install' (logs appear once it runs).",
			})
		}
	}

	stdout, stderr := service.RouterLogFiles()
	name, args := serveLogsCommand(runtime.GOOS, follow, stdout, stderr, service.SystemdUnit())
	c := exec.Command(name, args...)
	c.Stdout = os.Stdout
	c.Stderr = os.Stderr
	c.Stdin = os.Stdin
	return c.Run()
}

// serveLogsCommand builds the log-viewer command (name + args) for a platform
// without running it. macOS tails the launchd stdout/stderr files; Linux reads
// the systemd journal. --follow maps to `tail -F` / `journalctl -f`; otherwise
// a bounded recent tail. Pure so the per-platform selection is testable.
func serveLogsCommand(goos string, follow bool, stdout, stderr, unit string) (name string, args []string) {
	const recentLines = "200"
	switch goos {
	case "darwin":
		if follow {
			// -F keeps following across log rotation / re-creation.
			args = append(args, "-F")
		} else {
			args = append(args, "-n", recentLines)
		}
		args = append(args, stdout, stderr)
		return "tail", args
	case "linux":
		args = []string{"--user", "-u", unit, "--no-pager"}
		if follow {
			args = append(args, "-f")
		} else {
			args = append(args, "-n", recentLines)
		}
		return "journalctl", args
	}
	return "", nil
}

var serveRunCmd = &cobra.Command{
	Use:    "run",
	Short:  "Run the router daemon (called by launchd/systemd)",
	Hidden: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runRouter()
	},
}

func runRouter() error {
	uc := config.LoadUserConfig("")
	port := uc.RouterPort()
	domain, err := uc.ValidatedRouterDomain()
	if err != nil {
		return err
	}
	service.WriteRouterVersion(Version)
	reg := registry.New("")
	router := proxy.NewRouter(port, reg).
		WithBaseDomain(domain).
		WithVersion(Version).
		WithAliases(func() map[string]int { return config.LoadUserConfig("").RouterAliases() }).
		WithAliases(projectAliases(reg))
	if proxy.IsCAInstalled() {
		router.WithTLS()
	}
	return router.Run()
}

// projectAliases returns an AliasSource that merges aliases from all
// registered worktrees' project configs.
func projectAliases(reg *registry.Registry) proxy.AliasSource {
	return func() map[string]int {
		allocs := reg.Allocations()
		seen := make(map[string]bool)
		merged := make(map[string]int)
		for _, a := range allocs {
			wt, _ := a["worktree"].(string)
			if wt == "" || seen[wt] {
				continue
			}
			seen[wt] = true
			pc := config.LoadProjectConfigReadOnly(wt)
			for name, port := range pc.Aliases() {
				merged[name] = port
			}
		}
		return merged
	}
}

// formatPortForwardStatus returns the single-line "Port forwarding: ..."
// string used by `gtl serve status`. Distinct from the doctor's check —
// status is for at-a-glance reading, doctor is for diagnosis. Both pull
// from the same kernel-level CheckPortForward.
//
// Important: never report "pf disabled" or "rule missing" unless we
// actually read the relevant state. Without sudo on modern macOS, both
// `pfctl -s info` and `pfctl -s nat` may error — silently treating those
// failures as "disabled/missing" is the bug this helper exists to avoid.
func formatPortForwardStatus(st service.PortForwardStatus, routerPort int) string {
	switch {
	case st.ConfReverted:
		return "Port forwarding: ⚠ pf.conf lost the treeline lines (macOS updates revert this file) — run 'gtl serve reload-pf' to repair"
	case !st.ConfiguredOnDisk:
		return "Port forwarding: not configured"
	case st.PfStateKnown && !st.PfEnabled:
		return "Port forwarding: ⚠ configured but pf is disabled (run 'gtl serve reload-pf')"
	case !st.PfStateKnown && !st.KernelStateKnown:
		return fmt.Sprintf("Port forwarding: configured (443 → %d, run with sudo or 'gtl doctor' for kernel-state verification)", routerPort)
	case !st.KernelStateKnown:
		return fmt.Sprintf("Port forwarding: configured (443 → %d, kernel ruleset not readable without sudo)", routerPort)
	case !st.LoadedInKernel:
		return "Port forwarding: ⚠ pf.conf has the rule but the kernel ruleset doesn't (run 'gtl serve reload-pf')"
	default:
		return fmt.Sprintf("Port forwarding: active (443 → %d)", routerPort)
	}
}

// warnRouterVersionMismatch prints a warning if the running router was started
// by a different version of the CLI.
func warnRouterVersionMismatch() {
	running := service.RunningRouterVersion()
	if running == "" || running == Version {
		return
	}
	fmt.Fprintln(os.Stderr, style.Warnf("Router is running %s but CLI is %s.", running, Version))
	fmt.Fprintln(os.Stderr, style.Dimf("  Run 'gtl serve install' to update the router."))
}

var serveReloadPFCmd = &cobra.Command{
	Use:   "reload-pf",
	Short: "Reload port-forwarding rules into the running kernel",
	Long: `Re-applies the port-forwarding rules from /etc/pf.conf into pf's running
ruleset, repairing pf.conf first if it no longer references the treeline
anchor (macOS updates revert /etc/pf.conf to the stock file, which silently
removes our lines). Useful whenever port 443 is not reachable while the
router is otherwise healthy.

Requires sudo on macOS.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
			return cliErr(cmd, &CliError{
				Message: fmt.Sprintf("gtl serve reload-pf requires macOS or Linux (detected %s).", runtime.GOOS),
			})
		}
		fmt.Println(style.Actionf("Reloading pf rules..."))
		if err := service.ReloadPortForward(); err != nil {
			return cliErr(cmd, &CliError{
				Message: fmt.Sprintf("Could not reload pf: %v", err),
				Hint:    "Run 'gtl serve install' for a full reset.",
			})
		}
		fmt.Println(style.Dimf("pf rules reloaded."))
		return nil
	},
}

var serveAliasRemove bool

var serveAliasCmd = &cobra.Command{
	Use:   "alias [name] [port]",
	Short: "Manage static alias routes",
	Long: `Add, remove, or list static subdomain aliases.

Aliases let you route non-gtl services through the router:
  gtl serve alias redis-ui 8081    → redis-ui.{domain}:8081
  gtl serve alias redis-ui         → detect port from current directory
  gtl serve alias --remove redis-ui
  gtl serve alias                  → list all aliases`,
	Args: cobra.MaximumNArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		uc := config.LoadUserConfig("")

		if len(args) == 0 {
			if serveAliasRemove {
				return cliErr(cmd, &CliError{
					Message: "Missing alias name.",
					Hint:    "Usage: gtl serve alias --remove <name>",
				})
			}
			aliases := uc.RouterAliases()
			if len(aliases) == 0 {
				fmt.Println("No aliases configured.")
				return nil
			}
			fmt.Println("User aliases:")
			for name, port := range aliases {
				fmt.Printf("  %s → :%d\n", name, port)
			}
			return nil
		}

		name := strings.ToLower(args[0])
		if serveAliasRemove {
			aliases, _ := config.Dig(uc.Data, "router", "aliases").(map[string]any)
			if aliases == nil {
				return cliErr(cmd, &CliError{
					Message: fmt.Sprintf("Alias %q not found.", name),
					Hint:    "Run 'gtl serve alias' to list existing aliases.",
				})
			}
			key, exists := findAliasKey(aliases, name)
			if !exists {
				return cliErr(cmd, &CliError{
					Message: fmt.Sprintf("Alias %q not found.", name),
					Hint:    "Run 'gtl serve alias' to list existing aliases.",
				})
			}
			delete(aliases, key)
			if err := uc.Save(); err != nil {
				return fmt.Errorf("failed to save config: %w", err)
			}
			fmt.Printf("Removed alias %q.\n", name)
			return nil
		}

		if err := proxy.ValidateAliasName(name); err != nil {
			return cliErr(cmd, &CliError{
				Message: err.Error(),
				Hint:    "Alias names become subdomains, e.g. 'gtl serve alias redis-ui 8081'.",
			})
		}

		var port int
		if len(args) >= 2 {
			var err error
			port, err = strconv.Atoi(args[1])
			if err != nil || port < 1 || port > 65535 {
				return cliErr(cmd, errInvalidPort(args[1]))
			}
		} else {
			detected, err := detectAliasPort()
			if err != nil {
				return cliErr(cmd, err)
			}
			port = detected
		}

		aliases, _ := config.Dig(uc.Data, "router", "aliases").(map[string]any)
		for key := range aliases {
			if strings.ToLower(key) == name {
				delete(aliases, key)
			}
		}
		uc.Set("router.aliases."+name, float64(port))
		if err := uc.Save(); err != nil {
			return fmt.Errorf("failed to save config: %w", err)
		}
		fmt.Printf("Alias %s.%s → :%d\n", name, uc.RouterDomain(), port)
		fmt.Println("The router will pick this up on next refresh (~5s).")
		return nil
	},
}

func findAliasKey(aliases map[string]any, name string) (string, bool) {
	if _, exists := aliases[name]; exists {
		return name, true
	}
	for key := range aliases {
		if strings.ToLower(key) == name {
			return key, true
		}
	}
	return "", false
}

// detectAliasPort resolves the port for the current directory's allocation.
// If the allocation has multiple ports, the user is prompted to choose.
func detectAliasPort() (int, error) {
	absPath, err := os.Getwd()
	if err != nil {
		return 0, &CliError{
			Message: "Could not determine current directory.",
			Hint:    "Usage: gtl serve alias <name> <port>",
		}
	}
	return detectAliasPortFrom(absPath, registry.New(""), nil)
}

// detectAliasPortFrom is the testable core. reader overrides stdin for the
// multi-port prompt; pass nil for real interactive use.
func detectAliasPortFrom(absPath string, reg *registry.Registry, reader io.Reader) (int, error) {
	alloc := reg.Find(absPath)
	if alloc == nil {
		return 0, &CliError{
			Message: "No port found for this directory.",
			Hint:    "Run 'gtl setup' to allocate a port, or specify one explicitly:\n  gtl serve alias <name> <port>",
		}
	}

	ports := registry.ExtractPorts(alloc)
	if len(ports) == 0 {
		return 0, &CliError{
			Message: "Allocation exists but has no ports assigned.",
			Hint:    "Run 'gtl start' to assign a port, or specify one explicitly:\n  gtl serve alias <name> <port>",
		}
	}

	if len(ports) == 1 {
		return ports[0], nil
	}

	options := make([]string, len(ports))
	for i, p := range ports {
		options[i] = strconv.Itoa(p)
	}
	idx := confirm.Select("Multiple ports allocated — which one?", options, 0, reader)
	return ports[idx], nil
}

var serveHostsCmd = &cobra.Command{
	Use:   "hosts",
	Short: "Manage /etc/hosts entries for Safari support (macOS)",
	Long: `Safari on macOS does not resolve *.localhost subdomains without /etc/hosts
entries. These commands add and remove managed entries so Safari works
with the gtl router.

Other browsers (Chrome, Firefox, Arc) resolve *.localhost natively.`,
}

var serveHostsSyncCmd = &cobra.Command{
	Use:   "sync",
	Short: "Add /etc/hosts entries for all active routes",
	RunE: func(cmd *cobra.Command, args []string) error {
		uc := config.LoadUserConfig("")
		domain, err := uc.ValidatedRouterDomain()
		if err != nil {
			return err
		}
		if runtime.GOOS != "darwin" && domain == "localhost" {
			fmt.Println("Hosts sync is macOS-only (*.localhost resolves natively on Linux).")
			return nil
		}
		// routeHostnames reads an unreadable registry as no routes, which
		// would now remove every managed entry.
		if _, err := registry.New("").ReleasePreflight(); err != nil {
			return fmt.Errorf("hosts sync failed: %w", err)
		}
		return syncRouteHosts(routeHostnames(domain), service.SyncHosts)
	},
}

// syncRouteHosts also syncs an empty route list, so the entry a release left
// behind for the last worktree is removed. Without a managed block that is a
// no-op and asks for no privilege.
func syncRouteHosts(hostnames []string, sync func([]string) error) error {
	if err := sync(hostnames); err != nil {
		return fmt.Errorf("hosts sync failed: %w", err)
	}
	if len(hostnames) == 0 {
		fmt.Println("No active routes to sync.")
		return nil
	}
	fmt.Printf("Synced %d host(s) to /etc/hosts.\n", len(hostnames))
	return nil
}

var serveHostsCleanCmd = &cobra.Command{
	Use:   "clean",
	Short: "Remove all git-treeline entries from /etc/hosts",
	RunE: func(cmd *cobra.Command, args []string) error {
		if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
			fmt.Println("Nothing to clean (hosts sync is macOS/Linux only).")
			return nil
		}
		if err := service.CleanHosts(); err != nil {
			return fmt.Errorf("hosts clean failed: %w", err)
		}
		fmt.Println("Removed git-treeline entries from /etc/hosts.")
		return nil
	},
}

func sortedRouteKeys(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
