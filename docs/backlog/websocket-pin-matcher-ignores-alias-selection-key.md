# Responses websocket checks a pinned alias credential on the wrong model

- found: 2026-11-19, plan: 20261119-provider-disable-in-profiles, phase: evaluation
- narrowed: 2026-12-12, plan: 20261212-merge-upstream-v8-1-23, phase: internal review
- severity: minor
- area: sdk/api/handlers/openai/openai_responses_websocket_session.go

Upstream v8.1.23 (086f20f9f) made the websocket matcher accept a credential that
registers the turn's exact model: `responsesWebsocketAuthMatchesModel`
(`sdk/api/handlers/openai/openai_responses_websocket_session.go:202`, the exact
branch at `:215`), which the pin matcher
`responsesWebsocketPinnedAuthMatchesModel` (`:154`) uses outside Home. A
credential with a forked alias `x(high)` for `y` registers `x(high)`, so its pin
is no longer dropped for not registering `x`.

What remains: the matcher checks availability for the name the credential
registers (`x(high)`, or the base model), while credential selection checks
cooldown for the model the alias maps the request to (`selectionModelForAuth`,
`sdk/cliproxy/auth/conductor_models.go:308`, here `y`). When `y` cools down
while `x(high)` does not, the websocket keeps a pin that selection rejects, and
the turn fails over or errors at execution instead of the pin being released at
turn start. In the reverse case the websocket drops a pin that selection still
accepts.

Suggested fix direction: export a Manager check that reproduces selection for
one auth: `authSupportsRouteModel`
(`sdk/cliproxy/auth/conductor_selection.go:1742`) plus
`IsAuthAvailableForModel(auth, selectionModelForAuth(auth, model), now)`. Use it
in the non-Home branch of the pin matcher and in
`responsesWebsocketAuthMatchesModel`. Keep the Home runtime comparison of model
keys. Add a websocket test where a forked suffixed alias's upstream model cools
down between two turns.
