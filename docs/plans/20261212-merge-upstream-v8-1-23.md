# Merge upstream CLIProxyAPI v8.1.23 into the fork

## Overview
- Catch-up merge of upstream `router-for-me/CLIProxyAPI` tag `v8.1.23` (`60c4f9a7395c20c140d244740a766158137efbae`) into the fork's `main`.
- The fork last merged upstream on 2026-11-18 (merge-base `a5e8f69e5`). Since then upstream gained 625 commits (27 releases, v8.0.78 → v8.1.23) and the fork gained 126.
- Why now: GPT-6.3 Astra plus the Codex `persistent`/`ultra` modes (`d059100f2`, `ThinkingSupport.Modes`) are only in v8.1.22+, and three weeks of upstream fixes in auth, failover and session affinity are missing. Today 6.3 already works through the remote model catalog, but persistent mode will likely fail on the fork's thinking validation.
- A dry run (`git merge-tree --write-tree HEAD v8.1.23`) reports 27 conflicted files with about 85 hunks and 2.3k conflicted lines. About 70% of that is in four files that implement credential selection, which both sides rewrote independently: `sdk/cliproxy/auth/selector.go` (11 hunks, 518 lines), `sdk/cliproxy/auth/conductor_selection.go` + `conductor_execution.go` (25 hunks, 314 lines), `internal/registry/model_registry.go` (+ its 596-line `model_registry_first_available_test.go` hunk), and `sdk/api/handlers/handlers_routing.go`.
- The fork features in that zone are all live in production (verified from config and logs on 2026-12-12): per-key routing profiles, session affinity (~700k cache hits/week), quota reserves with `earliest-reset`/`round-robin` tiebreaks, provider `disabled` in a key profile, provider `mode: subscription`, and the Claude → API-key fallback to the Mac mini. The merge must keep every one of them working.

## Decisions
- **Context**: three ways to catch up were weighed in a brainstorm on 2026-12-12.
- **Chosen approach**: one merge of tag `v8.1.23`, resolving the hot files by porting fork logic onto upstream's new structure ("upstream structure + fork invariants"), not by picking ours/theirs per hunk. Upstream touched the hot files 87 times across the whole range, so a stepwise merge would resolve the same regions three or four times.
- **Rejected alternatives**:
  - stepwise merge through v8.1.0 → v8.1.12 → v8.1.23: smaller steps, but the selector conflicts recur at every step and the total work is larger;
  - re-platforming (fresh v8.1.23 plus fork features replayed as 6-8 squashed patches): cleanest history, but the most work. Deferred as a possible follow-up to reduce future merge cost.
- **Session-binding scope**: adopt upstream `callerScope` (`sessionAffinityCacheKey(provider, sessionID, model, callerScope)`, a prefix scope derived from `userApiKey` via `coresession.CallerScope`, upstream commits `e4c08be1c`, `d41b2b833`) and **delete** the fork's `sessionBindingScope`/`sessionBindingKey` (suffix `::key:<hash>`, applied only to keys with their own profile). Upstream's scope covers the fork's case. Accepted behavior change: keys on the shared profile no longer share bindings, which matters only when one session arrives through different client keys.
- **Cherry-picked upstream fixes**: four fork commits are cherry-picks of upstream commits. In their zones take the upstream side, since the fork copy only duplicates it:
  - `50b2a6cfd` = upstream `1256eef2e` (anthropic-ratelimit headers on 429);
  - `3ace71e69` = `cc4501058` (TransportCache mutex);
  - `43abcc2e7` = `06c1534ac` (cancellation before the first stream chunk);
  - `c5e8df4fc` = `096f77932` (gemini interactions goroutine leak).
- **Commit discipline**: the merge commit is a minimal correct state (conflicts resolved, compiles). Each semantic adaptation found afterwards is its own commit named `fix: port <fork feature> onto upstream <mechanism>`, so a regression can be traced to either the merge or a port.
- **Smoke ownership**: the agent runs the config-load, live-smoke and panel-contract checks itself (user's choice), under the secret-handling rules in Task 7.
- **Verified facts**:
  - `go.mod` keeps its Go directive; ⚠️ correction from Task 2: upstream bumps `MoeForge/moego` (alpha.4 → alpha.5), `golang.org/x/*`, and adds `gofrs/flock`, so `go.mod`/`go.sum` do change;
  - `config-version: 8` does not change, and the v8 config document's YAML keys in `config_v8.go` are identical on both sides;
  - upstream's new config fields are optional, except `google-ultra` and `meta` on the `Config` struct, which have no `omitempty`;
  - config decoding is strict on both sides (`decoder.KnownFields(true)` in `config_v8.go`), so an older binary rejects a config that a newer one wrote with new keys;
  - upstream breaking changes (`!:`) touch only Copilot (preset catalog, Fusion tiers replacing Auto), and this deployment has no Copilot credentials;
  - the 16 commits on `main` after the deployed binary (`06046472e`) ride along: the 4 cherry-picks above plus config write ETag and legacy claude-fallback acceptance.

## Context (from discovery)
- **Conflicted files (27)**, in the planned resolution order:
  - **mechanical**:
    - `internal/api/server_test.go`, `internal/api/server_management_v8_test.go`;
    - `internal/runtime/executor/claude_executor_ratelimit_headers_test.go` (cherry-pick zone);
    - `internal/runtime/executor/codex_websockets_duplex.go`;
    - `sdk/api/handlers/gemini/gemini_handlers.go`;
    - `sdk/api/handlers/handlers_execution.go`, `handlers_stream.go`, `model_execution.go` (cherry-pick zone);
    - `sdk/api/handlers/openai/openai_responses_websocket*.go` (3 files);
    - `sdk/cliproxy/executor/types.go`;
    - `sdk/cliproxy/service_config.go`, `sdk/cliproxy/service_executionregistry_test.go`;
    - `sdk/cliproxy/auth/conductor.go`, `sdk/cliproxy/auth/conductor_home.go`;
  - **config/management**: `internal/config/config_load.go`, `internal/config/config_yaml.go`, `internal/api/handlers/management/config_basic.go`, `config_v8.go`, `auth_files.go`;
  - **routing handlers**: `sdk/api/handlers/handlers_routing.go`;
  - **registry**: `internal/registry/model_registry.go`, `internal/registry/model_registry_first_available_test.go`;
  - **selection core**: `sdk/cliproxy/auth/conductor_selection.go`, `conductor_execution.go`, then `selector.go` last.
- **Fork-only files** absent upstream. They have no textual conflicts but will likely break at compile time against upstream's changed internals:
  - `sdk/cliproxy/auth/selection_pipeline.go`, `routing_profile.go`, `provider_policy.go`, `provider_fallback.go`;
  - `sdk/cliproxy/auth/quota_reserve.go`, `quota_selector.go`, `quota_probe.go`, `preferred_accounts.go`, `routing_activity.go`.
- **Fork selector functions upstream does not have**: `availabilityCandidates`, `boundCandidate`, `pickNewSelection`, `pickWithoutSession`, `availableForPipeline`, plus `sessionBindingScope`/`sessionBindingKey` (13 uses in `selector.go`, 1 in `session_affinity_profile_test.go`).
- **New upstream selector machinery**: `callerScope` everywhere, `explicitAffinityBinding`, per-model `rebind-on-models` (`SetRebindOnModels`, `rebindNeverForModel`), `InvalidateSession`/`InvalidateAuthCount`/`InvalidateDisabledAuth`, LCP namespaces per provider, Antigravity keepalive/cross-account pins, count-tokens result handling.
- **Known risk**: upstream `LookupAffinity(provider, model, sessionID, ...)` has no `callerScope` parameter while bindings are now stored under caller-scoped keys. The fork calls it from `conductor_selection.go` (affinity observer). Verify it still finds a caller-scoped binding (Task 4).
- **Existing tests that guard fork features**:
  - `test/key_routing_profiles_test.go`, `test/claude_codex_fallback_test.go`, `test/codex_quota_failover_test.go`;
  - `sdk/cliproxy/auth/session_affinity_profile_test.go`, including `TestSessionAffinityExplicitBindingsAreScopedPerKeyProfile`, which must be rewritten onto `callerScope`;
  - management: `config_subscription_routing_test.go`, `routing_api_credentials_test.go`, `routing_codex_speed_test.go`, `auth_files_quota_reserve*_test.go`, `config_v8_test.go`.
- **Known flaky tests** (backlog): `docs/backlog/flaky-websocket-pinned-auth-replay-close.md`, `docs/backlog/plugin-oauth-tests-fail-with-repeated-runs.md`.
- **Panel coupling**: CPA-Manager-Plus calls these CPA management endpoints:
  - `routing/profiles`, `routing/strategy`, `routing/activity`, `routing/claude-fallback`, `routing/cooldown/reset`;
  - `config/routing/claude-fallback`, `config/api-keys`, `config/api-keys/claude`, `config/oauth/providers/codex/fast-mode`, `config/optional`, `config`;
  - `credentials`, `credentials/fields`, `credentials/status`, `credentials/download`;
  - `observability/logs/storage`, `requests/api-call`.

  Its usage pipeline reads CPA usage records, which upstream changed in `f54522960` (reasoning effort inherited in websocket usage records).
- **Repo conventions**: `AGENTS.md`. Run `gofmt -w .`, check compilation with `go build -o test-output ./cmd/server && rm test-output`, use the moego JSON/regexp libraries, and use `nowFunc` instead of sleeps in TTL tests. The long `sdk/cliproxy/auth/` paragraph in `AGENTS.md` documents the fork's selection invariants and is the reference for "fork invariants" below.

## Development Approach
- **Testing approach**: Regular (code first, then tests)
- Complete each task fully before moving to the next
- Make small, focused changes
- **CRITICAL: every task MUST include new/updated tests** for code changes in that task
  - tests are not optional - they are a required part of the checklist
  - write unit tests for new functions/methods
  - write unit tests for modified functions/methods
  - add new test cases for new code paths
  - update existing test cases if behavior changes
  - tests cover both success and error scenarios
- **CRITICAL: all tests must pass before starting next task** - no exceptions. Here "pass" means: no failure beyond the pre-merge baseline recorded in Task 1. Task 2 is the one exception, see its notes.
- **CRITICAL: update this plan file when scope changes during implementation**
- Run tests after each change
- Maintain backward compatibility: the live `config.yaml` must load unchanged, and management API responses used by the panel keep their shape

## Testing Strategy
- **Unit and integration tests**: `go test ./...`, plus `go test -race ./sdk/cliproxy/auth/...` after any selection-core change. The `test/` package holds the cross-module integration tests.
- **Baseline comparison**: Task 1 records the failing-test set of pre-merge `main`. Every later run is compared against it. A test that also fails in the baseline is not a merge regression, but it must be named in the task notes.
- **No UI e2e tests** in this repo. Panel compatibility is checked by the management response-shape diff in Task 7.
- **Live smoke** (Task 7): an isolated instance built from the merged code, with a copy of the live config and an empty auth-dir. Real traffic goes only through the Mac mini API keys.

## Progress Tracking
- Mark completed items with `[x]` immediately when done
- Add newly discovered tasks with ➕ prefix
- Document issues/blockers with ⚠️ prefix
- Update plan if implementation deviates from original scope
- Keep plan in sync with actual work done

## What Goes Where
- **Implementation Steps** (`[ ]` checkboxes): the merge, the ports, tests, the isolated smoke run, and documentation. All of it runs in this repository and on this Mac without touching the live service.
- **Post-Completion** (no checkboxes): deploying to the live `local.clipproxyapi` service, watching live traffic, and rollback. The user drives these.

## Implementation Steps

### Task 1: Record the pre-merge baseline
- [x] confirm the `upstream` remote points at `https://github.com/router-for-me/CLIProxyAPI.git` and the tag `v8.1.23` resolves to `60c4f9a7395c20c140d244740a766158137efbae` (`git fetch upstream --tags` if missing)
- [x] on the branch's starting commit (fork `main`, before any merge), run `go build -o test-output ./cmd/server && rm test-output` and `go vet ./...`
- [x] run `go test ./... 2>&1 | tee` into a temp file outside the repo; list every failing package/test under "Baseline" in Technical Details of this plan, marking the two backlog flakies if they appear
- [x] run `go test -race ./sdk/cliproxy/auth/...` and record the result in the same Baseline note
- [x] re-run the dry merge (`git merge-tree --write-tree --name-only HEAD v8.1.23`) and confirm the conflicted-file list matches Context. Note any difference in the plan.

### Task 2: Merge v8.1.23 and resolve conflicts to a compiling state
- [x] `git merge --no-ff --no-commit v8.1.23`. In the cherry-pick zones (`claude_executor_ratelimit_headers_test.go`, `model_execution.go`, `handlers_execution.go`, `handlers_stream.go`, `gemini_handlers.go`, and `helps/transport_cache*.go` if it conflicts) take the upstream side.
- [x] resolve the remaining mechanical files from Context: keep both sides' additions, prefer upstream structure where they restructured
- [x] resolve config/management files (`config_load.go`, `config_yaml.go`, `config_basic.go`, `config_v8.go`, `auth_files.go`), keeping upstream's new fields and the fork's routing profiles, providers, quota reserve fields and config write ETag
- [x] resolve `handlers_routing.go`, `model_registry.go`, `conductor_selection.go`, `conductor_execution.go`, `selector.go` on upstream structure. Re-attach fork hooks (profile resolution, pipeline selection, provider policy, disabled-provider gate, fallback legs, reserves) at the equivalent points. In `selector.go` use upstream `callerScope` and remove `sessionBindingScope`/`sessionBindingKey`.
- [x] fix compile errors in the fork-only files listed in Context. Compile errors are expected even though these files show no textual conflicts.
- [x] update conflicted test files to compile (`model_registry_first_available_test.go`, `server_test.go`, `server_management_v8_test.go`, `service_executionregistry_test.go`, `claude_executor_ratelimit_headers_test.go`). Rewrite `TestSessionAffinityExplicitBindingsAreScopedPerKeyProfile` to assert per-caller scoping through `callerScope`.
- [x] `gofmt -w .`, compile check, `go vet ./...`, then commit with message `merge upstream router-for-me/CLIProxyAPI v8.1.23 (60c4f9a7)`
- [x] run `go test ./...` and list every failure that is not in the Baseline under "Post-merge failures" in Technical Details, each assigned to Task 3, 4, 5 or 6. Exception to the pass rule: this task may end with failures, provided each one is listed and assigned. Tasks 3-6 must clear them.

### Task 3: Port per-key routing profiles and the selection pipeline onto upstream selection
- [x] verify the profile is resolved once in the public `Execute*` and carried through retries and fallback legs (`routing_profile.go`), including upstream's new execution paths: Decisions routing, Home dispatch, Antigravity failover
- [x] verify new selections run through `PipelineSelector` (`selection_pipeline.go`): hard-only availability → preferred account → `selection {primary, tiebreak}` → round-robin for leftover ties. Re-wire `pickNewSelection`/`pickWithoutSession` equivalents into upstream's `Pick` if the merge dropped them.
- [x] verify hard reserves filter new selections, and a soft reserve never breaks a live binding against upstream's new rebind paths (`rebindNeverForModel`, `InvalidateSession`, credential lockouts)
- [x] write/update tests: `test/key_routing_profiles_test.go`, `session_affinity_profile_test.go` pipeline cases, quota reserve tests. Add a case where upstream's per-model `rebind-on-models` and a soft reserve interact on a bound session.
- [x] run `go test ./sdk/cliproxy/auth/... ./test/...` and `go test -race ./sdk/cliproxy/auth/...`. No failures beyond the Baseline in these packages before Task 4. Commit as `fix: port routing profiles and selection pipeline onto upstream selection`.

### Task 4: Adopt upstream callerScope for session bindings
- [x] grep guard: no `sessionBindingScope`, `sessionBindingKey`, or hand-built `::key:` binding keys remain anywhere in non-test or test Go code
- [x] verify a key with its own profile still gets its own bindings, now via `callerScope`, and that the profile's `session-affinity: false` still skips binding reads and writes
- [x] verify `LookupAffinity` (used by the affinity observer in `conductor_selection.go`) finds a caller-scoped binding. If upstream misses it, pass the caller scope through and note the upstream gap in Technical Details.
- [x] write a new test: two client keys sending the same `prompt_cache_key` do not share a binding, and each key's profile `selection` still applies
- [x] write a test that `LookupAffinity` returns the binding created under a caller scope
- [x] run `go test ./sdk/cliproxy/auth/... ./test/...` and the race run. Must pass before Task 5. Commit as `fix: port per-key session scoping onto upstream callerScope`.

### Task 5: Port provider policy, disabled providers and fallback legs
- [x] verify `filterDisabledProviders` still runs first in `executeWithProviderFallback`, ahead of `providerFallbackFor`, and that direct selection entry points (`SelectAuthExcluding`, `SelectAuthByKind`, `SelectAuthWithCredentialPolicy`) still call `refuseDisabledSelection`. Add the gate to any new upstream execute or direct-selection entry point (Decisions, Fusion, Home dispatch).
- [x] verify `authSelectionEligibility.allows` (`provider_policy.go`) still enforces `mode: subscription/api` on upstream's candidate paths
- [x] verify `HasAlternativeTargetForModel` in `model_registry.go` still counts an available `api` fallback leg after upstream's registration dedup (`cd81979d0`)
- [x] verify the fork fallback wrapper in `handlers_routing.go` composes with upstream auto-alias preference (`086f20f9f`) and Decisions routing, and that `model: auto` resolution still goes through `AutoModelProviderFilter`
- [x] write/update tests: `test/claude_codex_fallback_test.go`, provider-disable tests (403 `provider_disabled` before selection, including the new upstream entry points), API-key fallback leg counted as an alternative target
- [x] run `go test ./sdk/... ./internal/registry/... ./test/...`. Must pass before Task 6. Commit as `fix: port provider policy and fallback onto upstream routing`.

### Task 6: Config and management API compatibility
- [x] verify the v8 config document keeps the fork keys (`routing.key-profiles`, `routing.providers.*` with `mode`, `disabled`, `api-credential`, `fallback`, `speed`, `ignore-client-tier`; `routing.selection`; `routing.preferred-accounts`; quota reserve fields) alongside upstream's new keys
- [x] verify a config write marshals neither `google-ultra` nor `meta` when the source file lacks them. If one appears, make the v8 writer omit empty sections, so a write from the panel does not lock out a rollback to the previous binary (strict `KnownFields(true)`).
- [x] verify config write ETag behavior (fork feature `20261119-config-write-etag-and-legacy-fallback`) survived the `config_basic.go`/`config_v8.go` merge
- [x] write/update tests: round-trip of a fixture shaped like the live config (no secrets) through load → write produces identical YAML; ETag returned on write matches written bytes; management v8 tests for routing profiles and providers
- [x] run `go test ./internal/config/... ./internal/api/...`. Must pass before Task 7. Commit as `fix: keep v8 config writes rollback-safe after upstream merge` if code changed.
- [x] ➕ clear the two Task 6 registry entries under "Post-merge failures" (see Task 6 notes)

### Task 7: Isolated smoke run against a copy of the live config
- [x] secret handling, mandatory for every step:
  - never print, echo, log or commit client keys, the management key, API keys, or the config copy;
  - read keys into shell variables only and mask any output that may contain them;
  - never copy `~/Library/Application Support/CLIProxyAPI/auth/` (OAuth refresh tokens rotate, so a second instance would log out the live one);
  - do not stop, restart or reconfigure the live `local.clipproxyapi` service;
  - put all smoke files outside the repository worktree.
- [x] build the merged binary to a `mktemp -d` dir. Copy the live `config.yaml` there and in the copy set `server.port` to a free port (e.g. 18417), `oauth.auth-dir` to a new empty temp dir, and logs to the temp dir. Start the binary with cwd set to the temp dir. Confirm it loads without errors. Its startup warnings must equal the live ones (today only the `routing.providers.claude.fallback: mode and mappings are ignored` warning).
- [x] management round trip on the smoke instance, authenticating with the plaintext key from `management-key.txt`: GET `/v8/management/config`, PUT the same content with its ETag. The config copy's sha256 must be unchanged.
  - ⚠️ from Task 6: the first start rewrites the config copy (upstream persists `server.server-id` and re-encodes with 2-space indentation), so take the reference sha256 after startup, not from the original copy. Confirm the startup rewrite adds only `server.server-id`.
- [x] live requests through the smoke instance, using client keys from the copy:
  - a Claude model on the shared profile must be served via the Mac mini API-key fallback, with `Routing claude request to API key fallback` in the smoke log;
  - a Claude request with the profile key (Claude `disabled`) must get a 403 `provider_disabled`;
  - a Codex request with the profile key must get a clean error and no fallback attempt;
  - `/v1/models` must answer 200.
- [x] panel contract diff. GET these endpoints on both the smoke instance and the live :8317: `routing/profiles`, `routing/strategy`, `routing/activity`, `routing/claude-fallback`, `config/routing/claude-fallback`, `config/api-keys`, `config/api-keys/claude`, `config/oauth/providers/codex/fast-mode`, `config/optional`, `credentials/fields`, `credentials/status`, `observability/logs/storage`. Never call `routing/cooldown/reset`, `requests/api-call` or `credentials/download`.
  - Flatten each response to sorted JSON key paths, with array elements collapsed and values dropped, and diff the two.
  - A path missing only because an array is empty on the smoke instance (no OAuth credentials) is not a regression.
  - Record every other difference in Technical Details and either fix it or justify it.
- [x] stop the smoke process, delete the temp dirs (they hold a config copy with secrets), and confirm `git status` in the worktree shows no stray files
- [x] add a Go test for any defect this task found. Re-run the affected packages; they must pass before Task 8. (No defect found, so no test was added and no package was affected; see Task 7 notes.)

### Task 8: Verify acceptance criteria
- [x] verify every fork invariant from Overview holds: per-key profiles, session affinity per caller, reserves and tiebreaks, disabled provider, `mode: subscription/api`, API-key fallback
- [x] verify `gpt-6.3-astra` is in the embedded `internal/registry/models/models.json` and the Codex `persistent`/`ultra` modes validate (`internal/thinking/validate.go` accepts `disabled` as the persistent wire effort)
- [x] run the full `go test ./...` and `go test -race ./sdk/cliproxy/auth/...`. No failure beyond the Baseline.
- [x] run `gofmt -l .` (must be empty), `go vet ./...`, and the compile check
- [x] re-run the Task 4 grep guard

### Task 9: [Final] Update documentation
- [x] update the `sdk/cliproxy/auth/` paragraph in `AGENTS.md`: session bindings are scoped by upstream `callerScope`, the fork-specific scope is gone, and new execute/selection entry points from upstream that needed the disabled-provider gate are listed. Keep upstream's own `AGENTS.md` change.
- [x] update `docs/management-api-v8.md` if any management response changed shape
- [x] for each adjacent problem found but not fixed (e.g. an upstream `LookupAffinity` gap that was worked around), add an entry under `docs/backlog/` and commit it as `docs: add backlog entry`

## Technical Details
- **Merge mechanics**: merge the tag, not `upstream/main`, so the result matches a published release. The merge commit message follows the fork convention: `merge upstream router-for-me/CLIProxyAPI v8.1.23 (60c4f9a7)`.
- **Reviewing a merge**: the branch diff against `main` is ~400k lines of upstream code and not useful for review. Review instead:
  - `git show --remerge-diff <merge-commit>`, which shows only how conflicts were resolved compared with git's automatic merge;
  - `git log --no-merges <merge-commit>..HEAD -p`, which shows the port commits.

  Reviewers should check that each hunk keeps the fork invariants listed in Overview and Task 3-5.
- **Binding key formats**:
  - fork (being removed): `provider::sessionID::modelKey[::key:<hash>]`, scope only for keys with their own profile;
  - upstream (adopted): `callerScope + "\x00" + provider::sessionID::modelKey` when a caller scope exists, where `callerScope` comes from `userApiKey` through `coresession.CallerScope`. Upstream also uses the caller scope in the Claude executor and Antigravity state.
- **Baseline** (Task 1, 2026-12-12, fork `main` at `957c087c5`, go1.26.5 darwin/arm64):
  - `upstream` remote = `https://github.com/router-for-me/CLIProxyAPI.git`; tag `v8.1.23` resolves to `60c4f9a7395c20c140d244740a766158137efbae`;
  - compile check and `go vet ./...`: clean;
  - `go test ./...`: exit 0, 105 packages `ok`, **no failing package or test**. Neither backlog flaky (`flaky-websocket-pinned-auth-replay-close`, `plugin-oauth-tests-fail-with-repeated-runs`) failed in this run; if either fails later it is still treated as a known flaky, not a merge regression;
  - `go test -race ./sdk/cliproxy/auth/...`: `ok` (182s);
  - dry merge (`git merge-tree --write-tree --name-only HEAD v8.1.23`): exactly the 27 conflicted files listed in Context (`config_v8.go` is `internal/api/handlers/management/config_v8.go`), no difference.
- **Merge resolution notes** (Task 2, merge commit `36fa862d0`, follow-up `ce496d722`):
  - `selector.go`: upstream structure with `callerScope`; `sessionBindingScope`/`sessionBindingKey`, the `bindingScopes` map and `SessionAffinityScopeMetadataKey` are gone. Fork hooks re-attached: profile `session-affinity: false` (marker + `pickWithoutSession`, an Antigravity keepalive is refused there), `pickWithoutSession`/`pickNewSelection` for new selections (also for upstream's count-tokens bypass), `availabilityCandidates`, `logRoutingProfileSelection` on sticky hits, `boundCandidate` now reads caller-scoped keys. `LookupAffinity` is upstream's and reads only unscoped keys: the known gap, left for Task 4.
  - `conductor_selection.go`: `authSelectionEligibility` keeps `providerPolicy` next to upstream's Decisions/image fields; the scheduler fast-path scan stays unconditional so quota reserves still force the legacy path. `DecisionsProvidersForModel` builds its eligibility without a context, so without provider policy (Task 5: execution needs none, since Decisions requests pass the execute gate; the pi `/v1/models` `supports_decisions` flag, like the rest of the model listing, is not filtered per key profile).
  - `conductor_execution.go`: upstream request tracking (`withRequestRefusedAuths`, Antigravity tracking, `countRequestContextKey`) runs inside the fork's per-leg `execute*`, the in-flight scope stays in the public wrappers. Stop errors keep their marker (`unwrapExecutionBoundaryKeepingStop`, and the stream stop path re-wraps `unwrapStoppedStreamError`) so `executeWithProviderFallback` still honors stop rules. All `publishSelectedAuthMetadata` calls go through the routing-activity method.
  - `model_registry.go`: upstream per-client dedup (`cd81979d0`) adopted; the fork's `clientModelCounts` alias-pool weighting is removed (a client counts once), and its test was rewritten to that rule. Task 5 re-checks `HasAlternativeTargetForModel`.
  - `handlers_routing.go`: fork `providersForExecution(ctx, ...)` plus upstream lazy Antigravity catalog retry; `routedModel` takes upstream's exact-Copilot precedence; `ResolveAutoModelForRequest` honors an explicitly registered `auto` route and leaves `auto` to Home; `ResolveRequestedModelName` remains as a context-free wrapper. The Decisions branch runs after `withRequestRoutingProfile`.
  - Config: the fork's routing normalization landed in upstream's new `internal/config/parse.go`; `WriteConfig`/`ConfigV8` take upstream's CAS write, whose saved snapshot names the ETag, so the fork's `writeConfigBytes` and its test were dropped (Task 6 verifies ETag behavior).
  - Gemini `streamGenerateContent` writes in-band errors as upstream's raw JSON frame; a `provider_disabled` refusal keeps the fork body inside it.
  - `antigravity_failover_e2e_test.go` (upstream test) copied an `atomic.Bool` and failed `go vet`; fixed to take its address.
- **Post-merge failures** (Task 2, `go test ./...` after `ce496d722`; none are in the Baseline). The upstream tag itself, run in a scratch worktree, fails only `TestEmbeddedCodexClientModelsCatalogOmitsAudioForGPT62SolAndGPT55`:
  - **Task 5**: new upstream tests whose Claude/Codex `api_key` credentials the fork's default provider policy excludes (`auth_not_found: no subscription credentials ...`); each needs `withAPIModeRouting` or an equivalent api-mode profile, or a reason why the policy should differ:
    - `internal/runtime/executor`: `TestCodexPerCredentialDisableImageGeneration_ConfigOnlyFailoverDoesNotCooldown`;
    - `sdk/api/handlers/claude`: `TestClaudeLastCredential429PreservesUpstreamResetText`, `TestClaudeRoutesDecodeRequestBody`;
    - `sdk/api/handlers/openai`: `TestImagesEndpoints_GlobalDisableAllWithCodexCredentialOverride`, `TestImagesEndpoints_PerCredentialDisableAllSkipsWithoutCooldown`, `TestResponsesWebsocketCompactionPluginNestedSameAuthKeepsSocketOpen`, and the overload set `TestResponsesWebsocketUpstream502OverloadExposesErrorRetryAfterAndCloseFrame`, `TestResponsesWebsocketOverloadFailoverWithHealthyAlternative`, `TestResponsesWebsocketPinnedSingleCredentialContinuationOverload`, `TestResponsesWebsocketMidStreamOverloadConcurrentDisconnectDoesNotCloseEarly`, `TestResponsesWebsocketMidStreamOverloadSuppressesRetryAfterWithHealthyAlternative`, `TestResponsesWebsocketPinnedContinuationMidStreamOverloadReplays1012InsteadOfDisconnect502`, `TestResponsesWebsocketAllCoolingOverloadAuthUnavailableExposesOverloadAnd1013`, `TestResponsesWebsocketPinnedContinuationMidStreamOverloadStreamFirstRaceReplays1012`, `TestResponsesWebsocketAllCoolingOverloadDoesNotLeakPriorCallerErrorObject`, `TestResponsesWebsocketDisconnectReconcilesRetryAfterUsingResolvedModelRoute`, `TestResponsesWebsocketDisconnectUsesPostBeforeAuthInterceptorHeadersForPoolEligibility`;
    - `sdk/cliproxy/auth`: `TestExecuteStreamOverload502CarriesEarliestPoolRecovery`, `TestExecuteStreamMidStreamOverload502ReconcilesPoolRetryAfter`, `TestExecuteStreamOverload502SuppressesRetryAfterWhenHealthyAlternativeUntried`, `TestExecuteStreamMidStreamOverload502ChecksAllRoutedProviders` (`not implemented`: check after the api-mode fix);
    - `test`: `TestCodexResponsesBillingErrorFailsOverFromAPIKeyToOAuth` (the API key is never tried), `TestCodexSubscriptionSharingUsageLimitCoolsAccountAcrossModels`.
  - **Task 6**: embedded Codex catalog expectations in `internal/registry`:
    - `TestEmbeddedCodexClientModelsCatalogOmitsAudioForGPT62SolAndGPT55`, an upstream test that already fails at the v8.1.23 tag (the embedded `gpt-5.5` lists `audio`);
    - `TestCodexClientModelSupportsServiceTier`, a fork test asserting `gpt-5.5` has no `priority` tier, which the upstream catalog now lists again.
- **Task 3 verification notes** (port of routing profiles and the selection pipeline, no production code change needed):
  - profile resolution: the public `Execute`/`ExecuteCount`/`ExecuteStream` (`provider_fallback.go`) call `ensureRoutingProfile` once; the inner `execute*` calls are no-ops when the context already carries it, so retries, the Antigravity failover (inside the retry loop) and the fallback legs keep it. Decisions requests run through the same public `Execute*`; Home gets a nil profile by design. No inner path re-enters the public `Execute*` or drops context values (`context.WithoutCancel` keeps them). New test `TestKeyRoutingProfileCarriedThroughRetries` (`test/key_routing_profiles_test.go`);
  - pipeline: `service_config.go` still installs `PipelineSelector` (wrapped by `SessionAffinitySelector`); `pickWithoutSession`/`pickNewSelection` serve every new selection in `selector.go` (cold binding, cache-hit reselect, LCP, sticky-off, count-tokens), and hand the pipeline only hard-reserve-filtered, pre-marked candidates;
  - reserves vs upstream rebind paths: bindings are validated by `getSelectorAvailableAuthsAcrossPriorities` (no reserve), so a soft or hard reserve never breaks a live binding; `rebindNeverForModel` refuses instead of rebinding. New test `TestSessionAffinityRebindOnModelsKeepsSoftReservedBinding`;
  - remaining failures in `./sdk/cliproxy/auth/...` and `./test/...` are exactly the six Task 5 entries under "Post-merge failures";
  - the race run exposed `TestIssue7720_MidStreamPlainCancelDoesNotRecordFailure` as flaky; it also fails at the plain v8.1.23 tag (its goroutine could cancel before the post-bootstrap `execCtx.Err()` check). It and `TestIssue7720_CanceledStreamDoesNotRecordSuccess` now hand chunks over an unbuffered channel, so the cancellation always lands mid-stream (900 race runs green).
- **Task 4 notes** (callerScope for session bindings):
  - grep guard: no `sessionBindingScope`, `sessionBindingKey` or `::key:` in any Go file;
  - per-key bindings now come from upstream `callerScope` (`CallerScopeMetadataKey`, set by the handlers from `userApiKey`); a sticky-off profile still reads and writes no binding, also when a live binding exists under the same caller scope. New tests in `sdk/cliproxy/auth/session_affinity_caller_scope_test.go`: `TestSessionAffinityPromptCacheKeyBindingsArePerCaller` (two keys, same `prompt_cache_key`, separate bindings, each key's `selection`/preference applies), `TestSessionAffinityStickyOffIgnoresCallerScopedBinding`;
  - ⚠️ upstream gap, fixed here: `LookupAffinity` (plugin affinity observer, `Manager.LookupSessionAffinity` <- `internal/pluginhost/affinity_callbacks.go`) built only unscoped keys, so every binding made through a client key read as `unbound`. The plugin request carries no caller, so `LookupAffinity` now probes the unscoped key plus every caller scope holding a live binding for the session (`SessionCache.sessionCallerScopes`, read from the `sessionGroups` index, no TTL refresh). Two callers bound to different credentials report `ambiguous`. Test `TestLookupAffinityFindsCallerScopedBinding` fails without the fix;
  - `go test ./sdk/cliproxy/auth/... ./test/...` and the race run: only the six Task 5 entries under "Post-merge failures" fail, no data race.
- **Task 5 notes** (provider policy, disabled providers, fallback legs):
  - gate order: `executeWithProviderFallback` still calls `filterDisabledProviders` before `providerFallbackFor`. `SelectAuthExcluding`/`SelectAuthByKind`/`SelectAuthWithCredentialPolicy` still call `refuseDisabledSelection`. Upstream adds no new execute or direct-selection entry point outside the gate:
    - Decisions requests run through the public `Execute*`; their provider list (`DecisionsProvidersForModel`, built without a profile) is filtered there (new test `TestDisabledProviderRefusesDecisionsRequest`);
    - `SelectHomeAuth*` and `AuthorizeHomeLocalExecutor` are Home, exempt by design;
    - the lazy Antigravity discovery picks run only inside `execute*`;
  - ⚠️ gap fixed: `AnnotateMidStreamOverloadRetryAfter` (public; the Responses websocket calls it with a context that may carry no profile) judged the pool without the provider policy, so a Codex API key excluded by `mode: subscription` counted as a healthy alternative and suppressed Retry-After. It now resolves the profile (`ensureRoutingProfile`) like `HasAlternativeTargetForModel`. Test `TestAnnotateMidStreamOverloadRetryAfterFollowsProviderPolicy` fails without the fix;
  - `authSelectionEligibility.allows` still applies `providerPolicyAllows` on every upstream candidate path that builds its eligibility from the request (`authSelectionEligibilityForRequest`), pool snapshots and the overload annotation included;
  - `HasAlternativeTargetForModel` lives in `conductor_selection.go`, not `model_registry.go`. It scans auths through `hasAvailableTargetForModel`, not the registry counts that upstream's dedup changed, and still counts an available `api` fallback leg (`TestHasAlternativeTargetForModelCountsAPIFallbackLeg` and its siblings pass);
  - handlers: the Decisions branch runs after `withRequestRoutingProfile`. `ResolveAutoModelForRequest` returns an explicitly registered `auto` route first (upstream `086f20f9f`), else resolves through `AutoModelProviderFilter`; the websocket pin matcher uses it too. The execute gate still filters disabled providers from an explicit `auto` route;
  - post-merge failures cleared by fixture changes, no policy change. Two fork conventions apply:
    - a kind-agnostic pool or single-credential fixture gets `auth_kind: oauth` (as the fork's `newIssue7521Auth` does): `conductor_pool_cooldown_test.go` (4 tests), Claude `code_handlers_pool_cooldown_test.go`/`code_handlers_request_encoding_test.go`, OpenAI `openai_images_per_credential_issue5874_test.go`, `openai_responses_websocket_overload_test.go`, `openai_responses_steering_integration_test.go` (the compaction plugin test), and `test/codex_billing_failover_test.go` plus `test/codex_quota_failover_test.go`. In the fork a Codex API key never shares a pool with a subscription, and Subscription Sharing limits hit only subscriptions;
    - `TestCodexPerCredentialDisableImageGeneration_ConfigOnlyFailoverDoesNotCooldown` keeps API keys, because the config-only override applies only to API-key credentials. Mode api admits one `api-credential`, so the two-key failover cannot happen in the fork. The first half now runs with `api-credential` on the enabled key: the disabled key is never hit nor cooled. The all-disabled half runs with `api-credential` on the disabled key and still returns 404 without cooldown;
  - `go test ./sdk/... ./internal/registry/... ./test/... ./internal/runtime/executor/...`: only the two Task 6 registry catalog tests fail; `go test -race ./sdk/cliproxy/auth/...`: ok, no data race.
- **Task 6 notes** (config and management compatibility):
  - fork keys: the merged loader still reads `routing.key-profiles`, `routing.providers.*` (`mode`, `disabled`, `api-credential`, `fallback`, `speed`, `ignore-client-tier`), `routing.selection` and `routing.preferred-accounts` next to upstream's new keys. Quota reserves are not config keys: they live on credential files (`quota_reserve`), and their management tests pass;
  - `google-ultra`/`meta`: `Config` marshals both without `omitempty`, but the save merge does not add their zero-valued nodes. No write path adds them: startup, `SaveConfigPreserveComments` (used by single-field management endpoints), whole-document PUT, PATCH. No writer change was needed;
  - ⚠️ first start rewrites the config: upstream `LoadConfig` persists a stable `server.server-id` (`renderStartupConfig`) and its encoder writes 2-space indentation, so the live 4-space file is re-indented once and its sha256 changes on the first start of the merged binary. Later starts leave it alone. The pre-merge binary loads the rewritten file (checked against `main` in a scratch worktree), so rollback stays possible, but the runbook's rule "restore the backed-up `config.yaml` whenever its sha changed" will always apply;
  - `SaveConfigPreserveComments` normalizes a live-shaped file (drops explicit nulls and the key profile's default `ignore-client-tier: false`, reorders `access`/`api-keys`). `main` does the same; values are kept and a second save is a fixed point. The panel's whole-document GET→PUT with ETag is byte-identical;
  - ETag: survived the merge on upstream's CAS write (`WriteConfigFileCAS`); GET and every write return the sha256 of the on-disk bytes, a stale `If-Match` gets 412 (`TestConfigV8ETagIfMatch`);
  - new tests: `internal/config/live_shape_roundtrip_test.go` over the fixture `internal/config/testdata/live-shaped-v8.yaml` (fork keys load, startup adds only `server-id` and is idempotent, an unchanged save keeps every value and reaches a fixed point, an edit save adds no upstream-only root), and `internal/api/handlers/management/config_v8_live_shape_test.go` (whole-document round trip is byte-identical and its ETag matches the written bytes; GET of `routing/providers` and a key-profile flag; a key-profile provider PATCH keeps shared providers, adds no upstream-only root, and shows in `routing/profiles`);
  - registry: `TestEmbeddedCodexClientModelsCatalogOmitsAudioForGPT62SolAndGPT55` failed because upstream's Astra catalog regeneration (`ffe3be244`) re-added `audio` to `gpt-5.5`, which upstream had removed in `5fec95cf4` (#8036). The `audio` entry was removed again. The served Codex catalog filters modalities to text/image anyway. `TestCodexClientModelSupportsServiceTier` read the embedded catalog's tiers, which AGENTS.md forbids for tier tests; it now loads its own fixture catalog. Production behavior is unchanged: tiers come from the remote-refreshed catalog. Note that the embedded catalog now lists `priority` for `gpt-5.5`, so `speed: fast` applies to it when the remote catalog says the same;
  - `go test ./...`: no failures.
- **Task 7 notes** (isolated smoke run, 2026-12-12, merged `HEAD` `9bb76cf58` built as `dev`):
  - setup: binary, config copy and an empty auth-dir in `mktemp -d` dirs under `/tmp`, port 18417, cwd = temp dir. Discovery was already off in the live config. Logs went to `<auth-dir>/logs` (no `logs/` in cwd, which is the existing `ResolveLogDirectory` fallback). The live service, its auth dir and its config were not touched. The live binary was only copied to a temp dir to start a reference instance (port 18418, empty auth-dir) twice for a few seconds;
  - startup: loads without errors, `2 clients (1 Claude API keys + 1 Codex keys)`. The one distinct warning is `routing.providers.claude.fallback: mode and mappings are ignored when target is api`, the same as on live. The merged binary prints it 3 times at startup (the deployed binary prints it twice), and 2 times on a config reload after a management write (the live main.log has it once per reload). Upstream's loader parses the config once more. This is log noise only, so it was not changed;
  - startup rewrite: a whitespace-insensitive diff against the source config shows only the added `server.server-id` (plus the 2-space re-indent from Task 6). The reference sha256 was taken after startup;
  - management round trip: `GET /config.yaml` returns the file bytes, and its ETag is the file sha256. `PUT /config.yaml` of the same bytes with that `If-Match` returns 200 with the same ETag, and the file sha256 is unchanged. A stale `If-Match` gets 412 and leaves the file alone. `GET /config` (JSON) also carries the file's ETag, but a JSON whole-document `PUT /config` re-serializes the document with sorted keys, so the sha changes. The deployed binary does the same (checked on the reference instance), so this is existing behavior, not a merge regression. The panel's whole-document path is `config.yaml`;
  - live requests: Claude (`claude-haiku-4-5-20251001`, `/v1/messages`) on a shared-profile key got 200 from the Mac mini API key, and the log shows `Routing claude request to API key fallback provider=claude`. The profile key got 403 on Claude, with `code: provider_disabled` on `/v1/chat/completions` and `permission_error` with the same message on `/v1/messages`. Codex `gpt-6.3-astra` with the profile key got a clean 503 `auth_not_found: no subscription credentials for codex` and no fallback log line. `/v1/models` returned 200 for both keys and lists `gpt-6.3-astra`;
  - no defect was found, so no Go test was added.
- **Panel contract differences** (Task 7, response key paths: arrays collapsed, values dropped, smoke vs live :8317):
  - `routing/claude-fallback`: `models.codex.[]` exists only on live. The smoke instance has no Codex OAuth credentials, so `models.codex` is an empty array there. Not a regression (empty-array rule);
  - `routing/profiles`, `routing/activity`, `config/api-keys`, `config/api-keys/claude`, `observability/logs/storage`: identical;
  - `routing/strategy`, `config/routing/claude-fallback`, `config/oauth/providers/codex/fast-mode`, `config/optional`, `credentials/fields`, `credentials/status`: 404 on both instances (not routes in either binary), so their contract matches. Their existing neighbours were diffed too: `config/routing` is identical, `config/routing/strategy` is a scalar on both, and `credentials` has the same top level (`files`, `observed_at`, `quota_reserve_max_levels`), with `files` empty on the smoke instance.
- **Task 8 notes** (acceptance verification, 2026-12-12, `HEAD` `24ec9892e`, no code change):
  - fork invariants, each guard group re-run with `-count=1`, all green: per-key profiles (`test/` `TestKeyRouting*`, 7 pass), session affinity per caller (`TestSessionAffinity*`, `TestLookupAffinityFindsCallerScopedBinding`, `TestSharedProfileSticky*`: 266), reserves (`TestQuotaReserve*`, `TestSubscriptionWindows`: 360), tiebreaks and the pipeline (`TestPipeline*`, incl. `earliest-reset`/round-robin leftover ties: 146), disabled provider (`TestDisabled*`, `TestRefuseDisabled*`, `TestFilterDisabled*`, `TestOpenSessionPin*`, `TestDirectSelection*`: 77), `mode: subscription/api` (`TestProviderPolicy*`, `TestRoutingPolicyAllowsAuth`, `TestAnnotateMidStreamOverloadRetryAfterFollowsProviderPolicy`: 88), API-key fallback (`TestAPIFallback*`, `TestProviderFallbackFor*`, `TestHasAlternativeTarget*`, `TestClaudeFallback*`: 248; `test/` `TestClaude*`/`TestCodex*`: 43). Count is `--- PASS` lines, subtests included;
  - Astra: `gpt-6.3-astra` is in the embedded `models.json` (`codex-team` and two more sections) with levels `low..max` and modes `ultra`, `persistent`. `internal/thinking/` and `models.json` are byte-identical to v8.1.23. Through `ApplyThinkingWithModelInfo` (openai-response -> codex) the wire efforts `disabled` (persistent), `max` and `xhigh` validate; `TestCodexPersistentWireEffort` (11 cases) passes. `ultra` is a Codex client picker mode (`applyCodexClientModes`, `TestCodexClientModes`, `TestCodexClientModelsResponse_*Ultra*` pass), not a wire effort: upstream rejects `reasoning.effort: "ultra"` the same way, so this is not a merge difference;
  - `go test ./...`: exit 0, 114 packages `ok` (fresh `-count=1` run as well as the cached one), no failure, so nothing beyond the Baseline. `go test -race ./sdk/cliproxy/auth/...`: `ok` (84s), no data race;
  - `gofmt -l .` empty, `go vet ./...` clean, compile check clean;
  - grep guard: no `sessionBindingScope`, `sessionBindingKey` or `::key:` in any Go file.
- **Task 9 notes** (documentation):
  - `AGENTS.md`: the `sdk/cliproxy/auth/` paragraph now says bindings are scoped by upstream `callerScope` (no fork scope), how `LookupAffinity` probes caller scopes, and which upstream paths the disabled-provider gate covers (Decisions, lazy Antigravity picks, Home exemption, `AnnotateMidStreamOverloadRetryAfter`). The stale `clientModelCounts` alias-pool clause was replaced by upstream's per-client dedup. Upstream's own `AGENTS.md` change (catalog fetch timeout exception) is kept;
  - `docs/management-api-v8.md`: no management response changed shape (Task 7 diff). Its behavior text was stale: "Keys on the shared profile share bindings" is now per client key, and the upstream `DELETE /routing/session-affinity` notes now say a session release covers every caller scope and `active: false` means affinity is off for every profile;
  - backlog: `routing-provider-warnings-logged-per-parse.md` added (the duplicated fallback warning from Task 7). `model-listing-counts-alias-pool-entries.md` was removed, since upstream's per-client registration dedup (`cd81979d0`) resolves it. The `LookupAffinity` gap was fixed in Task 4, not worked around, so it has no entry.
- ➕ **Review-phase changes** (after Task 9; the external review rounds and the internal reviews, commits `45675fa89`, `2f3dc6ccb` and later `fix: address code review findings` commits). The reviews found gaps where the ported fork features and upstream's new routing interact, so these commits change production code in the selection core beyond what Tasks 3-5 ported. Each rule is spelled out in the `sdk/cliproxy/auth/` paragraph of `AGENTS.md`, and each fix has its own regression test (see the progress log):
  - fallback wrapper (`provider_fallback.go`): both legs share upstream's Antigravity credential tracker, so the fallback leg is held to the replay rules of what the primary leg tried. No fallback runs for a credential pin the primary leg set (`recordCredentialPin`) or for a session an Antigravity cross-account binding holds (`sessionCrossAccountPinned`). Mode `always` resolves the continuation owner once (`withContinuationOwner`). The attempted credentials are cleared before the fallback leg (`forgetPrimaryLegAttempts`): otherwise the fallback leg's first credential read as a cross-account failover and marked every binding of the session, an Antigravity one of another model included (`TestClaudeCodexFallbackLegIsNoCrossAccountFailover`);
  - direct selections (Codex search, live and realtime, Muse Code) take the caller scope from the client key (`withDirectSelectionCallerScope`). `LookupAffinity` resolves per caller scope and reports `ambiguous` for different owners;
  - alternative-target checks (`HasAlternativeTargetForModel`/`HasAlternativeTargetForPool`, used by handler replays and the Responses websocket): they now count only what execution can serve. That excludes credentials the weight filter drops and credentials a binding, an Antigravity cross-account hold, a keepalive or a continuation owner rules out. The websocket also releases a pin the policy rejects once an alternative exists;
  - Retry-After on a blocked pool under session affinity (`pendingPoolRecovery`, `replaySessionRecovery`): the hint is the first moment Pick serves the session again. It accounts for live bindings and their expiry, hard reserves, `rebind-on-models`, zero-weight credentials and an active plugin scheduler. A hard-reserved sibling no longer suppresses the 502/503 hint. With the default rebind behavior this equals the pool's earliest recovery, as upstream reports. It differs only where a binding, a hard reserve or rebind-never keeps Pick off the earliest credential. This change is intended. The replay runs after `m.mu` is released, and a plugin scheduler callback is no longer invoked under the lock;
  - ⚠️ the Task 7 live smoke ran on `9bb76cf58` and the Task 8 acceptance on `24ec9892e`, both before these commits. Task 8's automated checks were re-run at the final review commit (see the next note). The Task 7 live requests touch the shared Mac mini key and live secrets, so they are left to the deploy runbook below, which now repeats them on the built commit before the binary is installed.
- **Review-phase re-verification** (2026-12-13, at the commit that adds this note): compile check clean, `gofmt -l .` empty, `go vet ./...` clean, `go test ./...` no failures, `go test -race ./sdk/cliproxy/auth/...` ok with no data race.

## Post-Completion
*Manual, user-driven. Not executed by loopai.*

**Deploy runbook** (live service `local.clipproxyapi`, binary replaced in place; procedure from the local deploy notes):
- Before installing: repeat the Task 7 live requests on an isolated instance built from the commit being deployed. The Task 7 run predates the review-phase commits, which changed the fallback wrapper. Check that a shared-key Claude request is served by the API-key fallback (with its log line), that the profile key gets 403 `provider_disabled` on Claude and a clean Codex error, and that `/v1/models` answers 200. Follow Task 7's secret handling.
- Window: around 07:00 local, the quietest hour (~8 client requests/min vs ~45 at 14:00). Before restarting, check in-flight requests (request ids in `logs/main.log` without a `gin_logger` line yet) and wait for a gap, because a restart cuts streams.
- Back up the binary, `config.yaml` and the plist under `CLIProxyAPI/backups/<name>-<ts>/` with a sha256 manifest and a `deployment-result.json` naming the merged commit. Build with `-ldflags "-X main.Version=... -X main.Commit=<sha> -X main.BuildDate=..."`. Install via temp file + `mv`, then `launchctl kickstart -k gui/$(id -u)/local.clipproxyapi`.

**First 5 minutes**:
- the new `CLIProxyAPI Version` line in `~/Library/Logs/CLIProxyAPI/stdout.log`;
- management endpoints answer and the panel on :18318 opens;
- one live `gpt-6.3-astra` request and one Claude request;
- `Routing profile selection` appears for the profile key;
- a repeated session logs `session-affinity: cache hit`;
- new usage events show up in CPA-Manager-Plus.

**First 24 hours, against the 2026-12-05..11 baseline**:
- normal ranges: 39-49k client requests/day, sticky share (cache hit / (hit + new binding)) 92-95%, new bindings 2.0-3.5k/day, "auth unavailable, reselected" 22-183/day, 5xx 0-59/day;
- the sticky share drops in the first hour because bindings live in memory and are lost on restart. This is expected, and some prompt-cache cost follows. It should be back to ≥90% within 2 hours.

**Roll back if any of these happens**:
- the profile key is served by Claude;
- more than ~100 5xx in the first hours;
- the sticky share is below 80% after 2 hours;
- usage stops reaching the panel for more than 10 minutes.

**Rollback is asymmetric**:
- config decoding is strict (`KnownFields(true)`), so restore the backed-up `config.yaml` together with the binary whenever its sha changed since deploy;
- the first start of the merged binary always changes the sha (it persists `server.server-id` and re-indents the file), so a rollback always restores the backed-up `config.yaml`. The old binary does accept the rewritten file, but restoring it also drops panel edits made after deploy;
- freeze config edits in the panel for the 24-hour observation window, because a rollback would discard them.

**Follow-ups outside this repo**:
- CPA-Manager-Plus may want to expose Codex `persistent`/`ultra` modes and GPT-6.3 Astra prices. Check whether the panel's routing/activity view still reads correctly with caller-scoped bindings.
- Consider the re-platforming option (fork features as a small patch series on upstream) as a separate plan to cut future merge cost.
