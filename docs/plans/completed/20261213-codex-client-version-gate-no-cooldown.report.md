# Report: Codex client-version gate must not cool down credentials
**Plan:** `docs/plans/20261213-codex-client-version-gate-no-cooldown.md` · **Branch:** `codex-client-version-gate-no-cooldown` · **Base:** `main` · **Mode:** full · **Executor:** claude · **Task model:** claude:opus:high · **Review model:** claude:opus:xhigh · **Started:** 2026-12-13T14:08:34Z · **Finished:** 2026-12-13T14:42:42Z

## Summary
**Task (from the plan):**

> - OpenAI's Codex backend gates models by the client `Version` header. When a stale Codex client (older than the model's minimum, e.g. < 0.177.1 for gpt-6.3-astra) sends a request through CPA, OpenAI answers HTTP 400: `{"detail":"The 'gpt-6.3-astra' model is not supported when using Codex with a ChatGPT account.","error":{"type":"invalid_request_error","code":"model_not_found","message":"...","subreason":"model_not_in_accessible_catalog"}}`.
> - CPA classifies that 400 as `model_not_supported` and puts a 12h per-auth, per-model cooldown on the credential. It then rotates to the next credential, gets the same 400, and ends up cooling every codex credential. Until the cooldown expires, every request for that model from any client, including up-to-date ones, gets an instant 503, and clients appear to hang. This happened twice on 2026-12-13 on the live instance.
> - Fix: a built-in request-scoped rule for provider `codex` turns this specific 400 into "continue to the next credential, no cooldown". When every credential returns it, the client receives the original 400. It works without any config rule; configured rules keep precedence.

**Result:**

Codex now has a built-in request-scoped `continue` rule for HTTP 400 responses whose body contains `when using Codex with a ChatGPT account`. Before, a stale client `Version` header could put a 12h cooldown on every Codex credential. Now the conductor tries the next credential and cools none. When every credential is rejected, the caller gets the original upstream 400 and body.

- **Shared rule list.** `matchRequestScopedErrorAction` and `ResolveRequestScopedErrorRules` both use the rule, so the usage reporter also tags the gate 400 as `request_scoped` with no config.
- **Precedence.** The built-in rule is checked only after the auth's effective configured rules (per-auth metadata, else the OAuth channel or per-key rules) produce no match, so a matching configured rule still wins.
- **Plan-entitlement caveat.** OpenAI uses the same message when an account's plan lacks the model. Those credentials are no longer cooled either, and they are retried on each request. `config.example.yaml`, the code comment and `AGENTS.md` all document this. The documented opt-out is a configured `continue-and-cooldown` rule with the same match.

Run shape: 4 task iterations with 0 failed retries, then 1 internal review iteration (ended by `review_done`), then 1 external review iteration (codex, no findings). Post-review did not run. Finalize did not run either, so there was no base sync. The branch is diffed against local `main`, which is 4 commits ahead of `origin/main` and 0 behind.

| phase | duration |
|---|---:|
| tasks | 586312 ms (~9m46s) |
| internal review | 1370393 ms (~22m50s) |
| external review | 80681 ms (~1m21s) |
| evaluation | 10262 ms (~10s) |
| other | 59 ms |

Internal review took about 67% of the 34m08s wall time.

## Change scope
| stage | code | tests | docs | other | added | deleted | vs tasks |
|---|---:|---:|---:|---:|---:|---:|---:|
| tasks | +43 | +566 | +25 | +0 | +634 | -25 | 100% |
| internal review | +12 | +181 | +1 | +0 | +194 | -193 | +31% |
| codex:gpt-6.3-astra:high | +0 | +0 | +0 | +0 | +0 | -0 | +0% |

**Diff size:** 8 files, +636 / −26, in 5 commits.

**Production code: one file.**
- `sdk/cliproxy/auth/conductor_request_scoped_errors.go` adds:
  - the constant `codexClientVersionGateMatch`;
  - `builtinRequestScopedErrorRules(provider)`, which returns a freshly allocated one-rule slice for `codex` and `nil` for any other provider;
  - a fall-through in `matchRequestScopedErrorAction` to the built-in rules, after the configured rules and only when `auth != nil`;
  - an append of the built-in rules, after the cloned configured rules, in `ResolveRequestScopedErrorRules`.

**Tests: four new files.**
- `sdk/cliproxy/auth/conductor_codex_client_version_gate_rules_test.go` (201 lines): table-driven matching tests and resolve-order/scope tests.
- `sdk/cliproxy/auth/conductor_codex_client_version_gate_test.go` (276 lines): conductor behaviour for execute failover, execute all-fail, configured `stop` precedence, configured `continue-and-cooldown`, and both stream failure paths.
- `internal/runtime/executor/helps/usage_codex_client_version_gate_test.go` (39 lines): the usage reporter tags the gate 400 as `FailureRequestScopedCode`.
- `internal/runtime/executor/codex_client_version_gate_error_test.go` (43 lines): the errors the Codex executor actually builds (HTTP status error, with and without model-level cooling, and a parsed websocket error event) match the built-in rule.

**Docs.**
- `AGENTS.md` (+1/−1): adds a sentence on built-in provider rules and their precedence.
- `config.example.yaml` (+10/−1): explains the built-in rule, the plan-entitlement caveat and the opt-out in the OAuth request-scoped section. Also adds a pointer on the per-key `request-scoped-errors` line.
- The plan file (+24/−21): checkboxes and implementation notes.

**Commits:** `a62b3b894` (rule), `3ed7e93c5` (conductor tests), `fc965bcc2` (acceptance verification), `f9ad63f13` (docs), `9997163f0` (review fixes).

**Internal review churn.** Internal review changed +194/−193 lines, 31% of the task volume, and +181 of those lines were tests. In `9997163f0` it rewrote the conductor behaviour test file (310 lines touched), which included combining the stream tests into one table-driven `TestCodexClientVersionGate_Stream` and adding `TestCodexClientVersionGate_ConfiguredContinueAndCooldownRuleCools`. It also:
- added the executor-level error test;
- added a precedence case for a per-auth metadata rule;
- extended the code comment and `config.example.yaml` with the plan-entitlement caveat and opt-out.

The production code in that commit changed only in comments (+12 code-category lines in total). The codex external reviewer changed nothing.

## Evidence
The supplied validation facts record no runs (0 commands, 0 ms), so loopai has no before/after test output for this change. What follows comes from the diff and from notes the task executor wrote into the plan; loopai did not check those notes.

- **Before, from the diff.** `matchRequestScopedErrorAction` returned `MatchRequestScopedErrorRules(extractRequestScopedErrorRules(auth, cfg), err)` only. With no config rule, the gate 400 went through normal classification as `model_not_found`, which puts a ~12h per-model cooldown on the credential.
- **After, from the diff.** If no configured rule matches, the function evaluates `builtinRequestScopedErrorRules(auth.Provider)` and returns `continue` for a Codex 400 containing the gate phrase.
- **Before/after, from the executor's note in the plan (Task 2 deviation).** With the built-in rule disabled, every behaviour test in `conductor_codex_client_version_gate_test.go` except config precedence fails with the ~12h cooldown. With the rule in place they pass.
- **Acceptance, from the executor's note in the plan (Task 3).** These are recorded as passing:
  - the `TestCodexClientVersionGate_*` tests;
  - `TestMatchRequestScopedErrorActionCodexClientVersionGate`;
  - `TestResolveRequestScopedErrorRules*`;
  - `TestUsageReporterTagsCodexClientVersionGateAsRequestScoped`;
  - the unchanged regression guard `TestCodexStructuredModelNotFound_*` in `codex_model_not_found_cooldown_test.go`, so a different `model_not_found` body still cools for ~12h.

  `go build ./...`, `go vet` and `gofmt -l` are recorded as clean on the touched packages.

## Risk
**low**

- **Public APIs.** No signatures changed. The exported `ResolveRequestScopedErrorRules` and `MatchRequestScopedErrorAction` behave differently for `codex` auths: the first now returns one extra trailing rule, and the second matches the gate 400 with no config. SDK consumers that inspect the resolved list will see that rule.
- **Behaviour.** The scope is narrow: provider `codex`, status 400, and a case-sensitive substring. Configured rules keep precedence, and errors that don't match are classified as before.
  - Accepted trade-off: credentials that are really plan-gated with the same message are no longer cooled. Each request may spend an extra upstream call on them until an operator adds a `continue-and-cooldown` rule.
  - A stale client now makes every Codex credential get tried on each request, instead of hitting the cooldown and failing fast with a 503.
- **Data schemas.** None changed.
- **Configuration.** No new keys and no format change; the only config edits are comments in `config.example.yaml`.
- **Concurrency.** Built-in rules are allocated fresh on each call, and `ResolveRequestScopedErrorRules` appends to a clone, never to the config-owned slice. No shared state is added.
- **Migrations.** None.

## Merge danger
**Door:** two-way
A plain revert removes the built-in rule and restores the old classification. No persisted data, config format or published API shape changed.

**Blast radius:** codex
Limited to Codex 400 responses whose body contains the gate phrase. Other providers and other Codex errors are unaffected.

## Migrations and operational steps
- Deploy to the live service using the existing runbook: back up the binary and config, install during an idle gap, then kickstart.
- Run the live probes for gpt-6.3-astra with `Version: 0.171.0`, first over HTTP `POST /v1/responses` and then over websocket. Confirm that every Codex credential is attempted, no Codex cooldown appears in `GET /v8/management/credentials`, and the usage failure record carries `request_scoped`.
- After deploy, remove only the live mitigation rule from `oauth-request-scoped-errors`: `GET` the rules, drop the rule whose match contains `when using Codex with a ChatGPT account`, and `PATCH` the remaining `codex` rules back. Use `DELETE ?channel=codex` only if that rule was the channel's only entry. Then re-run the probes to confirm the built-in rule holds on its own.
  - Leaving the mitigation rule in place is harmless. Its content is identical, so the configured rule simply matches first with the same `continue` action.
- Run a control probe with `Version: 0.177.4` and expect 200.

## Plan deviation
- **Added:** none was supplied. Beyond the plan's checklist, the diff also contains:
  - `TestCodexClientVersionGate_ConfiguredContinueAndCooldownRuleCools`, a per-auth metadata precedence case, and the executor-level test `codex_client_version_gate_error_test.go`;
  - the plan-entitlement caveat and `continue-and-cooldown` opt-out in the docs and code comment;
  - an extra pointer comment on the per-key `request-scoped-errors` line of `config.example.yaml`.

  All of these are extra coverage or docs within the plan's scope.
- **Blocked: "⚠️ Possible merge overlap".** This was a context warning, not a blocker. A parallel run (`probe-clears-quota-cooldown`) touches `sdk/cliproxy/auth` cooldown code, and local `main` was ahead of origin. The implementation followed the plan's mitigation: the only production edit is in `conductor_request_scoped_errors.go`, and all tests are in new files or the `helps` package. Conflicts with that run are still possible at merge time, so preview them before merging.
- **Blocked: "⚠️ changed during implementation: conductor fixtures return `Error()` = the body".** This is a recorded deviation from Task 2's fixture spec, not a blocker.
  - The plan wanted a generic `Error()`, but then the conductor never classifies the 400 as `model_not_found`. No cooldown would be armed even without the built-in rule, so the cooldown assertions would pass vacuously.
  - The fixtures now mirror the Codex executor's `statusErr`. Matching from `ResponseBody()` alone stays covered by the Task 1 unit tests. The task was completed.
- **Other notes.**
  - Task 3: golangci-lint is not configured for the project. A default-config run reported 102 pre-existing issues, none in code this branch adds or changes. `gofmt` and `go vet` are clean.
  - Task 2 notes that in the all-fail stream case the public `ExecuteStream` returns the failure as an error stream, so the test reads the gate 400 from the first chunk.
- **Skipped:** none.

## Backlog
None. No backlog files were created by this run. The plan mentions the pre-existing `docs/backlog/websocket-all-credentials-400-closes-without-error-event.md` as out of scope; this run did not create or touch it.

## External review
### codex:gpt-6.3-astra:high
- label: codex
- iterations: 1
- duration_ms: 90795
- ended by: done
- had findings: false
- Iteration 1 (truncated: false): `NO ISSUES FOUND`. No findings, so nothing was fixed, dismissed or filed to the backlog. The evaluator confirmed a clean working tree and made no fix commit.

## Validation
- Commands: none
- Timings: duration_ms 0, runs 0