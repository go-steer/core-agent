# CI parallelism: making the PR wall clock the slowest lane, not the sum

**Status:** proposed, 2026-12-03 (updated 2026-12-20: CIP-1 shipped, CIP-2
retired/N/A after #1555 removed `dev/uat/gke-drill`, CIP-3 shipped in #1725,
CIP-4 remains unbuilt pending post-CIP-3 timings). This is the design of record
for how `.github/workflows/ci.yml` spreads its work across jobs.
<!-- design-baseline: CIP-1 -->

## TL;DR

- **A Go PR waits 16 minutes for CI, and all of it is one job.** `test`
  averages 960 s. The other three required jobs finish in 250 s, 69 s and
  19 s and then sit idle.
- **Three steps in `test` share nothing with the test run** and account for
  555 s of it: the offline GKE drill (318 s), `go vet` (147 s) and apidiff
  (90 s).
- **CIP-1 moves those three into the idle jobs.** No check is removed, no
  check name changes, branch protection is untouched. Predicted wall clock:
  about 7.5 minutes, down from 16. The first run with the change took
  6 minutes 20 seconds.
- **Getting below that needs one of two things**, each with a cost: sharding
  `go test` (needs a maintainer to change the required check names, CIP-4)
  or a build cache that holds what the jobs compile (needs measuring first,
  CIP-3).

## Evidence

Five consecutive green Go-route runs of `ci.yml` on pull requests, 2026-12-01
to 2026-12-03 (runs 46561752312, 46761526418, 46773835841, 46912809489,
47154934290). Times are from the Actions API's step timestamps.

| Job (required check) | Mean | Range |
|---|---|---|
| `test` | 960 s | 847–1021 s |
| `lint` | 250 s | 180–282 s |
| `govulncheck` | 69 s | 59–76 s |
| `go mod tidy is clean` | 19 s | 16–24 s |

Inside `test`, in run order:

| Step | Mean | Needs Go | Feeds a later step |
|---|---|---|---|
| Checkout, classify, routing guards, toolchain, terraform setup, `go mod download` | 27 s | — | yes |
| **Vet** (`go vet ./...`, then `-tags no_tui`) | **147 s** | yes | warms the build cache for Build only |
| Build | 25 s | yes | no |
| Capability, core-vcs, slim-deps and config-pin guards | 2 s | yes | no |
| **apidiff** | **90 s** | yes | no |
| **Test** (`go test -race -coverprofile ./...`) | **320 s** | yes | `coverage.out` for the summary |
| Evals, examples smoke | 11 s | yes | no |
| **GKE drill (offline)** | **318 s** | no | no |
| Terraform, release notes, coverage summary, upload | 16 s | mixed | no |

Three more facts from run 47154934290's `test` log:

- **The drill is five harnesses run one after another:** `selftest.sh` 15 s,
  `dryrun.sh` 163 s, `boundary_dryrun.sh` 93 s, `replay_dryrun.sh` 24 s,
  `grade_a7_selftest.py` 26 s. Most of that is the harnesses waiting on their
  own poll and idle timers.
- **`go test` printed its first package result 162 s after it started.** The
  107 packages report 406 s of test time between them; the slowest is 28 s
  (`dev/uat/selfdev-soak/dispatcher`), and sixteen packages take more than
  10 s.
- **`test` and `lint` restore the same 703 MB cache and neither saves one.**
  The key is `setup-go-Linux-x64-ubuntu26-go-1.26.11-<hash of go.sum>` in
  both, and both end with "Cache hit occurred on the primary key, not saving
  cache". So the cache is whatever one job wrote the first time that key was
  missing, and it does not follow the code after that. The other two lanes'
  logs were not read.

## Constraints

The routing invariants from #1271 are settled and `verify-ci-routing`
enforces them. They decide what "parallel" can mean here:

- **Only `ci.yml` may own `test`, `lint`, `go mod tidy is clean` and
  `govulncheck`**, each exactly once.
- **A required job has no job-level `if:` and no `needs:`.** A skipped job
  reports `skipped`, and branch protection reads that as a pass. So a required
  job cannot be an aggregator that waits on shards.
- **A new job name gates nothing** until a maintainer adds it to branch
  protection. A check moved into a new, un-required job stops blocking merges.

Inside those rules there are four parallel lanes and no way to add a fifth
that gates. The existing practice already follows from this: the guard steps
in `test` each carry a comment saying they sit there to inherit a required
check rather than add a name.

## Plan

### Rebalance the four required lanes {#CIP-1}

Move each of the three independent steps to a lane with room. Nothing else
about them changes: same presubmit script, same `if:` condition, same
classifier outputs.

| Lane | Before | After | Predicted | First run |
|---|---|---|---|---|
| `test` | everything below | build, guards, unit tests, evals, examples, terraform, release notes | 405–470 s | 376 s |
| `lint` | gofmt, golangci-lint | + `go vet` | about 400 s (302–433 s) | 257 s |
| `go mod tidy is clean` | `go mod tidy` | + offline GKE drill | 340 s | 341 s |
| `govulncheck` | govulncheck | + apidiff | 160 s | 173 s |

"First run" is run 47169280407, the pull request that made this change:
6 minutes 20 seconds from start to the last lane, against 14 to 17 minutes
for the five runs above. It is one run. Two of its numbers moved further
than predicted, and one run does not say whether they stay there:

- **Vet took 36 s after `golangci-lint`, not 147 s.**
- **Build took 91 s without vet ahead of it, up from 25 s**, and Test took
  236 s, under the 268–348 s of the earlier runs.

- **Why vet goes to `lint`.** It is a static check, and that lane is where
  a reader looks for one. The prediction is the two steps' times added run
  by run; whether vet gets cheaper after `golangci-lint` has loaded the same
  packages was not measured.
- **Why the drill goes to `tidy`.** It needs bash, jq and python3 and no Go,
  so any lane can host it, and `tidy` is the emptiest. It is not run in the
  background of `test` beside the Go tests: its cases assert on elapsed time,
  and its cleanup is `pkill -f socket.socket`.
- **Why apidiff goes to `govulncheck`.** That lane already checks out full
  history. Its toolchain step takes apidiff's changelog conditions so apidiff
  still runs on a non-Go PR that touches `CHANGELOG.md` or a
  `changelog.d/*.breaking.md` fragment.
- **The range on `test`.** Vet used to compile the dependency graph before
  Build ran. Build now pays for that itself, so it will take longer than its
  25 s; the upper figure allows a minute for it.
- **The cost.** Lane names no longer describe everything in the lane. A red
  `go mod tidy is clean` can mean the drill failed. The step name in the
  failed job says which, and the header of `ci.yml` lists what each lane
  runs.

**Check after merge (recorded 2026-12-20):** five consecutive green Go-route
runs of `ci.yml` (`50621187465`, `50670925150`, `50671523155`, `50672515368`,
`50692063989`) spanning the #1555 GKE-drill retirement and #1554 hermetic smoke
wiring:

| Job (required check) | Mean | Range | Notes |
|---|---|---|---|
| `test` | 435 s | 358–570 s | `Build` 74–128 s (mean 91 s); `Test` 250–382 s (mean 302 s) |
| `lint` | 258 s | 224–300 s | `golangci-lint` 165–224 s (mean 190 s); `Vet` 37–51 s (mean 42 s) |
| `go mod tidy is clean` | 139 s | 44–337 s | Pre-#1555: 337 s (GKE drill 313 s); post-#1555: 44–49 s (selfdev-soak 22–26 s); post-#1554: 132–135 s (+ hermetic `dev/smoke` 87–90 s) |
| `govulncheck` | 150 s | 116–207 s | `apidiff` 58–97 s; `Flow walkthrough symbols` 25–42 s |

`test` stays above 5 minutes on every run (mean 7m15s, peaking at 9m30s), while
`lint`, `tidy`, and `govulncheck` all finish well under 5 minutes. CIP-3 moves
up.

### Run the drill's harnesses side by side {#CIP-2}

**Status: N/A / retired (2026-12-20).** #1555 retired `dev/uat/gke-drill/` in
favor of `go-steer/shipmind`, leaving only the offline `selfdev-soak` graders
(`a2_count_selftest.py` and `grade_a7_selftest.py`, ~22–26 s total) plus the
hermetic `dev/smoke` suite (#1554, ~87–90 s) on the `go mod tidy is clean`
lane (~135 s total). No parallelization of `gke-drill` is needed.

### Make the build cache hold what the lanes compile {#CIP-3}

**Status: shipped (2026-12-20, #1725).**

After CIP-1, `test` remained the critical path (358–570 s) and log inspection
of the post-CIP-1 runs (`50671523155`, `50672515368`, `50692063989`) confirmed
the cache collision hypothesis:

1. **Shared key collision:** `test` and `lint` both restored the exact same
   518 MB `setup-go` key
   (`setup-go-Linux-x64-ubuntu26-go-1.27.5-<hash of go.sum>`) and both ended
   with `Cache hit occurred on the primary key ..., not saving cache.` Because
   whichever lane finishes first after `go.sum` changes (typically `tidy`)
   writes that key, `test`'s `-race` build cache was never saved and the cache
   never advanced with `.go` changes on `main`.
2. **Compile vs. test execution measurement:** Across the five measured runs,
   `go test` waited **114–179 s (mean 139 s, 44–47% of `Test`)** before the
   first package reported, on top of **74–128 s (mean 91 s)** in `Build`. A
   local cold-vs-warm measurement of `go test -race -run '^$' ./...` took
   **79.6 s** on an empty `GOCACHE` versus **2.1 s** on a warm `GOCACHE`.
3. **Implementation:** `.github/actions/go-toolchain` now accepts
   `cache: 'false'` and emits the current UTC ISO week (`cache-week`) so
   `ci.yml`'s `test` and `lint` lanes opt out of `setup-go`'s combined cache
   (avoiding `tar: File exists` collisions) and use:
   - a shared `~/go/pkg/mod` cache keyed on OS, arch, pinned Go version, and
     `**/go.sum` — saved only by full Go-route `test` (after `go mod download`)
     and restored read-only by `lint` and changelog-only `test` runs so a
     partial module set is never pinned under `go.sum`;
   - per-lane `actions/cache/restore` for `~/.cache/go-build` keyed on
     `go-build-<lane>-<os>-<arch>-go<version>-<go.sum hash>-<YYYY-Www>` with
     prefix `restore-keys` falling back to the previous week / `go.sum` cache;
   - per-lane `actions/cache/save` (`continue-on-error: true`) running only on
     `push` to `refs/heads/main` when `cache-hit != 'true'`, bounding uploads
     to at most once per ISO week (or `go.sum` / Go toolchain change) per lane
     so neither PRs nor frequent merges to `main` churn the 10 GB repo cache
     quota;
   - `-count=1` in `dev/tools/test-unit` so a restored `GOCACHE` reuses
     compiled packages and test binaries without replaying cached test passes
     across PRs.

The earlier decision not to cache `~/.cache/golangci-lint` stands. That was
about stale analyzer results, and this is the Go build cache, which is
content-addressed.

**Check after merge:** measure the next five Go-route PR runs once `main` has
populated `go-build-test-*` and `go-build-lint-*`. If `test` drops under 5
minutes, decline CIP-4 and archive this doc.

### Shard the unit tests behind their own check names {#CIP-4}

Splitting `go test ./...` across two or three jobs is the remaining large
win, and the only one that needs something this repo's CI cannot do for
itself:

- **Shards need new required check names.** A matrix on `test` reports as
  `test (1)`, `test (2)`, which are not the required context, and #1271 rules
  out a `test` job that `needs:` them.
- **So a maintainer changes branch protection** in the same window as the
  workflow change, and `REQUIRED_CHECKS` in `verify-ci-routing` grows to
  match.
- **The coverage floor has nowhere to run under #1271.** The floor is on
  the total, so some job has to wait for every shard's `coverage.out` and
  merge them. Waiting on shards means `needs:`, and a required job may not
  have one. Either that rule gets a reviewed exception for a merge job that
  fails closed when a shard is missing, or the floor stops gating PRs and is
  enforced on pushes to `main`. Both are amendments to a settled decision,
  not implementation details.

Do this only if CIP-3 leaves `test` over 5 minutes once `main` has populated
the per-lane `go-build-test-*` cache. (Pre-CIP-3, `test` averaged 435 s /
358–570 s — over 5 minutes — with ~139 s of `-race` compile and ~91 s of
`Build` compile; post-CIP-3 timings will decide whether CIP-4 is still needed.)

## Settled decisions (do not relitigate)

- **The #1271 routing invariants are not weakened for speed.** No `needs:`,
  no job-level `if:`, no `paths:` filter on the required jobs.
- **No check is dropped, made conditional or made advisory to save time.**
  Speed comes from where a check runs.
- **A check is placed by lane capacity, not by lane name**, while there are
  four required lanes. `ci.yml`'s header is the index.
- **The drill does not share a machine with the Go tests** until CIP-2 has
  scoped its cleanup *(superseded by #1555 retiring `dev/uat/gke-drill`)*.

## Out of scope

- Larger or self-hosted runners.
- Parallelizing `dev/tools/ci`, the local runner. It stays serial and
  fast-fail.
- The other workflows (`docs`, `review-gate`, `version fallback`, `go
  toolchain`, `agent attribution`, the e2e pair). None is on the critical
  path.
- Making individual tests faster.

## Decisions needed

1. **CIP-4 needs a maintainer** to edit branch protection, and a decision
   on where the coverage floor runs, which amends #1271 either way. Decide
   after CIP-3's measurement whether sharding is worth both.
2. **Lane names.** If a `go mod tidy is clean` check that also runs the offline
   `selfdev-soak` graders and hermetic `dev/smoke` suite reads as too
   confusing, the fix is the same branch-protection change: rename the four
   lanes to neutral names in one pass with CIP-4.
