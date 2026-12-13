# Report: Merge upstream CLIProxyAPI v8.1.23 into the fork
Plan `docs/plans/20261212-merge-upstream-v8-1-23.md` · branch `merge-upstream-v8-1-23` · base `main` · mode `full` · executor `claude` · task model `claude:opus:high` · review model `claude:opus:xhigh` · started `2026-12-12T10:43:20Z` · finished `2026-12-13T02:01:47Z`

## Summary
**Task (from the plan):**

> - Catch-up merge of upstream `router-for-me/CLIProxyAPI` tag `v8.1.23` (`60c4f9a7395c20c140d244740a766158137efbae`) into the fork's `main`.
> - The fork last merged upstream on 2026-11-18 (merge-base `a5e8f69e5`). Since then upstream gained 625 commits (27 releases, v8.0.78 → v8.1.23) and the fork gained 126.
> - Why now: GPT-6.3 Astra plus the Codex `persistent`/`ultra` modes (`d059100f2`, `ThinkingSupport.Modes`) are only in v8.1.22+, and three weeks of upstream fixes in auth, failover and session affinity are missing. Today 6.3 already works through the remote model catalog, but persistent mode will likely fail on the fork's thinking validation.
> - A dry run (`git merge-tree --write-tree HEAD v8.1.23`) reports 27 conflicted files with about 85 hunks and 2.3k conflicted lines. About 70% of that is in four files that implement credential selection, which both sides rewrote independently: `sdk/cliproxy/auth/selector.go` (11 hunks, 518 lines), `sdk/cliproxy/auth/conductor_selection.go` + `conductor_execution.go` (25 hunks, 314 lines), `internal/registry/model_registry.go` (+ its 596-line `model_registry_first_available_test.go` hunk), and `sdk/api/handlers/handlers_routing.go`.
> - The fork features in that zone are all live in production (verified from config and logs on 2026-12-12): per-key routing profiles, session affinity (~700k cache hits/week), quota reserves with `earliest-reset`/`round-robin` tiebreaks, provider `disabled` in a key profile, provider `mode: subscription`, and the Claude → API-key fallback to the Mac mini. The merge must keep every one of them working.

**Result:**

Upstream tag `v8.1.23` (`60c4f9a7`) is merged into the fork in merge commit `36fa862d0`. All 27 conflicted files were resolved on upstream's structure, and the fork's selection features were re-attached at the matching points:

- **Routing profiles and the selection pipeline (Task 3).** No production change was needed. Two guard tests were added: one checks that the profile is carried through retries, the other covers a soft reserve together with `rebind-on-models`.
- **Session binding scope (Task 4).** Upstream's `callerScope` replaces the fork's `sessionBindingScope`/`sessionBindingKey`, and the grep guard finds neither name. This also fixed an upstream gap: `LookupAffinity` could not see caller-scoped bindings.
- **Provider policy, disabled providers and fallback legs (Task 5).** All three now run on upstream's routing. Upstream's new entry points (Decisions, lazy Antigravity picks, Home) are covered. `AnnotateMidStreamOverloadRetryAfter` now applies the provider policy.
- **Config (Task 6).** v8 config writes stay rollback-safe, checked with a live-shaped fixture round trip and an ETag test. The embedded Codex catalog had `audio` re-added to `gpt-5.5` by upstream; that was removed again. One tier test that read the embedded catalog now loads its own fixture.
- **Isolated smoke run (Task 7).** It ran against a copy of the live config, with an empty auth dir, on port 18417:
  - a Claude request on the shared profile was served by the API-key fallback;
  - the profile key got 403 `provider_disabled` on Claude;
  - Codex `gpt-6.3-astra` got a clean 503;
  - `/v1/models` answered 200 and lists `gpt-6.3-astra`;
  - the panel contract diff found no regression.
- **Acceptance (Task 8).** Every fork invariant passed. `gpt-6.3-astra` is in the embedded catalog, and the Codex `persistent` wire effort validates. Task 9 updated `AGENTS.md`, `docs/management-api-v8.md` and the backlog.

After Task 9, the review phase (internal review, 10 Codex rounds, post-review) changed the selection core well beyond the plan's port. The changes cover:
- the fallback wrapper's replay and pin rules;
- caller scope for direct selections;
- alternative-target probes that count only credentials execution can serve;
- a new Retry-After replay that simulates when Pick would serve a blocked session again.

**Timings.** Phase durations were: tasks 5,899,595 ms (1h 38m), internal review 5,125,210 ms (1h 25m), external review 20,273,462 ms (5h 38m), evaluation 13,050,733 ms (3h 38m) and other 49 ms. That totals 12h 19m inside a 15h 18m wall-clock window.

**Finalize** did not run, so there was no base sync. `origin/main` (`50b2a6cfd`) is behind local `main` (`957c087c5`), so the diff is against `main`.

## Change scope
| stage | code | tests | docs | other | added | deleted | vs tasks |
|---|---:|---:|---:|---:|---:|---:|---:|
| tasks | +119162 | +285777 | +642 | +23 | +405604 | -15854 | 100% |
| internal review | +56 | +201 | +34 | +0 | +291 | -174 | +0% |
| codex:gpt-6.2-astra:xhigh | +1419 | +2778 | +31 | +0 | +4228 | -116 | +1% |
| post-review | +18 | +56 | +9 | +0 | +83 | -1 | +0% |

- **Whole branch:** 1,339 files, +410,107 / −16,046. Almost all of it is upstream code that came in with the merge. Against `main`, the merge commit alone accounts for 1,320 files, +404,382 / −15,711.
- **Fork work after the merge** (`36fa862d0..HEAD`): 48 files, +5,789 / −399.
- **Fork delta over the plain `v8.1.23` tag:** 244 files, +33,543 / −603. This includes the 16 fork commits on `main` that ride along.
- **Commits:** the branch's first-parent history has 15 fork commits: the baseline, the merge, `ce496d722`, the four port/verify commits, the smoke, the acceptance, the backlog, the docs, and three `fix: address code review findings` commits. `git log main..HEAD` lists 640 commits because it includes upstream's.
- **Where the review stages put their weight:** excluding the merge, the task commits added about 1.2k lines. The Codex review stage (`2f3dc6ccb`) added 4,228 (+1,419 code, +2,778 tests), which makes it the largest body of fork-written code on the branch. Most of it is in:
  - `sdk/cliproxy/auth/conductor_selection.go` (+670)
  - `selector.go` (+546)
  - `provider_fallback.go` (+152)
  - `session_cache.go` (+124)
  - three test files: `quota_reserve_selector_test.go` (+1,189), `alternative_target_test.go` (+626), `provider_fallback_test.go` (+496)
- **Internal review (`45675fa89`):** +291 / −174.
- **Post-review (`3321b0076`):** +83 / −1, adding `forgetPrimaryLegAttempts` and its test.
- **Module changes:** `go.mod` bumps `moego` from alpha.4 to alpha.5 and `golang.org/x/*`, and adds `gofrs/flock`.

## Evidence
loopai's validation facts record no command runs. Everything below comes from the plan's progress log, which is part of the diff. None of it was re-run for this report.

- **Post-merge failures cleared.** After the merge (Task 2), about 27 new tests failed:
  - Task 5 group: upstream tests whose Claude/Codex `api_key` fixtures the fork's default `mode: subscription` policy excludes, for example `TestResponsesWebsocketOverloadFailoverWithHealthyAlternative` and `TestCodexResponsesBillingErrorFailsOverFromAPIKeyToOAuth`;
  - Task 6 group: two Codex catalog tests.

  After Tasks 5–6, `go test ./...` passed with exit 0 and 114 packages `ok` (Task 8). The pre-merge baseline was 105 packages `ok` with no failures. `go test -race ./sdk/cliproxy/auth/...` passed.
- **Tests that fail without their fix:**
  - `TestLookupAffinityFindsCallerScopedBinding` (Task 4; without the fix, upstream's `LookupAffinity` reported every client-key binding as `unbound`);
  - `TestAnnotateMidStreamOverloadRetryAfterFollowsProviderPolicy` (Task 5; without the fix, a Codex API key excluded by the policy suppressed Retry-After).
- **Catalog test.** `TestEmbeddedCodexClientModelsCatalogOmitsAudioForGPT62SolAndGPT55` already fails at the plain `v8.1.23` tag. It passes after `audio` was removed from the embedded `gpt-5.5`.
- **Flaky test.** `TestIssue7720_MidStreamPlainCancelDoesNotRecordFailure` is flaky at the tag. After the channel hand-off change it passed 900 race runs.
- **Review fixes.** For each review round, the evaluator reports temporarily reverting each fix and seeing its new test fail. One round 10 test, for example, reported 120 s with the fix reverted where 10 min is correct. After the final review commit, the plan records the compile check, `gofmt -l .`, `go vet ./...`, `go test ./...` and the auth race run as clean.
- **Live behavior (Task 7, on `9bb76cf58`):**
  - a shared-key Claude request returned 200, and the log shows `Routing claude request to API key fallback provider=claude`;
  - the profile key got 403 `provider_disabled` on Claude;
  - Codex got 503 `auth_not_found` with no fallback line in the log.

  This run predates every review-phase commit.

## Risk
**high**
- **Size.** This is a 625-commit upstream catch-up, about 404k merged lines, through the credential-selection core that serves every request. Upstream adds whole providers (Copilot, Google Ultra, Meta transport) and changes Antigravity, Claude and Codex executor behavior widely.
- **Concurrency.** The review phase rewrote parts of fork selection logic that hold locks:
  - the Retry-After replay now runs after `m.mu` is released;
  - plugin `HasScheduler()` is no longer called under the read lock.

  Round 9 caught a deadlock that a round 8 fix had introduced. The race run is clean, but this code is new and complex.
- **Unreviewed fixes.** The Codex review ended at `max_iterations` with findings in every round. Round 10's six fixes, and the post-review `forgetPrimaryLegAttempts` change, were never re-reviewed by Codex.
- **Live smoke is stale.** The Task 7 smoke and Task 8 acceptance predate the review commits, which changed the fallback wrapper.
- **Behavior changes:**
  - keys on the shared profile no longer share session bindings;
  - under session affinity, Retry-After now reports when Pick would serve the session, not the pool's earliest recovery (intended, and it differs only with bindings, hard reserves or rebind-never);
  - a hard-reserved sibling no longer suppresses the 502/503 hint.
- **Configuration.** The first start rewrites `config.yaml`: it persists `server.server-id` and re-indents to 2 spaces. Decoding is strict (`KnownFields(true)`), so a panel write that adds upstream-only keys would lock out the old binary. Task 6 found that no write path adds `google-ultra` or `meta`.
- **Public APIs.** Management response shapes are unchanged (Task 7 diff). The SDK plugin types change (`sdk/pluginabi`, `sdk/pluginapi`, `sdk/cliproxy/executor`); these are upstream changes.
- **Schemas and migrations.** There is no database migration for the file-based store. Upstream's Postgres, git and object stores changed (config mirroring).

## Merge danger
**Door:** one-way
Reverting a merge of 625 upstream commits makes git treat them as already merged, which blocks the next upstream catch-up. Also, the merged binary rewrites the live `config.yaml` on its first start, so a rollback needs the backed-up config, not just a revert.

**Blast radius:** global
Every client key, provider and request path goes through the merged selection core and executors, and so does the CPA-Manager-Plus panel.

## Migrations and operational steps
- **Before installing:** build the exact commit being deployed and repeat the Task 7 live requests on an isolated instance, following Task 7's secret handling:
  - a shared-key Claude request is served by the API-key fallback, with its log line;
  - the profile key gets 403 `provider_disabled` on Claude and a clean error on Codex;
  - `/v1/models` answers 200.
- **Back up** the binary, `config.yaml` and the plist, with a sha256 manifest. The first start always changes `config.yaml`'s sha256 (it adds `server.server-id` and re-indents), so any rollback must restore the backed-up `config.yaml` together with the old binary.
- **Freeze panel config edits** for the 24-hour observation window.
- **Expect the sticky share to dip** after restart, because bindings live in memory. It should be back to ≥90% within about 2 hours. Bindings are now per client key.
- **Build machine** needs the bumped modules: `moego` alpha.5, `gofrs/flock` and `golang.org/x/*`.
- **Stores:** if `PGSTORE_*`, `GITSTORE_*` or `OBJECTSTORE_*` is configured, check upstream's store changes (config mirroring). The plan's deploy notes describe a file-based setup.
- **Follow-ups outside this repo:** CPA-Manager-Plus support for the Codex `persistent`/`ultra` modes and GPT-6.3 Astra prices, and a check that its routing/activity view reads correctly with caller-scoped bindings.

## Plan deviation
Tasks 1–9 are complete with no skipped items. Smaller deviations within the tasks:
- Task 3 needed no production change.
- Task 6 changed the embedded catalog data: it removed `audio` from `gpt-5.5` again.
- Task 7 found no defect, so no test was added.
- Task 9 deleted the backlog entry `model-listing-counts-alias-pool-entries.md`, which upstream's dedup resolves.

The internal review deleted `suffixed-only-registration-unservable.md` (resolved by a fix in that commit) and narrowed `websocket-pin-matcher-ignores-alias-selection-key.md`.

**Added:**
- ➕ *Clear the two Task 6 registry entries:* done. The `audio` entry was removed from `gpt-5.5`, and `TestCodexClientModelSupportsServiceTier` now uses a fixture catalog.
- ➕ *Review-phase changes:* this is the largest deviation, about 4.6k lines of production and test code in the selection core, beyond the Task 3–5 port. Each rule is documented in `AGENTS.md`, and each fix has a regression test.

**Blocked (all ⚠️ notes; none stopped the run):**
- *Task 7 reference sha256 must be taken after startup:* handled. The startup rewrite adds only `server.server-id` plus the re-indent.
- *Upstream `LookupAffinity` gap:* fixed in Task 4 (it probes every caller scope holding a live binding), with a test.
- *`AnnotateMidStreamOverloadRetryAfter` ignored the provider policy:* fixed in Task 5, with a test.
- *First start rewrites the config:* accepted, since it is upstream behavior. The pre-merge binary loads the rewritten file, and the rollback runbook always restores the backed-up config.
- *Live smoke and acceptance predate the review commits:* still open. The automated checks were re-run at the final review commit. The live requests moved into the deploy runbook as a pre-install step.

**Skipped:** none.

## Backlog
Both new entries are still open.
- `docs/backlog/claude-thread-continuation-falls-back-to-codex.md`: a Claude Thread continuation can fall back to Codex without its history. Filed during evaluation of Codex round 1. The code is the same on `main`, so this is not a regression from this merge.
- `docs/backlog/routing-provider-warnings-logged-per-parse.md`: the fallback warning is logged 3 times at startup and twice per reload. Found during the Task 7 smoke and filed in Task 9. It is log noise only.

Removed or changed:
- `model-listing-counts-alias-pool-entries.md`: deleted, since upstream's per-client dedup resolves it.
- `suffixed-only-registration-unservable.md`: deleted, resolved in the internal review.
- `websocket-pin-matcher-ignores-alias-selection-key.md`: narrowed, still open.
- A backlog entry for Codex round 3 finding 5 was created and then removed in round 4, when that finding was fixed.

## External review
### codex:gpt-6.2-astra:xhigh
- label: codex
- iterations: 10
- duration_ms: 33323944
- ended by: max_iterations
- had findings: true

The reviewer and evaluator outputs are truncated in the run facts. Where a finding's text is cut off, it is identified from the evaluator transcript.

**Iteration 1**
- [P1] Codex search reuses another client key's session binding -> fixed
- [P1] Provider fallback can replay an Antigravity continuation on a different credential -> fixed
- [P2] A hard-reserved credential can suppress Retry-After -> fixed
- [P2] `session-affinity: false` still lets an old binding shorten the reported cooldown -> fixed
- [P2] `LookupAffinity` reports a single owner for an ambiguous session across caller scopes -> fixed
- The evaluator also filed the adjacent, pre-existing Claude Thread issue -> filed to backlog

**Iteration 2**
- [P1] Antigravity replay restrictions (including `request.aicode.continuationToken`) drop at the fallback boundary, so the tracker must span both legs -> fixed (shared tracker; round 3 confirms)
- [P1] Codex realtime and Muse Code share session bindings across client keys -> fixed (`withDirectSelectionCallerScope`)
- [P1] A Copilot Fusion continuation can fall back after its owner is pinned -> fixed (pin record)
- [P2] An unbound Antigravity keepalive can trigger a paid generation through fallback -> fixed
- Findings 5–8 (text truncated: count-token bypass in `boundCandidate`, Antigravity lookup order, LCP per-scope rule) -> the evaluator worked on each; its final disposition is cut off. Round 3 refers to the resulting changes.

**Iteration 3**
- [P1] `mode: always` bypasses Copilot continuation ownership -> fixed
- [P1] A cached Antigravity cross-account pin can still fall back to a third credential -> fixed
- [P2] Reused direct-selection options carry the previous client's scope -> fixed (metadata cloned)
- [P2] A keepalive label suppresses a valid token-count fallback -> fixed
- [P2] The alternative-target probe can advertise an unusable API fallback for a continuation owner -> filed to backlog (re-raised and fixed in round 4)
- Findings 6–7: `LookupAffinity` under `rebind-on-models` -> fixed
- Finding 8: `boundCandidate` ignores aliases and the latest selection -> fixed

**Iteration 4**
- [P1] A fully cooling primary pool bypasses the Antigravity cross-account pin -> fixed
- [P2] `mode: always` discards the continuation owner it resolved -> dismissed (judged a benign race, since Copilot gives an ambiguous reference no owner by design; re-raised and fixed in round 5)
- [P2] Round 3 finding 5 is a merge regression -> fixed (owner check in the probe; backlog entry removed)
- [P2] Reserve recovery can overlook the credential that will actually serve the session -> fixed
- Finding 5: `LookupAffinity` exact/latest suppression should be per session candidate and scope -> fixed
- Finding 6: `boundCandidate` refreshes LCP state (use Peek instead) -> fixed

**Iteration 5**
- [P1] A live Antigravity binding can still fall back to a third credential at `max-retry-credentials: 1` -> fixed (post-leg `sessionCrossAccountPinned`)
- [P2] Round 4 finding 2 is still valid under `mode: always` -> fixed (single owner lookup)
- [P2] The WebSocket replay probe looks up a Copilot continuation under the wrong session -> fixed
- [P2] A continuation owner counts as available after losing its model route -> fixed
- Findings 5–7 (Antigravity continuation tokens in the probe, LCP wildcard namespace in recovery, zero-weight recovery) -> fixed

**Iteration 6** (the evaluator reports all six real and fixed)
- [P2] A cooling Antigravity account can suppress a valid Claude API fallback -> fixed
- [P2] The replay probe advertises primary credentials that cannot serve the turn -> fixed
- [P2] A zero-weight continuation owner counts as a replay target -> fixed
- [P2] A zero-weight sibling can shorten Retry-After -> fixed
- Findings 5–6 (text truncated, including event-ordered recovery) -> fixed

**Iteration 7** (round 8 confirms all seven addressed)
- [P2] A healthy lower-priority credential disappears from the replay probe -> fixed
- [P2] An excluded Antigravity credential can suppress a valid Claude replay -> fixed
- [P2] The keepalive probe rejects a live binding when a different credential is excluded -> fixed
- [P2] Recovery discards the time when an LCP binding becomes usable -> fixed
- Findings 5–7 (recovery simulation) -> fixed

**Iteration 8**
- [P2] The keepalive probe can approve a replay that execution rejects -> fixed
- [P2] A bound keepalive receives a sibling's Retry-After -> fixed
- [P2] A hard-reserved sibling hides an earlier bound recovery -> fixed
- [P2] The recovery simulation treats an expiring binding as live -> fixed (partly reopened in round 9)
- Findings 5–7 (weight-filter ordering, plugin scheduler vs probe, payload scan under the lock) -> fixed. The plugin-scheduler fix introduced the deadlock that round 9 found.

**Iteration 9** (the evaluator reports all nine fixed)
- [P1] A scheduler callback under `m.mu.RLock` can deadlock the auth manager -> fixed
- [P2] A failed reserve-only selection refreshes the binding after computing Retry-After -> fixed (exact-binding case; round 10 found the fallback-binding variant)
- [P2] Recovery treats individual bindings as live past expiry -> fixed (with a documented remainder; round 10 #3)
- [P2] Keepalive recovery can advertise a Claude credential -> fixed
- Findings 5–9 (text truncated, including reserve-before-preference order and running the replay outside the lock) -> fixed

**Iteration 10** (the evaluator reports all six fixed; Codex did not re-review)
- [P2] A WebSocket keeps a policy-rejected pin despite a usable session binding -> fixed
- [P2] A failed selection extends a fallback binding's lifetime only in the replay -> fixed
- [P2] Shared binding expiry still produces a wrong Retry-After -> fixed
- [P2] Plugin recovery counts credentials the plugin cannot receive -> fixed
- Findings 5–6 (reserve filter; rebind-never deadline lost on `session_auth_unavailable`) -> fixed

## Validation
- Commands: none
- Timings: duration_ms 0, runs 0

No validation runs are recorded. The plan's own log records the checks it ran at the final review commit: compile check, `gofmt -l .`, `go vet ./...`, `go test ./...` and `go test -race ./sdk/cliproxy/auth/...`, all clean. Those are agent-run checks, not loopai validation runs.