# CI parallelism: making the PR wall clock the slowest lane, not the sum

**Status:** proposed, 2026-12-03 (the lane rebalance, CIP-1, ships with this
doc; CIP-2 to CIP-4 are unbuilt). This is the design of record for how
`.github/workflows/ci.yml` spreads its work across jobs.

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

**Check after merge:** the slowest lane on the next five Go-route runs. If
`test` is not under 8 minutes, the Build estimate was wrong and CIP-3 moves
up.

### Run the drill's harnesses side by side {#CIP-2}

The five harnesses are independent, so the drill can take as long as its
slowest one: 163 s instead of 318 s. Two things stop that today, and both are
in the harnesses rather than in CI:

- `boundary_dryrun.sh` and `replay_dryrun.sh` both bind `DRILL_PORT=7861`.
- Each harness's cleanup runs `pkill -f 'socket.socket'`, which would kill the
  other harnesses' fake port-forwards.

Give each harness its own port and have cleanup kill the PIDs it started.
Then `verify-gke-drill` can start them together and wait. This takes the
`tidy` lane to about 3 minutes. It does not move the critical path, which is
`test`, so it ranks below CIP-3.

### Make the build cache hold what the lanes compile {#CIP-3}

After CIP-1 the critical path is `go test`, and half of its 320 s passes
before the first package reports. The cache evidence above says the lanes may
be compiling most of the tree from scratch on every run, race-instrumented in
`test` and plain in `lint`. That is an inference from the key and the
no-save line; it has not been measured.

1. **Measure.** One run with `go test -race -run '^$' ./...` timed ahead of
   the real test step splits compile from run.
2. **If compile dominates:** give each lane its own cache key, save it from
   pushes to `main`, and restore it on PRs. A PR then compiles what it
   changed and what depends on it.
3. **If it does not:** the time is in the tests, and the next step is CIP-4.

The earlier decision not to cache `~/.cache/golangci-lint` stands. That was
about stale analyzer results, and this is the Go build cache, which is
content-addressed.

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

Do this only if CIP-3 leaves `test` over 5 minutes.

## Settled decisions (do not relitigate)

- **The #1271 routing invariants are not weakened for speed.** No `needs:`,
  no job-level `if:`, no `paths:` filter on the required jobs.
- **No check is dropped, made conditional or made advisory to save time.**
  Speed comes from where a check runs.
- **A check is placed by lane capacity, not by lane name**, while there are
  four required lanes. `ci.yml`'s header is the index.
- **The drill does not share a machine with the Go tests** until CIP-2 has
  scoped its cleanup.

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
2. **Lane names.** If a `go mod tidy is clean` check that also runs the drill
   reads as too confusing, the fix is the same branch-protection change:
   rename the four lanes to neutral names in one pass with CIP-4.
