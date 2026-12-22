package allocator

import (
	"errors"
	"regexp"
	"strings"

	"github.com/git-treeline/cli/internal/config"
	"github.com/git-treeline/cli/internal/format"
)

// TestDatabaseScheme recognises the names this project's gtl configuration
// gives a worktree allocation's test databases, so leftovers can be
// identified positively: a database is only ever a candidate because its name
// follows the scheme and its worktree slug is owned by no current worktree,
// never merely because nothing claims it.
type TestDatabaseScheme struct {
	patterns  []*regexp.Regexp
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
	for _, slug := range append(reservedSlugs, sanitizeIdentifier(mainWorktreeName)) {
		if slug != "" {
			s.reserved[slug] = true
		}
	}
	// The main checkout's own names: the template, its test databases, and
	// the bare base a framework derives (bonnie_development → bonnie_test).
	s.protected = []string{template}
	base := strings.TrimSuffix(template, "_development")
	s.protected = append(s.protected, base, base+"_test", template+"_test", pc.Project()+"_test")

	primary := pc.DatabasePatterns()[0]
	for _, extra := range pc.DatabaseExtras() {
		if !format.IsTestExtraKey(extra.Key) {
			continue
		}
		s.protected = append(s.protected, sanitizeIdentifier(strings.NewReplacer(
			"{database}", template, "{database.name}", template,
			"{template}", template, "{worktree}", sanitizeIdentifier(mainWorktreeName), "{project}", pc.Project(),
		).Replace(extra.Pattern)))
		full := strings.NewReplacer("{database}", primary, "{database.name}", primary).Replace(extra.Pattern)
		full = strings.NewReplacer("{template}", template, "{project}", pc.Project()).Replace(full)
		if re := schemeRegexp(full); re != nil {
			s.patterns = append(s.patterns, re)
		}
	}
	if len(s.patterns) == 0 {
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

// Slugs returns every worktree slug db can be read as under the scheme: as a
// test database itself, or as a worker copy of one. nil means db does not
// follow the scheme.
func (s *TestDatabaseScheme) Slugs(db string) []string {
	forms := []string{db}
	if base := workerSuffixRe.ReplaceAllString(db, ""); base != db {
		forms = append(forms, base)
	}
	var slugs []string
	for _, re := range s.patterns {
		for _, form := range forms {
			m := re.FindStringSubmatch(form)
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

// Orphan reports whether db is a leftover test database: it follows the
// scheme, every slug it can be read as is owned by no current worktree, and
// it is neither a main-checkout database nor kept by a live allocation (nor a
// worker copy of either).
func (s *TestDatabaseScheme) Orphan(db string, owned, keep map[string]bool) bool {
	slugs := s.Slugs(db)
	if len(slugs) == 0 {
		return false
	}
	for _, slug := range slugs {
		if owned[slug] || s.reserved[slug] {
			return false
		}
	}
	for _, name := range s.protected {
		if format.IsWorkerCopyOf(db, name) {
			return false
		}
	}
	for name := range keep {
		if format.IsWorkerCopyOf(db, name) {
			return false
		}
	}
	return true
}

// WorktreeSlug is the slug a worktree folder name becomes in database names.
func WorktreeSlug(name string) string { return sanitizeIdentifier(name) }
