# devvm quickstart (Linux + Incus) — a learning runbook

Stand up one project VM with host-enforced egress, verify the boundary, then run
Claude inside it. Runs on a **Linux host with KVM** (not inside a container or WSL2). See [unsupported hosts](README.md#unsupported-hosts).
Each step says *what* and *why*; run them yourself and read the output.

> Status: experimental. Read the known limitations in [`README.md`](README.md)
> before relying on it.

## Phase 0 — host prerequisites (one-time)

Incus uses the `dnsmasq-base` binary for each bridge. Some vendor packages also require the full `dnsmasq` package. Keep it installed and check the standalone service with `systemctl show -p LoadState,ActiveState,UnitFileState dnsmasq.service`. If it is loaded, inactive and disabled, leave it alone. An inactive, persistently masked service also works.

SafeClaude uses `dpkg-query` to check for the full package during installation, network refresh, VM startup, upgrade, restore and `devvm doctor`. These checks only cover the moment they run. A disabled service can still start on demand and compete with Incus for DNS and DHCP while guests run. If that happens, run `devvm stop` in each project and check `systemctl status dnsmasq.service`. Use a separate Incus host if you need the standalone service running.

If you applied a mask solely for SafeClaude and the service was originally disabled and inactive, you can restore that state.

1. Stop any running SafeClaude guests with `devvm stop` in each project.
2. Run `sudo systemctl unmask dnsmasq.service`.
3. Check the state again before starting a guest.

```bash
# 0a. Confirm hardware virt + nested virt (needed for minikube's kvm2 inside).
ls -l /dev/kvm                                  # must exist
cat /sys/module/kvm_intel/parameters/nested 2>/dev/null \
  || cat /sys/module/kvm_amd/parameters/nested  # want Y or 1
#   If it's N: echo "options kvm_intel nested=1" | sudo tee /etc/modprobe.d/kvm.conf
#   then: sudo modprobe -r kvm_intel && sudo modprobe kvm_intel   (AMD: kvm_amd)
```

## Phase 1 — install devvm on the host

Choose the [release installer](../README.md#install) for normal use. To try your own changes, follow [Build from source](../README.md#build-from-source) instead, then continue with Incus setup below.

```bash
# Run as your normal user. The installer requests sudo.
curl -fsSL https://github.com/kurtb/safeclaude/releases/latest/download/install.sh | bash
devvm help
```

Bash downloads the prebuilt `devvm` for your CPU, checks its SHA-256 and requests sudo once. The root-owned copy is checked again before `devvm install` runs. The Go binary carries the host installation steps, network policy and service files. [How installation works](../README.md#how-installation-works)

On a **new Incus host**, create a storage pool and default profile. On a configured host check `incus storage list` first and skip initialization.

```bash
sudo incus admin init --minimal
# incus-admin grants host administrator privileges. Add your own trusted user.
sudo usermod -aG incus-admin "$USER"
# Log out and back in to activate the group.
```

The v1.4.0 and v1.5.0 installers require Git and GitHub CLI 2.72.0 or later. Starting with v1.6.0, use Bash, curl or GNU Wget, standard tools such as `sha256sum` and sudo. The pipe trusts GitHub and HTTPS for the script. For independent verification, follow [Verify a release](../README.md#verify-a-release) before running the downloaded script.

Repeat the one-liner to upgrade the host. A saved copy of the new script pins its original version. Existing project VMs keep their storage and guest clones. Skip Incus initialization on an already configured host. Use `devvm upgrade` from a project checkout to update that guest's tools.

The host installer requires the `incus-admin` group provided by Incus. It
creates `/usr/local/lib/devvm/sizing.lock` for root and that group. All
project VM starts and resizes need it. Rerun the host installer if the directory
is missing. For permission errors, use `sudo` or an authorized `incus-admin`
session.

You can also run `sudo ./vm/install-host.sh` from a trusted checkout or `sudo ./devvm/install-host.sh` from a verified, unpacked release bundle. The installer refreshes APT and installs the latest stable Incus and required host packages on Ubuntu 22.04/24.04/26.04 and Debian 13 (amd64 or arm64). It uses the [signed Zabbly stable channel](https://github.com/zabbly/incus#stable-repository) as a host package publisher. The installer checks the provenance of Incus, HAProxy and the named enforcement packages: each APT index offering them must have a Release file signed by the distribution archive keyring or, for Incus, the pinned Zabbly key over HTTPS. Sources marked `trusted=yes`, and mirrors or proxies that re-sign Release files with their own key, fail the check. APT resolves their dependencies using the host’s configured repositories. A configured Incus host can keep its existing storage and profile. Run `incus storage list` before initializing an existing host.

Checkout and archive installs execute scripts from the distribution directory as root. Use a checkout or release you trust and keep that directory under your control during installation. Regular CLI use loads the installed, root-owned runtime. The installer retains an existing host-configured Zabbly stable repository and its `Signed-By` setting. When adding the repository itself, it verifies the published primary key fingerprint and scopes the key with `Signed-By`.

Release installs use the same Go executable for the CLI, network services, verifier and guest setup. Existing command names still work. Rerun the release installer if a helper is missing or mismatched. Only a checkout build needs Go. For trusted checkout installs, put the Go version in [go.mod](../go.mod) on the installer's `PATH`. Use absolute directories in `PATH` for Incus and Git.

Use `./vm/install-host.sh --check` for a read-only check against local APT metadata. A checkout builds the CLI locally, so even this check needs Go on PATH. You can run it without sudo. A release uses its bundled CLI. If the executable is missing, unpack the full verified archive again. On another supported Debian/Ubuntu configuration with manually provisioned packages, `sudo ./vm/install-host.sh --skip-packages` checks the same requirements and installs the CLI; the check needs `gpgv` and the distribution archive keyring package. The minimum versions are Incus 7.5.1 and HAProxy 2.8. Ubuntu 22.04 also supports its distribution HAProxy 2.4 package (2.4.30 or later in the 2.4 series) from the signed `jammy-updates` or `jammy-security` archive. Keep security updates enabled for Ubuntu’s backported fixes.

The installer replaces the original shell launcher with a link from `/usr/local/bin/devvm` to `/usr/local/lib/devvm/devvm`. If it refuses an unrelated file or link, inspect it and move it aside before retrying. If an upgrade is interrupted, rerun the same release installer.

**Rolling back to v1.4.0:** Its installer refuses all launcher symlinks. Have the verified older bundle ready first. Check that `readlink /usr/local/bin/devvm` prints exactly `../lib/devvm/devvm`. Only then run `sudo unlink /usr/local/bin/devvm` and reinstall the older bundle. The command will be unavailable until installation completes.

## Phase 2 — boot a project VM

```bash
devvm rebuild-image             # optional, once per Incus project that holds its own images
cd ~/path/to/your-project      # your Git checkout
devvm                          # create network+VM (first run), apply egress, boot and enter
```

The driver creates a dedicated bridge and subnet for the project, configures its DNS allowlist, and initializes the VM stopped. Before starting the VM it checks that the effective devices, including those inherited from Incus profiles, consist of one managed root disk and the project NIC, and that the effective config has no `raw.*` keys such as `raw.qemu` or `raw.apparmor`. It then applies the host firewall and proxy.

`devvm rebuild-image` starts a disposable Ubuntu VM under the same egress policy, without inheriting the default profile. It installs git, `gh`, Docker, Claude Code and the `dev` user, then clears first-boot state so each VM gets its own identities. It never reads an existing guest or clones the current repo. The build takes a few minutes; new project VMs then boot without running installers. Timing still depends on storage, boot and the size of your repo.

The image stays private on the local Incus server at `safeclaude-base-ubuntu-24.04-v1`. The tools are current as of the build; check the creation date with `incus image info safeclaude-base-ubuntu-24.04-v1` and rebuild periodically. Run one build at a time. Rebuilding leaves existing VMs and old image fingerprints intact. Old images use disk space: review them with `incus image list` and remove unused fingerprints with `incus image delete FINGERPRINT`. To go back to bare first boots, remove only the alias with `incus image alias delete safeclaude-base-ubuntu-24.04-v1`.

If the host crashes during a build, look for a leftover `dvmbase-build-*` VM in `incus list`. After confirming no build is running, remove only that VM and its bridge: read the bridge with `incus config device get VM eth0 network`, check that `incus network get BRIDGE user.devvm.owner` shows that VM, then run `incus delete -f VM` and `incus network delete BRIDGE`.

The host checks guest source addresses against the incoming bridge's subnet and return route before processing DNS or redirecting web traffic. It blocks direct LAN access to the proxy listeners. DNS and the proxy both validate the base list and local additions before use. See the [host upgrade instructions](../README.md#upgrade-or-repair) to refresh the policy on running VMs.

Without a prepared image (or with a disk smaller than 10 GiB), a fresh VM opens a bare root shell. If `/root/workspace` contains exactly one non-hidden directory, the shell starts there. Exit it and run guest setup from the host:

```bash
devvm upgrade
devvm
```

Both `devvm upgrade` and `devvm rebuild-image` copy only the matching
`devvm-guest` executable into a temporary, root-only guest directory for
setup. Neither requires a previously installed guest helper or host mount.

`devvm upgrade` runs in the foreground and is safe to re-run. It disables
caching in the guest's `systemd-resolved` so cached aliases cannot outlive their
addresses. The guest still uses the host's allowlist-only DNS. Fresh guests
install Docker from Docker's signed APT repository at `download.docker.com`
without changing the allowlist. After setup,
`devvm` clones a public HTTPS origin into `/home/dev/workspace/<repo>` if needed
and opens a shell as `dev`. Use the same command for your next session.

`devvm up` is another spelling of `devvm`. Use `devvm shell` only if you want to
attach to a running VM without starting it or cloning the repo.
If Incus's guest agent times out during a cold boot, check `incus list` and retry
`devvm up` on the same VM.

### Resize a project VM

Use the same Incus account as for `devvm up`. A resize requires exclusive
access across all projects on the host. If a start and a resize or two
resizes overlap, the second command fails immediately. Retry after the
first operation finishes.

For a new VM, choose resources at first launch with `devvm up --cpus 6 --memory 12GiB --disk 80GiB`. Use plain `devvm up` on later launches.

For an existing VM, save your work and exit the guest. On the Incus host, in the same project directory, run `devvm stop`. If you used `--name PROJECT` at creation, add it to every command. Keep using `sudo` if you use it for Incus access.

If the Incus host runs inside **Multipass** and also needs resizing, exit it now. On the outer host, check capacity with `free -h` and `df -h`. Pick the instance from `multipass list`. Stop it, change its resources, then start it again. Leave room for Ubuntu and Incus before allocating RAM and disk to the inner VM.

```bash
mp=INSTANCE_NAME
multipass stop "$mp"
multipass set "local.$mp.cpus=8"
multipass set "local.$mp.memory=16G"
# Optional, only if growing the outer disk to 120G
# multipass set "local.$mp.disk=120G"
multipass start "$mp"
multipass shell "$mp"
```

Back on the Incus host, return to the project directory. Specify any combination of flags. CPU and RAM can go up or down. Both Multipass and project disks can only grow.

```bash
devvm resize --cpus 6 --memory 12GiB --disk 80GiB
devvm up
```

Inside the guest, check `nproc`, `free -h`, `lsblk` and `df -h /`. If the disk grew but the filesystem still shows the old capacity, the guest partition or filesystem may need expansion.

## Phase 3 — verify the boundary (do this before trusting it)

```bash
# From INSIDE the VM shell:
curl -sS --max-time 5 https://example.com            && echo UNEXPECTED || echo "blocked (good)"
curl -sS --max-time 5 https://api.github.com/zen     && echo "allowed (good)"
# A non-allowlisted name aimed at an allowed host's address — must be BLOCKED:
curl -sS --max-time 5 --resolve example.com:443:"$(getent hosts api.github.com | awk '{print $1}')" \
  https://example.com/ && echo UNEXPECTED || echo "blocked (good)"
# An allowed name aimed at a bogus address — WORKS, and that is the point: the
# proxy ignores 1.2.3.4 and connects to the real api.github.com (valid cert).
curl -sS --max-time 5 --resolve api.github.com:443:1.2.3.4 https://api.github.com/zen \
  && echo "reached the real host (good)"
# Nothing but web traffic leaves:
timeout 5 bash -c 'exec 3<>/dev/tcp/github.com/22' && echo UNEXPECTED || echo "ssh blocked (good)"
exit

# From the HOST — look at what's enforcing it:
sudo nft list table inet devvm        # DNAT to the proxy + input/forward chains
systemctl status devvm-proxy          # the by-name proxy
journalctl -u devvm-proxy -n 20       # connection logs: name -> address
incus network show devvmbr0           # firewall/nat/dns all off (we own them)
incus list                            # your VM
```

Why: this is the whole point — confirm that only allowlisted *names* get out,
and that the guest cannot choose where a connection really goes.

Run `devvm stats` from any directory on the host to see per-VM and total [CPU and RAM allocations and usage](README.md#vm-resource-usage) for the current local Incus project.

If a release install is interrupted or the network helper is missing, rerun
`sudo ./devvm/install-host.sh` from the same verified bundle before starting
guests. Run `devvm allow --refresh` on the host, then `devvm upgrade` from each
existing project's checkout. Release installs require root-owned
policy files, not symlinks or group/world-writable files. If the firewall unit
rejects the saved policy, keep guests stopped, fix the permissions on
`/etc/devvm`, and run `sudo /usr/local/lib/devvm/devvm-host-network firewall`
to regenerate the policy before retrying the firewall service and Incus.

### Proxy connection limits

If a download resets under load, run `devvm doctor` from the host project
checkout while the workload is active. It reports active connections across
HTTP and HTTPS against the proxy cap for the bridge's `/24` in the worker
accepting new connections. After an allowlist reload, connections still open
in older workers do not count against that worker's quota. A warning means
the quota is full at that moment, not that a refusal was logged. The check
is advisory and skips the reading if sudo needs another password prompt.
If the stats socket is missing after a host upgrade, run
`devvm allow --refresh` to apply the upgraded proxy config. The first apply
of the new config restarts the proxy and closes open guest proxy connections.

Doctor labels a VM on `devvmbr0` as legacy. You can also check directly from
the host: find the VM name with `incus list`, then run
`incus config device get VM_NAME eth0 network`. VMs on `devvmbr0` share one
quota; `dvmp-*` is a dedicated project bridge. To migrate a legacy VM, run
`devvm stop` and then `devvm up` from its host project checkout.

## Phase 4 — log in and start Claude inside

Treat the VM as a fresh dev machine. `devvm` never handles your credentials — you
log in inside the VM, as the `dev` user, with what *that VM* should hold:

```bash
claude --version                       # installed by devvm upgrade
gh auth login --with-token             # paste a fine-grained token scoped to this
                                       # VM's repos (read-only unless the agent
                                       # should push), then Ctrl-D
gh auth setup-git
# Private repo (the automatic clone was skipped):
#   git clone https://github.com/<you>/<repo>.git ~/workspace/<repo> && cd ~/workspace/<repo>
claude login                           # endpoints are allowlisted
claude --dangerously-skip-permissions  # fine here: egress is capped on the host
                                       # and the host FS isn't mounted
```

You are `dev`, not root (Claude's skip-permissions mode and minikube's docker
driver both refuse root), with `docker` access and passwordless `sudo`.

`devvm upgrade` installs the base tools: git, `gh`, Docker and Claude Code. Claude Code installs and updates as `dev` under `~/.local/bin`. If the installer download fails, fix the connection and rerun `devvm upgrade`; the guest will not run a partial download.
It also installs `/usr/local/bin/devvm-guest`. If that path is missing in an older VM,
exit and run `devvm upgrade` from the project's host checkout. The
`guest-setup.sh`, `guest-tools.sh`, `guest-cloud-tools.sh`, `guest-personal.sh`
and `gh-auth-setup` files in the distribution still work inside the guest,
including with an explicit `sh` or `bash`. They require the installed guest
binary; copying a script alone does not bootstrap a VM.

Run the optional toolbox as `dev` inside the guest (idempotent; re-run any time):

```bash
/usr/local/bin/devvm-guest tools          # everything
/usr/local/bin/devvm-guest tools agents   # or one group
```

| Group | Installs |
| --- | --- |
| `base` | zsh, fzf, ripgrep, jq, tmux, tree, htop, build-essential, Python venv/pip, shellcheck, hadolint, git-delta, Neovim |
| `node` | Node.js (via fnm; the current LTS line by default) and Bun |
| `mise` | [mise](https://mise.jdx.dev), for per-project tool versions (`mise.toml` / `.tool-versions`) |
| `agents` | Codex, Gemini and Cursor CLIs, plus the `yolo-claude` / `yolo-codex` / `yolo-gemini` / `yolo-cursor` aliases. **Turns off Claude Code's one-time bypass-permissions warning** (see below) |
| `git` | delta as the pager; `user.name` / `user.email` if you pass `GIT_USER_NAME` / `GIT_USER_EMAIL` |

Open a new shell afterwards to pick up `PATH` and the aliases.

**Node versions.** The default is the newest LTS line. Re-running the `node`
group is how you move:

```bash
/usr/local/bin/devvm-guest tools node                  # set default to newest LTS
NODE_VERSION=24 /usr/local/bin/devvm-guest tools node  # set default to a specific line
fnm install 24 && fnm use 24                  # switch only the current shell
fnm ls                                        # what's installed
```

Older versions stay installed, and globally installed npm tools (`gemini`) live
outside any one Node version, so they survive a switch. For a version pinned
per project, put it in the repo's `mise.toml`; mise takes over Node only inside
a directory whose config names it.

Things to know:

- **It changes a Claude Code safety default.** The `agents` group sets
  `skipDangerousModePermissionPrompt` in `~/.claude/settings.json`, so
  `yolo-claude` starts without the one-time acceptance screen. Run it with
  `DEVVM_KEEP_BYPASS_PROMPT=1` to keep the prompt.
- **It trusts upstream.** It runs the Bun and Cursor installers and fetches the
  latest Neovim, fnm and Codex releases with no checksum check
  (hadolint and mise are checksum-verified). The egress allowlist limits where code can send data,
  not what runs inside the VM.
- **mise fetches tools from wherever they are published.** Its version index
  and the common sources (GitHub releases, `nodejs.org`, `dl.google.com`) are
  on the allowlist; a tool hosted elsewhere fails with "Could not resolve
  host" until you `devvm allow` that host.
- **Don't edit `~/.config/devvm/shellrc.sh`.** It holds the `PATH` entries and
  aliases and is rewritten on every run; put your own settings in `~/.bashrc`
  or `~/.zshrc`.

Anything beyond that is the repo's own bootstrap step.

If a download fails with "Could not resolve host", that host isn't on the
allowlist. Add it **on the host** (not in the VM):

```bash
devvm allow nodejs.org static.rust-lang.org   # add + apply live, no VM restart
devvm allow                                   # list base domains and local additions
devvm allow --rm nodejs.org                   # take one back out
devvm allow --refresh                         # re-apply, change nothing
```

Details in [README.md](README.md#adding-hosts).

If *every* allowed host starts failing after the host changed networks or DNS
settings, the proxy is still using the old resolver: on the host, run
`sudo systemctl restart devvm-proxy`.

## Edit from the host

To reach a web app from your browser, [forward a guest port on demand](../README.md#forward-a-guest-port-on-demand). The guide also covers connecting through a remote SSH host and Multipass.

From the project directory on the Incus host, run `devvm ssh` to log in as `dev` on the running guest. Include the same `--name PROJECT` as at launch if applicable. This runs SSH setup on each connection and keeps the dedicated identity and host key pin under `~/.ssh/devvm/`. Install `openssh-client` on the host if `ssh` or `ssh-keygen` is missing. If the pin changes, verify that you replaced the VM before removing the indicated pin and retrying.

From a laptop with SSH access to the Linux host, substitute your host and project path below. For a remote Multipass instance, use `ssh -J user@outer-host -t ubuntu@MULTIPASS_IP` for the first hop to the Incus host.

```bash
ssh -t user@linux-host 'cd ~/projects/myproject && devvm ssh'
```

For editor integration, run `devvm ssh-config` in the project directory after guest setup. It prints an OpenSSH host entry with a dedicated identity and a pinned guest host key. Save it in a per-project SSH config fragment and include that file from `~/.ssh/config` before any `Host *` defaults. Connect with VS Code Remote-SSH using the printed host name. Set `remote.SSH.localServerDownload` to `always` for host-side VS Code Server downloads. SSH runs over the local Incus socket. The guest needs no network SSH listener.

### VS Code settings for devvm hosts

This applies only if you connect with VS Code Remote-SSH. `devvm shell` and `devvm cp` don't need it.

Remote-SSH runs the VS Code server inside the guest, so code in the VM can talk to your host VS Code. By default, VS Code answers guest Git requests with your host GitHub sign-in and forwards guest ports to your host `localhost`. Don't rely on a VS Code profile to keep accounts apart: signed-in accounts can be shared between profiles. Instead, run a separate VS Code instance with its own user data directory for devvm hosts, install the Remote-SSH extension in it, and don't sign in to GitHub or any other account there:

```bash
code --user-data-dir ~/.config/devvm-vscode --extensions-dir ~/.config/devvm-vscode/extensions
```

In that instance, check that the **Accounts** menu lists no accounts. Set these defaults in its user settings (Command Palette, then **Preferences: Open User Settings (JSON)**, which opens `~/.config/devvm-vscode/User/settings.json`):

```jsonc
{
  "remote.autoForwardPorts": false,
  "git.terminalAuthentication": false,
  "github.gitAuthentication": false,
  "git.useIntegratedAskPass": false
}
```

These values are defaults, not enforcement. While you're connected, VS Code applies the guest's Remote settings and the clone's `.vscode/settings.json` after your user settings, and the Git and GitHub extensions that read the `git.*` and `github.*` values run in the VS Code server inside the guest. Code in the VM can override any of them. Treat the guest as untrusted and rely on what stays on the host side:

- Connect only from the separate instance, with no accounts signed in. Then the host has no stored sign-in for the guest to take.
- Decline every sign-in, Git credential or account prompt while you're connected to a VM.
- Forward a guest port only when you started it yourself. Close any port you didn't start in the **Ports** view, and close each port you started when you're done.

Leave `remote.SSH.remoteServerListenOnSocket` off; the guest refuses Unix-socket forwarding. `devvm doctor` prints an advisory line that reports only whether a host profile sets these defaults. It never fails on them, doesn't read guest settings, and can't tell which instance or profile a connection uses or which accounts are signed in. After updating devvm, rerun `devvm ssh-config` so a running VM gets the current guest SSH settings.

### Transfer files

To export a directory, run the following on the Incus host. Choose a new destination outside the project.

```bash
devvm cp archive /home/dev/workspace/myproject/dist ~/build.tar.gz
```

The guest runs tar as `dev` and streams the directory contents, including hidden files, through Incus. The host saves a private file without extracting it. Treat the archive as guest-controlled data. The default 1 GiB cap applies to compressed bytes. For a 4 GiB cap, prefix the command with `DEVVM_CP_MAX=4294967296`. To retrieve the result from your laptop, run `scp user@linux-host:build.tar.gz .` or `scp -J user@outer-host ubuntu@MULTIPASS_IP:build.tar.gz .`.

For one file, use `devvm cp push HOST_FILE /absolute/guest/path` or `devvm cp pull /absolute/guest/path HOST_FILE`. Choose a regular source file (not a symlink) and a new destination path. Both commands work without configuring SSH. A pull stops at 1 GiB by default, because the guest controls the file; set `DEVVM_CP_MAX` to a byte count to change the cap. An oversized pull fails and leaves no host file.

On an older guest without `devvm-guest`, `devvm ssh-config` and `devvm doctor` use a temporary copy of the host-installed guest helper. They do not require `devvm upgrade` first if the guest already has its base setup.

## Optional cloud tools

Inside the guest as `dev`, run `/usr/local/bin/devvm-guest cloud-tools`, then `minikube start --driver=docker`. The installer supplies gcloud, Pulumi, kubectl, Helm and minikube. If a registry pull fails, inspect the Location header with `curl -sSI https://registry.k8s.io/v2/pause/manifests/3.10`. Run `devvm allow HOSTNAME` on the host for the exact regional redirect destination if the project needs it.

## Personal tools and logins

Guest setup installs `gh-auth-setup`. Run it as `dev` inside the guest for a VM-scoped GitHub login. Dotfiles and gstack are optional. See the [personal setup guide](PERSONAL.md) for installation groups, Chromium requirements and the decision on Tailscale.

## Teardown

```bash
devvm stop      # stop this project's VM
devvm rm        # destroy it (keeps nothing)
```

To start over across SafeClaude VMs, run `devvm clean` on the host from any directory. It previews the VMs (including their snapshots and guest clones) and dedicated bridges to remove from the current project on the local Incus server. Back up any guest work you need, check the list, then run `devvm clean --yes`. The command force-deletes running VMs. If interrupted, preview again and retry to finish removing unused owned bridges.

Finish other VM operations before applying cleanup. Cleanup identifies a VM by its generated name and its project NIC on the matching owner-tagged bridge. On the original `devvmbr0` bridge, a manually created VM with a matching `devvm-<slug>-<8-hex>` name also qualifies. Check those names in the preview. The shared bridge, host services, allowlist settings and Incus storage remain available for the next `devvm up`.

If your Incus project inherits networks from `default`, cleanup removes a dedicated bridge there only when its owning VM is in the current project. If an interrupted cleanup leaves a detached bridge, preview cleanup in the network's owning project to see it.

## Learning without KVM/nested virt

On a disposable Ubuntu host with the CLI installed and Incus initialized, run
`sudo test/incus-integration.sh container` from the checkout. It creates a
stopped Ubuntu system container and uses the regular CLI to migrate it to a
project bridge, apply egress, start it, check connectivity, and remove it.
When the test host is itself a devvm guest, allow the Incus image server on its
parent with `devvm allow images.linuxcontainers.org`. The inner bridge also
needs a DNS upstream reachable from that test host (`DEVVM_DNS_UPSTREAM`).
