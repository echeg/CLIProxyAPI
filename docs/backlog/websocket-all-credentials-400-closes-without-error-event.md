# Websocket turn closes with 1006 instead of an error event when every credential returns 400

- found: 2026-12-13, plan: codex-client-version-gate-no-cooldown, phase: planning
- severity: major
- area: sdk/api/handlers/openai/openai_responses_websocket_forward.go

A downstream `GET /v1/responses` websocket sent `response.create` for `gpt-6.3-astra` with an old `Version: 0.171.0` header. CPA tried all 6 codex credentials, and each returned upstream 400 "The 'gpt-6.3-astra' model is not supported when using Codex with a ChatGPT account". The log shows the attempts at `conductor_execution.go:4562`, followed by gin `200 GET /v1/responses`. The client then received no frame at all: the connection closed with `1006 abnormal closure: unexpected EOF`. The same request over HTTP returns a clean 400 with the upstream JSON body.

Codex clients treat the abrupt close as a transport failure. They reconnect the websocket several times, then fall back to HTTP. To the user, the session looks hung instead of showing the real error.

`writeResponsesWebsocketError` (`openai_responses_websocket_forward.go:1414`) exists but was not reached, or did not deliver its frame, on this path.

Suggested fix: when the conductor returns a terminal error for a websocket turn, write an `error` event that carries the upstream status and body (the same payload the HTTP path returns) before closing. Add a handler test where every credential fails with a 400.

Reproduce: use a tiny gorilla/websocket client with `Version: 0.171.0` and `OpenAI-Beta: responses_websockets=2026-02-06`, then send `response.create` for gpt-6.3-astra.
