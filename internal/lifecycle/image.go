package lifecycle

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var fingerprintRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

type image struct {
	Type, Fingerprint string
	Public            *bool
	Aliases           []struct{ Name string }
	Properties        map[string]string
}

func (d driver) localBaseImage(ctx context.Context) (*image, error) {
	out, err := d.output(ctx, "image", "list", "local:", baseAlias, "--format", "json")
	if err != nil {
		return nil, err
	}
	var images []image
	if err := json.Unmarshal([]byte(out), &images); err != nil {
		return nil, fmt.Errorf("read Incus images: %w", err)
	}
	var base *image
	for i := range images {
		for _, alias := range images[i].Aliases {
			if alias.Name != baseAlias {
				continue
			}
			if base != nil {
				return nil, fmt.Errorf("multiple Incus image entries for %s", baseAlias)
			}
			base = &images[i]
			break
		}
	}
	return base, nil
}

func (im *image) baseFingerprint() string {
	if im == nil || im.Type != "virtual-machine" || im.Public == nil || *im.Public ||
		im.Properties["devvm.base"] != baseAlias || !fingerprintRE.MatchString(im.Fingerprint) {
		return ""
	}
	return im.Fingerprint
}

func fitsBaseDisk(ctx context.Context, disk string) bool {
	if size, ok := strings.CutSuffix(disk, "kB"); ok {
		disk = size + "KB"
	}
	if size, ok := strings.CutSuffix(disk, " bytes"); ok {
		disk = size + "B"
	}
	// Match the existing GNU numfmt treatment of SI, IEC and fractional sizes.
	out, err := exec.CommandContext(ctx, "numfmt", "--from=auto", "--suffix=B", "--", disk).Output()
	if err != nil {
		return false
	}
	size, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(string(out)), "B"), 10, 64)
	return err == nil && size >= 10<<30
}

func envOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func (d driver) createIfAbsent(ctx context.Context, net string) error {
	if d.size == (sizing{}) && d.probe(ctx, "info", d.name) {
		return nil
	}
	src := ubuntuImage
	disk := cmp.Or(d.size.disk, envOr("DEVVM_DISK", "40GiB"))
	remote, err := d.output(ctx, "remote", "get-default")
	if err == nil && remote == "local" && fitsBaseDisk(ctx, disk) {
		im, err := d.localBaseImage(ctx)
		if err != nil {
			fmt.Fprintln(d.stderr, "Could not read the local base image; using bare Ubuntu.")
		} else if fingerprint := im.baseFingerprint(); fingerprint != "" {
			src = "local:" + fingerprint
		}
	}
	fmt.Fprintf(d.stdout, "Creating %s (stopped) ...\n", d.name)
	// Initialize stopped: enforcement is installed and checked before first boot.
	cpus := cmp.Or(d.size.cpus, envOr("DEVVM_CPUS", "4"))
	memory := cmp.Or(d.size.memory, envOr("DEVVM_MEMORY", "8GiB"))
	return d.incus(ctx, "init", src, d.name, "--vm", "-c", "limits.cpu="+cpus,
		"-c", "limits.memory="+memory, "-d", "root,size="+disk,
		"-c", "boot.autostart=false", "--network", net)
}

func (d driver) rebuildImage(ctx context.Context) error {
	ctx, stop := operationContext(ctx, "image build")
	defer stop()

	remote, err := d.output(ctx, "remote", "get-default")
	if err != nil {
		return err
	}
	if remote != "local" {
		return errors.New("devvm rebuild-image requires the local Incus remote")
	}
	im, err := d.localBaseImage(ctx)
	if err != nil {
		return err
	}
	old := im.baseFingerprint()
	if im != nil && old == "" {
		return fmt.Errorf("refusing to replace an unrelated image at %s", baseAlias)
	}
	pool, err := d.output(ctx, "profile", "device", "get", "default", "root", "pool")
	if err != nil {
		return err
	}
	if pool == "" {
		return errors.New("the default Incus profile needs a managed root storage pool")
	}
	payload, err := openGuestBinary(d.vmDir)
	if err != nil {
		return err
	}
	defer payload.Close()
	var random [8]byte
	// Since Go 1.24 crypto/rand.Read always fills the buffer or terminates.
	rand.Read(random[:])
	nonce := hex.EncodeToString(random[:])
	d.name = "dvmbase-build-" + nonce + "-" + nonce[:8]
	return d.buildOnBridge(ctx, pool, old, payload)
}

// An interruptError is the cancellation cause of an operation stopped by a signal.
type interruptError struct {
	operation string
	signal    os.Signal
}

func (e interruptError) Error() string {
	return e.operation + " interrupted: " + e.signal.String()
}

// ExitCode follows the shell convention for a command killed by a signal.
func (e interruptError) ExitCode() int {
	if sig, ok := e.signal.(syscall.Signal); ok {
		return 128 + int(sig)
	}
	return 1
}

func operationContext(parent context.Context, operation string) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(parent)
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		select {
		case sig := <-signals:
			cancel(interruptError{operation, sig})
		case <-ctx.Done():
		}
	}()
	return ctx, func() {
		signal.Stop(signals)
		cancel(nil)
	}
}

func (d driver) buildOnBridge(ctx context.Context, pool, old string, payload *os.File) error {
	net, err := projectBridge(d.name)
	if err != nil {
		return err
	}
	if err := d.ensureLegacyNetwork(ctx); err != nil {
		return err
	}
	raw, err := d.rawDNS(ctx)
	if err != nil {
		return err
	}
	return d.withBuilder(ctx, net, raw, pool, func() error {
		return d.provisionAndPublish(ctx, net, old, payload)
	})
}

func (d driver) withBuilder(ctx context.Context, net, raw, pool string, build func() error) (result error) {
	if err := d.createBuilderResource(ctx, d.projectNetworkArgs(net, raw)...); err != nil {
		return err
	}
	var vmCreated bool
	defer func() {
		// Clean up even after the build was interrupted.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		if vmCreated {
			result = errors.Join(result, d.incus(ctx, "delete", "-f", d.name))
		}
		result = errors.Join(result, d.incus(ctx, "network", "delete", net))
	}()

	// Use the pool, not the default profile: no host devices or cloud-init data.
	if err := d.createBuilderResource(ctx, "init", ubuntuImage, d.name, "--vm", "--no-profiles",
		"--storage", pool, "--network", net, "-d", "root,size="+baseDisk,
		"-c", "limits.cpu=2", "-c", "limits.memory=3GiB", "-c", "boot.autostart=false"); err != nil {
		return err
	}
	vmCreated = true
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return build()
}

func (d driver) createBuilderResource(ctx context.Context, args ...string) error {
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	// Once Incus receives a create request, wait for the result so cleanup knows
	// what succeeded. Neither a CLI cancellation nor a terminal signal to the
	// CLI's process group should orphan that operation.
	return d.protectedIncus(ctx, 20*time.Minute, args...)
}

func (d driver) protectedIncus(ctx context.Context, timeout time.Duration, args ...string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	cmd := d.cli.Command(ctx, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdout, cmd.Stderr = d.stdout, d.stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("incus %s: %w", args[0], err)
	}
	return nil
}

func (d driver) provisionAndPublish(ctx context.Context, net, old string, payload *os.File) error {
	if _, err := d.checkProjectDevices(ctx, net); err != nil {
		return err
	}
	if err := d.applyEgress(ctx); err != nil {
		return err
	}
	if err := d.checkDNSMasq(ctx); err != nil {
		return err
	}
	if err := d.incus(ctx, "start", d.name); err != nil {
		return err
	}
	if err := d.waitAgent(ctx); err != nil {
		return err
	}
	if err := d.waitCloudInit(ctx); err != nil {
		return err
	}
	if err := d.installGuestBase(ctx, payload); err != nil {
		return err
	}
	if err := d.runGuestLifecycle(ctx, "sanitize-image"); err != nil {
		return err
	}
	if err := d.incus(ctx, "stop", d.name, "--timeout", "120"); err != nil {
		return err
	}
	return d.publishBaseImage(ctx, old)
}

func (d driver) publishBaseImage(ctx context.Context, old string) error {
	// Keep QCOW2 separate so dir pools don't extract it before each import.
	cmd := d.cli.Command(ctx, "publish", d.name, "local:", "--quiet", "--format", "split",
		"--compression", "none", "devvm.base="+baseAlias, "description=SafeClaude Ubuntu 24.04 base")
	cmd.Stderr = d.stderr
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		return fmt.Errorf("incus publish: %w", err)
	}
	result := strings.TrimRight(string(out), "\n")
	fingerprint := result[strings.LastIndexByte(result, ' ')+1:]
	if !fingerprintRE.MatchString(fingerprint) {
		return fmt.Errorf("could not read the published image fingerprint: %s", result)
	}
	if old == "" {
		if err := d.incus(ctx, "image", "alias", "create", "local:"+baseAlias, fingerprint); err != nil {
			return err
		}
	} else {
		project, err := d.output(ctx, "project", "get-current", "local:")
		if err != nil {
			return err
		}
		// Retarget atomically; concurrent replacements are last-writer-wins.
		payload := `{"target":"` + fingerprint + `"}`
		query := "local:/1.0/images/aliases/" + baseAlias + "?project=" + url.QueryEscape(project)
		if err := d.incus(ctx, "query", "-X", "PATCH", "-d", payload, query); err != nil {
			return err
		}
		fmt.Fprintf(d.stdout, "Previous image retained at %s.\n", old)
	}
	fmt.Fprintf(d.stdout, "New project VMs will use %s (%s).\n", baseAlias, fingerprint)
	return nil
}
