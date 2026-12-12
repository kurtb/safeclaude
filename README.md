# SafeClaude

SafeClaude runs coding agents in an Ubuntu VM on a Linux host with KVM. The `devvm` command creates one Incus VM per project. Each guest has its own kernel and Git clone. The host enforces the DNS and web egress allowlist. Docker and minikube run inside the guest.

## Install

On the Linux host, run as your normal user:

```bash
curl -fsSL https://github.com/kurtb/safeclaude/releases/latest/download/install.sh | bash
```

Rerun the same command to upgrade the host. The script resolves the latest stable release, downloads its bundle and checks its SHA-256 checksum as your user. It then uses sudo to install host packages, the system-wide CLI, and firewall and proxy services. A new Incus APT source uses Zabbly's fingerprint-checked signing key scoped to that source. An existing Zabbly source keeps its `Signed-By` setting, but the package check still requires the pinned key over HTTPS and rejects `trusted=yes` sources.

This command trusts the SafeClaude GitHub release and HTTPS. The bundle and checksum come from the same release, so the checksum detects corruption but not a replaced release. To check build provenance, see [Verify a release](#verify-a-release). To inspect the script first, download `install.sh` from the [latest release](https://github.com/kurtb/safeclaude/releases/latest), read it, then run `bash ./install.sh`. For unattended shell pipelines, enable `set -o pipefail` to propagate a curl failure.

Running it again on the same release reapplies the host installation. Your Incus storage, project VMs and guest clones persist. To update the tools inside a guest, run `devvm upgrade` from its project directory.

To install a specific version, download **devvm.tar.gz** and **devvm.tar.gz.sha256** from that [GitHub release](https://github.com/kurtb/safeclaude/releases) and follow [Verify a release](#verify-a-release). The installer configures the signed stable Incus APT channel and installs the host tools on Ubuntu 24.04/26.04 or Debian 13 (amd64 and arm64). To install from a trusted checkout, run `sudo ./vm/install-host.sh`.

On a fresh Incus host, initialize storage with `sudo incus admin init --minimal`. On an existing installation, check `incus storage list` first. Give your trusted operator account access with `sudo usermod -aG incus-admin "$USER"` and log back in. The group grants host administrator privileges.

If a vendor package such as DGX Dashboard requires `dnsmasq`, keep it installed. Leave an inactive, disabled `dnsmasq.service` as it is. SafeClaude also accepts an inactive, persistently masked service. Incus runs its own DNS and DHCP processes on the VM bridges. If you rely on the standalone service, see the [host prerequisites](vm/QUICKSTART.md#phase-0--host-prerequisites-one-time) before installing.

### Verify a release

Releases published after v1.2.0 carry GitHub build provenance attestations for `install.sh` and `devvm.tar.gz`. Each attestation is signed for this repository's Release workflow, run from `main` on a GitHub-hosted runner. Releases up to v1.2.0 have no attestations, so `gh attestation verify` fails for them. The piped install doesn't check attestations.

To verify a release before anything runs as root, install the [GitHub CLI](https://cli.github.com/) and sign in with `gh auth login`. Download **devvm.tar.gz** and **devvm.tar.gz.sha256** from the release, then run:

```bash
tag=vX.Y.Z   # the release you downloaded
commit=$(gh api "repos/kurtb/safeclaude/commits/$tag" --jq .sha) &&
  gh attestation verify devvm.tar.gz --repo kurtb/safeclaude --source-ref refs/heads/main \
    --source-digest "$commit" --signer-workflow kurtb/safeclaude/.github/workflows/release.yml \
    --deny-self-hosted-runners &&
  sha256sum -c devvm.tar.gz.sha256 && tar -xzf devvm.tar.gz && sudo ./devvm/install-host.sh
```

Verification fails for a file the Release workflow didn't build, even when its checksum matches. `--source-digest` binds the file to the commit that the release tag points to, so an older signed bundle swapped into a newer release also fails. GitHub immutable releases, when enabled for the repository, also stop a published tag or its assets from being changed. To avoid trusting the tag when you verify, set `commit` to the release commit SHA from another source you trust. Don't install a release that fails verification. To check a downloaded `install.sh`, run the same `gh attestation verify` command on it before `bash ./install.sh`. That script checks the bundle it downloads only against the release checksum.

After installing the host upgrade, run `devvm allow --refresh` to apply the new firewall rules to existing VMs. The next `devvm up` also applies them. If validation fails, correct the reported allowlist line and repeat the refresh. When only root can read the local list, DNS validation may prompt for sudo, including during `devvm doctor`.

## Start a project

From the **host**, in the project's Git checkout:

```bash
devvm            # first boot opens a bare guest shell
exit             # back on the host
devvm upgrade    # install the dev user, GitHub CLI, Docker and Claude Code
devvm doctor     # check the guest tools, firewall, DNS and proxy
devvm            # clone a public HTTPS origin and enter the guest as dev
```

Edit the guest clone under `~/workspace`. For a private repo, log in with `gh-auth-setup` inside the guest, then clone there. Run `claude login` inside the guest as well. Use `devvm stop` on the host to shut down the VM and `devvm` to resume. The [quickstart](vm/QUICKSTART.md) covers optional tools, file transfers, editor setup and snapshots. See the [VM security model](vm/README.md) for the allowlist and its limitations.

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
