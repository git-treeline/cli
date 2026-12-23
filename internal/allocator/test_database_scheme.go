package allocator

import (
	"errors"
	"regexp"
	"strings"

	"github.com/git-treeline/cli/internal/config"
	"github.com/git-treeline/cli/internal/format"
)

// TestDatabaseScheme recognises the names this project's gtl configuration
// gives a worktree allocation's databases, so test databases can be
// identified positively. Release and prune both go through it: a test
// database is only ever dropped because its name is the scheme's test name
// for a worktree, never merely because nothing claims it.
//
// With database.name "{template}_{worktree}" and a test extra
// "{database}_test", a name like <template>_fix_flaky_test reads two ways:
// the test database of worktree fix_flaky, and the development database of
// worktree fix_flaky_test. The scheme reports both readings so callers can
// refuse whenever the development reading belongs to someone.
type TestDatabaseScheme struct {
	test      []*regexp.Regexp
	primary   *regexp.Regexp
	protected []string
	reserved  map[string]bool
}

// slugGroup matches a worktree name as sanitizeIdentifier leaves it.
const slugGroup = `([A-Za-z0-9]+(?:_[A-Za-z0-9]+)*)`

// reservedSlugs are never read as worktree slugs: a name like
// <template>_development_test is the main checkout's, not a worktree's.
var reservedSlugs = []string{"development", "test", "production", "staging"}

// ErrNoTestScheme means the project declares no test database a worktree
// allocation would get, so nothing can be identified for it.
var ErrNoTestScheme = errors.New("the project declares no per-worktree test database (database.extra.test)")

// NewTestDatabaseScheme builds the scheme from the project's database.name
// and its test extras. mainWorktreeName is the main checkout's folder name.
func NewTestDatabaseScheme(pc *config.ProjectConfig, mainWorktreeName string) (*TestDatabaseScheme, error) {
	template := pc.DatabaseTemplate()
	if template == "" {
		return nil, errors.New("the project has no database template")
	}
	s := &TestDatabaseScheme{reserved: map[string]bool{}}
	mainSlug := sanitizeIdentifier(mainWorktreeName)
	for _, slug := range append(reservedSlugs, mainSlug) {
		if slug != "" {
			s.reserved[slug] = true
		}
	}
	// The main checkout's own names: what allocation gives it (the template
	// and its extras), its test databases, and the bare base a framework
	// derives (bonnie_development → bonnie_test).
	s.protected = append(s.protected, ExpectedDatabases(pc, mainWorktreeName, true)...)
	base := strings.TrimSuffix(template, "_development")
	s.protected = append(s.protected, template, base, base+"_test", template+"_test", pc.Project()+"_test")

	primary := strings.NewReplacer("{template}", template, "{project}", pc.Project()).Replace(pc.DatabasePatterns()[0])
	s.primary = schemeRegexp(primary)
	if s.primary == nil {
		// One development database for every worktree: it is shared.
		s.protected = append(s.protected, sanitizeIdentifier(primary))
	}
	for _, extra := range pc.DatabaseExtras() {
		if !format.IsTestExtraKey(extra.Key) {
			continue
		}
		full := strings.NewReplacer("{database}", primary, "{database.name}", primary).Replace(extra.Pattern)
		full = strings.NewReplacer("{template}", template, "{project}", pc.Project()).Replace(full)
		if re := schemeRegexp(full); re != nil && full != primary {
			s.test = append(s.test, re)
		}
	}
	if len(s.test) == 0 {
		return nil, ErrNoTestScheme
	}
	return s, nil
}

// schemeRegexp turns a rendered pattern whose only token left is {worktree}
// into an anchored regexp with one group per {worktree}. A pattern without
// {worktree} names one database for every worktree, so it identifies none.
func schemeRegexp(pattern string) *regexp.Regexp {
	literals := strings.Split(pattern, "{worktree}")
	if len(literals) < 2 {
		return nil
	}
	var b strings.Builder
	b.WriteString("^")
	for i, literal := range literals {
		literal = collapseRe.ReplaceAllString(sanitizeRe.ReplaceAllString(literal, "_"), "_")
		if i == 0 {
			literal = strings.TrimLeft(literal, "_")
		}
		if i == len(literals)-1 {
			literal = strings.TrimRight(literal, "_")
		}
		b.WriteString(regexp.QuoteMeta(literal))
		if i < len(literals)-1 {
			b.WriteString(slugGroup)
		}
	}
	b.WriteString("$")
	return regexp.MustCompile(b.String())
}

var workerSuffixRe = regexp.MustCompile(`[_-][0-9]+$`)

// forms are db itself and every base it may be a worker copy of: without a
// separated worker suffix (_<n>, -<n>), and without each trailing run of
// digits parallel_tests may have appended (<n> >= 2, no separator). A name
// like x_8f942 reads as x_8f942 itself and as a copy of x_8f94, x_8f9 and
// x_8f; callers keep a database when any of its readings is owned.
func forms(db string) []string {
	out := []string{db}
	if base := workerSuffixRe.ReplaceAllString(db, ""); base != db {
		out = append(out, base)
	}
	for i := len(db) - 1; i > 0 && db[i] >= '0' && db[i] <= '9'; i-- {
		if base := db[:i]; format.IsParallelTestsSuffix(db[i:]) && !strings.HasSuffix(base, "_") && !strings.HasSuffix(base, "-") {
			out = append(out, base)
		}
	}
	return out
}

func readings(patterns []*regexp.Regexp, names []string) []string {
	var slugs []string
	for _, re := range patterns {
		if re == nil {
			continue
		}
		for _, name := range names {
			m := re.FindStringSubmatch(name)
			if m == nil {
				continue
			}
			consistent := true
			for _, g := range m[2:] {
				consistent = consistent && g == m[1]
			}
			if consistent {
				slugs = append(slugs, m[1])
			}
		}
	}
	return slugs
}

// Slugs returns every worktree slug db can be read as under the scheme's
// test names: as a test database itself, or as a worker copy of one. nil
// means db is not a scheme test name.
func (s *TestDatabaseScheme) Slugs(db string) []string { return readings(s.test, forms(db)) }

// DevSlugs returns every worktree slug db (or its base without a worker
// suffix) can be read as under database.name: the worktrees whose
// development database it may be.
func (s *TestDatabaseScheme) DevSlugs(db string) []string {
	return readings([]*regexp.Regexp{s.primary}, forms(db))
}

func (s *TestDatabaseScheme) isProtected(db string, keep map[string]bool) bool {
	for _, name := range s.protected {
		if format.IsWorkerCopyOf(db, name) {
			return true
		}
	}
	if keep[db] {
		return true
	}
	for name := range keep {
		if format.IsWorkerCopyOf(db, name) {
			return true
		}
	}
	return false
}

// OwnedDevDatabase reports whether db may be the development database (or a
// copy of one) of a worktree that exists: a slug in owned, or the main
// checkout's.
func (s *TestDatabaseScheme) OwnedDevDatabase(db string, owned map[string]bool) bool {
	for _, slug := range s.DevSlugs(db) {
		if owned[slug] || s.reserved[slug] {
			return true
		}
	}
	return false
}

// Claims reports whether db belongs to this project's living worktrees or
// main checkout in a way that forbids another project dropping it.
func (s *TestDatabaseScheme) Claims(db string, owned, keep map[string]bool) bool {
	if s.isProtected(db, keep) || s.OwnedDevDatabase(db, owned) {
		return true
	}
	for _, slug := range s.Slugs(db) {
		if owned[slug] || s.reserved[slug] {
			return true
		}
	}
	return false
}

// OwnTestName reports whether name, recorded as a test database of the
// worktree with this slug, is that worktree's alone: the scheme's test name
// for exactly this slug, not its primary database, and not one of the main
// checkout's names. Release drops nothing else, so it agrees with prune.
func (s *TestDatabaseScheme) OwnTestName(name, slug, primary string) bool {
	if slug == "" || name == primary || s.reserved[slug] || s.isProtected(name, nil) {
		return false
	}
	for _, got := range readings(s.test, []string{name}) {
		if got == slug {
			return true
		}
	}
	return false
}

// ReleaseGuard is what a release of the worktree with this slug may drop:
// its own scheme test names, minus any target that may be the development
// database of a worktree that exists (owned) or of the main checkout.
type ReleaseGuard struct {
	scheme        *TestDatabaseScheme
	slug, primary string
	owned         map[string]bool
}

// ReleaseGuard returns the guard for releasing the worktree with this slug,
// whose primary database is primary.
func (s *TestDatabaseScheme) ReleaseGuard(slug, primary string, owned map[string]bool) ReleaseGuard {
	return ReleaseGuard{scheme: s, slug: slug, primary: primary, owned: owned}
}

// RefuseName implements format.TestDropGuard.
func (g ReleaseGuard) RefuseName(name string) string {
	if !g.scheme.OwnTestName(name, g.slug, g.primary) {
		return "it is not this worktree's own test database under the project's naming scheme"
	}
	return ""
}

// RefuseTarget implements format.TestDropGuard. A worker copy is refused
// when it also reads as the test database (or a copy of one) of another
// worktree that exists, or of the main checkout: x_swift_ridge2 is a copy of
// swift-ridge's x_swift_ridge, but also worktree swift-ridge2's own name.
func (g ReleaseGuard) RefuseTarget(db string) string {
	if g.scheme.OwnedDevDatabase(db, g.owned) {
		return "its name is also another worktree's development database name"
	}
	if g.scheme.isProtected(db, nil) {
		return "its name is also one of the main checkout's databases"
	}
	if g.scheme.OwnTestName(db, g.slug, g.primary) {
		return ""
	}
	for _, slug := range g.scheme.Slugs(db) {
		if slug != g.slug && (g.owned[slug] || g.scheme.reserved[slug]) {
			return "its name is also another worktree's test database name"
		}
	}
	return ""
}

// Verdict is how prune classifies one database.
type Verdict int

const (
	// NotCandidate: never listed.
	NotCandidate Verdict = iota
	// Orphan: a test database (or copy) of a worktree that no longer exists.
	Orphan
	// Ambiguous: also reads as the development database of a worktree that
	// no longer exists, which may hold work; dropped only on request.
	Ambiguous
)

// Classify decides whether db is a leftover test database. It must follow
// the scheme's test names, no reading of it as a test or development
// database may belong to a current worktree (owned) or the main checkout,
// and it must not be a main-checkout database or kept by a live allocation
// (nor a worker copy of either).
func (s *TestDatabaseScheme) Classify(db string, owned, keep map[string]bool) Verdict {
	slugs := s.Slugs(db)
	if len(slugs) == 0 {
		return NotCandidate
	}
	for _, slug := range slugs {
		if owned[slug] || s.reserved[slug] {
			return NotCandidate
		}
	}
	if s.isProtected(db, keep) || s.OwnedDevDatabase(db, owned) {
		return NotCandidate
	}
	if len(s.DevSlugs(db)) > 0 {
		return Ambiguous
	}
	return Orphan
}

// WorktreeSlug is the slug a worktree folder name becomes in database names.
func WorktreeSlug(name string) string { return sanitizeIdentifier(name) }
