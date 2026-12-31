# devvm — platform-neutral per-project dev VM

SafeClaude runs each project in a real-kernel VM with native
Docker/minikube and a **host-enforced, default-deny egress allowlist**. One VM
per project (`devvm-<basename>-<hash>`), walk-up-and-boot, **clone-only** (no host
filesystem mounted into the guest).

## Runtime and test design

The [packager](../ci/package-vm.sh) builds one Go executable per Linux
architecture. The installer, host commands and guest helper use the same
executable. The release embeds the host policy, service files and shell
adapters. Run the published installer as your normal user.

| Component | Where it runs and what it does |
|---|---|
| `devvm` | Host CLI, Incus lifecycle and local project inventory. Installing on the host requires root (e.g. via sudo). |
| `devvm-host-network` | Privileged host helper for egress and firewall operations. The host owns `allowlist.conf`, DNS, HAProxy and nftables policy. |
| `devvm-guest` | Staged into the guest for setup, diagnostics and optional tools. Guest root provisions the VM; the `dev` user runs personal tools. |
| `devvm install` | Installs the running release as root. |
| `devvm-release` | Verifies the archive for older saved bootstrap scripts. See the [installer trust chain](../README.md#install). |

The release verifier links the full CLI, so root-run installation loads a
larger program than the former standalone verifier. Review package
initialization as part of that privileged path. Unknown executable names
use the normal CLI. Each privileged operation checks its caller.

- Host administration still requires host privileges and trusted, root-owned
  files. An alias or mode flag may select an operation, never authorize it.
- Stage only the required executable in the VM, not host credentials, sockets
  or filesystem mounts. Keep guest logins and credentials inside the VM.
- Guest root must have no control over host policy.

### Which tests belong where?

| Question | Test |
|---|---|
| How does a command respond when Incus fails? | Go unit test. Stub Incus and other external processes, supply output and exit status, then check diagnostics, return status and cleanup without a live VM. |
| Does the installed command work on a real host and guest? | Prefer Bash. Run the CLI on a disposable host and use `incus exec` for guest assertions, such as checking the login identity. Check both allowed and denied traffic against real enforcement. |
| Is a release safe to publish? | Keep simple build and verification recipes in Bash. Use Go for substantial decisions such as parsing scan results. Test that an invalid result blocks publication, not the order of shell commands. |

Both native installer jobs require **100% Go statement coverage of runtime code by unit tests**.
From the repository root, run `CGO_ENABLED=0 go run ./test/coverage` to list uncovered
blocks. A single uncovered statement fails the check.
The report counts each statement once across the commands and their
first-party dependencies, including packages without tests. The
[exclusion list](../test/coverage/main.go) names the three standalone CI
tools. The check fails if the list omits a file outside the runtime or
names a file linked into a shipped command. Keep the
[live checks](#validation-status) even when unit coverage reaches the target.

### Command parity checklist

Use this map when changing dispatch. The last column names the suite responsible
for proving parity, not a claim that every case is covered today. Paths are
relative to the repository root. “Operator” means a trusted
host user with Incus access, not an untrusted guest.

Run the separate two-VM check to verify isolation between live projects.

| Entry point | Caller and inputs | Outcome to preserve and test owner |
|---|---|---|
| `devvm help`, `-h`, `--help`, argument parsing | Host user; flags and project name | Usage, invalid arguments and exit codes: `cmd/devvm`, `ci/test-devvm-cli.sh` |
| No command, `up`, `shell` | Operator; directory or `--name`, Git origin, terminal | Same VM identity, sanitized clone URL, shell without implicit start, terminal handoff: `internal/lifecycle`, `ci/test-devvm-cli.sh` |
| `stop`, `rm`, `snapshot`, `restore` | Operator; project and snapshot label where applicable | Correct target, status and restored disk state: `internal/lifecycle`, `test/incus-integration.sh` |
| `upgrade`, `rebuild-image` | Operator; existing VM or private image, guest payload | Repeatable setup, clean image and distinct clones: `internal/lifecycle`, `test/incus-integration.sh` |
| `list`, `stats`, `clean` | Operator; Incus inventory, optional `clean --yes` | VM filtering, resource totals and preview before deletion: `cmd/devvm`, `internal/inventory`, `test/incus-integration.sh` |
| `doctor`, `ssh`, `ssh-config`, `cp push`, `cp pull`, `cp archive` | Operator; project, public key or file paths | Diagnostic failures, usable SSH config, bounded copy and interruption cleanup: `internal/operator`, `test/editor-test.sh` |
| `allow`, `allow --rm`, `allow --refresh` | Host user; exact names, privileged writes and refresh | List/add/remove behavior and failed refresh diagnostics: `cmd/devvm`, `test/run.sh` |
| `devvm-host-network apply`, `firewall [--restore]` and legacy names | Host root; trusted policy and saved rules | Real allow/deny behavior and restore after nftables changes: `test/egress-test.sh`, `test/incus-integration.sh` |
| `install.sh`, `devvm install`, `devvm-release`, `install-host.sh`, `devvm __install-host` | Host user verifies release; root applies it. Trusted checkout or authenticated bundle; package check can run unprivileged | Reject incorrect checksums before sudo and after staging; clean install, upgrade and reinstall: `test/release-install-test.sh`, `internal/hostinstall`, `ci/install-on-runner.sh` |
| `devvm-guest setup`, `upgrade`, `sanitize-image` | Guest root; package state and image files | Preserve package family and remove machine-specific state: `internal/guest`, `test/incus-integration.sh` |
| Guest `editor-setup`, `doctor`, `check-login-tools` | Guest root for editor setup and staged diagnostics; public key and domains. Login checks run as dev | Local SSH transport, DNS/TLS errors and tool visibility: `internal/guestdoctor`, `test/editor-test.sh`, `test/guest-tools-live.sh` |
| Guest `tools`, `cloud-tools`, `install-claude`, `update-claude` | Guest `dev`; tool groups, downloads and user home | User ownership, repeat installation, interrupted downloads: `internal/guest`, `test/guest-tools-live.sh` |
| Guest `personal`, `gh-auth-setup` | Guest `dev`; groups and guest-local login | No host login transfer, correct home and refusal as root: `test/guest-personal-test.py`, `internal/guest` |

**Shell entry points:** The release build fills [install.sh](install.sh) with
the version and both binary digests. It checks the selected binary, then
uses sudo to stage, recheck and run `devvm install`. [install-host.sh](install-host.sh) builds the Go
executable from a trusted checkout or selects the bundled executable, then
hands installation to Go. See the [bootstrap and sudo handoff](../README.md#install).
Interactive login and sourced profiles need a shell. Keep `devvm.sh` sourceable
and the generated [guest adapters](../internal/guest/aliases.go) usable by explicit
interpreter callers. Check forwarding and status in `ci/test-devvm-cli.sh` and
`internal/guest`. Adapters must not duplicate product logic.

Keep CLI parity and live checks independent of the harness language. Before
retiring any check, show that its replacement catches the same failures,
including interrupted copies, guest login and tool ownership, and isolation
between two running projects (`test/project-isolation.sh`).

### Unsupported hosts

Only Linux with Incus is supported. The Go CLI handles help directly and
refuses driver operations (including `allow --refresh`) on macOS and WSL2
with status 2, without starting Incus. The former driver comments outlined
two **unimplemented** designs:

- **macOS (`darwin-lima`):** Lima with Virtualization.framework and vmnet
  could expose a host interface for default-deny pf rules. This would need
  a new allowlist resolver and verification that no user-mode NIC bypasses
  filtering. The clone-only boundary rules out host project mounts.
- **WSL2 (`windows-wsl2`):** Nested Incus would require systemd, nested
  virtualization and `/dev/kvm`. Bridge filtering would run inside WSL2,
  not at the outer Windows-managed network boundary.

## Boundary model (Linux driver)

Egress is enforced **entirely on the host** (from a root-owned install dir, see
below), where guest-root can't reach it. Layered gates, each closing a bypass the
others don't:

1. **Everything web goes through the proxy (nftables)** — all of the guest's
   `:80`/`:443` traffic is DNATed to the proxy on the bridge IP, whatever address
   the guest aimed at. Before redirects, the host drops guest IPv6 and requires
   an IPv4 source in the incoming bridge's subnet with a return route through
   that bridge. Initial DHCP broadcasts can still reach the host's DHCP server.
2. **By-name proxy (a dedicated HAProxy, [`proxy/haproxy.cfg`](proxy/haproxy.cfg))**
   — reads the server name (TLS SNI, or HTTP Host), drops the connection unless
   that exact name is allowlisted, then **resolves the name itself and connects
   there**. No decryption, no MITM CA; the guest sees the real certificate.
   - The address the guest chose is never used, so
     `curl --resolve <allowed-name>:443:<evil-ip>` reaches the real
     `<allowed-name>` or nothing.
   - A name that resolves to a loopback, private, link-local (cloud metadata
     `169.254.169.254`), CGNAT or multicast address is refused
     ([`proxy/bogons.lst`](proxy/bogons.lst)), so an allowlisted name can't be
     turned on the host or the LAN.
   - The proxy connects over **IPv4 only**. A name with only IPv6 addresses is
     refused, so there is no second, IPv6 list of private ranges to get wrong.
   - There is **no list of allowed IPs**. Addresses are looked up per
     connection, so rotating CDN addresses need no refresh.
   - **One project cannot use up the proxy.** Each source `/24` (one project
     bridge) may hold at most 256 connections across both ports; more are
     refused at connect time without a log line. A guest that opens more in
     parallel sees connection resets. The HTTPS and HTTP frontends are capped
     at 3072 and 1024 of the 4096 total, so neither port can starve the other;
     a dozen projects at their cap together can still fill the HTTPS frontend.
     Cleartext HTTP/2 gets one stream per connection, so it cannot multiply
     upstream connections. Guests left on the legacy shared `devvmbr0` segment
     share one quota until they are migrated.
3. **`input` chain** — the guest can reach only DHCP/DNS/the proxy on the bridge
   IP, nothing else on the host (sshd, Incus API, resolvers on other host
   addresses, …).
4. **Allowlist-only DNS (Incus's own dnsmasq)** — resolves only allowlisted
   domains; `no-resolv` means no default upstream → DNS can't tunnel to
   arbitrary names. Incus's managed-bridge dnsmasq owns `:53` and does DHCP, so
   the driver makes *it* allowlist-only via the network's `raw.dnsmasq` (one
   `server=/<domain>/<upstream>` per allowlisted host) instead of running a
   second, competing dnsmasq.
5. **`forward` default-deny** on the VM subnet — nothing but the proxied web
   traffic leaves; every other direct connection is rejected.

The proxy reads the host's `/etc/resolv.conf` once, when it starts. If the
host's resolver changes, allowed names fail (closed) until you run
`sudo systemctl restart devvm-proxy`.

The proxy is its own service, `devvm-proxy.service`, with its config in
`/etc/devvm/`; the distro's `haproxy.service` is neither used nor modified.
`journalctl -u devvm-proxy` shows connection logs with the name and destination
address, but not over-cap refusals. `devvm doctor` reads live `/24` usage from a
root-only Unix socket on the host; see [proxy connection limits](QUICKSTART.md#proxy-connection-limits).

Clone-only: `devvm` reads the current folder's git remote and the guest clones it
into `/home/dev/workspace`; nothing is mounted from the host. Edit the clone
in-guest with `devvm` or `devvm ssh`, connect VS Code Remote-SSH with `devvm ssh-config`, or transfer files with `devvm cp`. Both `devvm cp pull` and `devvm cp archive` cap the host copy at `DEVVM_CP_MAX` bytes (default 1 GiB). See the [editor setup](QUICKSTART.md#edit-from-the-host).

**The guest is a fresh dev machine.** If you've built a private local base image
with `devvm rebuild-image`, new VMs start with the base tools installed. Without
an image, a new VM boots bare and opens a root shell. Exit and run
`devvm upgrade` on the host to apply `devvm-guest setup`
inside the VM (see [`QUICKSTART.md`](QUICKSTART.md)). It runs in the foreground and
installs only what every project needs (git, `gh`, Docker, Claude Code) and
creates the unprivileged **`dev`** user (in the `docker` group, with passwordless
`sudo`). It is idempotent, so re-run it if a step fails. After that `devvm`
logs you in as `dev` — not root, because Claude Code's
`--dangerously-skip-permissions` and minikube's docker driver both refuse to run
as root. Guest `sudo` is fine here because the egress boundary
is enforced on the host, where guest root can't reach it. A project's own
toolchain is the project's job — give the repo a bootstrap command.

**devvm never handles credentials.** Once setup has run, a public repo is cloned
for you. For a private one the clone is skipped (not fatal): inside the VM run
`gh-auth-setup` with a token scoped to what *that VM* should be able to do,
then `git clone`. Run `claude login` inside the VM as well. If the host
origin URL embeds credentials (`https://user:token@host/...`), `devvm up` warns
and removes them before passing the URL to the driver or the guest.
VS Code Remote-SSH is the exception you control: the host VS Code client can
pass its own GitHub sign-in and port forwards to the guest. Connect from a
separate VS Code user data directory with no accounts signed in, decline
sign-in prompts while connected and close forwarded ports you didn't start.
The [settings in the editor setup](QUICKSTART.md#vs-code-settings-for-devvm-hosts)
are host defaults that code in the guest can override.

## Known limitations

These are inherent to a name/IP allowlist and are **not** fixable without a
full MITM forward proxy or an app-layer gateway. Called out honestly rather than
claimed solved:

- **Shared-CDN domain fronting.** The proxy sees only the SNI. A TLS session to
  an allowlisted name on a shared CDN can carry a different Host inside the
  encryption and so reach another tenant of that CDN (`claude.ai`,
  `chatgpt.com`, Cloudflare-fronted hosts).
- **The host's resolver is trusted.** The proxy connects to whatever public
  address the host's DNS returns for an allowlisted name; there is no pinned
  IP list behind it to catch a poisoned answer. Private and metadata addresses
  are still refused. TLS still protects HTTPS content, since the guest
  verifies the real certificate. The host's own addresses are refused as well (a
  snapshot taken at each apply); other machines on a LAN that uses non-private
  address space are not.
- **Subdomain DNS tunneling.** `server=/<zone>/…` resolves any subdomain of an
  allowlisted zone, so a slow DNS tunnel under such a zone is possible.
- **General-purpose allowlisted hosts** (`github.com`, `sentry.io`,
  `statsig.com`, gists/raw) are usable as exfil channels by a hostile agent.
- **Credentials you put in the guest** (a `gh` token, the Claude login) are
  readable by the agent running there — it is `dev` with `sudo`. Give each VM a
  fine-grained token scoped to its repos and to the least it needs (read-only
  unless the agent should push).

## Validation status

The egress stack was redesigned around the by-name proxy (VEC-231, VEC-234).
The earlier Squid design pinned a snapshot of allowed IPs, which went stale as
CDNs rotated, and Squid refused any TLS connection where the guest's DNS answer
differed from its own — which for round-robin names such as `github.com` was
most of them. Neither can be configured away in Squid's intercept mode.

**Validated in the local rig** ([`test/egress-rig.sh`](../test/egress-rig.sh)): the
rig-only [`test/install-egress.sh`](../test/install-egress.sh) installer, Go network helper and `haproxy.cfg`, with a network
namespace standing in for the guest. [`test/egress-test.sh`](../test/egress-test.sh)
uses local DNS, HTTP and TLS fixtures to check the policy, including:

- an allowed name works over HTTPS and HTTP;
- aiming an allowed name at any other IP (`--resolve`) still reaches the real
  host — 10 out of 10 with random addresses;
- a non-allowlisted SNI, a missing SNI and non-TLS data on `:443` are dropped;
- an allowlisted name resolving to loopback, the bridge IP or the metadata
  address is refused, and a canary server on the host's loopback is never hit;
- SSH, other ports, host services and outside DNS are unreachable;
- with the proxy stopped, nothing gets out.

Run `test/run.sh` for ShellCheck, offline regression tests and isolated CLI/driver checks. Offline release gate, doctor and editor checks need the Go toolchain specified in `go.mod`. The full run needs ShellCheck, Python 3, GnuPG, HAProxy, `jq`, `nftables` and `iproute2` (the default host-egress case calls `ip -4 -o addr show`); install them with `sudo apt-get update && sudo apt-get install -y shellcheck haproxy jq nftables gnupg iproute2`. The isolated checks build the CLI and use mount and network namespaces through `sudo`. If a non-root caller cannot run `sudo -n true`, the runner skips those tests and exits successfully, so that is only a partial check. The runner copies the host `/etc/resolv.conf` into its network namespace; a host-only loopback resolver such as `127.0.0.53` is not reachable there and can make HAProxy validation fail.

To include the egress suite, run `test/run.sh --rig` only on a disposable Linux host with root access. The `VM checks` workflow installs `shellcheck haproxy jq nftables dnsmasq-base bind9-dnsutils` and then runs this command; the rig also uses OpenSSL, curl, iproute2, Python 3, GnuPG, and systemd. It starts host services, changes host network state and refuses an existing devvm install, so do not run it on a shared host. The rig adds a second guest namespace on its own `dvmp-*` bridge to check the per-project connection limit. Set `RIG_LIVE=1` when invoking the egress test directly to add a live GitHub check. The Incus jobs access the image server and guest package repositories.

For a release or isolation milestone:

1. Review the candidate PR with Devin Review and address its findings. Record the reviewed commit and any deferred findings in Linear.
2. Run the **VM checks** workflow manually for the full clean-guest and repeated guest-tool installation. Check the container, KVM and offline job results.
3. For a deeper security review, request a Devin security scan of the candidate. Scope it to the privileged host installer, guest isolation, DNS, proxy, credential handling and release workflow. On subsequent releases, scan new commits against the approved baseline and review the dispositions before tagging.
4. Publish the VM archive, checksum and build provenance attestations from main with the **Release** workflow. Use a major bump when changing the run model or removing a command.

Both native installer jobs need access to github.com and GitHub's release asset hosts to download the v1.4.0 archive and its provenance for the upgrade test. They verify the pinned checksum and run `gh attestation verify --bundle` against the downloaded provenance. The older installer also needs `python3-apt` from the Ubuntu mirror. CI also runs the published v1.4.0 and v1.5.0 bootstrap scripts, pinned by SHA-256, against local release fixtures with simulated GitHub downloads and attestations.

**Project isolation.** Each VM has a dedicated `dvmp-<hash>` bridge with a subnet allocated by Incus. The shared `devvmbr0` address hosts the proxy. The host drops inter-bridge forwarding and port-to-port traffic on legacy bridges. Stop a legacy VM once and run `devvm up` to move its NIC. Its files and snapshots stay on disk. Removing a project also removes its bridge.

Run `test/project-isolation.sh VM_A VM_B` against two running project VMs after upgrading your host. It checks HTTPS from each VM, starts a temporary TCP service in each, and verifies that the host can reach both services while the other project cannot. The [quickstart](QUICKSTART.md) covers DNS and proxy checks.

### Host setup (prerequisites)

0. Follow the [host quickstart](QUICKSTART.md) for KVM, storage initialization and Incus group access. The installer sets up the signed stable Incus APT channel and the current required packages on supported distributions.
1. `sudo ./install-host.sh` — installs the egress enforcement root-owned to
   `/usr/local/lib/devvm` (the driver runs that copy, never the checkout) and
   the dedicated proxy and firewall units. Incus requires `devvm-firewall.service`
   to restore the last applied rules before the daemon starts. A drop-in for
   `nftables.service` restores them again after that service starts, reloads or
   stops, since each of those flushes the whole ruleset. The restore runs only
   after the flush, and the stock `/etc/nftables.conf` also clears the Incus
   tables and any other rules, so stop project VMs before host nftables
   maintenance. A failed restore marks `nftables.service` as failed. At boot, an
   unsafe saved policy (for example, one owned by a non-root user) fails the
   required firewall unit and blocks Incus and the proxy from starting. With
   guests stopped and `/etc/devvm` root-owned and not writable by other users,
   regenerate the policy with
   `sudo /usr/local/lib/devvm/devvm-host-network firewall` before restarting
   the firewall unit, Incus and the proxy. The installer links
   `/usr/local/bin/devvm` directly to the Go binary. Existing scripts can still
   execute or source `/usr/local/lib/devvm/devvm.sh` in Bash.
2. Ensure your shell is in the `incus-admin` group (`newgrp incus-admin` or
   re-login) so `devvm` can talk to the Incus socket.

### Lifecycle

Run these from the project's directory, or pass the same `--name PROJECT` on each invocation.

| Command | Effect |
|---|---|
| `devvm` (or `devvm up`) | Create or start the project VM, clone a public HTTPS origin if needed after guest setup, and enter a shell. |
| `devvm shell` | Attach to a running VM without starting it or cloning. |
| `devvm resize` | Change CPU, memory or root disk capacity on a stopped VM. See [VM resource usage](#vm-resource-usage). |
| `devvm clean [--yes]` | Preview all recognized SafeClaude VMs and their dedicated bridges in the current local Incus project. Add `--yes` to remove them, including VM snapshots. |
| `devvm list` | List project VMs and their state. |
| `devvm stats` | Show per-VM and total CPU and RAM allocations and host usage for SafeClaude VMs in the current local Incus project. |
| `devvm upgrade` | Start an existing VM if needed and update its base setup, Docker and Claude Code. |
| `devvm rebuild-image` | Build or replace the private local base image for new VMs; takes no project name. |
| `devvm snapshot LABEL` | Save the project VM's disk. A snapshot can include guest credentials. |
| `devvm restore LABEL` | Replace the disk with that snapshot. A running VM reboots. Incus keeps its current network and configured limits. Check disk capacity after restoring an older snapshot. |
| `devvm doctor` | Check host enforcement, DNS and HTTPS from the guest, with an advisory (never failing) note on host VS Code Remote-SSH defaults, which the guest can override. Set `DEVVM_CHECKOUT` to the SafeClaude checkout to compare the source and installed allowlists. |
| `devvm help` | Show all commands. |

### VM resource usage

New VMs default to 4 vCPUs, 8 GiB of RAM and a 40 GiB root disk. For example,
`DEVVM_CPUS=2 DEVVM_MEMORY=4GiB DEVVM_DISK=20GiB devvm up` sets the size at creation.
Creation flags such as `devvm up --memory 12GiB` override the corresponding environment
variables for a new VM. Resume an existing VM with plain `devvm up`. The vCPU count is
not a reservation of host cores.

To [resize an existing VM](QUICKSTART.md#resize-a-project-vm) on the local Incus
server, run `devvm stop`, then `devvm resize --cpus 6 --memory 12GiB --disk 80GiB`,
then `devvm up`. Use the same directory or `--name PROJECT` throughout. Supply at
least one flag. Omitted resources keep their settings. Use positive whole numbers
with units such as MiB or GiB for memory and disk. Disk size is the new total
capacity and can only grow.

On a directory storage pool, restoring a snapshot from before a disk increase
can restore the smaller disk while Incus still shows the larger limit. Stop
the VM and repeat `devvm resize --disk 80GiB` with the desired capacity to
reapply the limit. Incus may show the equivalent size in bytes. Check
`lsblk` and `df -h /` after boot to verify the disk and filesystem.

Run `devvm stats` from any directory on the Linux host. It is read-only and needs no guest agent or monitoring stack. It covers SafeClaude VMs in the current project on the local Incus server and, on a cluster, only this host. VMs are identified the same way as for `devvm clean`: by their generated name and matching SafeClaude bridge, including the legacy `devvmbr0` bridge.

- **Allocations** (`vCPUs`, `RAM`) include stopped VMs and use the effective Incus config, including profiles. If no limit is set, Incus defaults to 1 vCPU and 1 GiB.
- **Host usage** is sampled over about one second. `1.00` CPU means one fully used host logical core; `RSS` is resident memory for the VM's QEMU process, not memory usage inside the guest. Shared pages can appear in more than one VM's RSS.
- Stopped VMs show `-` for usage. If a process cannot be sampled (for example, it restarted or `/proc` restricts access), its usage and the corresponding totals show `n/a` instead of zero.

Host usage does not include shared services such as Incus and the egress proxy, QEMU helper processes, or other host workloads. It isn't a measure of the host's remaining capacity.

For continuous monitoring, [Incus metrics](https://linuxcontainers.org/incus/docs/main/metrics/) can be scraped with Prometheus. These queries use Incus's instance metrics, which can differ from the QEMU process metrics in `devvm stats`. Filter by `instance` and `project` as needed to scope the total to your host and Incus project.

```promql
sum(rate(incus_cpu_seconds_total{type="virtual-machine",name=~"devvm-.*",mode=~"user|nice|system|irq|softirq"}[5m]))
sum(incus_memory_MemTotal_bytes{type="virtual-machine",name=~"devvm-.*"} - incus_memory_MemAvailable_bytes{type="virtual-machine",name=~"devvm-.*"})
```

### Cloud and cluster tools

The [optional cloud installer](QUICKSTART.md#optional-cloud-tools) adds gcloud, Pulumi, kubectl, Helm and minikube. The Docker driver runs inside the project VM.

## Guest toolbox

`devvm-guest setup` (root) installs the minimum: git, `gh`, Docker, Claude
Code and the `dev` user. The Go helper downloads the upstream Claude installer
and runs it only after a successful download, in a fresh `dev` login. Setup skips
an existing executable; upgrade runs its updater as `dev`.

`/usr/local/bin/devvm-guest tools` (as `dev`, optional) adds
shell tools, compilers, Python, Node (current LTS,
switchable), Bun, mise, linters, Neovim, the Codex/Gemini/Cursor CLIs and the
`yolo-*` aliases — in five groups (`base`, `node`, `mise`, `agents`, `git`).
Both are idempotent. Run `devvm upgrade` on the host to put the binary in an existing guest.
Run the optional groups by hand inside the VM. See [QUICKSTART.md](QUICKSTART.md). Everything the toolbox
downloads is on `allowlist.conf`, which also carries the two hosts mise itself
needs (`mise-versions.jdx.dev`, `tuf-repo-cdn.sigstore.dev`).
The [personal setup guide](PERSONAL.md) covers optional dotfiles, gstack and guest-local authentication.

The unified executable enters guest mode when installed as `devvm-guest`.
It recognizes the five legacy names by executable basename. Guest setup installs
only the helper and its `gh-auth-setup` symlink, not a host login. The release
and host runtime retain standalone shell adapters for explicit interpreter
calls. After changing the Go alias table, run `go generate ./internal/guest`
from the repository root and commit the updated adapters.
To run the offline personal and login parity tests against it, run from the repository root:

```sh
scratch=$(mktemp -d)
CGO_ENABLED=0 go build -o "$scratch/devvm-guest" ./cmd/devvm
DEVVM_GUEST_BINARY="$scratch/devvm-guest" python3 -B test/guest-personal-test.py
rm -r "$scratch"
```

## Adding hosts

Sooner or later a build wants a host that isn't on `allowlist.conf`. The symptom
inside the VM is `Could not resolve host` (allowlist-only DNS). On the **host**:

```bash
devvm allow crates.io static.crates.io   # add + apply live
devvm allow                              # list base domains and local additions
devvm allow --rm crates.io               # remove
devvm allow --refresh                    # re-apply the list, change nothing
```

- Extras go in `/etc/devvm/allowlist.local` — root-owned, on the host, outside
  the checkout — and are merged with `allowlist.conf` by both layers (DNS and
  the proxy). Nothing in a guest can reach that file, so an agent can
  tell you which host it needs but cannot allow it itself. The file survives
  `install-host.sh` re-runs.
- It applies **live**: no VM restart, and it never touches a VM. Adding a host
  leaves open connections alone. **Removing one restarts the proxy**, which
  cuts every open connection from every devvm VM (including to the host just
  removed); clients reconnect. It is
  **machine-wide** across all project bridges.
- **Exact host names only**, no wildcards: each layer works per name. A pasted
  URL is trimmed to its host.
- A download often needs a *second* host — the one it redirects to (a blob CDN,
  a regional mirror). `curl -sIL <url> | grep -i '^location'` in the VM shows
  it. Example: `registry.k8s.io` redirects manifests to a regional
  `<region>-docker.pkg.dev`, which depends on where you are and so isn't on the
  base list.
- A host everyone needs — including a redirect target like the blob CDNs above —
  belongs in `allowlist.conf` via a PR (a **minor** bump), followed by
  `sudo ./install-host.sh`.
- "Already allowed" is judged against the **installed** list
  (`/usr/local/lib/devvm/allowlist.conf`), not the checkout: after pulling a
  newer `allowlist.conf`, re-run `sudo ./install-host.sh` to put it in force.

## Allowlist / posture

Changes to the egress surface, including additions to `allowlist.conf`, require a **minor** bump.

## Fleet note

For many autonomous agents (no Docker/minikube), the substrate is **Firecracker**
(microVM density, snapshot/restore). The egress model — by-name allowlist
proxy + default-deny — is the same control plane across dev box and
fleet.
