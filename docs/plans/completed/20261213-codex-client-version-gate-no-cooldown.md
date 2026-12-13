# Codex client-version gate must not cool down credentials

## Overview
- OpenAI's Codex backend gates models by the client `Version` header. When a stale Codex client (older than the model's minimum, e.g. < 0.177.1 for gpt-6.3-astra) sends a request through CPA, OpenAI answers HTTP 400: `{"detail":"The 'gpt-6.3-astra' model is not supported when using Codex with a ChatGPT account.","error":{"type":"invalid_request_error","code":"model_not_found","message":"...","subreason":"model_not_in_accessible_catalog"}}`.
- CPA classifies that 400 as `model_not_supported` and puts a 12h per-auth, per-model cooldown on the credential. It then rotates to the next credential, gets the same 400, and ends up cooling every codex credential. Until the cooldown expires, every request for that model from any client, including up-to-date ones, gets an instant 503, and clients appear to hang. This happened twice on 2026-12-13 on the live instance.
- Fix: a built-in request-scoped rule for provider `codex` turns this specific 400 into "continue to the next credential, no cooldown". When every credential returns it, the client receives the original 400. It works without any config rule; configured rules keep precedence.

## Decisions
- **Context**: the rejection depends on the request's `Version` header, not on the credential. CPA forwards the client's `Version` unchanged (`internal/runtime/executor/codex_websockets_request.go:155`, `internal/runtime/executor/codex_executor_request.go:557`). Reproduced on demand on 2026-12-13: `Version: 0.171.0` gives the 400, and `Version: 0.177.4` gives 200 on the same accounts.
- **Chosen approach**:
  - Add a built-in default rule list for provider `codex` to `matchRequestScopedErrorAction` (`sdk/cliproxy/auth/conductor_request_scoped_errors.go:597`). It is evaluated only after the auth's effective configured rule list produces no match. That list comes from `extractRequestScopedErrorRules`: per-auth metadata first, otherwise the OAuth channel rules or the per-key rules; the sources are never merged.
  - Add the same built-in rules, after the cloned configured rules, to `ResolveRequestScopedErrorRules` (`:404`). The usage reporter resolves its rules there (`internal/runtime/executor/helps/usage_helpers.go:165,270`) and matches them itself (`:856`). Without this, usage records would lose `FailureRequestScopedCode` once the live config rule is removed.
  - The rule is `{Status: 400, Match: ["when using Codex with a ChatGPT account"], Action: "continue"}`, written as `internalconfig.RequestScopedErrorRule` and matched by the existing `MatchRequestScopedErrorRules` (`:409`), so there is no new matcher.
  - Everything downstream is unchanged:
    - `applyRequestScopedActionToResult` (`:607`) sets `ErrorCodeRequestScoped`;
    - `shouldSkipCredentialCooldown` (`conductor_cooldown.go:4077`, called through the guard at `:2380`) then skips the cooldown;
    - `shouldRebindSessionAffinityOnError` (`selector.go:1708`) does not rebind;
    - the continue path tries the next credential.
- **Rejected alternatives**: none was rejected by the user. Options not taken are listed in the Decision Log context below and remain open to critique.
- **Verified facts**:
  - A config rule with identical content is live now. It was added on 2026-12-13 at 15:54 via `PATCH /v0/management/oauth-request-scoped-errors`.
  - With an old `Version`, over both HTTP and websocket, all 6 codex credentials were tried and no cooldown was set. The HTTP client got a clean 400. The websocket client got an abrupt close 1006, which is out of scope here (backlog: `docs/backlog/websocket-all-credentials-400-closes-without-error-event.md`).
  - The websocket-path rejection is a plain status 400, not an `UpstreamWebsocketTurnError`, so the existing exclusion in `matchRequestScopedErrorAction` does not block the rule.
  - Precedent for built-in, provider-specific classification: the Antigravity policy stop in `applyRequestScopedActionToResult` (`conductor_request_scoped_errors.go:607-640`) and `classifyAntigravityPolicyStopForProvider` (`conductor_home.go:2308`).
  - `matchRequestScopedErrorAction` is the choke point for the conductor, with about 24 call sites in `conductor_execution.go`, `conductor_stream.go`, `conductor_home*.go` and `conductor_refresh.go`, plus the musecode relay via `ApplyRequestScopedErrorResult`.
  - Usage failure classification is a second path. `ResolveRequestScopedErrorRules` is called from `usage_helpers.go:165,270`, and `failFromErrorsWithRules` matches the result at `usage_helpers.go:856`.
  - The Antigravity executor uses the public `MatchRequestScopedErrorAction`, so it inherits the rule (`internal/runtime/executor/antigravity_executor_credits.go:146`).
  - The 401-only call sites (`conductor_execution.go:4921`, `conductor_refresh.go:1795`) are unaffected by a 400 rule.
  - Codex OAuth auths and codex API-key auths both carry provider `codex` (API keys via `internal/watcher/synthesizer/config.go:276`).
  - `codex_model_not_found_cooldown_test.go` already checks that a codex 400 `model_not_found` with a different body gets a ~12h model cooldown with `LastError.Code == "model_not_found"`.
  - Configured rules come from `extractRequestScopedErrorRules` (`:462`): per-auth metadata, then `oauth-request-scoped-errors[<provider>]` for OAuth auths, then per-credential `request-scoped-errors`.

## Context (from discovery)
- **Files involved**:
  - `sdk/cliproxy/auth/conductor_request_scoped_errors.go` (rule resolution and matching)
  - `sdk/cliproxy/auth/conductor_cooldown.go` (`isModelSupportResultError` `:4925`, patterns `:4825-4845`, 12h cooldown branch `:2453-2462`)
  - `sdk/cliproxy/auth/selector.go:1708`
  - `internal/runtime/executor/helps/usage_helpers.go` (usage failure classification; behavior changes through `ResolveRequestScopedErrorRules`, no code edit expected)
- **Existing tests and harnesses to follow**:
  - `sdk/cliproxy/auth/conductor_request_scoped_errors_test.go`: `mockCustomErrorExecutor`, `customStreamMockExecutor`, `wrappedResponseBodyError` (`:1203-1219`), `m.SetConfig`, `quotaCooldownDisabled` handling
  - `sdk/cliproxy/auth/conductor_oauth_request_scoped_errors_test.go`: an OAuth auth with `Attributes{"auth_kind":"oauth"}` (`:44`)
  - `sdk/cliproxy/auth/codex_model_not_found_cooldown_test.go`: the model_not_found cooldown regression guard
- **Live mitigation**: the config rule described above. Remove it after this change is deployed (see Post-Completion).
- ⚠️ **Possible merge overlap**:
  - Another loopai run (`probe-clears-quota-cooldown`) is executing in `.loopai/worktrees/probe-clears-quota-cooldown` and touches `sdk/cliproxy/auth` cooldown code. Keep production edits confined to `conductor_request_scoped_errors.go`, and put tests in new files plus the `helps` package to minimize conflicts.
  - Local `main` is ahead of origin by commits `f05058568` and `e8fb628b6`.

## Development Approach
- **Testing approach**: Regular (code first, then tests)
- Complete each task fully before moving to the next
- Make small, focused changes
- **CRITICAL: every task MUST include new/updated tests** for code changes in that task
- **CRITICAL: all tests must pass before starting next task** - no exceptions
- **CRITICAL: update this plan file when scope changes during implementation**
- Run tests after each change
- Maintain backward compatibility: configured rules behave exactly as before, and unmatched errors are classified exactly as before

## Testing Strategy
- **Unit tests**: conductor-level tests in `sdk/cliproxy/auth` with fake executors that return the exact upstream 400 status error and body
- **E2E tests**: none in this area. Live verification is a Post-Completion step.

## Progress Tracking
- Mark completed items with `[x]` immediately when done
- Add newly discovered tasks with ➕ prefix
- Document issues/blockers with ⚠️ prefix
- Keep plan in sync with actual work done

## What Goes Where
- **Implementation Steps** (`[ ]` checkboxes): code changes and tests in this repository
- **Post-Completion** (no checkboxes): deployment, live probe, removing the live config rule

## Decision Log
- 2026-12-13 loopai-brainstorm-v2: **accepted** - Where to classify. Chosen: a built-in default codex rule in `matchRequestScopedErrorAction`, evaluated after configured rules. Not taken: a special case inside `isModelSupportResultError`; an HTTP-only fix. Evidence: `conductor_request_scoped_errors.go:597` is the single choke point (~20 callers), and the Antigravity precedent is at `:607`.
- 2026-12-13 loopai-brainstorm-v2: **accepted** - Action. Chosen: `continue` (next credential, no cooldown). Not taken: `stop`. Evidence: the same message is also used for plan-entitlement gating (subreason `model_not_in_accessible_catalog`), so another credential may succeed; `continue` was verified live on 2026-12-13.
- 2026-12-13 loopai-brainstorm-v2: **accepted** - Match. Chosen: provider `codex`, status 400, and the case-sensitive substring `when using Codex with a ChatGPT account`. Not taken: `code: model_not_found` alone, which is too broad and would hit real entitlement and retired-model rejections. Evidence: the OpenAI response body captured on 2026-12-13, and the identical live config rule.
- 2026-12-13 loopai-brainstorm-v2: **accepted** - Tests. Chosen: conductor-level fakes covering no cooldown, the next credential being tried, config precedence, a regression guard, and the stream path. Not taken: e2e against OpenAI. Evidence: the existing request-scoped rule tests in `sdk/cliproxy/auth`.
- 2026-12-13 loopai-brainstorm-v2: **accepted** - Live config rule. Chosen: remove it manually after deploy (Post-Completion). Not taken: keep it permanently. Evidence: the built-in rule makes it redundant.
- 2026-12-13 grill: **accepted** - Task 1 and Decisions: also append the built-in rules to `ResolveRequestScopedErrorRules`, after cloned configured rules and without mutating config-owned slices. Added a usage-reporter test. Changed "single choke point" to name both paths. - decided by grill: `usage_helpers.go:165,270` resolve rules through `ResolveRequestScopedErrorRules` and match them at `:856`, bypassing `matchRequestScopedErrorAction`.
- 2026-12-13 grill: **accepted** - Task 1 tests: added the auth-kind cases (codex OAuth with no config → continue; codex API key with no `CodexKey` rules → continue; codex API key with a `CodexKey[i].RequestScopedErrors` stop rule → stop; nil auth → no match, no panic). - decided by grill: OAuth and API-key rules are resolved on different branches (`conductor_request_scoped_errors.go:488-496` vs `:528-532`).
- 2026-12-13 grill: **accepted** - Decisions, Technical Details and Task 4: precedence is stated as "after the auth's effective configured list (metadata → OAuth channel / per-key) produces no match". - decided by grill: `extractRequestScopedErrorRules` returns the first non-empty source and never merges them (`:463-496`).
- 2026-12-13 grill: **accepted** - Task 2: fakes use `wrappedResponseBodyError` with the exact body, and the all-fail assertions use `errors.As` to `StatusCode()`/`ResponseBody()` plus `IsRequestScopedContinueError`. - decided by grill: `extractErrorBody` prefers `ResponseBody()` (`:570-588`), `customStatusError` has none, and the final error is wrapped (`conductor_execution.go:2200`).
- 2026-12-13 grill: **accepted** - Task 2: the single stream test became the direct `ExecuteStream` error (`conductor_stream.go:1222`) and the first-chunk bootstrap error (`:1349`), each covering failover and all-fail. - decided by grill: these are separate handling paths, with separate existing tests.
- 2026-12-13 grill: **accepted** - Task 2: assertions read per-model `ModelStates[model]`; the tests set `quotaCooldownDisabled.Store(false)` and register the model in the global registry, both with cleanup; the precedence test uses OAuth-kind auths plus `m.SetConfig`. - decided by grill: the cooldown is written per model (`conductor_cooldown.go:2453-2462`), and `oauth-request-scoped-errors` applies only to OAuth-kind auths (`:488`, test `:44`).
- 2026-12-13 grill: **accepted** - Task 2: the new regression test was replaced by keeping `codex_model_not_found_cooldown_test.go` passing unchanged, with expected code `model_not_found`, not `model_not_supported`. - decided by grill: that test already asserts `LastError.Code == "model_not_found"` and a ~12h cooldown (`:82-89`), and its bodies do not contain the gate phrase.
- 2026-12-13 grill: **accepted** - Post-Completion: remove only the mitigation rule (GET, filter, PATCH the remainder) instead of DELETE on the channel. - decided by grill: DELETE drops the whole `codex` channel entry (`internal/api/handlers/management/config_lists.go:1537`).
- 2026-12-13 grill: **accepted** - Task 4: named exact doc targets, `config.example.yaml` OAuth request-scoped section (~`:1438`) and `AGENTS.md` `sdk/cliproxy/auth/` bullet (`:42`). - decided by grill: there are about 9 `request-scoped-errors` sections in `config.example.yaml`.

## Implementation Steps

### Task 1: Built-in codex request-scoped rule
- [x] in `sdk/cliproxy/auth/conductor_request_scoped_errors.go`, add `builtinRequestScopedErrorRules(provider string) []internalconfig.RequestScopedErrorRule`, keyed by lowercased, trimmed provider. For `codex` it returns one rule: `{Status: 400, Match: []string{"when using Codex with a ChatGPT account"}, Action: RequestScopedActionContinue}`; for any other provider it returns nil. Keep the match string in a named constant with a comment explaining the client `Version` gate. Return a fresh slice or a clone so callers cannot mutate a shared value
- [x] change `matchRequestScopedErrorAction` (`:597`) so that it first evaluates the configured rules from `extractRequestScopedErrorRules` exactly as today. Only when they produce no match and `auth != nil`, it evaluates `builtinRequestScopedErrorRules(auth.Provider)` through `MatchRequestScopedErrorRules`. Keep the existing early returns for `IsUpstreamWebsocketTurnError` and `antigravityTargetRejectedError`
- [x] change `ResolveRequestScopedErrorRules` (`:404`) to return the cloned configured rules followed by the built-in rules for `auth.Provider`. That way the usage reporter (`internal/runtime/executor/helps/usage_helpers.go:165,270,856`) tags the gate 400 as `FailureRequestScopedCode` without a config rule. Never append to the slice returned by `extractRequestScopedErrorRules`, because it can be config-owned; append to the clone. A nil auth returns no built-ins
- [x] write table-driven unit tests for `MatchRequestScopedErrorAction` with the exact 2026-12-13 body:
  - codex auth with `Attributes{"auth_kind":"oauth"}` and no config → `continue`;
  - codex API-key auth (`Attributes{"api_key":"k"}`) with no `CodexKey` rules → `continue`;
  - codex API-key auth whose `CodexKey[i].RequestScopedErrors` has a `stop` rule with the same substring → `stop`;
  - codex OAuth auth with an `oauth-request-scoped-errors.codex` `stop` rule → `stop`;
  - codex OAuth auth with a configured rule that does not match → falls through to built-in `continue`;
  - non-codex provider → no match;
  - status 404, or a 400 with a different body → no match;
  - nil auth → no match and no panic
- [x] write tests for `ResolveRequestScopedErrorRules`:
  - the configured rules come first and the built-in rule is last;
  - mutating the returned slice does not change `cfg.OAuthRequestScopedErrors`;
  - in `internal/runtime/executor/helps`, a codex auth with no config gets `usage.FailureRequestScopedCode` from the reporter's failure classification for the gate 400
- [x] run `go test ./sdk/cliproxy/auth/ -run 'RequestScoped' && go test ./internal/runtime/executor/helps/` - must pass before task 2

### Task 2: Conductor behavior tests for the client-version gate
- [x] add `sdk/cliproxy/auth/conductor_codex_client_version_gate_test.go` with two codex OAuth auths (`Attributes{"auth_kind":"oauth"}`) and model `gpt-6.3-astra`:
  - register the model for both auth IDs in `registry.GetGlobalRegistry()`, and set `quotaCooldownDisabled.Store(false)`, both with `t.Cleanup`, as the existing request-scoped tests do;
  - failing credentials return `wrappedResponseBodyError{code: 400, body: <exact 2026-12-13 JSON>}`, whose `Error()` is generic, so the match must come from `ResponseBody()`
  - ⚠️ changed during implementation: the conductor fixtures return `Error()` = the body, like the codex executor's `statusErr`. With a generic `Error()`, `resultErrorFromError` never classifies the 400 as `model_not_found`, so no cooldown is armed even without the built-in rule, and the cooldown assertions pass vacuously. Matching from `ResponseBody()` alone stays covered by the Task 1 unit tests. With the built-in rule disabled, every behavior test except config precedence fails with the ~12h cooldown
- [x] test (execute, failover): credential 1 returns the gate 400 and credential 2 succeeds:
  - the request succeeds on credential 2;
  - for credential 1, `GetByID(id1).ModelStates["gpt-6.3-astra"]` is nil or has zero `NextRetryAfter` and `Unavailable == false`;
  - the auth-level `Unavailable` is false
- [x] test (execute, all fail): both credentials return the gate 400:
  - check the returned error with `errors.As` against `interface{ StatusCode() int }` and `interface{ ResponseBody() []byte }`, expecting status 400 and the original body, and check that `IsRequestScopedContinueError(err)` is true;
  - neither credential has a model cooldown
- [x] test (config precedence): call `m.SetConfig` with `oauth-request-scoped-errors.codex` set to a `stop` rule with the same substring. Only credential 1 is attempted, the gate 400 is returned, and credential 1 is not cooled
- [x] test (stream, direct error): `ExecuteStream` returns `(nil, gate400)` for credential 1 and a stream for credential 2 (`conductor_stream.go:1222` path):
  - failover case: credential 2 is attempted, the stream succeeds, credential 1 has no model cooldown;
  - all-fail variant: the gate 400 is surfaced and neither credential is cooled
- [x] test (stream, first-chunk error): credential 1 returns a stream whose first chunk is `{Err: gate400}` (bootstrap path, `conductor_stream.go:1349`). Assert the same failover and all-fail expectations as the direct-error stream test
  - note: in the all-fail case the public `ExecuteStream` (`provider_fallback.go:480`) returns the bootstrap failure as an error stream (`streamErrorResult`) with a nil error, so the test reads the gate 400 from the first chunk
- [x] confirm `sdk/cliproxy/auth/codex_model_not_found_cooldown_test.go` passes unchanged. It is the regression guard: a different `model_not_found` body still yields `Unavailable`, `LastError.Code == "model_not_found"` and a ~12h `NextRetryAfter`
- [x] run `go test ./sdk/cliproxy/auth/...` - must pass before task 3

### Task 3: Verify acceptance criteria
- [x] verify success criteria (covered by TestCodexClientVersionGate_* failover/all-fail/precedence/stream tests, TestMatchRequestScopedErrorActionCodexClientVersionGate, TestResolveRequestScopedErrorRules*, TestUsageReporterTagsCodexClientVersionGateAsRequestScoped, and the unchanged TestCodexStructuredModelNotFound_* guard; all pass):
  - no model cooldown for the gate 400, and the next credential is tried;
  - when all credentials fail, the original 400 reaches the caller with no cooldowns;
  - a config rule overrides the built-in rule;
  - a regular `model_not_found` still cools;
  - both stream paths behave the same;
  - usage tags the gate 400 as request-scoped without config
- [x] run `go build ./...`
- [x] run `go vet ./sdk/cliproxy/auth/... ./internal/runtime/executor/helps/...`
- [x] run `go test ./sdk/cliproxy/auth/... ./internal/runtime/executor/...`
- [x] run the project linter if configured (`golangci-lint run ./sdk/cliproxy/auth/... ./internal/runtime/executor/helps/...` when available) and fix reported issues
  - note: golangci-lint is not configured for this project: there is no `.golangci*` file, it is not in CI or the Makefile, and AGENTS.md specifies `gofmt` + `go build`. A default-config run reports 102 issues (unused/staticcheck/errcheck/ineffassign), none of them in code this branch adds or changes. `gofmt -l` and `go vet` are clean on the touched packages

### Task 4: [Final] Update documentation
- [x] in `config.example.yaml`, in the OAuth provider request-scoped error rules section (~`:1438`), add a short comment: codex has a built-in `continue` rule for the client-version gate 400 ("when using Codex with a ChatGPT account"); it is evaluated only after the auth's effective configured rules produce no match
- [x] in `AGENTS.md`, add one clause to the `sdk/cliproxy/auth/` bullet (`:42`) naming the built-in codex rule and its precedence

## Technical Details
- **Rule resolution order** in `matchRequestScopedErrorAction`:
  1. existing early returns (websocket turn error, antigravity target rejected);
  2. `MatchRequestScopedErrorRules(extractRequestScopedErrorRules(auth, cfg), err)`; on a match, return it. The configured list is the first non-empty source among per-auth metadata, the OAuth channel `oauth-request-scoped-errors[<provider>]`, and per-key `request-scoped-errors`;
  3. `MatchRequestScopedErrorRules(builtinRequestScopedErrorRules(auth.Provider), err)`.
- **`ResolveRequestScopedErrorRules`** returns `clone(configured) + builtins` in the same order, so the usage reporter, which keeps the first matching rule, sees identical precedence.
- **Matching** is unchanged: the status must equal `statusCodeFromError(err)`, the body comes from `extractErrorBody(err)` (`ResponseBody()` first), and the substring test is case-sensitive.
- **Effect of `continue`**:
  - `applyRequestScopedActionToResult` sets `result.Error.Code = ErrorCodeRequestScoped`, after `resultErrorFromError` would have set `model_not_found`;
  - `isRequestScopedResultError` is then true, so `shouldSkipCredentialCooldown` is true; the guard at `conductor_cooldown.go:2380` skips the model-state block, so there is no cooldown and no rebind;
  - the conductor wraps the error with `wrapRequestScopedContinueError` (`conductor_execution.go:2200`) and moves to the next credential.

## Post-Completion
*Manual steps, no checkboxes*

**Deployment and live verification**:
- Build and deploy to the launchd service `local.clipproxyapi` following the existing deploy runbook (backup binary and config, idle-gap install, kickstart).
- Probe gpt-6.3-astra with header `Version: 0.171.0` over HTTP `POST /v1/responses`. Expect a 400 with the OpenAI body and every codex credential attempted.
- Probe it over websocket `GET /v1/responses` with a small gorilla/websocket client (`OpenAI-Beta: responses_websockets=2026-02-06`, then a `response.create` frame).
- Confirm that `GET /v8/management/credentials` shows no `files[].cooldowns` for codex.
- Remove only the live mitigation rule:
  - `GET /v0/management/oauth-request-scoped-errors`;
  - drop the rule whose `match` contains "when using Codex with a ChatGPT account";
  - `PATCH` the remaining `codex` rules back, or `DELETE ?channel=codex` only if that rule was the channel's sole entry;
  - verify that unrelated rules are preserved.
- Re-run both probes and confirm there are still no cooldowns. That shows the built-in rule alone holds.
- Check that the usage failure record for the probe carries code `request_scoped`.
- Control probe with `Version: 0.177.4`: expect 200.
