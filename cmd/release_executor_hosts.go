package cmd

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"

	"github.com/git-treeline/cli/internal/proxy"
	"github.com/git-treeline/cli/internal/registry"
	"github.com/git-treeline/cli/internal/service"
)

// Domain is supplied by the caller's validated configuration. This adapter
// never loads or migrates config and never elevates privileges. A hosts entry
// it cannot remove is a harmless leftover that the next hosts sync, which
// rebuilds the whole managed block from the registry, drops; it completes the
// phase and reports the note code to Leftover.
type releaseHostsAdapter struct {
	Registry *registry.Registry
	Domain   string
	Read     func() (service.ManagedHostsSnapshot, error)
	Write    func(service.ManagedHostsSnapshot, []string) error
	Leftover func(note string)
}

func (a releaseHostsAdapter) Run(ctx context.Context, op registry.ReleaseOperation) registry.PhaseResult {
	blocked := registry.PhaseResult{State: "blocked", Code: "failed"}
	unknown := registry.PhaseResult{State: "uncertain", Code: "unknown"}
	complete := registry.PhaseResult{State: "completed", Code: "ok"}
	if a.Registry == nil || ctx.Err() != nil {
		return blocked
	}
	current, err := a.Registry.GetRelease(op.OperationID)
	if err != nil || current == nil || !reflect.DeepEqual(*current, op) || op.Snapshot == nil {
		return blocked
	}
	retired, started := false, false
	for _, phase := range op.Phases {
		if phase.Name == registry.PhaseAllocation {
			retired = phase.State == "completed"
		}
		if phase.Name == registry.PhaseHosts {
			started = phase.State == "started"
		}
	}
	if !retired || !started {
		return blocked
	}
	if op.Snapshot.Project == "" {
		return complete
	}
	leave := func(note string) registry.PhaseResult {
		if a.Leftover != nil {
			a.Leftover(note)
		}
		return complete
	}
	domain := strings.ToLower(a.Domain)
	if !releaseHostsDomainValid(domain) {
		return leave(noteManagedHosts)
	}
	read := a.Read
	if read == nil {
		read = func() (service.ManagedHostsSnapshot, error) { return service.ReadManagedHostsStrict("") }
	}
	snapshot, err := read()
	if err != nil {
		return leave(noteManagedHosts)
	}
	managed := normalizedReleaseHosts(snapshot.Hostnames())
	released := strings.ToLower(proxy.RouteKey(op.Snapshot.Project, op.Snapshot.Branch) + "." + domain)
	if !slices.Contains(managed, released) {
		return complete
	}
	desired, err := a.desired(domain)
	if err != nil {
		return leave(noteManagedHosts)
	}
	if slices.Equal(managed, desired) {
		return complete
	}
	if ctx.Err() != nil {
		return blocked
	}
	write := a.Write
	if write == nil {
		write = service.SyncManagedHostsNoninteractive
	}
	switch err := write(snapshot, append([]string(nil), desired...)); {
	case errors.Is(err, service.ErrHostsUncertain):
		// The write began and its result is unknown, so the hosts file itself
		// may be damaged. Every other error precedes the write.
		return unknown
	case errors.Is(err, service.ErrHostsPrivilegeRequired):
		return leave(noteHostsPrivilege)
	case err != nil:
		return leave(noteManagedHosts)
	}
	verified, err := read()
	if err != nil || !slices.Equal(normalizedReleaseHosts(verified.Hostnames()), desired) {
		return leave(noteManagedHosts)
	}
	return complete
}

func (a releaseHostsAdapter) desired(domain string) ([]string, error) {
	allocs, err := a.Registry.ReleasePreflight()
	if err != nil {
		return nil, err
	}
	var hosts []string
	for _, alloc := range allocs {
		project, projectOK := alloc["project"].(string)
		branch, branchOK := alloc["branch"].(string)
		_, hasProject := alloc["project"]
		_, hasBranch := alloc["branch"]
		if hasProject && !projectOK || hasBranch && !branchOK {
			return nil, errors.New("invalid routing allocation")
		}
		if project == "" {
			continue
		}
		host := strings.ToLower(proxy.RouteKey(project, branch) + "." + domain)
		if !releaseHostsDomainValid(host) {
			return nil, errors.New("invalid route hostname")
		}
		hosts = append(hosts, host)
	}
	return normalizedReleaseHosts(hosts), nil
}

func releaseHostsDomainValid(domain string) bool {
	if len(domain) > 253 {
		return false
	}
	for _, label := range strings.Split(domain, ".") {
		if proxy.ValidateAliasName(label) != nil {
			return false
		}
	}
	return true
}

func normalizedReleaseHosts(hosts []string) []string {
	for i := range hosts {
		hosts[i] = strings.ToLower(hosts[i])
	}
	slices.Sort(hosts)
	return slices.Compact(hosts)
}
