# Security Policy

## Reporting a vulnerability

Report vulnerabilities privately through GitHub's private vulnerability
reporting: open
[**Report a vulnerability**](https://github.com/abd-ulbasit/pgoverlay/security/advisories/new)
(Security tab → Advisories). Please do not open a public issue, pull request
or discussion for an undisclosed vulnerability.

A useful report says which component is affected (`pgb`, `branchd`, the
`/v1` API, the Postgres router, the GitHub webhook service, the Helm chart or
the GitHub Action), the version or commit, how to reproduce it, and what an
attacker gains. The fix is developed in the private advisory, released, and
then the advisory is published with a CVE where one applies, crediting the
reporter unless you ask otherwise.

## Supported versions

Security fixes land on `main` and ship in the next release. Only the newest
release is supported; nothing is backported to older tags, and a pre-release
(`-rc`) is superseded by the release that follows it. Run the newest
[release](https://github.com/abd-ulbasit/pgoverlay/releases/latest).

The `/v1` REST contract in [docs/api.md](docs/api.md) is stable from v1.0.0
onwards and CI-enforced (`internal/api/compat_test.go`): within v1, fields and
endpoints are only ever added.

**The GitHub Action's major tag (`action@v1`) moves.** Following the Actions
convention, the release workflow points `v1` at the newest stable v1.x.y
release each time one is published, so `action@v1` runs different code over
time. Pin a full release tag or a commit SHA if you need an immutable
reference, as you would for any third-party action.

### The pgbranch → pgoverlay rename

This project was called `pgbranch` up to and including `v1.0.0-rc.3`. From
`v1.0.0-rc.4` the name, the Go module path
(`github.com/abd-ulbasit/pgoverlay`), every `PGOVERLAY_*` environment variable,
the container/pod labels, the Prometheus metric names, the on-disk state paths,
and the Helm chart all use `pgoverlay`. The `pgb` CLI and the `branchd` daemon
keep their names. Nothing is backported to the `pgbranch` tags, and there is no
automatic migration: a deployment created by a `pgbranch` release is not seen
by a `pgoverlay` release (different state directory, registry filename, labels,
and resource names). Destroy branches with the old version before upgrading.

One rename fails quietly rather than loudly and is worth calling out: the
GitHub App posts its commit status under the context `pgoverlay/branch`, which
was `pgbranch/branch`. A branch protection rule that lists `pgbranch/branch` as
a **required** status check will never be satisfied again — the new context is
a different check, so pull requests wait forever instead of erroring. Update
the rule at the same time you upgrade ghook.

## Release integrity

Every release is built by `.github/workflows/release.yml` from the tagged
commit, after the full CI suite passes at that commit:

- Binaries (`pgb`, `branchd`, `pgoverlay-github`; linux and darwin, amd64 and
  arm64) are published with a `checksums.txt` and a signed build provenance
  attestation. Verify an archive with
  `sha256sum --check --ignore-missing checksums.txt`, and its provenance with
  `gh attestation verify <archive> --repo abd-ulbasit/pgoverlay`.
- The images `ghcr.io/abd-ulbasit/pgoverlay-branchd` and
  `ghcr.io/abd-ulbasit/pgoverlay-ghook` are multi-arch (linux/amd64,
  linux/arm64), tagged with the release tag, and carry an SBOM and build
  provenance. Their base images are pinned by digest.

## Supply-chain scanning

[`govulncheck`](https://pkg.go.dev/golang.org/x/vuln/cmd/govulncheck) runs in
binary mode against the three shipped binaries (the `vuln` CI job) on every
push to `main`, on every pull request, on every release tag before anything is
published, and on a weekly schedule, so an advisory published against released
code fails a run within a week even when nobody pushes. The job is a thin
wrapper around [`hack/vulncheck.sh`](hack/vulncheck.sh), which is also
`make vuln`, so it can be run locally before pushing.

The gate:

- fails on any vulnerability whose vulnerable code is reachable from a shipped
  binary, standard library included, unless that advisory ID is listed in
  [`hack/vuln-allowlist.txt`](hack/vuln-allowlist.txt);
- **fails closed**: if govulncheck errors, cannot reach the vulnerability
  database, or prints anything but a complete result, the job fails rather
  than reporting a clean scan (`make vuln-test` checks this with a stub
  scanner);
- pins the govulncheck version, so a scanner release cannot change the gate
  without a commit.

The build toolchain is pinned by the `go` directive in `go.mod`, and
`make check-toolchain` keeps the Dockerfiles' base images on the same version;
bumping it is how standard-library advisories are cleared. The full unit suite
also runs under the Go race detector.

**Committed binaries.** Two small C programs ship prebuilt so that
`go install` needs no C toolchain: the lazyrw `LD_PRELOAD` shim
(`internal/cow/lazyrw/dist`, four builds: glibc and musl, x86_64 and aarch64)
and the static `pgoverlay-du` usage tool (`internal/cow/usage/dist`, x86_64
and aarch64). Each directory has a `SHA256SUMS`; the Go code embeds them and
refuses a build that does not match it, and the overlay install helper checks
each shim build's SHA-256 again after decoding it in the helper. The builds
are reproducible: `make lazyrw` rebuilds them in digest-pinned Debian and
Alpine images with `docker buildx`, and the `lazyrw` CI job (`make
lazyrw-check`) rebuilds them from source on every pull request and fails on
any byte of difference. Alpine's mirror keeps only the newest build of each
package, so the musl toolchain's packages are held to their upstream versions
rather than to one Alpine build: a new build that changes the output fails
the check until `make lazyrw` is rerun and its result reviewed and committed.
The `pg-import-audit` job checks, for the `postgres`
binaries of `postgres:14` to `18` and `17-alpine` and weekly, that every
write-class libc function they import is interposed by the shim or on a
reviewed list, since a write the shim does not see would hit a read-only file
descriptor.

## Accepted advisories

No advisory is accepted at present:
[`hack/vuln-allowlist.txt`](hack/vuln-allowlist.txt) has no entries. An entry
names one advisory ID, never a whole module, so a new advisory fails the build
until someone decides about it here. Each entry has an expiry date, and the
gate fails when an entry expires or when its advisory gains a fixed version on
the listed module.

govulncheck reports six `github.com/docker/docker` advisories as present in a
linked module but not reachable from pgoverlay's code, so they do not gate:

- [GO-2026-4887](https://pkg.go.dev/vuln/GO-2026-4887) (CVE-2026-34040),
  the daemon's authorization plugin bypass, and
  [GO-2026-4883](https://pkg.go.dev/vuln/GO-2026-4883) (CVE-2026-33997), an
  off-by-one in its plugin privilege validation. Both were on the allowlist
  until the vulnerability database narrowed them to the daemon's
  `pkg/authorization` and `plugin` packages.
- [GO-2026-5617](https://pkg.go.dev/vuln/GO-2026-5617) and
  [GO-2026-5668](https://pkg.go.dev/vuln/GO-2026-5668) (races in the daemon's
  `docker cp` that allow bind-mount redirection and arbitrary file creation)
  and [GO-2026-5746](https://pkg.go.dev/vuln/GO-2026-5746) (the daemon's
  `PUT /containers/{id}/archive` executing a container binary on the host).
- [GO-2026-7067](https://pkg.go.dev/vuln/GO-2026-7067), frame injection into
  the daemon's encrypted Swarm overlay networks.

All six are in the Docker daemon, and pgoverlay only runs the Docker
**client** to manage its own containers. It also never copies files into or
out of a container: branch data reaches a container through the OverlayFS
mount assembled in its own mount namespace (`internal/cow/entrypoint.sh`), and
seeding uses `pg_basebackup` against a running source.

### The frozen Docker client

The `github.com/docker/docker` module path has published nothing since
v28.5.2+incompatible, the version pgoverlay uses, and Moby now ships from
`github.com/moby/moby/v2` (daemon) and `github.com/moby/moby/client` /
`github.com/moby/moby/api` (client). pgoverlay uses
`github.com/docker/docker` in its Docker driver (`docker.go`,
`docker_volumeroot.go`, `dockercontext.go` and `errors.go` in
`internal/runtime`) and in tests in `internal/runtime` and `internal/engine`.
Porting all of them to `github.com/moby/moby/client` and
`github.com/moby/moby/api` removes the module and these advisories with it.

## Dependency updates

Dependabot opens weekly grouped update PRs for Go modules, GitHub Actions
(pinned by commit SHA) and the Dockerfiles' base images
([`.github/dependabot.yml`](.github/dependabot.yml)). The Go toolchain is the
exception: Dependabot cannot bump the `go` directive, so standard-library fixes
are applied by hand, and `make check-toolchain` keeps the Dockerfiles' base
images from drifting away from it.

Dependabot **alerts** are on. Dependabot **security updates** (a PR per alert)
are off: the `github.com/docker/docker` alerts have no fixed version on that
module path, and each attempt ends in `security_update_not_found` and a failed
job that can never pass. The alerts stay visible on the Security tab, and the
`vuln` job keeps gating.

## Hardening posture

[docs/security.md](docs/security.md) is the threat model (who can reach what,
what each component trusts) and the hardening checklist;
[docs/kubernetes.md](docs/kubernetes.md) covers the pod securityContext,
NetworkPolicy, RBAC and CSI vs hostPath, and [docs/api.md](docs/api.md) the
`/v1` routes, roles and stability promise. Notable defaults:

- Every `/v1` route is role-gated (viewer, operator, admin). branchd refuses
  to start with a `PGOVERLAY_TOKEN` shorter than 16 characters; stored tokens
  are kept as SHA-256 digests, and their names cannot impersonate the built-in
  token (`root`) or the system actors in the audit log.
- Rotated branch passwords are encrypted at rest with AES-256-GCM under a
  dedicated random key with a key id (`secret.key` in the state directory, or
  `PGOVERLAY_SECRET_KEY`), independent of `PGOVERLAY_TOKEN`, so the token can
  be rotated without touching them. A password no configured key can decrypt
  is reported as `password_unavailable` instead of breaking the branch, and a
  destroyed branch keeps no password.
- The state directory is created `0700`, and the registry and key files
  `0600`; older installs are tightened on start.
- An audit trail records the acting identity for every branch and source
  transition (`name (role)` for tokens, `root` for the built-in token,
  `local:<user>` for local-mode `pgb`, `system:reconcile` for the daemon),
  and outlives the source (`pgb history`).
- The GitHub webhook verifies HMAC-SHA256 with a secret of at least 16
  characters and de-duplicates deliveries.
- `make helm-test` asserts the chart's container hardening (no privilege
  escalation, all capabilities dropped, RuntimeDefault seccomp, read-only
  root filesystem, and a non-root user for the webhook service).

Branch containers are the exception to least privilege: on Docker and in
Kubernetes hostpath mode they run with `CAP_SYS_ADMIN` and AppArmor
unconfined for their overlay mount. See
[docs/security.md](docs/security.md#branch-instances). The lazyrw shim adds no
privilege: it is preloaded only inside the branch container and is active only
in its `postgres` server process.

On hosts where branch volumes sit on XFS with `reflink=1`, run a kernel with
the fix for CVE-2026-64600, an XFS copy-on-write race that lets a local user
write into a file they can only read; in pgoverlay that could be the shared
seed. Details in
[docs/security.md](docs/security.md#xfs-reflink-hosts-cve-2026-64600).
