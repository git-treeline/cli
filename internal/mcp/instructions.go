package mcp

// Instructions is returned in the initialize result so the agent gets gtl's
// lifecycle rules from the binary that will act on them. Keep it within 15
// lines and 2,000 characters. Backticks mark only tool names and `gtl ...`
// commands; tests check every one of them exists in this binary.
const Instructions = "git-treeline (gtl) manages this worktree when its root has a .treeline.yml: it owns the worktree's ports, databases, env file and dev server.\n" +
	"- Discover, never guess (and don't assume port 3000): tools `port`, `status`, `env`, `db_name`, `routes`, or `gtl port`, `gtl env --json`, `gtl db name`.\n" +
	"- Dev server: tools `start`, `stop`, `restart`, or `gtl start --await`, `gtl stop`, `gtl restart`. Only stop or restart a server you started.\n" +
	"- Never create or drop databases by hand (createdb, dropdb, DROP DATABASE, db:create, db:drop). Rebuild this worktree's database with `gtl db reset`. Test databases are dropped when the worktree is released; the test framework preparing its own test database is fine.\n" +
	"- Leave PARALLEL_WORKERS and the other env lines gtl manages alone; `gtl env --json` lists them under treeline_managed.\n" +
	"- Run tests the project's normal way. The machine's test worker cap applies; don't override it.\n" +
	"- Finished with the worktree: `gtl release` (`gtl release --remove-worktree` also deletes the directory). Never git worktree remove or rm -rf a gtl worktree.\n" +
	"- Something looks wrong: run the `doctor` tool or `gtl doctor` before any manual fix."
