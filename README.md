# SafeClaude

SafeClaude runs coding agents in an Ubuntu VM on a Linux host with KVM. [macOS and WSL2 are unsupported](vm/README.md#unsupported-hosts). The `devvm` command creates one Incus VM per project. Each guest has its own kernel and Git clone. The host enforces the DNS and web egress allowlist. Docker and minikube run inside the guest.

## Install

On Ubuntu 22.04/24.04/26.04 or Debian 13 (amd64 or arm64), run this as your **normal user**.

Ubuntu 22.04 support starts with v1.7.0 and requires the updated HAProxy package from Ubuntu’s Jammy security or updates archive.

```bash
curl -fsSL https://github.com/kurtb/safeclaude/releases/latest/download/install.sh | bash
```

Starting with v1.6.0, the script downloads one prebuilt `devvm` for your CPU, checks its SHA-256 and requests sudo once. It rechecks a root-owned copy and runs `devvm install`. The Go binary contains the installer, network policy and service files. It installs the host packages and makes `devvm` available at `/usr/local/bin/devvm`.

You need Bash, curl or GNU Wget, standard tools including `sha256sum`, and sudo access. You can start without a source checkout, Go, Git, GitHub CLI or a GitHub account. APT supplies Git if needed. [Build from source](#build-from-source) if you want to try local changes.

**What you trust changed in v1.6.0.** The pipe trusts GitHub and HTTPS for the script. The script checks the binary against its own pinned checksum. Anyone able to replace both downloads could also change the checksum. The v1.4.0 and v1.5.0 scripts required Git and GitHub CLI to verify provenance automatically. For independent verification now, [verify a saved installer](#verify-a-release) before running it.

With Wget, use `wget -qO- https://github.com/kurtb/safeclaude/releases/latest/download/install.sh | bash`. Enable `set -o pipefail` in automation to propagate download failures.

### Set up Incus once

Check the command with `devvm help`. On a **new Incus host**, initialize storage and give your trusted operator account host administrator privileges.

```bash
sudo incus admin init --minimal
sudo usermod -aG incus-admin "$USER"
```

Log out and back in to activate the group. On an existing host, check `incus storage list` first and skip initialization if already configured. See the [host prerequisites](vm/QUICKSTART.md#phase-0--host-prerequisites-one-time) for KVM and standalone dnsmasq compatibility.

## Start a project

On the **host**, build the local base image once to skip guest setup on each new VM:

```bash
devvm rebuild-image
cd ~/path/to/your-project
devvm                  # clone a public HTTPS origin and enter the guest as dev
```

The private image contains only the base tools and never comes from a project VM. Rebuild it to update new VMs; existing VMs are unchanged. Without a prepared image, `devvm` opens a bare root shell: exit, run `devvm upgrade` on the host, then run `devvm` again. Run `devvm doctor` on the host to check the tools and network.

Fresh guests install Docker from Docker's signed APT repository at `download.docker.com`, already on the stock allowlist. No local allowlist changes are needed.
Upgrade disables the guest's DNS cache so stale aliases don't trigger off-list lookups; DNS and egress are still enforced on the host.

Run `devvm allow` on the host to see the installed base domains and local additions. To [add a domain](vm/README.md#adding-hosts) for all project VMs, run `devvm allow api.example.com`.

Edit the guest clone under `~/workspace`. For a private repo, log in with `gh-auth-setup` inside the guest, then clone there. Run `claude login` inside the guest as well. Guest setup installs Claude Code as `dev`, the same user you log in as. Use `devvm stop` on the host to shut down the VM and `devvm` to resume. The [quickstart](vm/QUICKSTART.md) covers optional tools, file transfers, editor setup and snapshots. See the [VM security model](vm/README.md) for the allowlist and its limitations.

New VMs get 4 vCPUs and 8 GiB of RAM by default. Run `devvm stats` on the host to see [CPU and RAM allocations and usage](vm/README.md#vm-resource-usage) across SafeClaude VMs in the current local Incus project.

If downloads reset under load, see [proxy connection limits](vm/QUICKSTART.md#proxy-connection-limits) to check whether the project's proxy quota is full.

To start over, run `devvm clean` on the host to preview all SafeClaude VMs and dedicated bridges in the current local Incus project. `devvm clean --yes` permanently deletes the listed resources, including snapshots and guest clones.

## Size a project VM

On the Incus host, use `devvm up --cpus 6 --memory 12GiB --disk 80GiB` to create a VM with those resources. For an existing VM, save your work, exit the guest and run these commands from the same project directory. If you created it with `--name PROJECT`, repeat that option on each command.

```bash
devvm stop
devvm resize --cpus 6 --memory 12GiB --disk 80GiB
devvm up
```

Specify only the resources you want to change. CPU and memory can increase or decrease. The disk can only grow. Use `sudo` consistently if that's how you run `devvm`.

**Inside Multipass**, stop the project VM first. If the outer VM also needs more resources, exit Multipass and run the following on its host before resizing the project VM. Choose sizes that leave room for each host OS.

```bash
mp=INSTANCE_NAME
multipass stop "$mp"
multipass set "local.$mp.cpus=8"
multipass set "local.$mp.memory=16G"
# Optional, only to grow a smaller disk
# multipass set "local.$mp.disk=120G"
multipass start "$mp"
multipass shell "$mp"
```

Return to the project directory inside Multipass, run `devvm resize`, then `devvm up`. See the [quickstart](vm/QUICKSTART.md#resize-a-project-vm) to check the guest's new disk and filesystem sizes.

## Forward a guest port on demand

Open a tunnel any time after guest setup. Each listener binds to loopback, so other machines cannot connect to it directly. Other users on the same machine can reach it. Forward only services you trust.

**Inside the project VM**, start your app on `127.0.0.1:3000` and check it with `curl http://127.0.0.1:3000`. Leave the app running.

**On the Incus host** (inside Multipass if you use it), open a second terminal in the project directory. Save the SSH configuration once per project, replacing `myproject` with a unique label. Use the same `--name` as at launch if you supplied one.

```sh
mkdir -p -m 700 ~/.ssh
devvm ssh-config > ~/.ssh/myproject.conf && head -1 ~/.ssh/myproject.conf
```

Replace `VM_NAME` with the name after `Host` on the printed line. Run this whenever you want to forward the port.

```sh
ssh -F ~/.ssh/myproject.conf -NT -o ExitOnForwardFailure=yes \
  -L 127.0.0.1:3000:127.0.0.1:3000 VM_NAME
```

If you normally run `sudo devvm`, use these commands for both steps so the SSH config and keys belong to root.

```sh
sudo -H sh -c 'devvm ssh-config > /root/myproject.conf && head -1 /root/myproject.conf'
sudo -H ssh -F /root/myproject.conf -NT -o ExitOnForwardFailure=yes \
  -L 127.0.0.1:3000:127.0.0.1:3000 VM_NAME
```

Keep the tunnel running and open <http://127.0.0.1:3000> on the Incus host. SSH reaches the guest through the Incus socket. The guest needs no network SSH listener or firewall change. Regenerate the config after upgrading devvm.

### From a Mac through a remote Ubuntu host and Multipass

Keep the first tunnel running inside Multipass. On the outer Ubuntu host, run `multipass list` to find the instance's IPv4 address. Your Mac needs SSH access to both Ubuntu and the Multipass instance. If you've only used `multipass shell`, authorize your Mac's public key for the instance's `ubuntu` account first.

On your Mac, substitute your usual Ubuntu SSH destination and the instance address.

```sh
ssh -J user@REMOTE_UBUNTU -NT -o ExitOnForwardFailure=yes \
  -L 127.0.0.1:3000:127.0.0.1:3000 ubuntu@MULTIPASS_IP
```

Open <http://127.0.0.1:3000> on the Mac. To use a different Mac port, change only the first `3000` in the Mac command. Press Ctrl-C in each tunnel terminal to close it. You can add another port later by opening another tunnel at each hop while the VM runs.

## Upgrade or repair

Repeat the one-liner to upgrade the host. A saved v1.6.0 or newer script reinstalls its original version. The release lock rejects a downgrade after a newer successful install during the same boot. Your Incus storage, VMs and guest clones persist.

The installer requires the `incus-admin` group provided by Incus. It creates
`/usr/local/lib/devvm/sizing.lock` for root and that group. Every project VM
start, including plain `devvm up`, and every resize needs this directory.
If it's missing, rerun the host installer. If access is denied, run as root
with `sudo` or use an authorized `incus-admin` session.

If a start overlaps a resize or two resizes overlap on the same host, the
second command fails immediately. Retry when the first operation finishes.

If installation was interrupted or a network helper is missing, rerun the installer before starting guests. Run `devvm allow --refresh` on the host to update running VMs. The next `devvm up` also applies the policy. Run `devvm upgrade` from each project checkout to update that guest’s tools.

If validation fails, correct the reported allowlist line and repeat the refresh. When only root can read the local list, DNS validation may prompt for sudo, including during `devvm doctor`.

## How installation works

1. **Release build.** The [packager](ci/package-vm.sh) compiles one Go executable per architecture. It fills the [script template](vm/install.sh) with the version, sizes and SHA-256 hashes and publishes the generated script through the [release workflow](.github/workflows/release.yml).
2. **Download.** GitHub resolves `latest` once when you fetch the script. The script downloads only the pinned executable for your CPU. After checking it, the script uses sudo to copy and recheck it in a private root-owned directory.
3. **Host installation.** [Release installation](internal/release/apply_linux.go) checks root privileges and takes the install lock. [Stage](vm/assets.go) writes the embedded files and the running executable into a temporary directory. The [Go installer](internal/hostinstall/install.go) installs [packages](internal/hostinstall/packages.go), checks prerequisites and [installs the command, firewall hooks and proxy services](internal/hostinstall/runtime.go). The host commands and guest helper use identical executable bytes.

### What changes on the host

- **Packages.** APT installs or updates `ca-certificates`, `curl`, `gpg`, `gpgv`, `incus`, `incus-client`, `haproxy`, `nftables`, `dnsmasq-base`, `jq`, `bind9-dnsutils` and their dependencies. The installer adds `git` if missing.
- **Files.** The installer places the runtime and network policy under `/usr/local/lib/devvm` and links `/usr/local/bin/devvm` to the executable. Rerun the release installer to update these files.
- **Services.** It installs `devvm-proxy.service`, enables and starts `devvm-firewall.service`, and adds `nftables.service.d/devvm.conf` under `/etc/systemd/system`.

The installer configures the signed stable Incus APT channel. A new source uses Zabbly's fingerprint-checked signing key scoped to that source. An existing Zabbly source keeps its `Signed-By` setting, but the package check still requires the pinned key over HTTPS and rejects `trusted=yes` sources.

### Verify a release

For optional independent verification, install Git and [GitHub CLI](https://cli.github.com/) 2.72.0 or later. Download **release-provenance.json** and either **install.sh** or **devvm.tar.gz** from the same [GitHub release](https://github.com/kurtb/safeclaude/releases). The bundle is signed for this repository's Release workflow on `main` on a GitHub-hosted runner. GitHub CLI checks the bundle against its default Sigstore trust roots, not keys supplied with the release. Run the following from the download directory:

```bash
tag=vX.Y.Z   # the release you downloaded
asset=install.sh  # or devvm.tar.gz for an offline bundle
(
  set -eo pipefail
  gh_config=$(mktemp -d)
  trap 'rm -rf -- "$gh_config"' EXIT
  ref=refs/tags/$tag
  commit=$(GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null GIT_TERMINAL_PROMPT=0 GIT_ALLOW_PROTOCOL=https \
    git ls-remote --exit-code https://github.com/kurtb/safeclaude.git "$ref" "$ref^{}" |
    awk -v ref="$ref" '$2 == ref { tag = $1 } $2 == ref "^{}" { peeled = $1 }
                      END { print (peeled ? peeled : tag) }')
  [[ $commit =~ ^[a-f0-9]{40}$ ]]
  env -u GH_TOKEN -u GITHUB_TOKEN -u GH_ENTERPRISE_TOKEN -u GITHUB_ENTERPRISE_TOKEN \
    GH_CONFIG_DIR="$gh_config" GH_PROMPT_DISABLED=1 \
    gh attestation verify "$asset" --hostname github.com --bundle release-provenance.json \
    --repo kurtb/safeclaude --source-ref refs/heads/main \
    --source-digest "$commit" --signer-workflow kurtb/safeclaude/.github/workflows/release.yml \
    --deny-self-hosted-runners
)
```

**Run the exact copy you verified.** If you verified `install.sh`, run `bash ./install.sh` in that directory. Only that saved copy is authenticated. Repeating the curl pipe downloads another script and skips the attestation check.

If you verified `devvm.tar.gz`, extract it in a private directory with `tar -xzf devvm.tar.gz`, then run `sudo ./devvm/install-host.sh`. Use this route to select an older release through v1.5.0 because those scripts look up the latest release each time.

The commit check rejects an older signed archive swapped into a newer release. To avoid trusting the tag itself, use the release commit SHA from another source you trust. Releases through v1.2.0 are unsigned; v1.3.0 has online attestations but no downloadable provenance bundle. Its installer only checks the checksum: to verify v1.3.0, check `devvm.tar.gz` directly, signing in to `gh` and omitting `--bundle release-provenance.json`.

## Architecture

SafeClaude is one Go binary with no third-party modules. It runs in three places: as your user, as root on the host, and inside the guest. The guest is untrusted, so the host enforces all network policy.

### How it runs

```mermaid
flowchart LR
  subgraph host["Linux host"]
    cli["devvm<br/>host CLI"]
    incus["Incus daemon<br/>VMs, disks, bridges"]
    helper["devvm-host-network<br/>root helper"]
    dns["dnsmasq<br/>allowlist-only DNS"]
    nft["nftables<br/>default-deny firewall"]
    proxy["HAProxy<br/>allowlist by name"]
    subgraph vm["Project VM (untrusted)"]
      guest["devvm-guest<br/>setup and tools"]
      agents["agents, Docker<br/>and your clone"]
    end
  end
  web["Allowlisted sites"]

  cli -->|incus CLI| incus
  cli -->|sudo apply| helper
  incus -->|configures| dns
  incus -->|runs| vm
  helper -->|loads rules| nft
  helper -->|writes config| proxy
  vm ==>|all traffic| nft
  nft ==>|ports 80 and 443| proxy
  nft -->|DNS| dns
  proxy ==>|resolves the name itself| web
```

`devvm`, `devvm-guest` and `devvm-host-network` are copies of the same executable. [cmd/devvm](cmd/devvm/main.go) chooses the behavior from the file name; `dispatch` in that file lists every accepted name, including the release verifier and older script names. The name grants no authority: each privileged operation checks that it is running as root.

Running `devvm` in a project directory does the following:

1. **Identify the project.** Derive the VM name from the directory path and read the Git origin, removing any embedded credentials.
2. **Prepare the network.** Create a bridge for this project with no NAT and allowlist-only DNS.
3. **Create the VM, stopped.** Use the prepared base image if there is one, otherwise stock Ubuntu.
4. **Check isolation.** Require exactly one managed root disk and one project network card, with no `raw.*` Incus config.
5. **Apply egress policy.** Run the root helper through sudo to load the firewall, then the proxy.
6. **Start and enter.** Boot the VM if needed, clone a public HTTPS origin inside it once the `dev` user exists, and open a shell.

`prepare` in [network.go](internal/lifecycle/network.go) covers steps 2 to 5. It also maintains the older shared bridge and checks the host DNS service. All of this finishes before a new VM first boots.

### Go packages

Arrows mean "imports". This shows every first-party import in non-test code.

```mermaid
flowchart TD
  cmd["cmd/devvm"]
  cmd --> release & operator & inventory & lifecycle & guest & hostinstall & hostnet & incus
  release --> hostinstall & vm
  hostinstall --> preflight
  operator --> lifecycle & guestdoctor & preflight & incus & guestout & devlogin
  lifecycle --> hostnet & preflight & incus & guestout & devlogin
  inventory --> incus
  guest --> guestdoctor & devlogin
  guestdoctor --> devlogin
```

| Package | Responsibility |
|---|---|
| [cmd/devvm](cmd/devvm) | Parses commands, edits the allowlist and dispatches to the other packages |
| [lifecycle](internal/lifecycle) | Creates, starts, enters, snapshots and removes VMs; builds the base image |
| [operator](internal/operator) | `doctor`, `ssh-config` and `cp` |
| [inventory](internal/inventory) | `clean` and `stats` across project VMs |
| [incus](internal/incus) | Runs the Incus CLI, limits output size and checks VM isolation |
| [hostnet](internal/hostnet) | Validates the allowlist; renders and applies firewall and proxy policy as root |
| [release](internal/release) | Verifies and installs a release as root |
| [hostinstall](internal/hostinstall) | Installs host packages, runtime files and systemd units |
| [preflight](internal/preflight) | Checks host package versions, signatures and conflicting services |
| [guest](internal/guest) | Provisions the VM: Docker, the `dev` user, Claude Code and optional tools |
| [guestdoctor](internal/guestdoctor) | Checks tools, DNS and HTTPS from inside the VM |
| [guestout](internal/guestout) | Removes terminal control characters from non-interactive guest output |
| [devlogin](internal/devlogin) | Builds commands that run as `dev` in the VM |
| [vm](vm) | Embeds the network policy, service files and shell adapters in the binary |

Three standalone tools stay out of the release: [coverage](test/coverage) enforces 100% statement coverage, [release-scan](test/release-scan) blocks a release with open security findings, and [release-version](test/release-version) chooses the next tag.

To learn the code, start with [main.go](cmd/devvm/main.go), then [lifecycle.go](internal/lifecycle/lifecycle.go), the [firewall template](internal/hostnet/firewall.nft.tmpl) and the [proxy policy](vm/proxy/haproxy.cfg). The [boundary model](vm/README.md#boundary-model-linux-driver) explains the network rules and their limits.

## Build from source

Use a trusted checkout and the Go version in [go.mod](go.mod). To compile the CLI and try its help locally as a normal user, run these commands on Linux.

```bash
git clone https://github.com/kurtb/safeclaude.git
cd safeclaude
go test ./...
CGO_ENABLED=0 go build -o ./devvm ./cmd/devvm
./devvm help
```

To run VMs with your checkout’s changes, install the matching host services and policy. Make sure Go is on sudo’s `PATH`. The helper builds from your working tree, including local edits, and invokes the Go host installer.

```bash
sudo ./vm/install-host.sh
devvm help
```

Then [set up Incus once](#set-up-incus-once) and [start a project](#start-a-project). Use absolute directories in `PATH` for Incus and Git. To check package prerequisites without installing, run `./vm/install-host.sh --check` as your normal user.

To reproduce a release build, check out the corresponding tag and run the following from the repository root. The packager reads committed files at `HEAD` and requires GNU tar. The generated installer fetches binaries from the named **GitHub release**. Use the checkout helper above to install local changes.

```bash
out=$(mktemp -d)
./ci/package-vm.sh "$out" v1.6.0
(cd "$out" && sha256sum -c devvm.tar.gz.sha256)
```

The Go module starts at the repository root. [cmd/devvm](cmd/devvm) dispatches commands to [internal](internal). Run `go test ./...` from the root. [test](test) holds integration checks and standalone test tools, [ci](ci) builds and verifies releases, and [vm](vm) holds the installers, compatibility scripts, documentation and network policy shipped with the binary. See the [runtime and test design](vm/README.md#runtime-and-test-design).

## Migrating from the Docker runner

**The host Docker runner and its GHCR image are retired.** Previously published image tags remain available. The supported command is `devvm`. The VM installer leaves existing containers, volumes and project checkouts alone.

1. The old runner bind-mounted your host project. Review and commit or otherwise back up any local changes you want to keep. Push the commits you want the guest to clone.
2. Inventory old containers and volumes with `docker ps -a --filter name=safeclaude-` and `docker volume ls --filter name=safeclaude-`. The old home directory was in a named volume mounted at `/home/ubuntu`. Copy out individual files you need before removing anything. For example, `docker cp safeclaude-PROJECT:/home/ubuntu/notes.txt ./notes-backup.txt` works with a stopped container. Keep credentials scoped to the new guest.
3. Remove the old `safeclaude.zsh` source line or the installer-managed `# >>> safeclaude >>>` block from your shell startup file. Open a new shell, install the VM release and start the project as above. Use `devvm cp push` for selected local files.
4. Once you have verified your backups and guest clone, you can remove the old container and its volume by their exact names. Removing the volume permanently deletes its contents.

The [v0.5.0 documentation](https://github.com/kurtb/safeclaude/tree/v0.5.0) covers the retired runner.

## Publishing a release

Before running **Release** on `main`, create a dedicated Devin service user in the organization connected to this repository. Grant `UseCodeScans` and `ViewCodeScans` at the organization level. Limit repository access to SafeClaude where granular grants are available. [Devin Code Scans API](https://docs.devin.ai/api-reference/v3/code-scans/triggering-code-scans)

In this repository's GitHub Actions settings, store the service user's key as the secret `DEVIN_API_KEY`. Set `DEVIN_ORG_ID` to the organization ID as either a variable or a secret. A nonempty variable takes precedence.

Each dispatch sends the repository name and commit SHA to Devin Security, which reads the code at that commit through the Git integration. The workflow logs the scan link and waits up to three hours. Every release, including a hotfix, requires a completed scan with zero open findings across all severities.

Review any findings in Devin Security and rerun **Release** on the verified fix. If the API is unavailable or the scan times out, check the linked scan and dispatch **Release** again once the service recovers. A new dispatch starts a fresh scan.
