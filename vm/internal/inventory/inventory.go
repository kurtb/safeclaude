// Package inventory identifies SafeClaude VMs and bridges on the local Incus server.
package inventory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kurtb/safeclaude/vm/internal/incus"
)

type server struct {
	cli     incus.Client
	stderr  io.Writer
	timeout time.Duration
}

func (s server) output(ctx context.Context, args ...string) (string, error) {
	if s.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.timeout)
		defer cancel()
	}
	return s.cli.Output(ctx, s.stderr, args...)
}

func (s server) project(ctx context.Context) (string, error) {
	out, err := s.output(ctx, "project", "get-current", "local:")
	if err != nil {
		return "", err
	}
	project := strings.TrimSpace(out)
	if project == "" {
		return "", errors.New("Incus returned an empty project")
	}
	return project, nil
}

func (s server) query(ctx context.Context, path string, result any) error {
	out, err := s.output(ctx, "query", "local:/1.0"+path)
	if err != nil {
		return err
	}
	if strings.TrimSpace(out) == "null" {
		return fmt.Errorf("read Incus %s: unexpected null", path)
	}
	if err := json.Unmarshal([]byte(out), result); err != nil {
		return fmt.Errorf("read Incus %s: %w", path, err)
	}
	return nil
}

type network struct {
	Name, Type, Project string
	Managed             bool
	Config              map[string]string
	UsedBy              json.RawMessage `json:"used_by"`
}

type instance struct {
	Name, Type, Project, Location, Status string
	CreatedAt                             string `json:"created_at"`
	Config                                map[string]string
	ExpandedConfig                        map[string]string `json:"expanded_config"`
	// Ownership requires an instance NIC, not a device inherited from a profile.
	Devices map[string]incus.Device
}

var vmName = regexp.MustCompile(`^devvm-[a-z][a-z0-9-]{0,47}-([0-9a-f]{8})$`)

func (n network) owner() string {
	owner := n.Config["user.devvm.owner"]
	match := vmName.FindStringSubmatch(owner)
	if match == nil || !n.Managed || n.Type != "bridge" || n.Name != "dvmp-"+match[1] {
		return ""
	}
	return owner
}

func (vm instance) uses(n network) bool {
	nic := vm.Devices["eth0"]
	if vm.Type != "virtual-machine" || !vmName.MatchString(vm.Name) || nic.Type != "nic" || nic.Network != n.Name {
		return false
	}
	if n.Name == "devvmbr0" {
		return n.Managed && n.Type == "bridge" && n.Config["ipv4.address"] == "10.63.0.1/24"
	}
	return n.owner() == vm.Name
}

func projectParam(project string) string {
	return "?project=" + url.QueryEscape(project)
}

func (s server) list(ctx context.Context, project, filter string) ([]instance, map[string]network, error) {
	params := projectParam(project) + "&recursion=1"
	var nets []network
	if err := s.query(ctx, "/networks"+params, &nets); err != nil {
		return nil, nil, err
	}
	networks := make(map[string]network, len(nets))
	for _, n := range nets {
		networks[n.Name] = n
	}
	if filter != "" {
		params += "&filter=" + url.QueryEscape(filter)
	}
	var instances []instance
	if err := s.query(ctx, "/instances"+params, &instances); err != nil {
		return nil, nil, err
	}
	vms := slices.DeleteFunc(instances, func(vm instance) bool {
		return !vm.uses(networks[vm.Devices["eth0"].Network])
	})
	slices.SortFunc(vms, func(a, b instance) int { return strings.Compare(a.Name, b.Name) })
	return vms, networks, nil
}
