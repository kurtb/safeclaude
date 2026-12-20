package inventory

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/kurtb/safeclaude/vm/internal/incus"
)

// Clean previews or removes the current local project's SafeClaude resources.
func Clean(ctx context.Context, cli incus.Client, apply bool, stdout, stderr io.Writer) error {
	s := server{cli: cli, stderr: stderr}
	project, err := s.project(ctx)
	if err != nil {
		return err
	}
	vms, networks, err := s.list(ctx, project, "")
	if err != nil {
		return err
	}
	vms = slices.DeleteFunc(vms, func(vm instance) bool {
		return vm.Project != "" && vm.Project != project
	})
	bridges, err := removableBridges(project, vms, networks)
	if err != nil {
		return err
	}

	var preview strings.Builder
	fmt.Fprintf(&preview, "SafeClaude cleanup in local:%s\n", project)
	for _, vm := range vms {
		fmt.Fprintf(&preview, "  VM %s (including all snapshots)\n", vm.Name)
	}
	for _, n := range bridges {
		fmt.Fprintf(&preview, "  bridge %s\n", n.Name)
	}
	if len(vms)+len(bridges) == 0 {
		preview.WriteString("No SafeClaude resources to remove.\n")
	} else if !apply {
		preview.WriteString("Preview only. Run devvm clean --yes to permanently delete these resources.\n")
	}
	if _, err := io.WriteString(stdout, preview.String()); err != nil || !apply {
		return err
	}

	for _, vm := range vms {
		if err := s.deleteVM(ctx, project, vm, stdout); err != nil {
			return err
		}
	}
	for _, n := range bridges {
		if err := s.deleteBridge(ctx, n, stdout); err != nil {
			return err
		}
	}
	return nil
}

// Incus can return null for an unused bridge. Require the used_by field
// before treating any bridge as unused.
func (n network) users() ([]string, error) {
	var users []string
	if err := json.Unmarshal(n.UsedBy, &users); err != nil {
		return nil, fmt.Errorf("read bridge %s users: %w", n.Name, err)
	}
	return users, nil
}

func removableBridges(project string, vms []instance, networks map[string]network) ([]network, error) {
	refs := make(map[string]bool)
	links := make(map[string]string)
	for _, vm := range vms {
		ref := "/1.0/instances/" + vm.Name
		refs[ref+projectParam(project)] = true
		if project == "default" {
			refs[ref] = true
		}
		links[vm.Name] = vm.Devices["eth0"].Network
	}

	var bridges []network
	for _, n := range networks {
		owner := n.owner()
		if owner == "" {
			continue
		}
		if n.Project == "" {
			return nil, fmt.Errorf("missing Incus project for bridge %s", n.Name)
		}
		// With features.networks=false the project inherits default's bridges.
		// Only the owning VM can establish a link to an inherited bridge.
		inherited := n.Project == "default" && links[owner] == n.Name
		if n.Project != project && !inherited {
			continue
		}
		users, err := n.users()
		if err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(users, func(ref string) bool { return !refs[ref] }) {
			bridges = append(bridges, n)
		}
	}
	slices.SortFunc(bridges, func(a, b network) int { return strings.Compare(a.Name, b.Name) })
	return bridges, nil
}

func (s server) deleteVM(ctx context.Context, project string, vm instance, stdout io.Writer) error {
	var current instance
	if err := s.query(ctx, "/instances/"+vm.Name+projectParam(project), &current); err != nil {
		return err
	}
	name := vm.Devices["eth0"].Network
	var n network
	if err := s.query(ctx, "/networks/"+name+projectParam(project), &n); err != nil {
		return err
	}
	if current.Name != vm.Name || (current.Project != "" && current.Project != project) ||
		n.Name != name || !current.uses(n) ||
		vm.CreatedAt == "" || current.CreatedAt != vm.CreatedAt ||
		vm.Config == nil || current.Config == nil || current.Config["volatile.uuid"] != vm.Config["volatile.uuid"] {
		return fmt.Errorf("VM %s changed during cleanup; rerun devvm clean", vm.Name)
	}
	return s.cli.Run(ctx, nil, stdout, s.stderr, "delete", "--force", "local:"+vm.Name, "--project", project)
}

func (s server) deleteBridge(ctx context.Context, n network, stdout io.Writer) error {
	var current network
	if err := s.query(ctx, "/networks/"+n.Name+projectParam(n.Project), &current); err != nil {
		return err
	}
	users, err := current.users()
	if err != nil {
		return err
	}
	if current.owner() != n.owner() || current.Project != n.Project || len(users) != 0 {
		return fmt.Errorf("bridge %s changed or is still in use; rerun devvm clean", n.Name)
	}
	return s.cli.Run(ctx, nil, stdout, s.stderr, "network", "delete", "local:"+n.Name, "--project", n.Project)
}
