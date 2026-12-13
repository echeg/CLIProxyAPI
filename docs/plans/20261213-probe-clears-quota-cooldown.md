# Clear stale quota cooldown after a successful usage probe

## Overview
- **Problem.** When Codex or Claude credentials get a 429 usage limit, CPA puts them in a `credential_quota` cooldown. The cooldown lasts until the reset time from the error, which can be days away. When the provider restores quota early (a used reset credit, an early weekly reset), the usage probe (`POST /v8/management/requests/api-call` against `wham/usage` / `api/oauth/usage`) records the new observation. It does not touch the cooldown (`docs/management-api-v8.md:157-161`).
- **Result.** The panel shows 100% remaining while the router still skips the credential.
- **Live example, 2026-12-13.** The probe at 11:18 showed andreas/maria/eirini with `Used-Percent: 0` and `Limit-Reached: false`. Their cooldowns still ran until 13.12 16:00 and 15.12 09:51, so three Pro accounts sat idle until someone called `/routing/cooldown/reset` by hand.
- **Change.** A successful probe that shows every quota window available, on a credential with an active quota block, runs the same reset as `POST /v8/management/routing/cooldown/reset` (`Manager.ResetQuota`).

## Decisions
- **Context**: the probe already parses the quota windows (`internal/api/handlers/management/api_tools_quota.go:78-169`) and records them via `Manager.ObserveQuotaProbe` (`sdk/cliproxy/auth/quota_probe.go:13-42`). The only question is what to clear and when.
- **Chosen approach** (user's choice, 2026-12-13): call the existing `Manager.ResetQuota`, the same action as the manual cooldown reset button.
  - Trigger only when the credential currently has an active quota block (`hasActiveQuotaBlock`, `sdk/cliproxy/auth/types.go:1485`). A routine panel refresh on a healthy credential must not wipe unrelated cooldowns.
  - The trigger covers both Codex and Claude.
- **Accepted side effect**: `ResetQuota` clears every model state through `resetModelState`, not only quota ones. When it fires, it also drops `transient_error` (502), `model_not_supported` (400) and similar model cooldowns on that credential. The router may then hit those errors once more and cool the model down again.
- **Rejected alternatives**:
  - release only `quota`/`credential_quota` states, following `applyDevinQuotaRestoration` (`sdk/cliproxy/auth/conductor_refresh.go:987-1047`). It is more precise, but it is a new code path. The user preferred reusing the manual reset.
  - Codex only. The Claude probe already yields 5h/7d utilization, so the same criterion covers it at no extra cost.
- **Sequencing**: run this plan **after** `20261212-merge-upstream-v8-1-23` lands (user's choice). That merge lists `quota_probe.go` as fork-only and likely to break at compile time. This plan must be written against the merged code. If file or function names moved, follow them, not the line numbers below.
- **Verified facts**:
  - Normal successful responses deliberately keep an active `credential_quota` (`sdk/cliproxy/auth/conductor_cooldown.go:1644-1655`). This change applies only to probes.
  - A probe already rejects stale observations: `current.Quota.ObservedAt.After(startedAt)`, registration epoch, account id and credentials changed (`quota_probe.go:26-33`).
  - `ResetQuota` (`conductor_cooldown.go:1094-1188`) takes the per-auth mutation lock, persists, refreshes registry projections and the scheduler, and does nothing to a disabled or terminally unauthorized credential's status.
  - The Codex probe yields `X-Codex-Limit-Reached`, `X-Codex-Allowed`, `X-Codex-{Primary,Secondary}-Used-Percent`. The Claude probe yields `Anthropic-Ratelimit-Unified-{5h,7d}-Utilization` as a 0-1 fraction (`api_tools_quota.go:93-110`).
  - `TestManagerObserveQuotaProbePreservesRuntimeState` (`sdk/cliproxy/auth/quota_probe_test.go:11-55`) currently asserts that a probe at 25% used keeps a `credential_quota` cooldown. It must be rewritten.

## Context (from discovery)
- Files/components involved:
  - `sdk/cliproxy/auth/quota_probe.go`: `ObserveQuotaProbe`, where the trigger goes
  - `sdk/cliproxy/auth/conductor_cooldown.go`: `ResetQuota`, reused as is
  - `sdk/cliproxy/auth/types.go`: `hasActiveQuotaBlock`
  - `sdk/cliproxy/auth/quota_signals.go`: signal names and the merged `QuotaState`
  - `internal/api/handlers/management/api_tools_quota.go`: `observeAPICallQuota`, which calls the manager; no change expected
  - `docs/management-api-v8.md`: :113, :157-161, :1089, :1277
- Related patterns: the Devin restoration (`conductor_refresh.go:959-1047`) requires an observation newer than the stored one and `existing.UpdatedAt` before releasing quota. Reuse the same freshness idea.
- Tests: `sdk/cliproxy/auth/quota_probe_test.go`, `internal/api/handlers/management/api_tools_quota_test.go` (`TestAPICallV8ObservesQuota...`, `httptest.NewTLSServer`), `conductor_availability_test.go:108` (ResetQuota).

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
- **CRITICAL: all tests must pass before starting next task** - no exceptions
- **CRITICAL: update this plan file when scope changes during implementation**
- Run tests after each change
- Maintain backward compatibility
- Follow `AGENTS.md`: `gofmt -w`, compile check, English comments, `errX` naming, no `time.Sleep` in tests (inject times, set fields on `manager.auths[...]` directly)

## Testing Strategy
- **Unit tests**: required for every task (see Development Approach above)
- **E2E tests**: none in this repo for this area; the management handler test with `httptest.NewTLSServer` covers the HTTP path

## Progress Tracking
- Mark completed items with `[x]` immediately when done
- Add newly discovered tasks with ➕ prefix
- Document issues/blockers with ⚠️ prefix
- Update plan if implementation deviates from original scope
- Keep plan in sync with actual work done

## What Goes Where
- **Implementation Steps** (`[ ]` checkboxes): code changes, tests, documentation updates in this repo
- **Post-Completion** (no checkboxes): deploy and live verification

## Implementation Steps

### Task 1: Add the "quota available" predicate for probe observations
- [ ] add an unexported helper in `sdk/cliproxy/auth/quota_probe.go` (e.g. `quotaProbeShowsAvailable(provider string, q QuotaState) bool`) that reads the freshly parsed observation's `Signals`
- [ ] Codex: true only when `X-Codex-Limit-Reached` is not `true`, `X-Codex-Allowed` is not `false`, at least one window used-percent is present, and every present `X-Codex-{Primary,Secondary}-Used-Percent` is < 100
- [ ] Claude: true only when at least one of `Anthropic-Ratelimit-Unified-{5h,7d}-Utilization` is present and every present one is < 1.0
- [ ] unparsable values or no windows → false (never reset on doubtful data)
- [ ] write table tests for the helper: codex available, limit reached, allowed=false, one window at 100, no windows, garbage value; claude 5h/7d below, one at 1.0, missing both
- [ ] run `go test ./sdk/cliproxy/auth/...` - must pass before task 2

### Task 2: Reset quota cooldown from `ObserveQuotaProbe`
- [ ] in `ObserveQuotaProbe`, under the existing lock, after the merge, decide `shouldReset := quotaProbeShowsAvailable(provider, observation) && current.hasActiveQuotaBlock(now) && !current.Disabled && !current.UpdatedAt.After(startedAt)`. The last condition skips the reset when the credential changed (e.g. a new 429) after the probe was sent.
- [ ] after unlocking and upserting the scheduler snapshot, call `m.ResetQuota(context.Background(), base.ID)` when `shouldReset`. Log one info line at logrus level `info` with auth id, provider and released models. Log a reset error at `warn` without failing the observation (the function still returns true).
- [ ] update the doc comment of `ObserveQuotaProbe`: it no longer says "without ... resetting cooldowns". Describe the new conditional reset.
- [ ] rewrite `TestManagerObserveQuotaProbePreservesRuntimeState`. Keep it as the "no reset" case: a probe at 25% used **on a credential whose block is a 429 but with `Limit-Reached: true`**, or another not-available observation, still preserves state exactly.
- [ ] add tests:
  - available probe on a `credential_quota`-blocked credential clears auth and model cooldowns (`quota_blocked` false, `Status` active, `NextRetryAfter` zero)
  - available probe on a credential without a quota block leaves a `transient_error` model cooldown untouched
  - available probe whose `startedAt` precedes the credential's `UpdatedAt` does not reset
  - disabled credential is not reset
  - Claude variant of the clearing case
- [ ] run `go test ./sdk/cliproxy/auth/...` - must pass before task 3

### Task 3: Cover the management API path
- [ ] add a test in `internal/api/handlers/management/api_tools_quota_test.go`. It drives `APICallV8` against an `httptest.NewTLSServer` usage endpoint that returns `limit_reached: false` and `used_percent: 0` for a Codex credential in a `credential_quota` cooldown, and asserts the cooldown is gone afterwards.
- [ ] add the negative case: the same endpoint returning `limit_reached: true` keeps the cooldown
- [ ] run `go test ./internal/api/handlers/management/...` - must pass before task 4

### Task 4: Verify acceptance criteria
- [ ] verify all requirements from Overview are implemented (Codex + Claude, only with an active quota block, uses `ResetQuota`)
- [ ] verify the race guard and the disabled-credential guard
- [ ] run `gofmt -l .` (no output) and the compile check from `AGENTS.md`
- [ ] run `go test ./...`
- [ ] run `go vet ./sdk/cliproxy/auth/... ./internal/api/handlers/management/...`

### Task 5: [Final] Update documentation
- [ ] `docs/management-api-v8.md:157-161`: replace "Probes update observations without clearing cooldowns" with the new rule (available probe + active quota block → same reset as `/routing/cooldown/reset`, including the non-quota model cooldowns it clears)
- [ ] `docs/management-api-v8.md:113` and `:1089`: adjust the wording so it stays consistent
- [ ] check `:936-964` (quota reserve "never writes cooldown state") still reads correctly; the reserve itself is unchanged
- [ ] note in the docs that CLIProxyAPIHome needs a matching change for cluster mode, if Home handles probes

## Technical Details
- Trigger condition, evaluated under `m.mu` on the current auth:
  `available(observation) && hasActiveQuotaBlock(now) && !Disabled && !UpdatedAt.After(startedAt)`
- `ResetQuota` runs outside `m.mu`, because it takes the per-auth mutation lock and `m.mu` itself. Calling it while holding `m.mu` would deadlock.
- Between unlock and `ResetQuota` a new 429 can land. Accepted: it re-cools the credential on the next failure, which is the same race as the manual button.
- The probe response format is unchanged. The panel sees the effect through `quota_blocked` / `cooldowns` in `GET /v8/management/credentials` on its next refresh.

## Post-Completion
**Deploy** (see the local deploy notes): build from `main` after the upstream merge, smoke on a copy, back up, then replace `local.clipproxyapi` and kickstart it. Check first that no request is in flight.

**Live verification**:
- When a Codex account next hits a usage-limit 429 and the provider resets it early, press Refresh on the Quota page. `GET /v8/management/credentials` should show `quota_blocked: false` and no `credential_quota` cooldowns, and `logs/main.log` should contain the info line.
- Check that a Refresh on healthy accounts leaves their `transient_error` cooldowns in place.
