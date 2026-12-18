# Release process

Cutting a release is fully automated from a tag push. The two release workflows fire in parallel:

- **`.github/workflows/release.yml`** — cross-compiles `core-agent` + `core-agent-tui` binaries via GoReleaser (see [`.goreleaser.yml`](../.goreleaser.yml)), signs the checksum file via Sigstore keyless, and publishes the GitHub Release with notes drawn from `CHANGELOG.md` plus a static install/verify footer.
- **`.github/workflows/release-images.yml`** — builds and pushes three multi-arch container images (`core-agent`, `core-agent-slim`, `core-agent-tui`) to ghcr.io, signed via Sigstore keyless. (The `k8s-event-watcher` image ships from [go-steer/k8s-lookout](https://github.com/go-steer/k8s-lookout) as of v2.8; tags published here through v2.7 remain pullable.)

Both trigger on `push: tags: ['v*.*.*']`.

## Before a major bump (`vN.0.0`, N ≥ 2)

**The module path moves first, before any `vN` tag, pre-releases included.** Go's semantic import versioning means a `vN.x.y` tag can only be `go install`ed or `go get`ed when `go.mod`'s module path ends in `/vN`, and a tag cut before the rename can never be repaired: v2.0.0 through v2.7.0-dev.4 are permanently un-installable because the `/v2` rename (#327) came after them.

1. **Land the `/vN` rename PR.** Update the module line and every import, plus each place the path lives outside Go code:
   - the `-X` ldflags in `Dockerfile`, `.goreleaser.yml` and `extras/scion/Dockerfile`;
   - the release-notes footer `dev/release/install-verify-footer.md.tmpl`, which every GitHub Release body includes;
   - the `go install` / `go get` / import snippets in `README.md`, the published site, `SKILLS/` and the example READMEs.

   Set `internal/version.Version` to `vN.0.0-dev` in the same PR. `verify-version-fallback` reads the major from `go.mod`, so it fails a `/vN` path with an old-major fallback, a `vN` fallback on an old path, a module path behind the latest release, `-X` flags that name another module, and any live install or import path with the wrong suffix. Because `golang.org/x/exp/cmd/apidiff` identifies types by full import path, renaming `/v(N-1)` to `/vN` reports every cross-package type in `promised` packages as changed against the previous `v(N-1)` GA baseline; record `pkg/<name> * # vN module path rename` in `dev/api-breaks.txt` on the rename PR and clear `dev/api-breaks.txt` when cutting `vN.0.0` (see [`docs/compatibility-policy.md`](compatibility-policy.md)).
2. **After it merges, check the default branch installs:** `GOPROXY=direct go install github.com/go-steer/core-agent/vN/cmd/core-agent@main`. This can't be checked on the PR. Until `main`'s `go.mod` says `/vN` and no `vN` tag exists, `go install` fails its deprecation lookup with `no matching versions for query "latest"`.
3. **Cut `vN.0.0-dev.1` on `main`** (see [Pre-release / dev tags](#pre-release--dev-tags)), then check `go install …/vN/cmd/core-agent@vN.0.0-dev.1`. Use `GOPROXY=direct` first. proxy.golang.org can serve a stale version list for a while after the tag.

## Cut a release

0. **Run the outcome evaluation gate (O tier)** before cutting a minor or major release (`docs/archive/mast-fold-design.md` §3.8, [#1403](https://github.com/go-steer/core-agent/issues/1403)).

   **In GitHub Actions (recommended — no local Docker/kind required):**
   ```bash
   gh workflow run evals-outcome.yml --ref main
   ```
   Optional inputs: `-f model=…`, `-f provider=…`, `-f ceiling=…`. Uses the repository's keyless WIF Vertex credentials and publishes the board to the job summary and `evals-outcome-board` artifact.

   **Or locally** (requires `kind`, `kubectl`, a container runtime, `lookout` at `outcome.PinnedLookout`, and live model credentials):
   ```bash
   go install "github.com/go-steer/k8s-lookout/cmd/lookout@$(go run ./internal/evals/cmd/outcome --print-lookout-pin)"
   for img in $(go run ./internal/evals/cmd/outcome --print-images); do docker pull "$img"; done
   go run ./internal/evals/cmd/outcome
   ```
   On Docker 29+ with the containerd image store enabled, replace the `for` line above with a single-platform round-trip before `go run` (matching `.github/workflows/evals-outcome.yml`):
   ```bash
   (
     set -euo pipefail
     arch="$(docker version --format '{{.Server.Arch}}')"
     tmpdir="$(mktemp -d /tmp/fixture.XXXXXX)"
     trap 'rm -rf "$tmpdir"' EXIT
     trap 'exit 130' INT
     trap 'exit 143' TERM
     images="$(go run ./internal/evals/cmd/outcome --print-images)"
     printf '%s\n' "$images" | while IFS= read -r img; do
       [ -n "$img" ] || continue
       docker pull --platform "linux/${arch}" "$img"
       docker save --platform "linux/${arch}" -o "$tmpdir/image.tar" "$img"
       docker rmi "$img"
       docker load -i "$tmpdir/image.tar"
       rm -f "$tmpdir/image.tar"
       docker image inspect "$img" >/dev/null
     done
   )
   ```
   The command creates an isolated throwaway `kind` cluster, side-loads the pre-pulled fixture images via `kind load docker-image`, runs the 3 admitted K8s troubleshooting cases (15 runs total, 5 repetitions per case) over `lookout`'s read-only MCP server, and tears the cluster and scratch directory down on exit. An exit code of `0` ("the board is green") is required before tagging.

   For any milestone release that also cites live GKE drill or soak boxes (`dev/uat/gke-drill/runs/`), confirm that every cited scorecard satisfies the re-gradable evidence contract ([`dev/uat/gke-drill/README.md`](../dev/uat/gke-drill/README.md#re-gradable-evidence-1382), [#1382](https://github.com/go-steer/core-agent/issues/1382)): the `grader commit` SHA is recorded and was not modified in the run-note commit, the raw run bundle is archived and linked in `artifact archive`, two passing runs on distinct seeds/days are present, and a second maintainer has re-run the grader and countersigned (`countersigned by`).
1. **Update `CHANGELOG.md`** — cumulative since the last GA. Run [`dev/release/cut-ga-tag.sh vX.Y.Z`](../dev/release/cut-ga-tag.sh); it folds every pre-release section between `## [Unreleased]` and the previous GA plus any remaining `changelog.d/*.md` fragments into a new `## [X.Y.Z] — YYYY-MM-DD` entry, hoists `.breaking.md` / `**BREAKING:**` bullets to a `### Breaking Changes` section, groups merged PRs by kind (`#### Feature` / `#### Bug or Regression` / `#### Documentation` / `#### Other (Cleanup)` / `#### Security` / `#### Changed`), removes the folded fragment files, leaves `## [Unreleased]` static, and appends a pre-release-history trailer listing the dev/rc tags folded. Two things the script leaves for you: (a) replace the `<HEADLINE — ...>` placeholder with a 3-5 sentence operator-facing summary; (b) optionally sub-group bullets under theme headers within a kind (e.g. `_Digest + cost attribution stack:_`) — see v2.7.0 for the pattern. **Do NOT hand-carve** — the manual "promote [Unreleased] verbatim" path is how v2.7.0's first-cut notes ended up covering only ~5 post-dev.5 bullets instead of the full v2.6.0 → v2.7.0 delta, requiring a full rewrite. The whole entry becomes the GitHub Release body verbatim.
2. **Merge the release-prep PR (leave `internal/version.Version` at its `-dev` fallback).** Commit `CHANGELOG.md` and the removed `changelog.d/` fragments and merge to `main`. Do **not** bump [`internal/version/version.go`](../internal/version/version.go) to `vX.Y.Z` before tagging: `verify-version-fallback` always expects the next-target `-dev` fallback (`vX.Y.0-dev` before a minor/major tag, or `vX.(Y+1).0-dev` for a patch release) — it never accepts a bare `vX.Y.Z`, so setting `vX.Y.Z` on the PR fails required CI. GoReleaser and the Dockerfiles inject `vX.Y.Z` via `-ldflags` on tag builds, and `go install …@vX.Y.Z` reads the exact tag from module `BuildInfo`.
3. **Tag and push** on the merged `main` commit:
   ```bash
   git -c tag.gpgsign=false tag vX.Y.Z
   git push origin vX.Y.Z
   ```
   **Every tag in this repo is lightweight** (`git cat-file -t v2.9.0-dev.3` → `commit`). A local `tag.gpgsign true` forces an annotated tag and then fails with "no tag message?", so pass `-c tag.gpgsign=false` rather than reaching for `-m`.

   **Dry-running the release body requires the tag to already exist.** `compose-release-notes.sh TAG OUT` resolves `LAST_STABLE..$TAG` through git, so on a tag that does not exist yet it **exits 128 having written a full-size file and printed nothing** — the failing `git log` sits inside a `2>/dev/null` command substitution, so there is no error and the half-written output looks like a result. A "dry run" done before tagging therefore proves nothing, and in particular never exercises the 125,000-character shed. Create the tag locally first, compose, read the output, then `git tag -d` it and re-create it on the merge commit. A correct run prints `wrote release notes for … (N characters)` on stderr.
4. **Bump `internal/version.Version`** to `v<next-minor>.0-dev` (e.g. `v2.4.0` release → main becomes `v2.5.0-dev`) so post-release builds report their next-target version. Open and merge the post-tag PR (no-op on patch releases `vX.Y.Z` with `Z > 0`, where `main` is already on `vX.(Y+1).0-dev`). Enforced by [`dev/ci/presubmits/verify-version-fallback`](../dev/ci/presubmits/verify-version-fallback) — the next PR after a minor or major release will fail CI until this bump lands, so drift can't rot silently (this was retroactive after the bump was skipped for v2.5.0 + v2.6.0).
5. **Verify both workflows went green** on the [Actions tab](https://github.com/go-steer/core-agent/actions):
   - `Release` → produces 8 archives (`core-agent` + `core-agent-tui`, each in linux/darwin × amd64/arm64), `checksums.txt` and its Sigstore bundle `checksums.txt.sigstore.json`. All attached to the GitHub Release.
   - `Release images` → publishes `:X.Y.Z`, `:X.Y`, `:X`, `:latest` tags for each of the three images plus their cosign signatures (Sigstore bundles attached to the digest as OCI referrers, beside the SLSA provenance from #1408; `cosign verify` lists both).
6. **Sanity-check the GitHub Release page** — confirm the body shows the right CHANGELOG content, the assets list looks complete, and the "Latest" badge appears (non-prerelease tags only).

## Republish (rerun the workflows against an existing tag)

If the workflow at the target tag ref was buggy or missing pieces (e.g. dev-tag CHANGELOG fallback landed after the tag was cut), dispatch **against `main`** and pass the tag as an input:

```bash
gh workflow run release.yml        --ref main -f tag=vX.Y.Z
gh workflow run release-images.yml --ref main -f tag=vX.Y.Z
```

`release.yml` in retroactive-tag mode does three things: (1) checks out the tag so goreleaser's HEAD-vs-tag check passes and the binary's version stamp is correct; (2) overlays `dev/release/`, `.goreleaser.yml`, and `CHANGELOG.md` from `origin/main` so the current release infra + narrative drive the run; (3) passes `--skip=validate` + `GORELEASER_CURRENT_TAG` to goreleaser to tolerate the working-tree drift. The pricing-freshness guard is also skipped — historical tags carry historical pricing on purpose.

`release-images.yml` supports the same `-f tag=vX.Y.Z` pattern via `docker/metadata-action`'s manual-input branch; see the comment there.

Republishing an existing GitHub Release is idempotent: goreleaser overwrites the same asset filenames and the same tag reference.

## Pre-release / dev tags

Every user-visible PR adds a fragment under [`changelog.d/`](../changelog.d/README.md) (per `AGENTS.md`), so by the time you're ready to cut a dev tag `changelog.d/` already holds the unreleased entries. Cutting the tag is one command:

```bash
./dev/release/cut-dev-tag.sh v3.3.0-dev.1
```

That script validates and folds all `changelog.d/*.md` fragments into a new `## [X.Y.Z-dev.N] — YYYY-MM-DD` section in `CHANGELOG.md`, removes the folded fragment files, and keeps `## [Unreleased]` static. It shows the diff and prints the git commands to commit + tag + push (doesn't run them itself). Bails early if `changelog.d/` has no fragments — add missing fragments from `git log` first if any PR skipped one.

Tags cut without a matching CHANGELOG section still publish successfully: [`dev/release/compose-release-notes.sh`](../dev/release/compose-release-notes.sh) renders any present `changelog.d/*.md` fragments into `### Changes by Kind` as the narrative and appends a K8s-style-grouped PR list from `git log vLAST_STABLE..vTAG`, produced by [git-cliff](https://git-cliff.org) using [`dev/release/cliff.toml`](../dev/release/cliff.toml). That's the safety net; the script above is the happy path.

The composer also appends a `### Contributors` trailer listing unique commit authors in the tag range — fires on BOTH the primary CHANGELOG-driven path and the git-cliff fallback, so every release credits the folks whose PRs landed.

**Local install for dry-running:**

```bash
curl -sfL "https://github.com/orhun/git-cliff/releases/download/v2.13.1/git-cliff-2.13.1-x86_64-unknown-linux-gnu.tar.gz" \
  | sudo tar xz -C /usr/local/bin --strip-components=1 git-cliff-2.13.1/git-cliff
```

The release workflow installs the same pinned version — bumps happen in both places together.

Dry-run the composer locally to preview the notes for a tag before pushing:

```bash
./dev/release/compose-release-notes.sh v2.7.0-dev.3 /tmp/notes.md
less /tmp/notes.md
```

## The Go toolchain images build on

`release-images.yml` builds every image on `golang:<version>-alpine`, where `<version>` comes from **`go.mod`'s `toolchain` directive** — not the `go` directive, which is only the language compatibility floor. Stdlib CVEs are fixed by toolchain patch releases, so that distinction decides whether a published image ships a vulnerable standard library ([#736](https://github.com/go-steer/core-agent/issues/736)).

`go.mod` does not always carry a `toolchain` line. `go mod tidy` deletes it whenever it would name the same version as the `go` directive (a dependency bump that raises the floor to the current patch, as core-vcs did in #1512, collapses the two) — re-adding it by hand does not survive the next tidy, and `dev/ci/presubmits/verify-mod-tidy` runs tidy in place, so a hand-added line is removed before the check even compares. `resolve_toolchain` handles that by falling back to the `go` directive, which is exactly right in this state because the two versions are equal. A patch bump is strictly *ahead* of the `go` directive, so tidy keeps the line and the toolchain directive takes over again. In other words: the toolchain directive is present precisely when it says something the `go` directive does not, and the resolver never reads the compatibility floor as the toolchain unless they are the same number.

Three checks keep it honest, and all of them read the same resolver ([`dev/tools/verify-go-toolchain`](../dev/tools/verify-go-toolchain), backed by `resolve_toolchain` in [`dev/tools/common.sh`](../dev/tools/common.sh)):

- **Before merge** — the `go toolchain` check verifies that every Dockerfile in its `DOCKERFILES` list has an `ARG GO_VERSION` default that agrees with `go.mod`, that no workflow reaches for `actions/setup-go` directly or defines its own `GO_VERSION`, and that the composite action still resolves and verifies through this script. Run it locally with `dev/ci/presubmits/verify-go-toolchain`.
- **In every job** — [`.github/actions/go-toolchain`](../.github/actions/go-toolchain/action.yml) installs exactly the pinned toolchain, exports `GOTOOLCHAIN` job-wide, and then runs `verify-go-toolchain --running`, which fails the job unless `go env GOVERSION` reports that version. Sourcing `dev/tools/common.sh` applies the same pin locally, so a contributor's presubmit run scans the stdlib we ship rather than whichever patch release they happen to have installed.
- **Before publish** — the release workflow builds `linux/amd64`, exports the image filesystem, and asserts the binary's recorded Go version matches `go.mod` and that its stdlib carries no advisories. This runs *before* the push, so a mismatch fails the release instead of shipping.

If the publish-time check reports stdlib advisories, bump `toolchain` in `go.mod` to the current patch release and re-tag — adding the `toolchain` line back if it isn't there, which it won't be while it would only repeat the `go` directive. The new patch is ahead of the floor, so `go mod tidy` keeps it. Every listed Dockerfile's `ARG GO_VERSION` default has to follow (and the soak image's `FROM` digests with it), and the pre-merge check fails loudly until they do. Source-mode `govulncheck` (CI's `vuln` job) used to be no help on this class, because it scanned with whatever toolchain the runner resolved — deliberately the *newest* 1.x, which is not what the image is built with. With the pin in place both scans now describe the same stdlib, though the binary check remains the authority: the official `golang` images set `GOTOOLCHAIN=local`, so a build that starts from the wrong base image is only visible in the artifact.

## Verify a release locally

```bash
# Binaries — checksum file signs every archive transitively. Needs
# cosign v3+: the signature is a Sigstore bundle, not a .sig/.pem pair.
gh release download vX.Y.Z --repo go-steer/core-agent --pattern 'checksums.txt*'
cosign verify-blob \
  --bundle checksums.txt.sigstore.json \
  --certificate-identity-regexp '^https://github.com/go-steer/core-agent' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  checksums.txt
sha256sum -c checksums.txt --ignore-missing

# Container images (cosign v3+; signatures are OCI referrers).
cosign verify ghcr.io/go-steer/core-agent:X.Y.Z \
  --certificate-identity-regexp '^https://github.com/go-steer/core-agent' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

## Dry-run GoReleaser locally

```bash
goreleaser release --snapshot --clean
```

Writes to `./dist/` without publishing. Useful for checking the archive layout and ldflags injection before pushing a real tag. The `--snapshot` flag fabricates a version like `2.3.2-next` so it works on any branch.

## Dry-run the workflow

To smoke-test `release.yml` from a feature branch (without publishing anything):

```bash
gh workflow run release.yml \
  --ref <your-branch> \
  -f tag=v2.3.1 \
  -f dry_run=true
```

This invokes the workflow file on `<your-branch>` (so changes to the workflow itself are exercised), uses `v2.3.1` to resolve the CHANGELOG section, and runs `goreleaser release --snapshot --clean --skip=sign`. The built `dist/` is uploaded as a workflow artifact named `dist-dry-run-v2.3.1` for inspection — no Release is created, no signatures emitted.
