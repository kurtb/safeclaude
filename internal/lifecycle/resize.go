package lifecycle

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/kurtb/safeclaude/internal/incus"
	"github.com/kurtb/safeclaude/internal/inventory"
)

// The installer restricts sizing.lock to Incus operators. Serialize resizes
// from inspection through update so two disk increases cannot race into a
// shrink. Starts may run together, but must not cross a stopped-state check.
func (d driver) sizingLock(mode int) (*os.File, error) {
	dir, err := os.Open(filepath.Join(d.host.Dir, "sizing.lock"))
	if err != nil {
		return nil, fmt.Errorf("check Incus administrator access and reinstall devvm if the sizing lock is missing: %w", err)
	}
	if err := syscall.Flock(int(dir.Fd()), mode|syscall.LOCK_NB); err != nil {
		dir.Close()
		return nil, fmt.Errorf("cannot lock VM sizing; retry after other starts or resizes finish: %w", err)
	}
	return dir, nil
}

type resizeTarget struct {
	incus.Instance
	Type, Project string
	LocalDevices  map[string]map[string]string `json:"devices"`
}

func (d driver) resize(ctx context.Context) error {
	remote, err := d.output(ctx, "remote", "get-default")
	if err != nil {
		return err
	}
	if remote != "local" {
		return errors.New("resize requires the local Incus remote")
	}
	project, err := d.output(ctx, "project", "get-current", "local:")
	if err != nil {
		return err
	}
	if project == "" {
		return errors.New("Incus returned an empty project")
	}
	lock, err := d.sizingLock(syscall.LOCK_EX)
	if err != nil {
		return err
	}
	defer lock.Close()

	path := "local:/1.0/instances/" + url.PathEscape(d.name) + "?project=" + url.QueryEscape(project)
	out, err := d.output(ctx, "query", path)
	if err != nil {
		return err
	}
	var vm resizeTarget
	if err := json.Unmarshal([]byte(out), &vm); err != nil {
		return fmt.Errorf("read Incus VM: %w", err)
	}
	if vm.Name != d.name || vm.Type != "virtual-machine" || (vm.Project != "" && vm.Project != project) {
		return fmt.Errorf("expected project VM %s in local:%s", d.name, project)
	}
	if !strings.EqualFold(vm.Status, "Stopped") {
		return fmt.Errorf("%s must be stopped; save your work and run devvm stop before resizing", d.name)
	}
	return d.applySize(ctx, path, vm)
}

func (d driver) applySize(ctx context.Context, path string, vm resizeTarget) error {
	bridge, err := projectBridge(d.name)
	if err != nil {
		return err
	}
	if vm.Devices["eth0"].Network == legacyNet {
		bridge = legacyNet
	}
	if err := vm.Isolated(bridge); err != nil {
		return err
	}

	// One PATCH lets Incus validate the whole request before applying it.
	// PATCH merges config keys but replaces each named device in full.
	config := map[string]string{}
	if d.size.cpus != "" {
		config["limits.cpu"] = d.size.cpus
	}
	if d.size.memory != "" {
		config["limits.memory"] = d.size.memory
	}
	patch := struct {
		Config  map[string]string            `json:"config,omitempty"`
		Devices map[string]map[string]string `json:"devices,omitempty"`
	}{Config: config}
	if d.size.disk != "" {
		root := vm.LocalDevices["root"]
		current := inventory.ByteSize(root["size"])
		if root["type"] != "disk" || root["path"] != "/" || current <= 0 {
			return errors.New("cannot determine the current root disk size; inspect the Incus root device")
		}
		requested := inventory.ByteSize(d.size.disk)
		if requested < current {
			return fmt.Errorf("cannot shrink the root disk from %s to %s", root["size"], d.size.disk)
		}
		// A disk-only restore on a dir pool can copy a smaller disk back
		// while retaining the configured size. Incus reapplies the quota
		// only when the size string changes. Use equivalent bytes on retry.
		size := d.size.disk
		if size == root["size"] {
			size = strconv.FormatInt(requested, 10)
		}
		root["size"] = size
		patch.Devices = map[string]map[string]string{"root": root}
	}
	// Only string maps are encoded, so marshaling cannot fail.
	payload, _ := json.Marshal(patch)
	if err := d.cli.Run(ctx, bytes.NewReader(payload), d.stdout, d.stderr,
		"query", "--wait", "-X", "PATCH", "--data-file", "-", path); err != nil {
		return err
	}
	fmt.Fprintf(d.stdout, "Updated %s. Run devvm up with the same project selection to start it.\n", d.name)
	return nil
}
