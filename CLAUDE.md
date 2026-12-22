# Project Instructions

- SafeClaude builds the Linux/Incus host command `devvm` from the root Go module. The `vm/` directory holds release assets. The Docker runner is retired. Docker inside the guest and the Incus system-container integration tests are intentional.
- Keep `README.md` and the VM quickstart current when changing installation, runtime behavior or the release bundle.

## Runtime and tests

- Build [one Go `devvm` binary](vm/README.md#runtime-and-test-design) without changing command behavior or crossing privilege boundaries. Use the same bytes for installed compatibility names, the guest and release verification. Never rely on the executable name or a subcommand to grant authority.
- Write Go unit tests for command behavior. Stub Incus and other external calls at the process boundary. Exercise failures and cleanup as well as success. CI requires **100% Go statement coverage** of runtime code on both Linux architectures. Run `CGO_ENABLED=0 go run ./test/coverage` from the repository root. Only the explicitly listed standalone test tools are excluded. Stubs do not prove isolation.
- Prefer Bash for integration and end-to-end tests that run real commands, including `incus exec` to inspect a guest. Assert observable results. Don't build a Go wrapper just to run a shell recipe.

## CI scripts

Keep short recipes that run existing commands in Bash. Use Go for substantial logic such as parsing structured results or recovering from partial failures. Let CI exercise the recipe directly. Test outcomes that matter (for example, reproducible release assets or a blocked release on scan failure), not the sequence of commands.

## Go host CLI

Use the Go team's [Code Review Comments](https://go.dev/wiki/CodeReviewComments) and [Google Go Style Guide](https://google.github.io/styleguide/go/guide). [Effective Go](https://go.dev/doc/effective_go) is useful for language idioms, not current tooling.

- Run `gofmt`; keep package names short, use mixedCaps, and prefer clear names and small functions over framework abstractions. Start with the standard library. Add an interface at its point of use only when callers need it.
- Handle every error. Return errors with useful context, wrap with `%w` when the caller needs the cause, and print errors and choose exit status at the CLI boundary. Keep error text lowercase without trailing punctuation.
- Run external commands with explicit argument vectors, not interpolated shell strings. Preserve command output, exit status and privilege boundaries when replacing a shell path.
- When changing signal handling, test an interrupt while the command is busy or waiting for input. Assert the exit status seen by the caller and check that any temporary resources or terminal settings are cleaned up or restored.
- Use the standard `testing` package, with named table-driven cases for inputs that share assertions. Stub Incus for CLI contract tests, and test installed behavior on both supported architectures.
- From the repository root, run `go test ./...` and `go vet ./...`. CI builds Linux amd64 and arm64 with cgo disabled; the released runtime needs no Go toolchain on the host.

## Deliberate design choices — do not flag these in review

These have been raised in review repeatedly and are decided. Reviewers (human or agent) should not report them as findings; raise one again only if the facts below have changed.

The next two choices apply to both `devvm-guest tools` and its generated compatibility adapter `vm/guest-tools.sh`.

- **`devvm-guest tools` turns off Claude Code's bypass-permissions warning by default.** The VM lane exists to run agents in bypass mode: egress is capped on the host and no host filesystem is mounted. The command prints a note when it sets `skipDangerousModePermissionPrompt`, and `DEVVM_KEEP_BYPASS_PROMPT=1` keeps the warning. Opt-out, not opt-in, is intended.
- **`devvm-guest tools` runs upstream installers and "latest" release binaries without pinning or checksums** (Bun, Cursor, Neovim, fnm, Codex, the Gemini npm package). This is the same trust model as the container image it replaces, and it is documented in `vm/QUICKSTART.md`. Checksums are verified only where upstream publishes them alongside a file we fetch directly (hadolint, mise). The mitigation is the VM boundary and the egress allowlist, not per-download verification.
- **The supported host is Linux with Incus.** The Go CLI refuses macOS and WSL2 driver operations.
- **Guest `dev` has passwordless sudo.** The boundary is enforced on the host, where guest root cannot reach it.

## Pull requests

The maintainer authorizes merging SafeClaude PRs once all checks pass on the final commit. Verify every job in **VM checks** and **Build VM installer** (see Quality checks below). Missing or skipped jobs do not count as passes. Recheck after each push and merge only the verified commit.

Read both Claude and Devin reviews and reply to each point. Fix blockers or explain with evidence why they do not apply. Ask the maintainer about any unresolved disagreement before merging. Apply the rules on the base branch when a PR edits these instructions.

Before requesting review on a change to the VM runtime:

- **Firewall, DNS or proxy:** Exercise the affected path in an isolated namespace or Incus test. Check both what should be denied and what should still work. Rule text and mocked calls alone do not show what traffic actually does. If the namespace suite skips (see Quality checks), record it as a coverage gap.
- **Host prerequisites or installed files:** Check that the release bundle and host installer provide what the runtime needs. Verify affected clean-install and upgrade paths, as a normal operator when permissions matter. Document any new prerequisite, reinstall or refresh step, and how to recover if it is missed.

Note what you verified and any gaps in the PR description. Use the [review retrospective](.github/REVIEW_RETROSPECTIVE.md) to propose improvements based on recurring feedback.

## Versioning & releases

Releases are cut from main via the **Release** workflow (Actions → Release → pick a bump). Choose the bump by the effect on the VM operator:

- **patch** — fixes and tool-version bumps with no change to behavior or to what the sandbox is allowed to reach.
- **minor** — a new capability (tool/command) **OR any change to the firewall egress allowlist / surface** — i.e. what the sandbox is permitted to reach out to. Broadening egress (e.g. widening a host to a `/24`, adding a domain, or adding a provider IP range) is a **posture change** and is a minor even when it "just fixes" an already-listed host, so the change is visible to anyone auditing the egress posture.
- **major** — a breaking change to how you use it (removed/renamed command, changed volume or run model).

Get explicit maintainer approval for the version before dispatching **Release**. The workflow requires zero open findings in the Devin Security scan of the release commit. After a fix lands, start a fresh run on `main` so the scan covers the new commit.

## Quality checks

- Use `go test ./internal/preflight` for the focused host-package preflight regression tests.
- Run `test/run.sh` for ShellCheck, offline regression tests and isolated CLI/driver checks. The full run needs ShellCheck, Python 3, GnuPG, HAProxy, `jq`, `nftables` and `iproute2` (the default host-egress case calls `ip -4 -o addr show`); install them with `sudo apt-get update && sudo apt-get install -y shellcheck haproxy jq nftables gnupg iproute2`. Both offline and isolated checks need the Go version in `go.mod`. The isolated checks also require mount/network namespace privileges through `sudo`. If non-root `sudo -n true` is unavailable, the runner skips the namespace suite and exits successfully; treat that as a partial check. See `vm/README.md` for setup details.
- `test/run.sh --rig` starts host services and changes network state; run it only on a disposable Linux host, never a shared machine.
- PR CI runs `VM checks` (`vm` runs `test/run.sh --rig`; `incus` tests container and KVM guests) and `Build VM installer` (builds and installs on `linux/amd64` and `linux/arm64`). Preserve these checks when changing workflows.
