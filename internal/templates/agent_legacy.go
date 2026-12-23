package templates

import (
	"fmt"
	"regexp"
	"strings"
)

// The unmarked "## Git Treeline" section gtl wrote before markers (through
// 0.63.0). It is frozen here, port hints included, so refresh can recognise
// it byte for byte however the live templates change later. Never edit it.

var legacyEnvTargetLine = regexp.MustCompile("(?m)^- Allocated env vars: .* in `([^`\n]*)`$")

// legacyFrameworks are the frameworks whose legacy output differs; any other
// framework renders like "other".
var legacyFrameworks = []string{"nextjs", "vite", "rails", "phoenix", "node", "django", "other"}

// isReleasedLegacySection reports whether section (header through its last
// non-newline byte) is exactly what a released gtl wrote for some repo. The
// env file is read back from the section; every other input is enumerated.
func isReleasedLegacySection(section string) bool {
	m := legacyEnvTargetLine.FindStringSubmatch(section)
	if m == nil {
		return false
	}
	for _, fw := range legacyFrameworks {
		for _, prisma := range []bool{false, true} {
			for _, redis := range []bool{false, true} {
				candidate := agentSectionHeader + "\n\n" + legacyAgentContentV0(fw, prisma, redis, m[1])
				if section == strings.TrimRight(candidate, "\n") {
					return true
				}
			}
		}
	}
	return false
}

func legacyAgentContentV0(framework string, hasPrisma, hasRedis bool, envTarget string) string {
	var b strings.Builder
	b.WriteString("This project uses git-treeline for port and resource allocation.\n")
	b.WriteString("**Do not assume port 3000.** Ports are dynamically allocated per worktree.\n\n")
	b.WriteString("- After creating a worktree, run `gtl setup .` to allocate ports and configure the environment.\n")
	b.WriteString("- Get the allocated port: `gtl port`\n")
	b.WriteString("- Full allocation details: `gtl status --json`\n")
	b.WriteString("- Check if services are running: `gtl status --check`\n")

	envVars := []string{"PORT"}
	switch framework {
	case "nextjs":
		if hasPrisma {
			envVars = append(envVars, "DATABASE_URL")
		}
	case "rails":
		envVars = append(envVars, "DATABASE_NAME")
		if hasRedis {
			envVars = append(envVars, "REDIS_URL")
		}
	}

	fmt.Fprintf(&b, "- Allocated env vars: %s in `%s`\n", strings.Join(envVars, ", "), envTarget)
	b.WriteString("- Inspect the env file: `gtl env` (add `--json` for structured output)\n")
	b.WriteString("- Start and wait for readiness: `gtl start --await`\n")
	b.WriteString("- Resolve another project's URL: `gtl resolve <project> --json`\n")

	if hint := legacyPortHintV0[framework]; hint != "" {
		b.WriteString("\n### Port wiring\n\n")
		b.WriteString(hint)
		b.WriteString("\n")
	}

	return b.String()
}

var legacyPortHintV0 = map[string]string{
	"nextjs": `Next.js reads PORT from the environment but not from .env files for the dev server.
Use {port} in your start command:

  commands:
    start: npm run dev -- --port {port}`,
	"vite": `Vite ignores the PORT env var for the dev server.
Use {port} in your start command (gtl init does this automatically):

  commands:
    start: npx vite --port {port} --host 127.0.0.1`,
	"node": `Ensure your server reads the allocated port from the environment:

  const port = process.env.PORT || 3000;
  app.listen(port);`,
	"phoenix": `Phoenix doesn't read PORT by default. Wire it up in config/dev.exs:

  config :myapp, MyAppWeb.Endpoint,
    http: [ip: {127, 0, 0, 1}, port: String.to_integer(System.get_env("PORT") || "4000")]

The generated start command sets PORT for you (PORT={port} mix phx.server).`,
	"django": `Use {port} in your start command for the allocated port:

  commands:
    start: python manage.py runserver 127.0.0.1:{port}`,
}
