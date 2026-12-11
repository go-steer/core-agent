# Multi-stage distroless build for core-agent / core-agent-slim /
# core-agent-tui. Same Dockerfile produces all three variants via
# build args:
#
#   VARIANT     — "core-agent" (default) or "core-agent-tui".
#   BUILD_TAGS  — "" (default; full build) or "no_tui" (slim variant,
#                 ~5MB smaller; omits the embedded bubble-tea TUI for
#                 headless-only deployments).
#
# The Go toolchain version is passed in from `go.mod` via GO_VERSION —
# resolved by dev/tools/common.sh's resolve_toolchain, which prefers the
# `toolchain` directive and falls back to the `go` directive when tidy
# has dropped a toolchain line that would only repeat it. So the build
# image automatically tracks the project's Go version without a
# hardcoded duplicate that can drift.
# The ARG default below is only used by a bare `docker build`;
# dev/ci/presubmits/verify-go-toolchain keeps it in sync with go.mod.
#
# Final stage is gcr.io/distroless/static-debian12:nonroot. We can use
# the "static" variant (not "base") because all Cgo-flavored
# dependencies have been swapped for pure-Go equivalents — notably
# glebarez/sqlite (pure-Go) instead of mattn/go-sqlite3 (cgo). That
# leaves the binary fully self-contained and lets us run as the
# distroless nonroot user (UID 65532) without any glibc or musl
# runtime to worry about.
#
# Future: a `-debug` variant on a minimal OS (Ubuntu-minimal or
# debian-slim) for operators who need a shell + basic tools (curl,
# kubectl-style debugging) inside the pod. Defer until a consumer
# asks — most debugging happens via `kubectl exec` into a sidecar
# or by inspecting the eventlog from outside.

# ---- Builder stage ----
# Alpine base for a smaller (~150MB vs ~900MB) builder image — faster
# CI cold-cache pulls. CGO_ENABLED=0 below means we don't care about
# the builder's libc (musl vs glibc); we only ship the binary.
ARG GO_VERSION=1.26.12
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine@sha256:d8fb4fff81351d1107e8cf6e1e542e556dcb78bb55e70631c65813e4a4e685dd AS builder

WORKDIR /src

# Cache module downloads in a separate layer so iterative source
# changes don't re-fetch dependencies.
COPY go.mod go.sum ./
RUN go mod download

# Install go-licenses for the native $BUILDPLATFORM before GOOS/GOARCH switch
# to the cross-compile target below, so collecting third-party notices works on
# both linux/amd64 and linux/arm64 builds (#1667).
ARG GO_LICENSES_VERSION=v2.0.1
RUN go install "github.com/google/go-licenses/v2@${GO_LICENSES_VERSION}"

# Bring in the rest of the source.
COPY . .

# Build-time inputs. Defaults are appropriate for `docker build`
# without explicit args (produces a dev-flavored binary); the
# release-images.yml GitHub Action overrides them all.
ARG VARIANT=core-agent
ARG BUILD_TAGS=""
ARG VERSION=v0.0.0-dev
ARG COMMIT=none
ARG BUILD_DATE=unknown

# Cross-compile target. Set by `docker buildx build --platform`
# when building multi-arch images. Without buildx these default to
# the host's GOOS/GOARCH.
ARG TARGETOS
ARG TARGETARCH

# CGO_ENABLED=0 is mandatory — we want a fully-static binary that
# drops into distroless/static without any glibc/musl runtime. The
# project's deps are pure-Go (verified: glebarez/sqlite,
# modernc.org/sqlite, no `import "C"` in our source).
ENV CGO_ENABLED=0 \
    GOOS=${TARGETOS} \
    GOARCH=${TARGETARCH}

# -s -w strips DWARF + symbol table to shrink the binary by ~30%.
# -trimpath strips the absolute paths in stack traces (which would
# otherwise leak the build host's filesystem layout).
# The -X flags overwrite the internal/version package's defaults so
# `--version` reports the real release identity.
RUN go build \
    -tags "${BUILD_TAGS}" \
    -ldflags "-s -w \
        -X github.com/go-steer/core-agent/v3/internal/version.Version=${VERSION} \
        -X github.com/go-steer/core-agent/v3/internal/version.Commit=${COMMIT} \
        -X github.com/go-steer/core-agent/v3/internal/version.Date=${BUILD_DATE}" \
    -trimpath \
    -o /out/binary \
    ./cmd/${VARIANT}

# Collect third-party Go dependency licenses and NOTICE files for the exact
# VARIANT + BUILD_TAGS + TARGETOS/TARGETARCH being shipped (#1667).
# filepath-securejoin is handled explicitly because its combined COPYING.md
# would cause go-licenses save to copy unused MPL-2.0 pathrs-lite sources; we
# enforce an allowlist over that ignored prefix (root + internal/consts only)
# and copy LICENSE.BSD directly (never COPYING.md).
RUN set -eu; \
    if [ -n "${BUILD_TAGS}" ]; then \
      tags_csv="$(printf '%s' "${BUILD_TAGS}" | tr ' ' ',')"; \
      export GOFLAGS="${GOFLAGS:+${GOFLAGS} }-tags=${tags_csv}"; \
    fi; \
    self_mod="$(go list -m)"; \
    deps="$(go list -f '{{range .Deps}}{{.}}{{"\n"}}{{end}}' "./cmd/${VARIANT}" | sort -u)"; \
    bad_sj="$(printf '%s\n' "$deps" | grep -E '^github\.com/cyphar/filepath-securejoin' | grep -vE '^github\.com/cyphar/filepath-securejoin(/internal/consts)?$' || true)"; \
    if [ -n "$bad_sj" ]; then \
      echo "error: disallowed filepath-securejoin package(s) imported by ./cmd/${VARIANT}: ${bad_sj}" >&2; \
      exit 1; \
    fi; \
    go-licenses save "./cmd/${VARIANT}" \
      --force \
      --save_path=/out/THIRD_PARTY_LICENSES \
      --ignore "${self_mod}" \
      --ignore github.com/cyphar/filepath-securejoin; \
    if printf '%s\n' "$deps" | grep -qx 'github.com/cyphar/filepath-securejoin'; then \
      sj_dir="$(go list -m -f '{{.Dir}}' github.com/cyphar/filepath-securejoin)"; \
      test -f "${sj_dir}/LICENSE.BSD"; \
      mkdir -p /out/THIRD_PARTY_LICENSES/github.com/cyphar/filepath-securejoin; \
      cp "${sj_dir}/LICENSE.BSD" /out/THIRD_PARTY_LICENSES/github.com/cyphar/filepath-securejoin/LICENSE.BSD; \
    fi; \
    if [ "${VARIANT}" = "core-agent" ] && [ -f internal/webui/dist/vendor/THIRD_PARTY_LICENSES.txt ]; then \
      mkdir -p /out/THIRD_PARTY_LICENSES/mast-web; \
      cp internal/webui/dist/vendor/THIRD_PARTY_LICENSES.txt /out/THIRD_PARTY_LICENSES/mast-web/THIRD_PARTY_LICENSES.txt; \
    fi; \
    cp /src/LICENSE /out/LICENSE; \
    chmod 0644 /out/LICENSE; \
    chmod -R a+rX /out/THIRD_PARTY_LICENSES

# ---- Final stage ----
# distroless/static-debian12 carries only the bits needed to run a
# static Go binary (CA certs, /etc/passwd with the nonroot user,
# tzdata). No shell, no package manager, no userland — minimal
# attack surface.
#
# :nonroot tag pre-creates UID 65532 + GID 65532 (user "nonroot")
# and sets USER, so the binary runs unprivileged out of the box.
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab

# OCI image labels for registry tooling + GHCR metadata pages.
# Only the truly per-image-invariant labels live here — the release
# pipeline sets per-variant `title` / `description` / `documentation`
# via docker/metadata-action (see .github/workflows/release-images.yml)
# and those overrides win over anything set here.
LABEL org.opencontainers.image.source="https://github.com/go-steer/core-agent" \
      org.opencontainers.image.licenses="Apache-2.0"

COPY --from=builder /out/binary /usr/local/bin/binary
COPY --from=builder /out/LICENSE /usr/share/doc/core-agent/LICENSE
COPY --from=builder /out/THIRD_PARTY_LICENSES /usr/share/doc/core-agent/THIRD_PARTY_LICENSES

WORKDIR /workspace

# nonroot is already set by the base image's :nonroot tag, but we
# redeclare for clarity and to insulate against any future base-image
# default change.
USER nonroot:nonroot

ENTRYPOINT ["/usr/local/bin/binary"]
