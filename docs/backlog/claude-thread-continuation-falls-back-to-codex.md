# Claude Thread continuation can fall back to Codex without its history

- found: 2026-12-12, plan: 20261212-merge-upstream-v8-1-23, phase: evaluation
- severity: minor
- area: sdk/cliproxy/auth/provider_fallback.go

A Claude-format request that continues a Claude Thread (`thread.previous_message_id`)
is pinned to the Thread's owner credential inside the primary leg
(`withClaudeThreadAuth`, `sdk/cliproxy/auth/conductor_claude_thread.go:20`), after
`providerFallbackFor` (`sdk/cliproxy/auth/provider_fallback.go:40`) has already
decided the fallback. When the owner fails with a fallback trigger that
`claudeThreadReplayError` (`conductor_claude_thread.go:64`) does not rewrite to
`thread_not_found` (for example a 5xx), a profile with the Claude -> Codex
fallback runs the Codex leg (`provider_fallback.go:370`). The Codex translator
ignores `thread`, so Codex answers only the client's new turn, without the
conversation history. The fork already refuses this for a disabled Claude for
the same reason (`filterDisabledProviders`, `provider_fallback.go:277`). The API
leg is harmless: it lists `claude`, so it re-pins the owner.

The code predates the v8.1.23 merge (it is the same on `main`). The merge added
the same rule for Antigravity continuations (`antigravityBoundRequest`), which
needs no lookup because the token alone decides the pin, and for continuations
that `withContinuationAuth` pins inside the primary leg (`recordCredentialPin`,
read by `ruledOutByPrimaryLeg`, `provider_fallback.go:126`).

Suggested fix: when `withClaudeThreadAuth` pins the Thread owner inside the
primary leg, call `recordCredentialPin` there too, so `ruledOutByPrimaryLeg`
skips the fallback without a second KV lookup and the client gets the owner's
error. Optionally map that error through `claudeThreadReplayError` to the 404
`thread_not_found`, so that thread-aware clients replay the conversation.
