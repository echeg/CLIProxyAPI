# Routing provider warnings are logged once per config parse

- found: 2026-12-12, plan: 20261212-merge-upstream-v8-1-23, phase: task
- severity: minor
- area: internal/config/provider_routing.go

`normalizeProfileProviders` (`internal/config/provider_routing.go:210`) logs each
provider routing warning (for example `routing.providers.claude.fallback: mode and
mappings are ignored when target is api`, `provider_routing.go:172`) directly with
`log.Warn` (`provider_routing.go:241`). It runs on every config parse,
through `RoutingConfig.Normalize` (`internal/config/routing_profile.go:155`, `:181`)
from `ParseConfigBytes` (`internal/config/parse.go:109`).

The startup path parses the same bytes more than once (`validateStartupConfig` and
the upload verification in `internal/config/config_load.go`), so one config problem
shows up several times. The deployed pre-merge binary logs it twice at startup. The
v8.1.23 merge logs it 3 times at startup and twice per reload after a management
write. This is log noise only: values and behavior are unaffected.

Suggested fix: have normalization return the warnings, not log them, and log them
once from the caller that owns the final parse (`loadConfigFile` and the reload
path). Alternatively, dedupe by message per load. Add a test that captures logrus
output for one `LoadConfig` call and expects each warning once.
