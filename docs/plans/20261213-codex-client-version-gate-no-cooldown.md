# Codex client-version gate must not cool down credentials

## Overview
- OpenAI's Codex backend gates models by the client `Version` header. When a stale Codex client (older than the model's minimum, e.g. < 0.177.1 for gpt-6.3-astra) sends a request through CPA, OpenAI answers HTTP 400: `{"detail":"The 'gpt-6.3-astra' model is not supported when using Codex with a ChatGPT account.","error":{"type":"invalid_request_error","code":"model_not_found","message":"...","subreason":"model_not_in_accessible_catalog"}}`.
- CPA classifies that 400 as `model_not_supported` and puts a 12h per-auth, per-model cooldown on the credential. It then rotates to the next credential, gets the same 400, and ends up cooling every codex credential. Until the cooldown expires, every request for that model from any client, including up-to-date ones, gets an instant 503, and clients appear to hang. This happened twice on 2026-12-13 on the live instance.
- Fix: a built-in request-scoped rule for provider `codex` turns this specific 400 into "continue to the next credential, no cooldown". When every credential returns it, the client receives the original 400. It works without any config rule; configured rules keep precedence.

## Decisions
- **Context**: the rejection depends on the request's `Version` header, not on the credential. CPA forwards the client's `Version` unchanged (`internal/runtime/executor/codex_websockets_request.go:155`, `internal/runtime/executor/codex_executor_request.go:557`). Reproduced on demand on 2026-12-13: `Version: 0.171.0` gives the 400, and `Version: 0.177.4` gives 200 on the same accounts.
- **Chosen approach**:
  - Add a built-in default rule list for provider `codex` to `matchRequestScopedErrorAction` (`sdk/cliproxy/auth/conductor_request_scoped_errors.go:597`). It is evaluated after configured rules, and only when no configured rule matched.
  - The rule is `{Status: 400, Match: ["when using Codex with a ChatGPT account"], Action: "continue"}`, written as `internalconfig.RequestScopedErrorRule` and matched by the existing `MatchRequestScopedErrorRules` (`:409`), so there is no new matcher.
  - Everything downstream is unchanged:
    - `applyRequestScopedActionToResult` (`:607`) sets `ErrorCodeRequestScoped`;
    - `shouldSkipCredentialCooldown` (`conductor_cooldown.go:4077`) then skips the cooldown;
    - `shouldRebindSessionAffinityOnError` (`selector.go:1710`) does not rebind;
    - the continue path tries the next credential.
- **Rejected alternatives**: none was rejected by the user. Options not taken are listed in the Decision Log context below and remain open to critique.
- **Verified facts**:
  - A config rule with identical content is live now. It was added on 2026-12-13 at 15:54 via `PATCH /v0/management/oauth-request-scoped-errors`.
  - With an old `Version`, over both HTTP and websocket, all 6 codex credentials were tried and no cooldown was set. The HTTP client got a clean 400. The websocket client got an abrupt close 1006, which is out of scope here (backlog: `docs/backlog/websocket-all-credentials-400-closes-without-error-event.md`).
  - The websocket-path rejection is a plain status 400, not an `UpstreamWebsocketTurnError`, so the existing exclusion in `matchRequestScopedErrorAction` does not block the rule.
  - Precedent for built-in, provider-specific classification: the Antigravity policy stop in `applyRequestScopedActionToResult` (`conductor_request_scoped_errors.go:607-640`) and `classifyAntigravityPolicyStopForProvider` (`conductor_home.go:2308`).
  - `matchRequestScopedErrorAction` is the single choke point, with roughly 20 call sites in `conductor_execution.go`, `conductor_stream.go`, `conductor_home*.go` and `conductor_refresh.go`, plus the musecode relay via `ApplyRequestScopedErrorResult`.
  - Configured rules come from `extractRequestScopedErrorRules` (`:462`): per-auth metadata, then `oauth-request-scoped-errors[<provider>]` for OAuth auths, then per-credential `request-scoped-errors`.

## Context (from discovery)
- **Files involved**:
  - `sdk/cliproxy/auth/conductor_request_scoped_errors.go` (rule resolution and matching)
  - `sdk/cliproxy/auth/conductor_cooldown.go` (`isModelSupportResultError` `:4925`, patterns `:4825-4845`, 12h cooldown branch `:2453-2462`)
  - `sdk/cliproxy/auth/selector.go:1710`
- **Existing tests to follow**:
  - `sdk/cliproxy/auth/conductor_request_scoped_errors_test.go`
  - `sdk/cliproxy/auth/conductor_oauth_request_scoped_errors_test.go`
- **Live mitigation**: the config rule described above. Remove it after this change is deployed (see Post-Completion).
- ⚠️ **Possible merge overlap**:
  - Another loopai run (`probe-clears-quota-cooldown`) is executing in `.loopai/worktrees/probe-clears-quota-cooldown` and touches `sdk/cliproxy/auth` cooldown code. Keep this change confined to `conductor_request_scoped_errors.go` and new test files to minimize conflicts.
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

## Implementation Steps

### Task 1: Built-in codex request-scoped rule
- [ ] in `sdk/cliproxy/auth/conductor_request_scoped_errors.go`, add `builtinRequestScopedErrorRules(provider string) []internalconfig.RequestScopedErrorRule`, keyed by lowercased, trimmed provider. For `codex` it returns one rule: `{Status: 400, Match: []string{"when using Codex with a ChatGPT account"}, Action: RequestScopedActionContinue}`; for any other provider it returns nil. Keep the match string in a named constant with a comment explaining the client `Version` gate
- [ ] change `matchRequestScopedErrorAction` (`:597`) so that it first evaluates configured rules exactly as today. When they produce no match and `auth != nil`, it evaluates `builtinRequestScopedErrorRules(auth.Provider)` through `MatchRequestScopedErrorRules`. Keep the existing early returns for `IsUpstreamWebsocketTurnError` and `antigravityTargetRejectedError`
- [ ] make sure the built-in rule applies to codex OAuth and codex API-key auths alike, because the provider is the key, not the auth kind; and that a configured rule that matches (for example `stop` with the same substring) wins over the built-in rule
- [ ] write table-driven unit tests for `builtinRequestScopedErrorRules` and the new `matchRequestScopedErrorAction` order:
  - the codex 400 with the exact upstream body gives `continue`;
  - other providers return no match;
  - status 404, or a 400 with a different body, returns no match;
  - a configured `stop` rule takes precedence;
  - a configured non-matching rule still falls through to the built-in rule
- [ ] run `go test ./sdk/cliproxy/auth/ -run 'RequestScoped'` - must pass before task 2

### Task 2: Conductor behavior tests for the client-version gate
- [ ] add `sdk/cliproxy/auth/conductor_codex_client_version_gate_test.go`. Build a manager with two codex credentials and a fake executor that returns the upstream 400 (status error whose body is the exact 2026-12-13 JSON) for chosen credentials and success for others. Follow the harness used in `conductor_request_scoped_errors_test.go` / `conductor_oauth_request_scoped_errors_test.go`
- [ ] test: the first credential returns the gate 400 and the second succeeds. The request succeeds on the second, the first has no model cooldown, no `model_not_supported` state and `NextRetryAfter` is zero for the model
- [ ] test: both credentials return the gate 400. The caller gets a 400 that carries the original upstream body, and neither credential is cooled
- [ ] test: a configured `oauth-request-scoped-errors.codex` rule with `stop` and the same substring is present. Only the first credential is attempted, and it is not cooled
- [ ] test (regression guard): a codex 400 with body `{"error":{"code":"model_not_found","message":"The requested model is not supported"}}` still applies the `model_not_supported` model cooldown on that credential
- [ ] test: the first scenario through the streaming execution path (`conductor_stream.go`). The next credential is attempted and there is no cooldown
- [ ] run `go test ./sdk/cliproxy/auth/...` - must pass before task 3

### Task 3: Verify acceptance criteria
- [ ] verify success criteria:
  - no cooldown for the gate 400, and the next credential is tried;
  - when all credentials fail, the original 400 reaches the caller with no cooldowns;
  - a config rule overrides the built-in rule;
  - a regular `model_not_found` still cools;
  - the stream path behaves the same
- [ ] run `go build ./...`
- [ ] run `go vet ./sdk/cliproxy/auth/...`
- [ ] run the full `go test ./sdk/cliproxy/auth/... ./internal/runtime/executor/...` suite
- [ ] run the project linter if configured (`golangci-lint run ./sdk/cliproxy/auth/...` when available) and fix reported issues

### Task 4: [Final] Update documentation
- [ ] in `config.example.yaml` near the `request-scoped-errors` docs, add a short comment: codex has a built-in rule for the client-version gate 400; configured rules take precedence
- [ ] update project knowledge docs (CLAUDE.md / AGENTS.md, if they describe request-scoped errors or cooldown classification) with the built-in rule and its precedence

## Technical Details
- **Rule resolution order** in `matchRequestScopedErrorAction`:
  1. existing early returns (websocket turn error, antigravity target rejected);
  2. `MatchRequestScopedErrorRules(extractRequestScopedErrorRules(auth, cfg), err)`; on a match, return it;
  3. `MatchRequestScopedErrorRules(builtinRequestScopedErrorRules(auth.Provider), err)`.
- **Matching** is unchanged: the status must equal `statusCodeFromError(err)`, the body comes from `extractErrorBody(err)`, and the substring test is case-sensitive.
- **Effect of `continue`**: `applyRequestScopedActionToResult` sets `result.Error.Code = ErrorCodeRequestScoped`. `isRequestScopedResultError` is then true, so `shouldSkipCredentialCooldown` is true and there is no cooldown and no rebind. The conductor wraps the error as request-scoped continue and moves to the next credential.

## Post-Completion
*Manual steps, no checkboxes*

**Deployment and live verification**:
- Build and deploy to the launchd service `local.clipproxyapi` following the existing deploy runbook (backup binary and config, idle-gap install, kickstart).
- Probe gpt-6.3-astra with header `Version: 0.171.0` over HTTP `POST /v1/responses`. Expect a 400 with the OpenAI body and every codex credential attempted.
- Probe it over websocket `GET /v1/responses` with a small gorilla/websocket client (`OpenAI-Beta: responses_websockets=2026-02-06`, then a `response.create` frame).
- Confirm that `GET /v8/management/credentials` shows no `files[].cooldowns` for codex.
- Remove the live config rule with `DELETE /v0/management/oauth-request-scoped-errors?channel=codex`, re-run both probes, and confirm there are still no cooldowns. That shows the built-in rule alone holds.
- Control probe with `Version: 0.177.4`: expect 200.
