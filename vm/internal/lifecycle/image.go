package lifecycle

import (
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

func (d driver) localBaseImage() (*image, error) {
	out, err := d.output("image", "list", "local:", baseAlias, "--format", "json")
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
	if strings.HasSuffix(disk, "kB") {
		disk = strings.TrimSuffix(disk, "kB") + "KB"
	}
	if strings.HasSuffix(disk, " bytes") {
		disk = strings.TrimSuffix(disk, " bytes") + "B"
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

func (d driver) createIfAbsent(net string) error {
	if d.probe("info", d.name) {
		return nil
	}
	src := ubuntuImage
	disk := envOr("DEVVM_DISK", "40GiB")
	remote, err := d.output("remote", "get-default")
	if err == nil && remote == "local" && fitsBaseDisk(d.ctx, disk) {
		im, err := d.localBaseImage()
		if err != nil {
			fmt.Fprintln(d.stderr, "Could not read the local base image; using bare Ubuntu.")
		} else if fingerprint := im.baseFingerprint(); fingerprint != "" {
			src = "local:" + fingerprint
		}
	}
	fmt.Fprintf(d.stdout, "Creating %s (stopped) ...\n", d.name)
	// Initialize stopped: enforcement is installed and checked before first boot.
	return d.incus("init", src, d.name, "--vm", "-c", "limits.cpu="+envOr("DEVVM_CPUS", "4"),
		"-c", "limits.memory="+envOr("DEVVM_MEMORY", "8GiB"), "-d", "root,size="+disk,
		"-c", "boot.autostart=false", "--network", net)
}

func (d driver) rebuildImage() error {
	ctx, stop := imageBuildContext(d.ctx)
	defer stop()
	d.ctx = ctx

	remote, err := d.output("remote", "get-default")
	if err != nil {
		return err
	}
	if remote != "local" {
		return errors.New("devvm rebuild-image requires the local Incus remote")
	}
	im, err := d.localBaseImage()
	if err != nil {
		return err
	}
	old := im.baseFingerprint()
	if im != nil && old == "" {
		return fmt.Errorf("Refusing to replace an unrelated image at %s", baseAlias)
	}
	pool, err := d.output("profile", "device", "get", "default", "root", "pool")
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
	if _, err := rand.Read(random[:]); err != nil {
		return fmt.Errorf("name image builder: %w", err)
	}
	nonce := hex.EncodeToString(random[:])
	d.name = "dvmbase-build-" + nonce + "-" + nonce[:8]
	net, err := projectBridge(d.name)
	if err != nil {
		return err
	}
	return d.buildOnBridge(net, pool, old, payload)
}

type interruptedBuild struct{ signal syscall.Signal }

func (e interruptedBuild) Error() string { return "image build interrupted: " + e.signal.String() }

func (e interruptedBuild) ExitCode() int { return 128 + int(e.signal) }

func imageBuildContext(parent context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(parent)
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		select {
		case sig := <-signals:
			cancel(interruptedBuild{sig.(syscall.Signal)})
		case <-ctx.Done():
		}
	}()
	return ctx, func() {
		signal.Stop(signals)
		cancel(nil)
	}
}

func (d driver) buildOnBridge(net, pool, old string, payload *os.File) error {
	if err := d.ensureLegacyNetwork(); err != nil {
		return err
	}
	raw, err := d.rawDNS()
	if err != nil {
		return err
	}
	return d.withBuilder(net, raw, pool, func() error {
		return d.provisionAndPublish(net, old, payload)
	})
}

func (d driver) withBuilder(net, raw, pool string, build func() error) (result error) {
	if err := d.createBuilderResource(d.projectNetworkArgs(net, raw)...); err != nil {
		return err
	}
	var vmCreated bool
	defer func() {
		cleanup := d
		ctx, cancel := context.WithTimeout(context.WithoutCancel(d.ctx), 2*time.Minute)
		defer cancel()
		cleanup.ctx = ctx
		if vmCreated {
			result = errors.Join(result, cleanup.incus("delete", "-f", d.name))
		}
		result = errors.Join(result, cleanup.incus("network", "delete", net))
	}()

	// Use the pool, not the default profile: no host devices or cloud-init data.
	if err := d.createBuilderResource("init", ubuntuImage, d.name, "--vm", "--no-profiles",
		"--storage", pool, "--network", net, "-d", "root,size="+baseDisk,
		"-c", "limits.cpu=2", "-c", "limits.memory=3GiB", "-c", "boot.autostart=false"); err != nil {
		return err
	}
	vmCreated = true
	if cause := context.Cause(d.ctx); cause != nil {
		return cause
	}
	return build()
}

func (d driver) createBuilderResource(args ...string) error {
	if cause := context.Cause(d.ctx); cause != nil {
		return cause
	}
	// Once Incus receives a create request, wait for the result so cleanup knows
	// what succeeded. Neither a CLI cancellation nor a terminal signal to the
	// CLI's process group should orphan that operation.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(d.ctx), 20*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, d.incusPath, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdout, cmd.Stderr = d.stdout, d.stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("incus %s: %w", args[0], err)
	}
	return nil
}

func (d driver) provisionAndPublish(net, old string, payload *os.File) error {
	if _, err := d.checkProjectDevices(net); err != nil {
		return err
	}
	if err := d.applyEgress(); err != nil {
		return err
	}
	if err := d.checkDNSMasq(); err != nil {
		return err
	}
	if err := d.incus("start", d.name); err != nil {
		return err
	}
	if err := d.waitAgent(); err != nil {
		return err
	}
	if err := d.waitCloudInit(); err != nil {
		return err
	}
	if err := d.installGuestBase(payload); err != nil {
		return err
	}
	if err := d.incus("exec", d.name, "-T", "--", "bash", "-ceu", sanitizeImage); err != nil {
		return err
	}
	if err := d.incus("stop", d.name, "--timeout", "120"); err != nil {
		return err
	}
	return d.publishBaseImage(old)
}

func (d driver) publishBaseImage(old string) error {
	// Keep QCOW2 separate so dir pools don't extract it before each import.
	cmd := exec.CommandContext(d.ctx, d.incusPath, "publish", d.name, "local:", "--quiet", "--format", "split",
		"--compression", "none", "devvm.base="+baseAlias, "description=SafeClaude Ubuntu 24.04 base")
	cmd.Stderr = d.stderr
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		if cause := context.Cause(d.ctx); cause != nil {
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
		if err := d.incus("image", "alias", "create", "local:"+baseAlias, fingerprint); err != nil {
			return err
		}
	} else {
		project, err := d.output("project", "get-current", "local:")
		if err != nil {
			return err
		}
		// Retarget atomically; concurrent replacements are last-writer-wins.
		payload := `{"target":"` + fingerprint + `"}`
		query := "local:/1.0/images/aliases/" + baseAlias + "?project=" + url.QueryEscape(project)
		if err := d.incus("query", "-X", "PATCH", "-d", payload, query); err != nil {
			return err
		}
		fmt.Fprintf(d.stdout, "Previous image retained at %s.\n", old)
	}
	fmt.Fprintf(d.stdout, "New project VMs will use %s (%s).\n", baseAlias, fingerprint)
	return nil
}

// These operations run inside the builder, which has no project disk or host
// filesystem mounted. Incus's agent certificates live on its config drive.
const sanitizeImage = `
systemctl stop docker.socket docker.service containerd.service systemd-random-seed.service
rm -rf /var/lib/docker /var/lib/containerd
rm -f /etc/docker/key.json /var/lib/dbus/machine-id /var/lib/systemd/random-seed /etc/ssh/ssh_host_*
rm -f /root/.bash_history /home/dev/.bash_history
apt-get clean
rm -rf /var/lib/apt/lists/*
cloud-init clean --logs --seed --machine-id
sync
fstrim --quiet-unsupported /
`
