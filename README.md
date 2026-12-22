# SafeClaude

SafeClaude runs coding agents in an Ubuntu VM on a Linux host with KVM. [macOS and WSL2 are unsupported](vm/README.md#unsupported-hosts). The `devvm` command creates one Incus VM per project. Each guest has its own kernel and Git clone. The host enforces the DNS and web egress allowlist. Docker and minikube run inside the guest.

The Go module starts at the repository root. [cmd/devvm](cmd/devvm) dispatches commands to [internal](internal). Run `go test ./...` from the root. [test](test) holds integration checks and standalone test tools, [ci](ci) builds and verifies releases, and [vm](vm) holds the installers, compatibility scripts, documentation and network policy shipped with the binary. See the [runtime and test design](vm/README.md#runtime-and-test-design).

## Install

Run this as your **normal user** on Ubuntu 24.04/26.04 or Debian 13 (amd64 or arm64).

```bash
curl -fsSL https://github.com/kurtb/safeclaude/releases/latest/download/install.sh | bash
```

The single-binary installer starts with **v1.6.0**. The v1.4.0 and v1.5.0 installers require Git and GitHub CLI 2.72.0 or later.

You need Bash, curl or GNU Wget, standard Linux tools including `sha256sum`, and sudo access. With Wget, use `wget -qO- https://github.com/kurtb/safeclaude/releases/latest/download/install.sh | bash`. The installer can install Git for you. You can start without Go, GitHub CLI or a GitHub account.

GitHub resolves `latest` once. The published script pins the release version and SHA-256 for each CPU. It downloads one executable, checks its digest, then calls sudo once. A small Bash command copies the bytes into a private root-owned directory and rechecks the digest before running `devvm install`. Go installs the host packages, command, embedded network policy and services.

**What you trust changed in v1.6.0.** The one-liner trusts GitHub and HTTPS for the script. Previous installers used GitHub CLI to authenticate the binary’s build provenance automatically. The new script checks SHA-256 only, even when GitHub CLI is present. Anyone able to replace both downloads could also change the checksum. To independently authenticate the release workflow and source commit for the script and its pinned digests, [verify the release](#verify-a-release) before running it.

Repeat the one-liner to upgrade. A saved copy of the new script selects its original version. During a boot, the installer refuses to replace a newer successful release with an older one.

A new Incus APT source uses Zabbly's fingerprint-checked signing key scoped to that source. An existing Zabbly source keeps its `Signed-By` setting, but the package check still requires the pinned key over HTTPS and rejects `trusted=yes` sources. For unattended shell pipelines, enable `set -o pipefail` to propagate a curl failure.

Running it again on the same release reapplies the host installation. The installer updates the firewall service and nftables hooks together, keeping the old command paths available during upgrades. Your Incus storage, project VMs and guest clones persist. To update the tools inside a guest, run `devvm upgrade` from its project directory.

To install a specific version, follow [Verify a release](#verify-a-release). The installer configures the signed stable Incus APT channel and installs the host tools on Ubuntu 24.04/26.04 or Debian 13 (amd64 and arm64). To install from a trusted checkout, run `sudo ./vm/install-host.sh`; this path does not download a release or require `gh`.

Each Linux architecture has one Go executable. The release download, installed host commands and guest helper use identical bytes. The installer supplies the existing command names, and release installs need no Go toolchain. The installer links `/usr/local/bin/devvm` directly to the Go binary. Checkout installs build the executable locally with the Go version in [go.mod](go.mod). The read-only checkout package check also requires Go. An incomplete release never falls back to a checkout build. Use absolute directories in `PATH` for Incus and Git.

If a release install is interrupted or the network helper is missing, rerun the installer for that release before starting guests. Run `devvm allow --refresh` on the host, then `devvm upgrade` from each existing project's checkout.

On a fresh Incus host, initialize storage with `sudo incus admin init --minimal`. On an existing installation, check `incus storage list` first. Give your trusted operator account access with `sudo usermod -aG incus-admin "$USER"` and log back in. The group grants host administrator privileges.

If a vendor package such as DGX Dashboard requires `dnsmasq`, keep it installed. Leave an inactive, disabled `dnsmasq.service` as it is. SafeClaude also accepts an inactive, persistently masked service. Incus runs its own DNS and DHCP processes on the VM bridges. If you rely on the standalone service, see the [host prerequisites](vm/QUICKSTART.md#phase-0--host-prerequisites-one-time) before installing.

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

After successful verification, run `bash ./install.sh`. Older scripts through v1.5.0 look up the latest release each time. For a specific older version, verify its `devvm.tar.gz`, extract it in a private directory with `tar -xzf devvm.tar.gz`, then run `sudo ./devvm/install-host.sh`.

The commit check rejects an older signed archive swapped into a newer release. To avoid trusting the tag itself, use the release commit SHA from another source you trust. Releases through v1.2.0 are unsigned; v1.3.0 has online attestations but no downloadable provenance bundle. Its installer only checks the checksum: to verify v1.3.0, check `devvm.tar.gz` directly, signing in to `gh` and omitting `--bundle release-provenance.json`.

After installing the host upgrade, run `devvm allow --refresh` to apply the new firewall rules to existing VMs. The next `devvm up` also applies them. If validation fails, correct the reported allowlist line and repeat the refresh. When only root can read the local list, DNS validation may prompt for sudo, including during `devvm doctor`.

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

Edit the guest clone under `~/workspace`. For a private repo, log in with `gh-auth-setup` inside the guest, then clone there. Run `claude login` inside the guest as well. Guest setup installs Claude Code as `dev`, the same user you log in as. Use `devvm stop` on the host to shut down the VM and `devvm` to resume. The [quickstart](vm/QUICKSTART.md) covers optional tools, file transfers, editor setup and snapshots. See the [VM security model](vm/README.md) for the allowlist and its limitations.

New VMs get 4 vCPUs and 8 GiB of RAM by default. Run `devvm stats` on the host to see [CPU and RAM allocations and usage](vm/README.md#vm-resource-usage) across SafeClaude VMs in the current local Incus project.

If downloads reset under load, see [proxy connection limits](vm/QUICKSTART.md#proxy-connection-limits) to check whether the project's proxy quota is full.

To start over, run `devvm clean` on the host to preview all SafeClaude VMs and dedicated bridges in the current local Incus project. `devvm clean --yes` permanently deletes the listed resources, including snapshots and guest clones.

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
