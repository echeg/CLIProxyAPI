package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// reserveSpec describes one credential in a quota reserve selection scenario.
type reserveSpec struct {
	priority string
	// mode is "", "soft" or "hard"; empty means no reserve is configured.
	mode string
	// steps are optional additional soft thresholds.
	steps []int
	// used is the observed primary window usage in percent.
	used int
	// reset is the primary window reset relative to the observation.
	reset time.Duration
	// weight is the weighted round-robin weight; empty keeps the default.
	weight string
}

// reserveQuota builds a Codex observation whose primary window used percent and reset are given.
func reserveQuota(observedAt time.Time, used int, reset time.Duration) QuotaState {
	return QuotaState{ObservedAt: observedAt, Signals: map[string]string{
		"X-Codex-Primary-Used-Percent": strconv.Itoa(used),
		"X-Codex-Primary-Reset-At":     strconv.FormatInt(observedAt.Add(reset).Unix(), 10),
	}}
}

func reserveSpecAuth(id string, spec reserveSpec, observedAt time.Time) *Auth {
	attributes := map[string]string{}
	if spec.priority != "" {
		attributes["priority"] = spec.priority
	}
	if spec.weight != "" {
		attributes[AttributeWeight] = spec.weight
	}
	if spec.mode != "" {
		attributes[AttributeQuotaReservePercent] = "30"
		attributes[AttributeQuotaReserveMode] = spec.mode
		if len(spec.steps) > 0 {
			steps, _ := json.Marshal(spec.steps)
			attributes[AttributeQuotaReserveSteps] = string(steps)
		}
	}
	reset := spec.reset
	if reset == 0 {
		reset = time.Hour
	}
	return &Auth{ID: id, Provider: "codex", Status: StatusActive, Attributes: attributes,
		Quota: reserveQuota(observedAt, spec.used, reset)}
}

func reserveTestManager(t *testing.T, selector Selector, specs []reserveSpec) (*Manager, []*Auth, string) {
	t.Helper()
	manager := NewManager(nil, selector, nil)
	inner := selector
	if affinity, ok := inner.(*SessionAffinitySelector); ok {
		inner = affinity.fallback
	}
	if pipeline, ok := inner.(*PipelineSelector); ok && pipeline.sharedSelection != nil {
		// The request's shared profile is resolved from the runtime config.
		manager.SetConfig(&config.Config{Routing: config.RoutingConfig{Selection: pipeline.sharedSelection()}})
	}
	manager.RegisterExecutor(schedulerTestExecutor{provider: "codex"})
	const model = "quota-reserve-model"
	observedAt := time.Now().Add(-time.Minute)
	var accounts []*Auth
	for i, spec := range specs {
		auth := reserveSpecAuth(fmt.Sprintf("%s-%d", t.Name(), i), spec, observedAt)
		registered, errRegister := manager.Register(WithSkipPersist(context.Background()), auth)
		if errRegister != nil {
			t.Fatal(errRegister)
		}
		accounts = append(accounts, registered)
		registry.GetGlobalRegistry().RegisterClient(auth.ID, "codex", []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
	}
	return manager, accounts, model
}

func reservePick(manager *Manager, model, session string, mixed bool) (*Auth, error) {
	opts := cliproxyexecutor.Options{Metadata: map[string]any{}}
	if session != "" {
		opts.Metadata[cliproxyexecutor.DerivedSessionIDMetadataKey] = session
	}
	if mixed {
		selected, _, _, errPick := manager.pickNextMixed(context.Background(), []string{"codex"}, model, opts, nil)
		return selected, errPick
	}
	selected, _, errPick := manager.pickNext(context.Background(), "codex", model, opts, nil)
	return selected, errPick
}

// reserveSelectors lists the legacy selectors and the pipeline under the selection
// each legacy strategy derives, {reserves, <strategy>}, which must keep the same
// reserve behavior.
func reserveSelectors() []func() Selector {
	return []func() Selector{
		func() Selector { return &RoundRobinSelector{} },
		func() Selector { return &WeightedRoundRobinSelector{} },
		func() Selector { return &FillFirstSelector{} },
		func() Selector { return &EarliestResetSelector{} },
		pipelineLegacySelector("round-robin"),
		pipelineLegacySelector("weighted-round-robin"),
		pipelineLegacySelector("fill-first"),
		pipelineLegacySelector("earliest-reset"),
	}
}

// pipelineLegacySelector returns a pipeline whose shared selection is the one derived
// from the legacy routing strategy; reserveTestManager mirrors it into the manager
// config so the request's shared profile carries the same slots.
func pipelineLegacySelector(strategy string) func() Selector {
	return func() Selector {
		selection := (&config.RoutingConfig{Strategy: strategy}).EffectiveSelection()
		return NewPipelineSelector(func() config.SelectionConfig { return selection })
	}
}

// selectorName names a selector in subtests, including the pipeline's selection.
func selectorName(selector Selector) string {
	if pipeline, ok := selector.(*PipelineSelector); ok {
		selection := pipeline.selection(context.Background())
		return fmt.Sprintf("pipeline{%s,%s}", selection.Primary, selection.Tiebreak)
	}
	return fmt.Sprintf("%T", selector)
}

func TestQuotaReserveFilter(t *testing.T) {
	now := time.Now()
	observed := now.Add(-time.Minute)
	free := reserveSpecAuth("free", reserveSpec{}, observed)
	healthy := reserveSpecAuth("healthy", reserveSpec{mode: QuotaReserveModeHard, used: 70}, observed)
	soft := reserveSpecAuth("soft", reserveSpec{mode: QuotaReserveModeSoft, used: 80}, observed)
	hardEarly := reserveSpecAuth("hard-early", reserveSpec{mode: QuotaReserveModeHard, used: 90, reset: time.Hour}, observed)
	hardLate := reserveSpecAuth("hard-late", reserveSpec{mode: QuotaReserveModeHard, used: 90, reset: 3 * time.Hour}, observed)

	tests := []struct {
		name      string
		in        []*Auth
		want      []*Auth
		hardCount int
		recoverAt time.Time
	}{
		{name: "no reserve unchanged", in: []*Auth{free}, want: []*Auth{free}},
		{name: "reserve not tripped", in: []*Auth{healthy, free}, want: []*Auth{healthy, free}},
		{name: "hard dropped", in: []*Auth{hardEarly, free}, want: []*Auth{free}, hardCount: 1, recoverAt: observed.Add(time.Hour)},
		{name: "soft skipped while unreserved exists", in: []*Auth{soft, healthy}, want: []*Auth{healthy}},
		{name: "soft pool when nothing else", in: []*Auth{soft, hardEarly}, want: []*Auth{soft}, hardCount: 1, recoverAt: observed.Add(time.Hour)},
		{name: "all hard", in: []*Auth{hardLate, hardEarly}, want: []*Auth{}, hardCount: 2, recoverAt: observed.Add(time.Hour)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, hardCount, recoverAt := quotaReserveFilter(tt.in, now)
			if len(got) != len(tt.want) || (len(got) > 0 && !reflect.DeepEqual(got, tt.want)) {
				t.Fatalf("selectable = %v, want %v", authIDs(got), authIDs(tt.want))
			}
			if hardCount != tt.hardCount || recoverAt.Unix() != tt.recoverAt.Unix() {
				t.Fatalf("hardCount, recoverAt = %d, %v; want %d, %v", hardCount, recoverAt, tt.hardCount, tt.recoverAt)
			}
		})
	}
}

func authIDs(auths []*Auth) []string {
	ids := make([]string, 0, len(auths))
	for _, auth := range auths {
		ids = append(ids, auth.ID)
	}
	return ids
}

func TestQuotaReserveSelectionAcrossStrategies(t *testing.T) {
	for _, newSelector := range reserveSelectors() {
		for _, mixed := range []bool{false, true} {
			name := fmt.Sprintf("%s/mixed=%t", selectorName(newSelector()), mixed)
			t.Run(name+"/hard excluded across tiers", func(t *testing.T) {
				manager, accounts, model := reserveTestManager(t, newSelector(), []reserveSpec{
					{priority: "10", mode: QuotaReserveModeHard, used: 90},
					{priority: "0"},
				})
				for range 3 {
					if selected, errPick := reservePick(manager, model, "", mixed); errPick != nil || selected.ID != accounts[1].ID {
						t.Fatalf("selected %v, %v; want %s", selected, errPick, accounts[1].ID)
					}
				}
			})
			t.Run(name+"/soft skipped while lower tier unreserved", func(t *testing.T) {
				manager, accounts, model := reserveTestManager(t, newSelector(), []reserveSpec{
					{priority: "10", mode: QuotaReserveModeSoft, used: 90},
					{priority: "0", mode: QuotaReserveModeSoft, used: 10},
				})
				for range 3 {
					if selected, errPick := reservePick(manager, model, "", mixed); errPick != nil || selected.ID != accounts[1].ID {
						t.Fatalf("selected %v, %v; want %s", selected, errPick, accounts[1].ID)
					}
				}
			})
			t.Run(name+"/soft pool used as last resort", func(t *testing.T) {
				manager, accounts, model := reserveTestManager(t, newSelector(), []reserveSpec{
					{mode: QuotaReserveModeHard, used: 95},
					{mode: QuotaReserveModeSoft, used: 90},
				})
				if selected, errPick := reservePick(manager, model, "", mixed); errPick != nil || selected.ID != accounts[1].ID {
					t.Fatalf("selected %v, %v; want %s", selected, errPick, accounts[1].ID)
				}
			})
			t.Run(name+"/all hard returns model cooldown", func(t *testing.T) {
				manager, _, model := reserveTestManager(t, newSelector(), []reserveSpec{
					{mode: QuotaReserveModeHard, used: 90, reset: 3 * time.Hour},
					{mode: QuotaReserveModeHard, used: 90, reset: time.Hour},
				})
				selected, errPick := reservePick(manager, model, "", mixed)
				assertReserveCooldown(t, selected, errPick, time.Hour)
			})
			t.Run(name+"/state untouched", func(t *testing.T) {
				manager, accounts, model := reserveTestManager(t, newSelector(), []reserveSpec{
					{mode: QuotaReserveModeHard, used: 90},
					{mode: QuotaReserveModeSoft, used: 90},
					{},
				})
				before := reserveStateSnapshot(manager, accounts)
				for range 3 {
					if _, errPick := reservePick(manager, model, "", mixed); errPick != nil {
						t.Fatal(errPick)
					}
				}
				if after := reserveStateSnapshot(manager, accounts); !reflect.DeepEqual(before, after) {
					t.Fatalf("selection mutated credential state:\nbefore %+v\nafter  %+v", before, after)
				}
			})
		}
	}
}

func TestQuotaReserveSoftPoolUsesStrategy(t *testing.T) {
	specs := []reserveSpec{
		{mode: QuotaReserveModeSoft, used: 90},
		{mode: QuotaReserveModeSoft, used: 90},
	}
	t.Run("round-robin rotates", func(t *testing.T) {
		manager, accounts, model := reserveTestManager(t, &RoundRobinSelector{}, specs)
		seen := map[string]int{}
		for range 4 {
			selected, errPick := reservePick(manager, model, "", false)
			if errPick != nil {
				t.Fatal(errPick)
			}
			seen[selected.ID]++
		}
		if seen[accounts[0].ID] != 2 || seen[accounts[1].ID] != 2 {
			t.Fatalf("round-robin over soft pool = %v", seen)
		}
	})
	t.Run("fill-first sticks", func(t *testing.T) {
		manager, accounts, model := reserveTestManager(t, &FillFirstSelector{}, specs)
		for range 3 {
			if selected, errPick := reservePick(manager, model, "", false); errPick != nil || selected.ID != accounts[0].ID {
				t.Fatalf("selected %v, %v; want %s", selected, errPick, accounts[0].ID)
			}
		}
	})
}

func TestQuotaReservePreferredAccountFallback(t *testing.T) {
	for _, mode := range []string{QuotaReserveModeHard, QuotaReserveModeSoft} {
		for _, affinity := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/affinity=%t", mode, affinity), func(t *testing.T) {
				var selector Selector = &FillFirstSelector{}
				if affinity {
					sessionSelector := NewSessionAffinitySelector(selector)
					t.Cleanup(sessionSelector.Stop)
					selector = sessionSelector
				}
				manager, accounts, model := reserveTestManager(t, selector, []reserveSpec{
					{mode: QuotaReserveModeSoft, used: 10},
					{mode: mode, used: 90},
				})
				setPreferredAccount(manager, "codex", accounts[1].Index)
				if selected, errPick := reservePick(manager, model, "new", false); errPick != nil || selected.ID != accounts[0].ID {
					t.Fatalf("selected %v, %v; want fallback %s", selected, errPick, accounts[0].ID)
				}
			})
		}
	}
	t.Run("soft preferred wins inside the pool", func(t *testing.T) {
		manager, accounts, model := reserveTestManager(t, &FillFirstSelector{}, []reserveSpec{
			{mode: QuotaReserveModeSoft, used: 90},
			{mode: QuotaReserveModeSoft, used: 90},
		})
		setPreferredAccount(manager, "codex", accounts[1].Index)
		if selected, errPick := reservePick(manager, model, "", false); errPick != nil || selected.ID != accounts[1].ID {
			t.Fatalf("selected %v, %v; want preferred %s", selected, errPick, accounts[1].ID)
		}
	})
}

func TestQuotaReserveWeightedIgnoresZeroWeightAlternatives(t *testing.T) {
	selectors := map[string]func() Selector{
		"weighted":          func() Selector { return &WeightedRoundRobinSelector{} },
		"affinity-weighted": func() Selector { return NewSessionAffinitySelector(&WeightedRoundRobinSelector{}) },
	}
	for name, newSelector := range selectors {
		for _, mixed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/mixed=%t/soft kept as last resort", name, mixed), func(t *testing.T) {
				selector := newSelector()
				if affinity, ok := selector.(*SessionAffinitySelector); ok {
					t.Cleanup(affinity.Stop)
				}
				manager, accounts, model := reserveTestManager(t, selector, []reserveSpec{
					{mode: QuotaReserveModeSoft, used: 90},
					{weight: "0"},
				})
				for _, session := range []string{"", "fresh"} {
					if selected, errPick := reservePick(manager, model, session, mixed); errPick != nil || selected.ID != accounts[0].ID {
						t.Fatalf("session %q selected %v, %v; want %s", session, selected, errPick, accounts[0].ID)
					}
				}
			})
			t.Run(fmt.Sprintf("%s/mixed=%t/hard returns model cooldown", name, mixed), func(t *testing.T) {
				selector := newSelector()
				if affinity, ok := selector.(*SessionAffinitySelector); ok {
					t.Cleanup(affinity.Stop)
				}
				manager, _, model := reserveTestManager(t, selector, []reserveSpec{
					{mode: QuotaReserveModeHard, used: 90},
					{weight: "0"},
				})
				selected, errPick := reservePick(manager, model, "", mixed)
				assertReserveCooldown(t, selected, errPick, time.Hour)
			})
		}
	}
}

func TestQuotaReserveSessionAffinityKeepsBoundSessions(t *testing.T) {
	for _, mode := range []string{QuotaReserveModeHard, QuotaReserveModeSoft} {
		for _, mixed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/mixed=%t", mode, mixed), func(t *testing.T) {
				selector := NewSessionAffinitySelector(&FillFirstSelector{})
				t.Cleanup(selector.Stop)
				manager, accounts, model := reserveTestManager(t, selector, []reserveSpec{
					{mode: mode, used: 10},
					{},
				})
				pick := func(session, want string) {
					t.Helper()
					if selected, errPick := reservePick(manager, model, session, mixed); errPick != nil || selected.ID != want {
						t.Fatalf("session %s selected %v, %v; want %s", session, selected, errPick, want)
					}
				}
				pick("bound", accounts[0].ID)
				manager.mu.Lock()
				manager.auths[accounts[0].ID].Quota = reserveQuota(time.Now().Add(-time.Second), 90, time.Hour)
				manager.mu.Unlock()
				pick("bound", accounts[0].ID)
				pick("fresh", accounts[1].ID)
				pick("bound", accounts[0].ID)
			})
		}
	}
	for _, mixed := range []bool{false, true} {
		t.Run(fmt.Sprintf("all hard keeps bound session and rejects new ones/mixed=%t", mixed), func(t *testing.T) {
			selector := NewSessionAffinitySelector(&RoundRobinSelector{})
			t.Cleanup(selector.Stop)
			manager, accounts, model := reserveTestManager(t, selector, []reserveSpec{{mode: QuotaReserveModeHard, used: 10}})
			if selected, errPick := reservePick(manager, model, "bound", mixed); errPick != nil || selected.ID != accounts[0].ID {
				t.Fatalf("selected %v, %v", selected, errPick)
			}
			manager.mu.Lock()
			manager.auths[accounts[0].ID].Quota = reserveQuota(time.Now().Add(-time.Second), 90, time.Hour)
			manager.mu.Unlock()
			if selected, errPick := reservePick(manager, model, "bound", mixed); errPick != nil || selected.ID != accounts[0].ID {
				t.Fatalf("bound session selected %v, %v", selected, errPick)
			}
			wantProvider := "codex"
			if mixed {
				// A mixed selection reports no single provider, matching the manager cooldown error.
				wantProvider = ""
			}
			for _, session := range []string{"fresh", ""} {
				selected, errPick := reservePick(manager, model, session, mixed)
				assertReserveCooldown(t, selected, errPick, time.Hour)
				var cooldownErr *modelCooldownError
				if errors.As(errPick, &cooldownErr) && cooldownErr.provider != wantProvider {
					t.Fatalf("session %q cooldown provider = %q, want %q", session, cooldownErr.provider, wantProvider)
				}
			}
		})
	}
}

func TestQuotaReserveSelectorDirectAvailability(t *testing.T) {
	now := time.Now()
	observed := now.Add(-time.Minute)
	reserved := reserveSpecAuth("a-reserved", reserveSpec{priority: "10", mode: QuotaReserveModeHard, used: 90}, observed)
	free := reserveSpecAuth("b-free", reserveSpec{priority: "0"}, observed)
	for _, newSelector := range reserveSelectors() {
		selector := newSelector()
		t.Run(selectorName(selector), func(t *testing.T) {
			selected, errPick := selector.Pick(context.Background(), "codex", "", cliproxyexecutor.Options{}, []*Auth{reserved, free})
			if errPick != nil || selected.ID != free.ID {
				t.Fatalf("selected %v, %v; want %s", selected, errPick, free.ID)
			}
			selected, errPick = selector.Pick(context.Background(), "codex", "", cliproxyexecutor.Options{}, []*Auth{reserved})
			assertReserveCooldown(t, selected, errPick, time.Hour)
		})
	}
}

func TestQuotaReservePinnedAuthIgnoresReserve(t *testing.T) {
	newSelectors := append(reserveSelectors(), func() Selector {
		return NewSessionAffinitySelector(&RoundRobinSelector{})
	})
	for _, newSelector := range newSelectors {
		for _, mixed := range []bool{false, true} {
			selector := newSelector()
			if sessionSelector, ok := selector.(*SessionAffinitySelector); ok {
				t.Cleanup(sessionSelector.Stop)
			}
			t.Run(fmt.Sprintf("%s/mixed=%t", selectorName(selector), mixed), func(t *testing.T) {
				manager, accounts, model := reserveTestManager(t, selector, []reserveSpec{
					{mode: QuotaReserveModeHard, used: 90},
					{},
				})
				opts := cliproxyexecutor.Options{Metadata: map[string]any{
					cliproxyexecutor.PinnedAuthMetadataKey:       accounts[0].ID,
					cliproxyexecutor.DerivedSessionIDMetadataKey: "pinned-session",
				}}
				var selected *Auth
				var errPick error
				if mixed {
					selected, _, _, errPick = manager.pickNextMixed(context.Background(), []string{"codex"}, model, opts, nil)
				} else {
					selected, _, errPick = manager.pickNext(context.Background(), "codex", model, opts, nil)
				}
				if errPick != nil || selected == nil || selected.ID != accounts[0].ID {
					t.Fatalf("pinned selection = %v, %v; want %s", selected, errPick, accounts[0].ID)
				}
			})
		}
	}
}

func TestQuotaReservePluginSchedulerDelegatedBuiltinHonorsReserve(t *testing.T) {
	for _, delegate := range []string{pluginapi.SchedulerBuiltinRoundRobin, pluginapi.SchedulerBuiltinFillFirst} {
		t.Run(delegate, func(t *testing.T) {
			manager, accounts, model := reserveTestManager(t, &RoundRobinSelector{}, []reserveSpec{
				{mode: QuotaReserveModeHard, used: 90},
				{},
			})
			manager.SetPluginScheduler(&fakePluginScheduler{
				resp:    pluginapi.SchedulerPickResponse{Handled: true, DelegateBuiltin: delegate},
				handled: true,
			})
			for range 3 {
				if selected, errPick := reservePick(manager, model, "", false); errPick != nil || selected.ID != accounts[1].ID {
					t.Fatalf("selected %v, %v; want %s", selected, errPick, accounts[1].ID)
				}
			}
		})
	}
}

func TestQuotaReserveRetryWaitsForHardReserve(t *testing.T) {
	manager, accounts, model := reserveTestManager(t, &RoundRobinSelector{}, []reserveSpec{
		{mode: QuotaReserveModeHard, used: 90, reset: time.Hour},
	})
	wait, found := manager.closestCooldownWait([]string{"codex"}, model, 0, authSelectionEligibility{}, "", 3)
	if !found || wait < 55*time.Minute || wait > time.Hour {
		t.Fatalf("closestCooldownWait = %s, %t; want about 1h", wait, found)
	}
	wait, found = manager.closestCooldownWait([]string{"codex"}, model, 0, authSelectionEligibility{}, accounts[0].ID, 3)
	if !found || wait != 0 {
		t.Fatalf("pinned closestCooldownWait = %s, %t; want immediate retry", wait, found)
	}
	// A session bound to the held auth was served in the failed round, so a 5xx retries at once.
	attempted := map[string]struct{}{accounts[0].ID: {}}
	wait, found = manager.closestCooldownWaitWithAttempted([]string{"codex"}, model, 0, authSelectionEligibility{}, "", 3, http.StatusBadGateway, attempted)
	if !found || wait != 0 {
		t.Fatalf("bound closestCooldownWait = %s, %t; want immediate retry", wait, found)
	}
}

func TestQuotaReserveCooldownMixesWithRealCooldown(t *testing.T) {
	now := time.Now()
	observed := now.Add(-time.Minute)
	reserved := reserveSpecAuth("a-reserved", reserveSpec{mode: QuotaReserveModeHard, used: 90, reset: time.Hour}, observed)
	for _, tt := range []struct {
		name      string
		cooldown  time.Duration
		wantReset time.Duration
	}{
		{name: "cooldown recovers first", cooldown: 10 * time.Minute, wantReset: 10 * time.Minute},
		{name: "reserve recovers first", cooldown: 3 * time.Hour, wantReset: time.Hour},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cooling := &Auth{ID: "b-cooling", Provider: "codex", Status: StatusActive, Quota: QuotaState{
				Exceeded: true, Reason: "credential_quota", NextRecoverAt: now.Add(tt.cooldown),
			}}
			selected, errPick := (&RoundRobinSelector{}).Pick(context.Background(), "codex", "", cliproxyexecutor.Options{}, []*Auth{reserved, cooling})
			assertReserveCooldown(t, selected, errPick, tt.wantReset)
		})
	}
}

func TestQuotaReserveSessionAffinityCooldownMixesWithRealCooldown(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		for _, session := range []string{"", "reserve-cooldown-session"} {
			t.Run(fmt.Sprintf("mixed=%t/session=%q", mixed, session), func(t *testing.T) {
				manager, accounts, model := reserveTestManager(t, NewSessionAffinitySelector(&RoundRobinSelector{}), []reserveSpec{
					{mode: QuotaReserveModeHard, used: 90, reset: 3 * time.Hour},
					{},
				})
				manager.mu.Lock()
				manager.auths[accounts[1].ID].Quota = QuotaState{
					Exceeded: true, Reason: "credential_quota", NextRecoverAt: time.Now().Add(10 * time.Minute),
				}
				manager.mu.Unlock()
				selected, errPick := reservePick(manager, model, session, mixed)
				assertReserveCooldown(t, selected, errPick, 10*time.Minute)
			})
		}
	}
}

// coolReserveAuth adds a credential-wide quota cooldown to an auth, keeping its window signals.
func coolReserveAuth(auth *Auth, recoverAt time.Time) {
	auth.Quota.Exceeded = true
	auth.Quota.Reason = "credential_quota"
	auth.Quota.NextRecoverAt = recoverAt
}

func TestQuotaReserveCoolingCredentialRecoversAtLaterDeadline(t *testing.T) {
	now := time.Now()
	observed := now.Add(-time.Minute)
	for _, tt := range []struct {
		name      string
		cooldown  time.Duration
		other     bool
		wantReset time.Duration
	}{
		{name: "reserve outlasts cooldown", cooldown: 10 * time.Minute, wantReset: time.Hour},
		{name: "cooldown outlasts reserve", cooldown: 3 * time.Hour, wantReset: 3 * time.Hour},
		{name: "other reserve recovers first", cooldown: 10 * time.Minute, other: true, wantReset: 30 * time.Minute},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cooling := reserveSpecAuth("a-cooling", reserveSpec{mode: QuotaReserveModeHard, used: 90, reset: time.Hour}, observed)
			coolReserveAuth(cooling, now.Add(tt.cooldown))
			auths := []*Auth{cooling}
			if tt.other {
				auths = append(auths, reserveSpecAuth("b-reserved", reserveSpec{mode: QuotaReserveModeHard, used: 90, reset: 30 * time.Minute}, observed))
			}
			selected, errPick := (&RoundRobinSelector{}).Pick(context.Background(), "codex", "", cliproxyexecutor.Options{}, auths)
			assertReserveCooldown(t, selected, errPick, tt.wantReset)
		})
	}
}

func TestQuotaReserveManagerCoolingCredentialRecoversAtLaterDeadline(t *testing.T) {
	affinity := func() Selector { return NewSessionAffinitySelector(&RoundRobinSelector{}) }
	for _, tt := range []struct {
		name      string
		selector  func() Selector
		bound     bool
		wantReset time.Duration
	}{
		{name: "round-robin", selector: func() Selector { return &RoundRobinSelector{} }, wantReset: time.Hour},
		{name: "affinity/new session", selector: affinity, wantReset: time.Hour},
		// A bound session may return to its credential once the cooldown ends, so it reports
		// the reserve-free recovery.
		{name: "affinity/bound session", selector: affinity, bound: true, wantReset: 10 * time.Minute},
	} {
		for _, mixed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/mixed=%t", tt.name, mixed), func(t *testing.T) {
				selector := tt.selector()
				if affinitySelector, ok := selector.(*SessionAffinitySelector); ok {
					t.Cleanup(affinitySelector.Stop)
				}
				manager, accounts, model := reserveTestManager(t, selector, []reserveSpec{
					{mode: QuotaReserveModeHard, used: 10, reset: time.Hour},
				})
				const session = "reserve-cooling-session"
				if tt.bound {
					if selected, errPick := reservePick(manager, model, session, mixed); errPick != nil || selected.ID != accounts[0].ID {
						t.Fatalf("binding pick selected %v, %v", selected, errPick)
					}
				}
				manager.mu.Lock()
				held := manager.auths[accounts[0].ID]
				held.Quota = reserveQuota(time.Now().Add(-time.Minute), 90, time.Hour)
				coolReserveAuth(held, time.Now().Add(10*time.Minute))
				manager.mu.Unlock()
				selected, errPick := reservePick(manager, model, session, mixed)
				assertReserveCooldown(t, selected, errPick, tt.wantReset)

				wait, found := manager.closestCooldownWait([]string{"codex"}, model, 0, authSelectionEligibility{}, "", 3)
				if !found || wait < 55*time.Minute || wait > time.Hour {
					t.Fatalf("closestCooldownWait = %s, %t; want about 1h", wait, found)
				}
			})
		}
	}
}

func TestQuotaReserveBoundSessionExemptsOnlyBoundCredential(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		t.Run(fmt.Sprintf("mixed=%t", mixed), func(t *testing.T) {
			selector := NewSessionAffinitySelector(&FillFirstSelector{})
			t.Cleanup(selector.Stop)
			manager, accounts, model := reserveTestManager(t, selector, []reserveSpec{
				{mode: QuotaReserveModeHard, used: 10, reset: time.Hour},
				{mode: QuotaReserveModeHard, used: 10, reset: time.Hour},
			})
			const session = "reserve-bound-session"
			if selected, errPick := reservePick(manager, model, session, mixed); errPick != nil || selected.ID != accounts[0].ID {
				t.Fatalf("binding pick selected %v, %v", selected, errPick)
			}
			manager.mu.Lock()
			for i, cooldown := range []time.Duration{30 * time.Minute, 10 * time.Minute} {
				held := manager.auths[accounts[i].ID]
				held.Quota = reserveQuota(time.Now().Add(-time.Minute), 90, time.Hour)
				coolReserveAuth(held, time.Now().Add(cooldown))
			}
			manager.mu.Unlock()
			// The bound credential returns after its cooldown, while the other one stays
			// hard-reserved for the session after its shorter cooldown.
			selected, errPick := reservePick(manager, model, session, mixed)
			assertReserveCooldown(t, selected, errPick, 30*time.Minute)
			selected, errPick = reservePick(manager, model, "fresh", mixed)
			assertReserveCooldown(t, selected, errPick, time.Hour)
		})
	}
}

// A request that reads no binding makes a new selection, so an old binding of its
// session does not exempt that credential from the hard reserve in the reported
// recovery: every credential waits for its reserve. A profile with session
// affinity off reads no binding, and neither does a token count, which Pick serves
// as a new selection. The same session as a generation still waits only for its
// bound credential.
func TestQuotaReserveUnboundRequestIgnoresBoundCredential(t *testing.T) {
	stickyOff := withRoutingProfile(context.Background(), &routingProfile{keyHash: "sticky-off", fromKey: true, sticky: false})
	for _, tc := range []struct {
		name  string
		ctx   context.Context
		count bool
	}{
		{name: "sticky off", ctx: stickyOff},
		{name: "token count", ctx: context.Background(), count: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selector := NewSessionAffinitySelector(&FillFirstSelector{})
			t.Cleanup(selector.Stop)
			manager, accounts, model := reserveTestManager(t, selector, []reserveSpec{
				{mode: QuotaReserveModeHard, used: 10, reset: time.Hour},
				{mode: QuotaReserveModeHard, used: 10, reset: time.Hour},
			})
			const session = "reserve-unbound-request-session"
			if selected, errPick := reservePick(manager, model, session, false); errPick != nil || selected.ID != accounts[0].ID {
				t.Fatalf("binding pick selected %v, %v", selected, errPick)
			}
			manager.mu.Lock()
			for i, cooldown := range []time.Duration{30 * time.Minute, 10 * time.Minute} {
				held := manager.auths[accounts[i].ID]
				held.Quota = reserveQuota(time.Now().Add(-time.Minute), 90, time.Hour)
				coolReserveAuth(held, time.Now().Add(cooldown))
			}
			manager.mu.Unlock()
			opts := cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.DerivedSessionIDMetadataKey: session}}
			if tc.count {
				opts.Metadata[countTokensOperationMetadataKey] = true
			}
			selected, _, errPick := manager.pickNext(tc.ctx, "codex", model, opts, nil)
			assertReserveCooldown(t, selected, errPick, time.Hour)
			if bound := boundCandidateOf(t, selector, tc.ctx, "codex", model, opts, accounts); bound != nil {
				t.Fatalf("boundCandidate = %s, want none", bound.ID)
			}
			selected, errPick = reservePick(manager, model, session, false)
			assertReserveCooldown(t, selected, errPick, 30*time.Minute)
		})
	}
}

// A 502/503 keeps its Retry-After when the only sibling of the failed credential is
// under a hard reserve: a new selection cannot reach the sibling, so it is no healthy
// alternative. An unreserved sibling still suppresses the hint.
func TestOverloadRetryAfterIgnoresHardReservedSibling(t *testing.T) {
	upstreamErr := newIssue8789Upstream502(361 * time.Second)
	for _, tc := range []struct {
		name         string
		sibling      reserveSpec
		wantSuppress bool
	}{
		{name: "hard-reserved sibling", sibling: reserveSpec{mode: QuotaReserveModeHard, used: 90, reset: time.Hour}},
		{name: "soft-reserved sibling", sibling: reserveSpec{mode: QuotaReserveModeSoft, used: 90, reset: time.Hour}, wantSuppress: true},
		{name: "unreserved sibling", sibling: reserveSpec{}, wantSuppress: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager, accounts, model := reserveTestManager(t, &RoundRobinSelector{}, []reserveSpec{{}, tc.sibling})
			failed := accounts[0].ID
			now := time.Now()
			midStream := manager.annotateMidStreamOverloadRetryAfterAt(context.Background(), []string{"codex"}, model, cliproxyexecutor.Options{}, failed, upstreamErr, now)
			terminal := manager.annotatePoolCooldownTerminalErrorWithAttemptedAt(context.Background(), []string{"codex"}, model, cliproxyexecutor.Options{}, upstreamErr, time.Time{}, map[string]struct{}{failed: {}}, now)
			for name, got := range map[string]error{"mid-stream": midStream, "terminal": terminal} {
				// A pool error without a deadline suppresses the failed credential's hint.
				var pooled *poolRetryAfterError
				suppressed := errors.As(got, &pooled) && pooled.deadline.IsZero()
				if suppressed != tc.wantSuppress {
					t.Fatalf("%s Retry-After suppressed = %t, want %t (error %T %v)", name, suppressed, tc.wantSuppress, got, got)
				}
			}
		})
	}
}

func TestQuotaReserveBoundCandidateFollowsPickLookupOrder(t *testing.T) {
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	t.Cleanup(selector.Stop)
	const model = "quota-reserve-model"
	parent, child := &Auth{ID: "parent-auth"}, &Auth{ID: "child-auth"}
	auths := []*Auth{parent, child}
	opts := cliproxyexecutor.Options{
		OriginalRequest: []byte(`{"sessionId":"claw-c-1","forkSource":{"sessionId":"claw-p-1"}}`),
		Metadata:        map[string]any{},
	}
	key := func(sessionID string) string {
		return "codex::" + cliproxysession.BoundSessionIdentity(sessionID) + "::" + canonicalModelKey(model)
	}
	if bound := boundCandidateOf(t, selector, context.Background(), "codex", model, opts, auths); bound != nil {
		t.Fatalf("unbound session resolved to %s", bound.ID)
	}
	selector.cache.Set(key("session:claw-p-1"), parent.ID)
	if bound := boundCandidateOf(t, selector, context.Background(), "codex", model, opts, auths); bound != parent {
		t.Fatalf("fork without own binding resolved to %v, want parent binding", bound)
	}
	// Pick reselects when the fork's own binding is not a candidate, so the parent binding
	// no longer applies.
	selector.cache.Set(key("session:claw-c-1"), "excluded-auth")
	if bound := boundCandidateOf(t, selector, context.Background(), "codex", model, opts, auths); bound != nil {
		t.Fatalf("fork bound outside candidates resolved to %s", bound.ID)
	}
	selector.cache.Set(key("session:claw-c-1"), child.ID)
	if bound := boundCandidateOf(t, selector, context.Background(), "codex", model, opts, auths); bound != child {
		t.Fatalf("fork binding resolved to %v, want %s", bound, child.ID)
	}
}

// boundCandidate follows Pick through a bound explicit session alias (a new session
// header with an already-bound labels.cascade_id) and through the Antigravity latest
// selection of another model, so the reported recovery waits only for the
// credential Pick reuses.
func TestQuotaReserveBoundCandidateFollowsAliasesAndLatestSelection(t *testing.T) {
	const model = "quota-reserve-alias-model"
	t.Run("alias", func(t *testing.T) {
		selector := NewSessionAffinitySelector(&RoundRobinSelector{})
		t.Cleanup(selector.Stop)
		bound, other := &Auth{ID: "alias-bound"}, &Auth{ID: "alias-other"}
		opts := cliproxyexecutor.Options{
			Headers:         http.Header{"X-Session-Id": {"alias-new-session"}},
			OriginalRequest: []byte(`{"labels":{"cascade_id":"alias-cascade-1"}}`),
			Metadata:        map[string]any{},
		}
		primaryID, _, aliasIDs := extractExplicitSessionIDsWithAliases(opts.Headers, opts.OriginalRequest, maps.Clone(opts.Metadata))
		if primaryID == "" || len(aliasIDs) == 0 {
			t.Fatalf("request has session %q and aliases %v; want both", primaryID, aliasIDs)
		}
		selector.cache.Set(sessionAffinityCacheKey("codex", cliproxysession.BoundSessionIdentity(aliasIDs[0]), canonicalModelKey(model), ""), bound.ID)
		if got := boundCandidateOf(t, selector, context.Background(), "codex", model, opts, []*Auth{other, bound}); got != bound {
			t.Fatalf("boundCandidate = %v, want the alias binding %s", got, bound.ID)
		}
		if picked, errPick := selector.Pick(context.Background(), "codex", model, opts, []*Auth{other, bound}); errPick != nil || picked != bound {
			t.Fatalf("Pick() = %v, %v; want %s", picked, errPick, bound.ID)
		}
	})
	t.Run("antigravity latest selection", func(t *testing.T) {
		selector := NewSessionAffinitySelector(&RoundRobinSelector{})
		t.Cleanup(selector.Stop)
		bound := &Auth{ID: "latest-bound", Provider: "antigravity"}
		other := &Auth{ID: "latest-other", Provider: "antigravity"}
		opts := cliproxyexecutor.Options{Headers: http.Header{"X-Session-Id": {"latest-session"}}, Metadata: map[string]any{}}
		id, _, _ := extractExplicitSessionIDsWithAliases(opts.Headers, nil, nil)
		id = cliproxysession.BoundSessionIdentity(id)
		key := sessionAffinityCacheKey("antigravity", id, "another-model", "")
		selector.cache.setSessionAliasesPreserveForeignOwners(bound.ID, "antigravity", id, key, false, []string{key}, nil, "")
		if got := boundCandidateOf(t, selector, context.Background(), "antigravity", model, opts, []*Auth{other, bound}); got != bound {
			t.Fatalf("boundCandidate = %v, want the latest selection %s", got, bound.ID)
		}
		if picked, errPick := selector.Pick(context.Background(), "antigravity", model, opts, []*Auth{other, bound}); errPick != nil || picked != bound {
			t.Fatalf("Pick() = %v, %v; want %s", picked, errPick, bound.ID)
		}
	})
}

// recoveryBoundID returns the credential that serves the session through its binding
// when the fully blocked pool auths first serves it again (replaySessionRecovery), or ""
// when a new selection does, with the moment it does, relative to now.
func recoveryBoundID(manager *Manager, selector *SessionAffinitySelector, auths []*Auth, provider, model string, opts cliproxyexecutor.Options, now time.Time) (string, time.Duration) {
	manager.mu.RLock()
	recoveries := manager.poolRecoveriesLocked(context.Background(), auths, model, opts.Headers, now, true)
	manager.mu.RUnlock()
	at, bound, _ := replaySessionRecovery(context.Background(), selector, recoveries, provider, model, opts, now, false)
	var after time.Duration
	if !at.IsZero() {
		after = at.Sub(now)
	}
	if bound == nil {
		return "", after
	}
	return bound.ID, after
}

// boundCandidateOf returns the bound candidate of a route on which every credential is
// available.
func boundCandidateOf(t *testing.T, selector *SessionAffinitySelector, ctx context.Context, provider, model string, opts cliproxyexecutor.Options, auths []*Auth) *Auth {
	t.Helper()
	return selector.boundCandidateFor(ctx, provider, model, opts, auths)
}

// On a mixed route, Pick consults a session's Antigravity latest selection only while
// an Antigravity credential is available. So a fully blocked pool serves the session
// again when the session's exact-model binding recovers, if that credential recovers
// before every Antigravity credential, and otherwise when the latest selection's
// credential does. The Claude credential stays hard-reserved for new selections, but
// an Antigravity credential carries no reserve, so when another one recovers first, it
// serves the session as a new selection, the latest selection being unavailable and
// holding nothing. Under weighted round-robin, Pick drops a zero-weight credential
// before that check, so its recovery does not count.
func TestQuotaReserveBoundRecoveryFollowsAntigravityAvailability(t *testing.T) {
	const model, otherModel = "quota-reserve-mixed-model", "quota-reserve-other-model"
	for _, tc := range []struct {
		name                 string
		claude, bound, other time.Duration
		zeroWeightOther      bool
		wantBound            string
		wantAfter            time.Duration
	}{
		{name: "exact binding recovers first", claude: 5 * time.Minute, bound: time.Hour, other: time.Hour, wantBound: "claude", wantAfter: 5 * time.Minute},
		{name: "another antigravity credential recovers first", claude: 5 * time.Minute, bound: time.Hour, other: 2 * time.Minute, wantAfter: 2 * time.Minute},
		{name: "zero-weight antigravity credential recovers first", claude: 5 * time.Minute, bound: time.Hour, other: 2 * time.Minute, zeroWeightOther: true, wantBound: "claude", wantAfter: 5 * time.Minute},
		{name: "latest selection recovers first", claude: 30 * time.Minute, bound: 10 * time.Minute, other: time.Hour, wantBound: "ag-bound", wantAfter: 10 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var fallback Selector = &RoundRobinSelector{}
			if tc.zeroWeightOther {
				fallback = &WeightedRoundRobinSelector{}
			}
			selector := NewSessionAffinitySelector(fallback)
			t.Cleanup(selector.Stop)
			manager := NewManager(nil, selector, nil)
			now := time.Now()
			newAuth := func(id, provider string, cooldown time.Duration) *Auth {
				auth := reserveSpecAuth(id, reserveSpec{mode: QuotaReserveModeHard, used: 90, reset: 3 * time.Hour}, now.Add(-time.Minute))
				auth.Provider = provider
				coolReserveAuth(auth, now.Add(cooldown))
				return auth
			}
			claude := newAuth("claude", "claude", tc.claude)
			bound := newAuth("ag-bound", "antigravity", tc.bound)
			other := newAuth("ag-other", "antigravity", tc.other)
			if tc.zeroWeightOther {
				other.Attributes[AttributeWeight] = "0"
			}
			auths := []*Auth{claude, bound, other}

			headers := http.Header{"X-Session-Id": {"mixed-recovery-session"}}
			id, _, _ := extractExplicitSessionIDsWithAliases(headers, nil, nil)
			id = cliproxysession.BoundSessionIdentity(id)
			if id == "" {
				t.Fatal("test request did not provide an explicit session")
			}
			// The session's binding of this model is on Claude, and its later
			// Antigravity selection, made for another model, on ag-bound.
			bindSession := func(selector *SessionAffinitySelector) {
				exactKey := sessionAffinityCacheKey("mixed", id, model, "")
				selector.cache.setSessionAliasesPreserveForeignOwners(claude.ID, "claude", id, exactKey, false, []string{exactKey}, nil, "")
				agKey := sessionAffinityCacheKey("antigravity", id, otherModel, "")
				selector.cache.setSessionAliasesPreserveForeignOwners(bound.ID, "antigravity", id, agKey, false, []string{agKey}, nil, "")
				selector.cache.Set(exactKey, claude.ID)
			}
			bindSession(selector)
			opts := cliproxyexecutor.Options{Headers: headers, Metadata: map[string]any{}}
			if got := selector.boundCandidateFor(context.Background(), "mixed", model, opts, []*Auth{claude}); got != claude {
				t.Fatalf("boundCandidateFor(claude) = %v, want %s", got, claude.ID)
			}
			if got := selector.boundCandidateFor(context.Background(), "mixed", model, opts, auths); got != bound {
				t.Fatalf("boundCandidateFor(all) = %v, want %s", got, bound.ID)
			}
			if got, after := recoveryBoundID(manager, selector, auths, "mixed", model, opts, now); got != tc.wantBound || after != tc.wantAfter {
				t.Fatalf("recovery serves the session after %s on binding %q, want after %s on %q", after, got, tc.wantAfter, tc.wantBound)
			}

			// Pick agrees (it rebinds, so it runs last): Claude alone resolves through the
			// exact binding, and with an Antigravity credential available the latest
			// selection wins.
			active := func(auth *Auth) *Auth {
				clone := auth.Clone()
				clone.Quota = QuotaState{}
				return clone
			}
			if picked, errPick := selector.Pick(context.Background(), "mixed", model, opts, []*Auth{active(claude)}); errPick != nil || picked.ID != claude.ID {
				t.Fatalf("Pick(claude) = %v, %v; want %s", picked, errPick, claude.ID)
			}
			if tc.zeroWeightOther {
				// The zero-weight credential does not make Pick read the latest selection.
				if picked, errPick := selector.Pick(context.Background(), "mixed", model, opts, []*Auth{active(claude), active(other)}); errPick != nil || picked.ID != claude.ID {
					t.Fatalf("Pick(claude, zero-weight ag-other) = %v, %v; want %s", picked, errPick, claude.ID)
				}
			}
			if picked, errPick := selector.Pick(context.Background(), "mixed", model, opts, []*Auth{active(claude), active(bound)}); errPick != nil || picked.ID != bound.ID {
				t.Fatalf("Pick(claude, ag-bound) = %v, %v; want %s", picked, errPick, bound.ID)
			}
			if tc.wantBound == "" {
				// The recovered sibling keeps its quota observation, but Antigravity has
				// no reserve, so it serves the session as a new selection. The Picks above
				// moved the session, so this one starts from the original bindings.
				fresh := NewSessionAffinitySelector(&RoundRobinSelector{})
				t.Cleanup(fresh.Stop)
				bindSession(fresh)
				recovered := other.Clone()
				recovered.Quota.Exceeded = false
				if picked, errPick := fresh.Pick(context.Background(), "mixed", model, opts, []*Auth{recovered}); errPick != nil || picked.ID != other.ID {
					t.Fatalf("Pick(ag-other) = %v, %v; want %s", picked, errPick, other.ID)
				}
			}
		})
	}
}

// After a model switch, Pick recovers an LCP conversation on a mixed route from the
// Antigravity namespace, which spans models, once an Antigravity credential is among its
// candidates. So the recovery of a fully blocked pool waits for the cooldown of that
// binding's credential, not for its hard reserve.
func TestQuotaReserveBoundRecoveryFollowsAntigravityLCPNamespace(t *testing.T) {
	const model, otherModel = "quota-reserve-lcp-model", "quota-reserve-lcp-other-model"
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	now := time.Now()
	newAuth := func(id, provider string, cooldown time.Duration) *Auth {
		auth := reserveSpecAuth(id, reserveSpec{mode: QuotaReserveModeHard, used: 90, reset: 3 * time.Hour}, now.Add(-time.Minute))
		auth.Provider = provider
		coolReserveAuth(auth, now.Add(cooldown))
		return auth
	}
	claude := newAuth("lcp-claude", "claude", 30*time.Minute)
	bound := newAuth("lcp-ag-bound", "antigravity", 5*time.Minute)
	auths := []*Auth{claude, bound}
	active := func(auth *Auth) *Auth {
		clone := auth.Clone()
		clone.Quota = QuotaState{}
		return clone
	}
	scope := cliproxysession.CallerScope("lcp-recovery-client-key")
	request := []byte(`{"messages":[{"role":"system","content":"lcp-recovery-sys"},{"role":"user","content":"lcp-recovery-user"}]}`)
	options := func() cliproxyexecutor.Options {
		return cliproxyexecutor.Options{OriginalRequest: request, Metadata: map[string]any{cliproxyexecutor.CallerScopeMetadataKey: scope}}
	}
	// The conversation was served by Antigravity under another model.
	if picked, errPick := selector.Pick(context.Background(), "antigravity", otherModel, options(), []*Auth{active(bound)}); errPick != nil || picked.ID != bound.ID {
		t.Fatalf("Antigravity LCP Pick() = %v, %v; want %s", picked, errPick, bound.ID)
	}
	for _, tc := range []struct {
		available []*Auth
		want      *Auth
	}{{[]*Auth{claude}, nil}, {[]*Auth{bound}, bound}, {auths, bound}} {
		if got := selector.boundCandidateFor(context.Background(), "mixed", model, options(), tc.available); got != tc.want {
			t.Fatalf("boundCandidateFor(%v) = %v, want %v", tc.available, got, tc.want)
		}
	}
	if got, _ := recoveryBoundID(manager, selector, auths, "mixed", model, options(), now); got != bound.ID {
		t.Fatalf("recovery serves the binding on %q, want %q", got, bound.ID)
	}
	// Pick agrees: with the Antigravity credential available, the mixed route recovers
	// the conversation from the Antigravity namespace.
	if picked, errPick := selector.Pick(context.Background(), "mixed", model, options(), []*Auth{active(claude), active(bound)}); errPick != nil || picked.ID != bound.ID {
		t.Fatalf("mixed LCP Pick() = %v, %v; want %s", picked, errPick, bound.ID)
	}
}

// With rebind-on-models configured, a mixed route reads an LCP conversation from the
// mixed namespace first, but Pick picks its namespaces by its candidates: with only
// Antigravity credentials available it reads the Antigravity exact-model namespace
// alone. So when the conversation's mixed binding is on Claude and its Antigravity one
// on another credential, the recovery of a fully blocked pool waits for the cooldown of
// whichever of the two recovers first; the other waits for its hard reserve.
func TestQuotaReserveBoundRecoveryFollowsLCPNamespaceOfRecoveredCredentials(t *testing.T) {
	const model = "quota-reserve-lcp-exact-model"
	for _, tc := range []struct {
		name          string
		claude, agent time.Duration
		wantExempt    string
	}{
		{name: "antigravity recovers first", claude: 30 * time.Minute, agent: 5 * time.Minute, wantExempt: "lcp-exact-ag"},
		{name: "claude recovers first", claude: 5 * time.Minute, agent: 30 * time.Minute, wantExempt: "lcp-exact-claude"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selector := NewSessionAffinitySelector(&RoundRobinSelector{})
			t.Cleanup(selector.Stop)
			selector.SetRebindOnModels([]string{"quota-reserve-lcp-unrelated-model"})
			manager := NewManager(nil, selector, nil)
			now := time.Now()
			newAuth := func(id, provider string, cooldown time.Duration) *Auth {
				auth := reserveSpecAuth(id, reserveSpec{mode: QuotaReserveModeHard, used: 90, reset: 3 * time.Hour}, now.Add(-time.Minute))
				auth.Provider = provider
				coolReserveAuth(auth, now.Add(cooldown))
				return auth
			}
			claude := newAuth("lcp-exact-claude", "claude", tc.claude)
			agent := newAuth("lcp-exact-ag", "antigravity", tc.agent)
			auths := []*Auth{claude, agent}
			active := func(auth *Auth) *Auth {
				clone := auth.Clone()
				clone.Quota = QuotaState{}
				return clone
			}
			scope := cliproxysession.CallerScope("lcp-exact-client-key")
			request := []byte(`{"messages":[{"role":"system","content":"lcp-exact-sys"},{"role":"user","content":"lcp-exact-user"}]}`)
			options := func() cliproxyexecutor.Options {
				return cliproxyexecutor.Options{OriginalRequest: request, Metadata: map[string]any{cliproxyexecutor.CallerScopeMetadataKey: scope}}
			}
			// The conversation is bound on Antigravity, and on Claude in the mixed namespace.
			for _, auth := range []*Auth{agent, claude} {
				provider := "antigravity"
				if auth == claude {
					provider = "mixed"
				}
				if picked, errPick := selector.Pick(context.Background(), provider, model, options(), []*Auth{active(auth)}); errPick != nil || picked.ID != auth.ID {
					t.Fatalf("%s LCP Pick() = %v, %v; want %s", provider, picked, errPick, auth.ID)
				}
			}
			for _, view := range []struct {
				available []*Auth
				want      *Auth
			}{{[]*Auth{claude}, claude}, {[]*Auth{agent}, agent}, {auths, claude}} {
				if got := selector.boundCandidateFor(context.Background(), "mixed", model, options(), view.available); got != view.want {
					t.Fatalf("boundCandidateFor(%v) = %v, want %v", view.available, got, view.want)
				}
			}
			if got, _ := recoveryBoundID(manager, selector, auths, "mixed", model, options(), now); got != tc.wantExempt {
				t.Fatalf("recovery serves the binding on %q, want %q", got, tc.wantExempt)
			}
			// Pick agrees: with only the Antigravity credential available, the mixed route
			// serves the conversation on its Antigravity binding.
			if picked, errPick := selector.Pick(context.Background(), "mixed", model, options(), []*Auth{active(agent)}); errPick != nil || picked.ID != agent.ID {
				t.Fatalf("mixed LCP Pick(antigravity) = %v, %v; want %s", picked, errPick, agent.ID)
			}
		})
	}
}

// A guardian subagent inherits its parent's latest credential, also one selected for
// another model, so the recovery of a fully blocked pool waits for that credential's
// cooldown, not its hard reserve: Pick serves the guardian there once it recovers. An
// ordinary subagent stays model-scoped, so every credential waits for its reserve.
func TestQuotaReserveBoundRecoveryFollowsGuardianParent(t *testing.T) {
	const parentModel, reviewModel = "quota-reserve-parent-model", "quota-reserve-review-model"
	enabled := true
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: &FillFirstSelector{}, TTL: time.Hour, SubagentAffinity: &enabled})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	now := time.Now()
	newAuth := func(id string, cooldown time.Duration) *Auth {
		auth := reserveSpecAuth(id, reserveSpec{mode: QuotaReserveModeHard, used: 90, reset: 3 * time.Hour}, now.Add(-time.Minute))
		coolReserveAuth(auth, now.Add(cooldown))
		return auth
	}
	other := newAuth("guardian-recovery-other", 30*time.Minute)
	parent := newAuth("guardian-recovery-parent", 5*time.Minute)
	auths := []*Auth{other, parent}
	active := func(auth *Auth) *Auth {
		clone := auth.Clone()
		clone.Quota = QuotaState{}
		return clone
	}
	parentOpts := cliproxyexecutor.Options{Headers: http.Header{"Session_id": {"guardian-recovery-main"}}, Metadata: map[string]any{}}
	if picked, errPick := selector.Pick(context.Background(), "codex", parentModel, parentOpts, []*Auth{active(parent)}); errPick != nil || picked.ID != parent.ID {
		t.Fatalf("parent Pick() = %v, %v; want %s", picked, errPick, parent.ID)
	}
	exempt := func(opts cliproxyexecutor.Options) []string {
		if id, _ := recoveryBoundID(manager, selector, auths, "codex", reviewModel, opts, now); id != "" {
			return []string{id}
		}
		return nil
	}
	ordinary := guardianTestOptions("guardian-recovery-review", "guardian-recovery-main")
	ordinary.Headers.Set("X-Openai-Subagent", "collab_spawn")
	if got := exempt(ordinary); len(got) != 0 {
		t.Fatalf("ordinary subagent: exempt from the reserve = %v, want none", got)
	}
	review := guardianTestOptions("guardian-recovery-review", "guardian-recovery-main")
	if got := exempt(review); !reflect.DeepEqual(got, []string{parent.ID}) {
		t.Fatalf("guardian: exempt from the reserve = %v, want [%s]", got, parent.ID)
	}
	// Pick agrees: the fill-first fallback would choose the other credential.
	if picked, errPick := selector.Pick(context.Background(), "codex", reviewModel, review, []*Auth{active(other), active(parent)}); errPick != nil || picked.ID != parent.ID {
		t.Fatalf("guardian Pick() = %v, %v; want %s", picked, errPick, parent.ID)
	}
}

// Under weighted round-robin, Pick serves neither a binding to nor a new selection of a
// zero-weight credential the profile does not prefer, so a fully blocked pool reports
// the recovery of the credentials it serves: a zero-weight sibling that recovers first
// does not shorten a bound session's Retry-After, with or without a quota reserve.
func TestQuotaReserveBoundRecoveryIgnoresZeroWeightSibling(t *testing.T) {
	for _, reserve := range []bool{true, false} {
		for _, mixed := range []bool{false, true} {
			t.Run(fmt.Sprintf("reserve=%t/mixed=%t", reserve, mixed), func(t *testing.T) {
				selector := NewSessionAffinitySelector(NewPipelineSelector(fixedSelection(config.SelectionWeightedRoundRobin, "")))
				t.Cleanup(selector.Stop)
				boundSpec := reserveSpec{weight: "1"}
				if reserve {
					boundSpec = reserveSpec{weight: "1", mode: QuotaReserveModeHard, used: 10, reset: time.Hour}
				}
				manager, accounts, model := reserveTestManager(t, selector, []reserveSpec{boundSpec, {weight: "0"}})
				const session = "zero-weight-recovery-session"
				if selected, errPick := reservePick(manager, model, session, mixed); errPick != nil || selected.ID != accounts[0].ID {
					t.Fatalf("binding pick selected %v, %v", selected, errPick)
				}
				manager.mu.Lock()
				bound := manager.auths[accounts[0].ID]
				if reserve {
					bound.Quota = reserveQuota(time.Now().Add(-time.Minute), 90, time.Hour)
				}
				coolReserveAuth(bound, time.Now().Add(10*time.Minute))
				coolReserveAuth(manager.auths[accounts[1].ID], time.Now().Add(2*time.Minute))
				manager.mu.Unlock()
				selected, errPick := reservePick(manager, model, session, mixed)
				assertReserveCooldown(t, selected, errPick, 10*time.Minute)
			})
		}
	}
}

// With rebind-on-models listing the model, Pick holds a conversation on its binding and
// refuses it while that credential is unavailable. A mixed route reads the LCP
// conversation from the Antigravity namespace alone while only Antigravity credentials
// are available, so when that namespace binds it to a credential still cooling, the
// Antigravity credential that the mixed namespace binds serves it only once a
// credential of another provider recovers and the route reads the mixed namespace
// again. A fully blocked pool reports that moment, not the earlier end of the serving
// credential's own cooldown.
func TestQuotaReserveBoundRecoveryWaitsForNamespaceServingBinding(t *testing.T) {
	const model = "quota-reserve-lcp-held-model"
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	t.Cleanup(selector.Stop)
	// While the conversation is bound, rebind-on-models lists another model, so the
	// Antigravity namespace moves to its own credential.
	selector.SetRebindOnModels([]string{"quota-reserve-lcp-unrelated-model"})
	manager := NewManager(nil, selector, nil)
	now := time.Now()
	newAuth := func(id, provider string, cooldown time.Duration) *Auth {
		auth := reserveSpecAuth(id, reserveSpec{mode: QuotaReserveModeHard, used: 90, reset: 3 * time.Hour}, now.Add(-time.Minute))
		auth.Provider = provider
		coolReserveAuth(auth, now.Add(cooldown))
		return auth
	}
	mixedBound := newAuth("lcp-held-mixed-ag", "antigravity", 2*time.Minute)
	claude := newAuth("lcp-held-claude", "claude", 5*time.Minute)
	agentBound := newAuth("lcp-held-agent-ag", "antigravity", 10*time.Minute)
	auths := []*Auth{mixedBound, claude, agentBound}
	active := func(auth *Auth) *Auth {
		clone := auth.Clone()
		clone.Quota = QuotaState{}
		return clone
	}
	scope := cliproxysession.CallerScope("lcp-held-client-key")
	request := []byte(`{"messages":[{"role":"system","content":"lcp-held-sys"},{"role":"user","content":"lcp-held-user"}]}`)
	options := func() cliproxyexecutor.Options {
		return cliproxyexecutor.Options{OriginalRequest: request, Metadata: map[string]any{cliproxyexecutor.CallerScopeMetadataKey: scope}}
	}
	// The mixed route binds the conversation on mixedBound (Claude is cooling), then the
	// Antigravity route moves its namespace to agentBound.
	if picked, errPick := selector.Pick(context.Background(), "mixed", model, options(), []*Auth{active(mixedBound), claude}); errPick != nil || picked.ID != mixedBound.ID {
		t.Fatalf("mixed LCP Pick() = %v, %v; want %s", picked, errPick, mixedBound.ID)
	}
	if picked, errPick := selector.Pick(context.Background(), "antigravity", model, options(), []*Auth{active(agentBound)}); errPick != nil || picked.ID != agentBound.ID {
		t.Fatalf("Antigravity LCP Pick() = %v, %v; want %s", picked, errPick, agentBound.ID)
	}
	selector.SetRebindOnModels([]string{model})
	for _, view := range []struct {
		available []*Auth
		want      *Auth
	}{{[]*Auth{mixedBound}, nil}, {[]*Auth{mixedBound, claude}, mixedBound}} {
		if got := selector.boundCandidateFor(context.Background(), "mixed", model, options(), view.available); got != view.want {
			t.Fatalf("boundCandidateFor(%v) = %v, want %v", view.available, got, view.want)
		}
	}
	if got, after := recoveryBoundID(manager, selector, auths, "mixed", model, options(), now); got != mixedBound.ID || after != 5*time.Minute {
		t.Fatalf("recovery serves the session after %s on binding %q, want after 5m on %q", after, got, mixedBound.ID)
	}
	_, _, _, errAvailable := manager.availableAuthsForSelector(context.Background(), selector, auths, "mixed", model, options(), now, false, true)
	errAvailable = manager.resolvePoolRecovery(errAvailable)
	assertReserveCooldown(t, nil, errAvailable, 5*time.Minute)
	// Pick agrees: alone, mixedBound reads the Antigravity namespace and is refused; with
	// Claude back, the mixed namespace serves the conversation on it.
	if picked, errPick := selector.Pick(context.Background(), "mixed", model, options(), []*Auth{active(mixedBound)}); errPick == nil {
		t.Fatalf("mixed LCP Pick(%s) = %v; want a refusal", mixedBound.ID, picked)
	}
	if picked, errPick := selector.Pick(context.Background(), "mixed", model, options(), []*Auth{active(mixedBound), active(claude)}); errPick != nil || picked.ID != mixedBound.ID {
		t.Fatalf("mixed LCP Pick(%s, claude) = %v, %v; want %s", mixedBound.ID, picked, errPick, mixedBound.ID)
	}
}

// An Antigravity binding whose session already failed over across accounts holds the
// session: while an Antigravity credential is among Pick's candidates, Pick serves it
// only on the bound credential and refuses to move it. So a sibling that recovers first
// does not shorten a fully blocked pool's Retry-After. Without that history it does,
// serving the session as a new selection.
func TestBoundRecoveryWaitsForCrossAccountBinding(t *testing.T) {
	const model = "cross-account-recovery-model"
	for _, crossAccount := range []bool{true, false} {
		t.Run(fmt.Sprintf("cross-account=%t", crossAccount), func(t *testing.T) {
			selector := NewSessionAffinitySelector(&RoundRobinSelector{})
			t.Cleanup(selector.Stop)
			manager := NewManager(nil, selector, nil)
			now := time.Now()
			newAuth := func(id string, cooldown time.Duration) *Auth {
				auth := &Auth{ID: id, Provider: "antigravity", Status: StatusActive, Attributes: map[string]string{}}
				coolReserveAuth(auth, now.Add(cooldown))
				return auth
			}
			bound := newAuth("cross-account-recovery-bound", 10*time.Minute)
			sibling := newAuth("cross-account-recovery-sibling", 2*time.Minute)
			auths := []*Auth{bound, sibling}
			headers := http.Header{"X-Session-Id": {"cross-account-recovery-session"}}
			id, _, _ := extractExplicitSessionIDsWithAliases(headers, nil, nil)
			id = cliproxysession.BoundSessionIdentity(id)
			key := sessionAffinityCacheKey("antigravity", id, model, "")
			selector.cache.setSessionAliasesPreserveForeignOwners(bound.ID, "antigravity", id, key, crossAccount, []string{key}, nil, "")
			opts := cliproxyexecutor.Options{Headers: headers, Metadata: map[string]any{}}
			wantBound, wantAfter := "", 2*time.Minute
			if crossAccount {
				wantBound, wantAfter = bound.ID, 10*time.Minute
			}
			if got, after := recoveryBoundID(manager, selector, auths, "antigravity", model, opts, now); got != wantBound || after != wantAfter {
				t.Fatalf("recovery serves the session after %s on binding %q, want after %s on %q", after, got, wantAfter, wantBound)
			}
			_, _, _, errAvailable := manager.availableAuthsForSelector(context.Background(), selector, auths, "antigravity", model, opts, now, false, true)
			errAvailable = manager.resolvePoolRecovery(errAvailable)
			assertReserveCooldown(t, nil, errAvailable, wantAfter)
			// Pick agrees once the sibling recovers.
			recovered := sibling.Clone()
			recovered.Quota = QuotaState{}
			if picked, errPick := selector.Pick(context.Background(), "antigravity", model, opts, []*Auth{recovered}); (errPick != nil) != crossAccount {
				t.Fatalf("Pick(sibling) = %v, %v; want refused %t", picked, errPick, crossAccount)
			}
		})
	}
}

// Pick serves an Antigravity keepalive only through its binding, never by a new
// selection, also under ordinary rebinding: a keepalive bound to an account that cools
// down for ten minutes recovers with that account, not with a sibling that recovers
// after two.
func TestBoundRecoveryOfKeepaliveWaitsForItsBinding(t *testing.T) {
	const model = "keepalive-recovery-model"
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	now := time.Now()
	newAuth := func(id string, cooldown time.Duration) *Auth {
		auth := &Auth{ID: id, Provider: "antigravity", Status: StatusActive, Attributes: map[string]string{}}
		coolReserveAuth(auth, now.Add(cooldown))
		return auth
	}
	bound := newAuth("keepalive-recovery-bound", 10*time.Minute)
	sibling := newAuth("keepalive-recovery-sibling", 2*time.Minute)
	auths := []*Auth{bound, sibling}
	payload := []byte(`{"request":{"sessionId":"keepalive-recovery-session","labels":{"prompt_cache_keep_alive":"true","request_id":"traj-1-keepalive-1"},"contents":[]}}`)
	id, _, _ := extractExplicitSessionIDsWithAliases(nil, payload, map[string]any{})
	id = cliproxysession.BoundSessionIdentity(id)
	key := sessionAffinityCacheKey("antigravity", id, model, "")
	selector.cache.setSessionAliasesPreserveForeignOwners(bound.ID, "antigravity", id, key, false, []string{key}, nil, "")
	opts := cliproxyexecutor.Options{OriginalRequest: payload, Metadata: map[string]any{}}
	if got, after := recoveryBoundID(manager, selector, auths, "antigravity", model, opts, now); got != bound.ID || after != 10*time.Minute {
		t.Fatalf("recovery serves the keepalive after %s on binding %q, want after 10m on %q", after, got, bound.ID)
	}
	_, _, _, errAvailable := manager.availableAuthsForSelector(context.Background(), selector, auths, "antigravity", model, opts, now, false, true)
	errAvailable = manager.resolvePoolRecovery(errAvailable)
	assertReserveCooldown(t, nil, errAvailable, 10*time.Minute)
	// Pick agrees once the sibling recovers: it refuses the keepalive.
	recovered := sibling.Clone()
	recovered.Quota = QuotaState{}
	if picked, errPick := selector.Pick(context.Background(), "antigravity", model, opts, []*Auth{recovered}); errPick == nil {
		t.Fatalf("Pick(sibling) = %v; want the keepalive refused", picked)
	}
}

// A bound session whose credential cools down for two minutes, while every available
// sibling is hard-reserved for an hour, needs a new selection only until its credential
// recovers: then Pick serves it on its binding, which a hard reserve does not block. So
// the new selection's error advertises the two minutes, not the hour.
func TestQuotaReserveNewSelectionErrorWaitsForBoundCredential(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		t.Run(fmt.Sprintf("mixed=%t", mixed), func(t *testing.T) {
			selector := NewSessionAffinitySelector(&FillFirstSelector{})
			t.Cleanup(selector.Stop)
			manager, accounts, model := reserveTestManager(t, selector, []reserveSpec{
				{mode: QuotaReserveModeHard, used: 10, reset: time.Hour},
				{mode: QuotaReserveModeHard, used: 10, reset: time.Hour},
			})
			const session = "reserve-new-selection-bound-session"
			if selected, errPick := reservePick(manager, model, session, mixed); errPick != nil || selected.ID != accounts[0].ID {
				t.Fatalf("binding pick selected %v, %v", selected, errPick)
			}
			manager.mu.Lock()
			for _, account := range accounts {
				manager.auths[account.ID].Quota = reserveQuota(time.Now().Add(-time.Minute), 90, time.Hour)
			}
			coolReserveAuth(manager.auths[accounts[0].ID], time.Now().Add(2*time.Minute))
			manager.mu.Unlock()
			selected, errPick := reservePick(manager, model, session, mixed)
			assertReserveCooldown(t, selected, errPick, 2*time.Minute)
			// A session without a binding waits for the reserves.
			selected, errPick = reservePick(manager, model, "reserve-new-selection-unbound-session", mixed)
			assertReserveCooldown(t, selected, errPick, time.Hour)
		})
	}
}

// Pick reads a session's bindings only until they expire, and nothing refreshes them
// while the pool is fully blocked. So an Antigravity cross-account binding that expires
// before its credential recovers holds the session only until then: a sibling that has
// recovered by then serves it as a new selection.
func TestBoundRecoveryReleasesExpiredBinding(t *testing.T) {
	const model = "expiring-binding-recovery-model"
	for _, tc := range []struct {
		name      string
		expiresIn time.Duration
		wantBound bool
		wantAfter time.Duration
	}{
		{name: "expires before the sibling recovers", expiresIn: time.Minute, wantAfter: 2 * time.Minute},
		{name: "expires after the sibling recovers", expiresIn: 5 * time.Minute, wantAfter: 5 * time.Minute},
		{name: "outlives the bound credential's cooldown", expiresIn: 20 * time.Minute, wantBound: true, wantAfter: 10 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selector := NewSessionAffinitySelector(&RoundRobinSelector{})
			t.Cleanup(selector.Stop)
			now := time.Now()
			var clock atomic.Int64
			clock.Store(now.Add(tc.expiresIn - time.Hour).UnixNano())
			selector.cache.Stop()
			selector.cache = newSessionCacheWithOptions(time.Hour, defaultMaxSessionEntries, func() time.Time { return time.Unix(0, clock.Load()) })
			manager := NewManager(nil, selector, nil)
			newAuth := func(id string, cooldown time.Duration) *Auth {
				auth := &Auth{ID: id, Provider: "antigravity", Status: StatusActive, Attributes: map[string]string{}}
				coolReserveAuth(auth, now.Add(cooldown))
				return auth
			}
			bound := newAuth("expiring-binding-bound", 10*time.Minute)
			sibling := newAuth("expiring-binding-sibling", 2*time.Minute)
			auths := []*Auth{bound, sibling}
			headers := http.Header{"X-Session-Id": {"expiring-binding-session"}}
			id, _, _ := extractExplicitSessionIDsWithAliases(headers, nil, nil)
			id = cliproxysession.BoundSessionIdentity(id)
			key := sessionAffinityCacheKey("antigravity", id, model, "")
			selector.cache.setSessionAliasesPreserveForeignOwners(bound.ID, "antigravity", id, key, true, []string{key}, nil, "")
			clock.Store(now.UnixNano())
			opts := cliproxyexecutor.Options{Headers: headers, Metadata: map[string]any{}}
			wantBound := ""
			if tc.wantBound {
				wantBound = bound.ID
			}
			if got, after := recoveryBoundID(manager, selector, auths, "antigravity", model, opts, now); got != wantBound || after != tc.wantAfter {
				t.Fatalf("recovery serves the session after %s on binding %q, want after %s on %q", after, got, tc.wantAfter, wantBound)
			}
			// Pick agrees: once the binding expired, nothing holds the session. (A Pick
			// that refuses it while the binding lives refreshes the binding, but on a fully
			// blocked pool nothing calls Pick.)
			recovered := sibling.Clone()
			recovered.Quota = QuotaState{}
			clock.Store(now.Add(tc.expiresIn + time.Second).UnixNano())
			if picked, errPick := selector.Pick(context.Background(), "antigravity", model, opts, []*Auth{recovered}); errPick != nil || picked.ID != sibling.ID {
				t.Fatalf("Pick(sibling) after the binding expired = %v, %v; want %s", picked, errPick, sibling.ID)
			}
		})
	}
}

// While weighted round-robin is active, Pick serves no zero-weight credential the
// profile does not prefer, so a pool of only such credentials never serves a request
// again: once they all cool down, its error advertises no recovery.
func TestBoundRecoveryOfZeroWeightPoolAdvertisesNoRecovery(t *testing.T) {
	selector := NewSessionAffinitySelector(NewPipelineSelector(fixedSelection(config.SelectionWeightedRoundRobin, "")))
	t.Cleanup(selector.Stop)
	manager, accounts, model := reserveTestManager(t, selector, []reserveSpec{{weight: "0"}, {weight: "0"}})
	manager.mu.Lock()
	for i, cooldown := range []time.Duration{2 * time.Minute, 10 * time.Minute} {
		coolReserveAuth(manager.auths[accounts[i].ID], time.Now().Add(cooldown))
	}
	manager.mu.Unlock()
	selected, errPick := reservePick(manager, model, "zero-weight-pool-session", false)
	if selected != nil || errPick == nil {
		t.Fatalf("selected %v, error %v; want an error", selected, errPick)
	}
	var cooldownErr *modelCooldownError
	if errors.As(errPick, &cooldownErr) || trustedRetryAfterHint(errPick) != nil {
		t.Fatalf("error %T %v advertises a recovery", errPick, errPick)
	}
}

// Execution refuses a keepalive that Pick serves on a credential of another provider,
// so on a mixed route a keepalive whose exact binding names a Claude credential never
// recovers, not even when that credential does. A token count with a keepalive payload
// is no keepalive: Pick serves it as a new selection, so it recovers with the first
// credential that does.
func TestBoundRecoveryOfMixedRouteKeepaliveAndCount(t *testing.T) {
	const model = "mixed-keepalive-recovery-model"
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	now := time.Now()
	newAuth := func(id, provider string, cooldown time.Duration) *Auth {
		auth := &Auth{ID: id, Provider: provider, Status: StatusActive, Attributes: map[string]string{}}
		coolReserveAuth(auth, now.Add(cooldown))
		return auth
	}
	claude := newAuth("mixed-keepalive-recovery-claude", "claude", 2*time.Minute)
	antigravity := newAuth("mixed-keepalive-recovery-antigravity", "antigravity", 10*time.Minute)
	auths := []*Auth{claude, antigravity}
	payload := []byte(`{"request":{"sessionId":"mixed-keepalive-recovery-session","labels":{"prompt_cache_keep_alive":"true","request_id":"traj-1-keepalive-1"},"contents":[]}}`)
	id, _, _ := extractExplicitSessionIDsWithAliases(nil, payload, map[string]any{})
	id = cliproxysession.BoundSessionIdentity(id)
	key := sessionAffinityCacheKey("mixed", id, model, "")
	selector.cache.setSessionAliasesPreserveForeignOwners(claude.ID, "claude", id, key, false, []string{key}, nil, "")
	keepalive := cliproxyexecutor.Options{OriginalRequest: payload, Metadata: map[string]any{}}
	if got, after := recoveryBoundID(manager, selector, auths, "mixed", model, keepalive, now); got != "" || after != 0 {
		t.Fatalf("keepalive bound to Claude recovers after %s on %q, want never", after, got)
	}
	count := cliproxyexecutor.Options{OriginalRequest: payload, Metadata: map[string]any{countTokensOperationMetadataKey: true}}
	if got, after := recoveryBoundID(manager, selector, auths, "mixed", model, count, now); got != "" || after != 2*time.Minute {
		t.Fatalf("token count recovers after %s on binding %q, want after 2m as a new selection", after, got)
	}
}

// An active plugin scheduler receives the available credentials before the session
// affinity selector and may serve any of them, so the Antigravity cross-account hold
// Pick applies does not delay a fully blocked pool's recovery: it recovers with the
// sibling that recovers first.
func TestBoundRecoveryOfPluginSelectionIgnoresCrossAccountHold(t *testing.T) {
	const model = "plugin-recovery-model"
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	now := time.Now()
	newAuth := func(id string, cooldown time.Duration) *Auth {
		auth := &Auth{ID: id, Provider: "antigravity", Status: StatusActive, Attributes: map[string]string{}}
		coolReserveAuth(auth, now.Add(cooldown))
		return auth
	}
	bound := newAuth("plugin-recovery-bound", 10*time.Minute)
	sibling := newAuth("plugin-recovery-sibling", 2*time.Minute)
	auths := []*Auth{bound, sibling}
	headers := http.Header{"X-Session-Id": {"plugin-recovery-session"}}
	id, _, _ := extractExplicitSessionIDsWithAliases(headers, nil, nil)
	id = cliproxysession.BoundSessionIdentity(id)
	key := sessionAffinityCacheKey("antigravity", id, model, "")
	selector.cache.setSessionAliasesPreserveForeignOwners(bound.ID, "antigravity", id, key, true, []string{key}, nil, "")
	opts := cliproxyexecutor.Options{Headers: headers, Metadata: map[string]any{}}
	recovery := func() error {
		_, _, _, errAvailable := manager.availableAuthsForSelector(context.Background(), selector, auths, "antigravity", model, opts, now, false, true)
		return manager.resolvePoolRecovery(errAvailable)
	}
	assertReserveCooldown(t, nil, recovery(), 10*time.Minute)
	manager.SetPluginScheduler(&fakePluginScheduler{})
	assertReserveCooldown(t, nil, recovery(), 2*time.Minute)
}

// The replay orders the recovered credentials by ID, as execution orders the candidates
// it hands Pick, so weighted round-robin grants its one preference exception to the same
// credential as at execution: on a mixed route with a zero-weight preferred Claude and
// Codex subscription, the first by ID. A session bound to the other one is then served
// by a new selection on the first, in whatever order the pool lists them.
func TestBoundRecoveryOrdersCredentialsByID(t *testing.T) {
	const model = "ordered-recovery-model"
	selector := NewSessionAffinitySelector(NewPipelineSelector(fixedSelection(config.SelectionWeightedRoundRobin, "")))
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	now := time.Now()
	newAuth := func(id, provider string) *Auth {
		auth := &Auth{ID: id, Provider: provider, Index: provider + "-preferred", Status: StatusActive, Attributes: map[string]string{AttributeWeight: "0"}}
		coolReserveAuth(auth, now.Add(2*time.Minute))
		return auth
	}
	first, second := newAuth("ordered-recovery-a", "claude"), newAuth("ordered-recovery-b", "codex")
	headers := http.Header{"X-Session-Id": {"ordered-recovery-session"}}
	id, _, _ := extractExplicitSessionIDsWithAliases(headers, nil, nil)
	id = cliproxysession.BoundSessionIdentity(id)
	key := sessionAffinityCacheKey("mixed", id, model, "")
	selector.cache.setSessionAliasesPreserveForeignOwners(second.ID, "codex", id, key, false, []string{key}, nil, "")
	ctx := withRoutingProfile(context.Background(), &routingProfile{
		sticky:    true,
		selection: config.SelectionConfig{Primary: config.SelectionWeightedRoundRobin},
		preferred: map[string]string{"claude": "claude-preferred", "codex": "codex-preferred"},
	})
	opts := cliproxyexecutor.Options{Headers: headers, Metadata: map[string]any{}}
	for _, auths := range [][]*Auth{{first, second}, {second, first}} {
		manager.mu.RLock()
		recoveries := manager.poolRecoveriesLocked(ctx, auths, model, headers, now, true)
		manager.mu.RUnlock()
		at, bound, _ := replaySessionRecovery(ctx, selector, recoveries, "mixed", model, opts, now, false)
		if bound != nil || !at.Equal(now.Add(2*time.Minute)) {
			t.Fatalf("pool [%s %s] recovers after %s on binding %v, want a new selection after 2m", auths[0].ID, auths[1].ID, at.Sub(now), bound)
		}
	}
}

// A Pick that finds a session's binding on a credential that is not available refreshes
// the binding, also when every available credential is hard-reserved and the new
// selection fails. So the binding outlives a cooldown longer than its remaining TTL, and
// the new selection's error advertises the bound credential's recovery, not the end of
// the reserves. The error that leaves selection carries the resolved recovery.
func TestQuotaReserveNewSelectionErrorCountsBindingRefresh(t *testing.T) {
	selector := NewSessionAffinitySelector(&FillFirstSelector{})
	t.Cleanup(selector.Stop)
	now := time.Now()
	var clock atomic.Int64
	clock.Store(now.Add(time.Minute - time.Hour).UnixNano())
	selector.cache.Stop()
	selector.cache = newSessionCacheWithOptions(time.Hour, defaultMaxSessionEntries, func() time.Time { return time.Unix(0, clock.Load()) })
	manager, accounts, model := reserveTestManager(t, selector, []reserveSpec{
		{mode: QuotaReserveModeHard, used: 10, reset: time.Hour},
		{mode: QuotaReserveModeHard, used: 10, reset: time.Hour},
	})
	const session = "reserve-binding-refresh-session"
	if selected, errPick := reservePick(manager, model, session, false); errPick != nil || selected.ID != accounts[0].ID {
		t.Fatalf("binding pick selected %v, %v", selected, errPick)
	}
	// The binding expires a minute from now, a minute before its credential recovers.
	clock.Store(now.UnixNano())
	manager.mu.Lock()
	for _, account := range accounts {
		manager.auths[account.ID].Quota = reserveQuota(now.Add(-time.Minute), 90, time.Hour)
	}
	coolReserveAuth(manager.auths[accounts[0].ID], now.Add(2*time.Minute))
	manager.mu.Unlock()
	opts := cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.DerivedSessionIDMetadataKey: session}}
	manager.mu.RLock()
	_, _, errNewSelection, _ := manager.availableAuthsForSelector(context.Background(), selector, []*Auth{manager.auths[accounts[0].ID], manager.auths[accounts[1].ID]}, "codex", model, opts, now, false, true)
	manager.mu.RUnlock()
	var pending *pendingPoolRecovery
	if !errors.As(errNewSelection, &pending) {
		t.Fatalf("new selection error %T under the manager lock, want its recovery left to the caller", errNewSelection)
	}
	selected, errPick := reservePick(manager, model, session, false)
	if errors.As(errPick, &pending) {
		t.Fatalf("selection returned an unresolved recovery: %v", errPick)
	}
	assertReserveCooldown(t, selected, errPick, 2*time.Minute)
	// Execution agrees: once the credential recovers, after the binding's original
	// expiry, the refreshed binding serves the session on it despite its reserve.
	clock.Store(now.Add(2*time.Minute + time.Second).UnixNano())
	manager.mu.Lock()
	manager.auths[accounts[0].ID].Quota = reserveQuota(now.Add(-time.Minute), 90, time.Hour)
	manager.mu.Unlock()
	if selected, errPick = reservePick(manager, model, session, false); errPick != nil || selected.ID != accounts[0].ID {
		t.Fatalf("pick after the recovery selected %v, %v; want %s", selected, errPick, accounts[0].ID)
	}
}

// Pick reads a session's binding of another model only through a latest selection,
// which it never reads on a route without Antigravity credentials (but for a guardian
// subagent). So there the requested model's binding alone decides how long the replay
// reads the session's bindings: once it expires, a credential that recovers later needs
// a new selection, which its hard reserve holds off, however long the other model's
// binding lives.
func TestBoundRecoveryIgnoresOtherModelBindingOffAntigravity(t *testing.T) {
	const model, otherModel = "other-model-recovery-model", "other-model-recovery-other"
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	t.Cleanup(selector.Stop)
	now := time.Now()
	var clock atomic.Int64
	selector.cache.Stop()
	selector.cache = newSessionCacheWithOptions(time.Hour, defaultMaxSessionEntries, func() time.Time { return time.Unix(0, clock.Load()) })
	manager := NewManager(nil, selector, nil)
	newAuth := func(id string, cooldown time.Duration) *Auth {
		auth := reserveSpecAuth(id, reserveSpec{mode: QuotaReserveModeHard, used: 90, reset: time.Hour}, now.Add(-time.Minute))
		coolReserveAuth(auth, now.Add(cooldown))
		return auth
	}
	bound, sibling := newAuth("other-model-recovery-bound", 2*time.Minute), newAuth("other-model-recovery-sibling", 3*time.Minute)
	headers := http.Header{"X-Session-Id": {"other-model-recovery-session"}}
	id, _, _ := extractExplicitSessionIDsWithAliases(headers, nil, nil)
	id = cliproxysession.BoundSessionIdentity(id)
	bind := func(bindModel string, at time.Time) string {
		clock.Store(at.UnixNano())
		key := sessionAffinityCacheKey("codex", id, bindModel, "")
		selector.cache.setSessionAliasesPreserveForeignOwners(bound.ID, "codex", id, key, false, []string{key}, nil, "")
		return key
	}
	key := bind(model, now.Add(time.Minute-time.Hour))
	bind(otherModel, now)
	clock.Store(now.UnixNano())
	selector.cache.mu.RLock()
	expiresAt := selector.cache.entries[key].expiresAt
	selector.cache.mu.RUnlock()
	if !expiresAt.Equal(now.Add(time.Minute)) {
		t.Fatalf("requested model's binding expires after %s, want 1m", expiresAt.Sub(now))
	}
	opts := cliproxyexecutor.Options{Headers: headers, Metadata: map[string]any{}}
	if got, after := recoveryBoundID(manager, selector, []*Auth{bound, sibling}, "codex", model, opts, now); got != "" || after < 30*time.Minute {
		t.Fatalf("recovery serves the session after %s on binding %q, want a new selection once the reserves end", after, got)
	}
}

// The reserve recovery reads an LCP binding with a peek: it leaves the group's expiry
// and access number, which Pick uses to break ties between namespaces, unchanged.
func TestQuotaReserveBoundCandidateLeavesLCPAccessUnchanged(t *testing.T) {
	const model = "gpt-4o"
	selector := NewSessionAffinitySelector(nil)
	t.Cleanup(selector.Stop)
	owner := &Auth{ID: "lcp-peek-account", Provider: "openai"}
	owner.EnsureIndex()
	scope := cliproxysession.CallerScope("lcp-peek-client-key")
	request := []byte(`{"messages":[{"role":"system","content":"lcp-peek-sys"},{"role":"user","content":"lcp-peek-user"}]}`)
	pickOpts := cliproxyexecutor.Options{OriginalRequest: request, Metadata: map[string]any{cliproxyexecutor.CallerScopeMetadataKey: scope}}
	if picked, errPick := selector.Pick(context.Background(), "openai", model, pickOpts, []*Auth{owner}); errPick != nil || picked.ID != owner.ID {
		t.Fatalf("LCP Pick() = %v, %v", picked, errPick)
	}
	opts := cliproxyexecutor.Options{OriginalRequest: request, Metadata: map[string]any{cliproxyexecutor.CallerScopeMetadataKey: scope}}
	namespace := lcpAffinityNamespace("openai", model, opts.Metadata)
	fingerprints, minPrefixLength, tailFingerprints, envDigest := selector.matcher.PrepareExt(cliproxysession.ExtractCanonicalTurns(opts.SourceFormat, request))
	peek := func() cliproxysession.MerklePrefixMatch {
		t.Helper()
		match, ok := selector.matcher.PeekFingerprintsWithContext(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength)
		if !ok {
			t.Fatal("the pick left no LCP binding")
		}
		return match
	}
	before := peek()
	if bound := boundCandidateOf(t, selector, context.Background(), "openai", model, opts, []*Auth{owner}); bound != owner {
		t.Fatalf("boundCandidates() = %v, want %s", bound, owner.ID)
	}
	if after := peek(); after.AccessNumber != before.AccessNumber {
		t.Fatalf("LCP access number = %d after the recovery probe, want %d", after.AccessNumber, before.AccessNumber)
	}
}

func assertReserveCooldown(t *testing.T, selected *Auth, errPick error, wantResetIn time.Duration) {
	t.Helper()
	var cooldownErr *modelCooldownError
	if selected != nil || !errors.As(errPick, &cooldownErr) {
		t.Fatalf("selected %v, error %v; want model cooldown", selected, errPick)
	}
	retryAfter, errAtoi := strconv.Atoi(cooldownErr.Headers().Get("Retry-After"))
	if errAtoi != nil {
		t.Fatalf("Retry-After = %q", cooldownErr.Headers().Get("Retry-After"))
	}
	// Observations are up to a minute old and resets are truncated to seconds.
	if delta := time.Duration(retryAfter)*time.Second - wantResetIn; delta < -2*time.Minute || delta > 2*time.Minute {
		t.Fatalf("Retry-After = %ds, want about %s", retryAfter, wantResetIn)
	}
}

type reserveState struct {
	Unavailable    bool
	NextRetryAfter time.Time
	Quota          QuotaState
	ModelStates    int
}

func reserveStateSnapshot(manager *Manager, accounts []*Auth) map[string]reserveState {
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	snapshot := make(map[string]reserveState, len(accounts))
	for _, account := range accounts {
		current := manager.auths[account.ID]
		snapshot[account.ID] = reserveState{Unavailable: current.Unavailable, NextRetryAfter: current.NextRetryAfter,
			Quota: current.Quota, ModelStates: len(current.ModelStates)}
	}
	return snapshot
}

// replayRetryAfter returns the Retry-After err advertises, or a negative duration when
// it advertises none.
func replayRetryAfter(err error) time.Duration {
	var carrier interface{ RetryAfter() *time.Duration }
	if !errors.As(err, &carrier) || carrier == nil {
		return -1
	}
	if retryAfter := carrier.RetryAfter(); retryAfter != nil {
		return *retryAfter
	}
	return -1
}

// An active plugin scheduler receives only the available credentials the reserve
// leaves, so on a fully blocked pool it first receives one once a credential is
// available and not hard-reserved: a credential whose cooldown ends before its reserve
// gives it none then. The error advertises the unreserved credential's recovery.
func TestPluginRecoveryWaitsForUnreservedCredential(t *testing.T) {
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	t.Cleanup(selector.Stop)
	manager, accounts, model := reserveTestManager(t, selector, []reserveSpec{
		{mode: QuotaReserveModeHard, used: 90, reset: time.Hour},
		{},
	})
	manager.SetPluginScheduler(&fakePluginScheduler{})
	manager.mu.Lock()
	coolReserveAuth(manager.auths[accounts[0].ID], time.Now().Add(2*time.Minute))
	coolReserveAuth(manager.auths[accounts[1].ID], time.Now().Add(10*time.Minute))
	manager.mu.Unlock()
	for _, mixed := range []bool{false, true} {
		selected, errPick := reservePick(manager, model, "plugin-reserve-recovery-session", mixed)
		assertReserveCooldown(t, selected, errPick, 10*time.Minute)
	}
}

// While weighted round-robin is active, a new selection never takes a zero-weight
// credential, so it fails when every positive-weight credential available is
// hard-reserved, also while a zero-weight one is not. Its error then advertises the
// recovery of the unreserved positive-weight credential that is cooling down, not the
// end of the reserve.
func TestQuotaReserveNewSelectionIgnoresZeroWeightCredential(t *testing.T) {
	selector := NewSessionAffinitySelector(NewPipelineSelector(fixedSelection(config.SelectionWeightedRoundRobin, "")))
	t.Cleanup(selector.Stop)
	manager, accounts, model := reserveTestManager(t, selector, []reserveSpec{
		{mode: QuotaReserveModeHard, used: 90, reset: time.Hour},
		{},
		{weight: "0"},
	})
	manager.mu.Lock()
	coolReserveAuth(manager.auths[accounts[1].ID], time.Now().Add(2*time.Minute))
	manager.mu.Unlock()
	for _, mixed := range []bool{false, true} {
		selected, errPick := reservePick(manager, model, "zero-weight-reserve-session", mixed)
		assertReserveCooldown(t, selected, errPick, 2*time.Minute)
	}
}

// Under rebind-never, Pick refuses a session whose bound credential cools down rather
// than move it, and it runs on a fully blocked pool to do so. Its lookup refreshes the
// binding, so the binding outlives a cooldown longer than its remaining TTL, and the
// refusal advertises when the bound credential recovers, which the replay found, not
// the pool's earliest recovery: the sibling that recovers first never serves the
// session. The refusal keeps its error code.
func TestRebindNeverRefusalAdvertisesBoundRecovery(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		t.Run(fmt.Sprintf("mixed=%t", mixed), func(t *testing.T) {
			selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: &FillFirstSelector{}, TTL: time.Hour, RebindOn: "never"})
			t.Cleanup(selector.Stop)
			now := time.Now()
			var clock atomic.Int64
			clock.Store(now.Add(5*time.Minute - time.Hour).UnixNano())
			selector.cache.Stop()
			selector.cache = newSessionCacheWithOptions(time.Hour, defaultMaxSessionEntries, func() time.Time { return time.Unix(0, clock.Load()) })
			manager, accounts, model := reserveTestManager(t, selector, []reserveSpec{{}, {}})
			const session = "rebind-never-recovery-session"
			if selected, errPick := reservePick(manager, model, session, mixed); errPick != nil || selected.ID != accounts[0].ID {
				t.Fatalf("binding pick selected %v, %v", selected, errPick)
			}
			// The binding expires five minutes from now, before its credential recovers.
			clock.Store(now.UnixNano())
			manager.mu.Lock()
			coolReserveAuth(manager.auths[accounts[0].ID], now.Add(10*time.Minute))
			coolReserveAuth(manager.auths[accounts[1].ID], now.Add(2*time.Minute))
			manager.mu.Unlock()
			check := func(name string, err error) {
				t.Helper()
				var authErr *Error
				if !errors.As(err, &authErr) || authErr == nil || authErr.Code != "session_auth_unavailable" {
					t.Fatalf("%s error %T %v, want session_auth_unavailable", name, err, err)
				}
				if retryAfter := replayRetryAfter(err); retryAfter < 8*time.Minute || retryAfter > 10*time.Minute {
					t.Fatalf("%s Retry-After = %s, want about 10m", name, retryAfter)
				}
			}
			selected, errPick := reservePick(manager, model, session, mixed)
			if selected != nil {
				t.Fatalf("pick selected %s, want the session refused", selected.ID)
			}
			check("pick", errPick)
			if mixed {
				// Execution selects on the mixed route, where the session is bound, and keeps
				// the refusal's Retry-After through its terminal annotation.
				opts := cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.DerivedSessionIDMetadataKey: session}}
				_, errExec := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: model}, opts)
				check("Execute", errExec)
			}
		})
	}
}

// Pick looks a session up through its fallback ID (the conversation of a Codex request
// that rotated its prompt_cache_key) without a refresh, and writes no binding when the
// new selection it then needs fails. So that binding expires on its own: when it does
// before its credential recovers, the session needs a new selection, which the hard
// reserves hold off, and the error advertises their end, not the credential's recovery.
func TestQuotaReserveNewSelectionErrorLetsFallbackBindingExpire(t *testing.T) {
	selector := NewSessionAffinitySelector(&FillFirstSelector{})
	t.Cleanup(selector.Stop)
	now := time.Now()
	var clock atomic.Int64
	clock.Store(now.Add(time.Minute - time.Hour).UnixNano())
	selector.cache.Stop()
	selector.cache = newSessionCacheWithOptions(time.Hour, defaultMaxSessionEntries, func() time.Time { return time.Unix(0, clock.Load()) })
	manager, accounts, model := reserveTestManager(t, selector, []reserveSpec{
		{mode: QuotaReserveModeHard, used: 10, reset: time.Hour},
		{mode: QuotaReserveModeHard, used: 10, reset: time.Hour},
	})
	pick := func(bucket string) (*Auth, error) {
		opts := cliproxyexecutor.Options{
			OriginalRequest: []byte(fmt.Sprintf(`{"conversation":{"id":"rotating-bucket-conversation"},"prompt_cache_key":%q}`, bucket)),
			Metadata:        map[string]any{},
		}
		selected, _, errPick := manager.pickNext(context.Background(), "codex", model, opts, nil)
		return selected, errPick
	}
	if selected, errPick := pick("rotating-bucket-1"); errPick != nil || selected.ID != accounts[0].ID {
		t.Fatalf("binding pick selected %v, %v", selected, errPick)
	}
	// The bindings expire a minute from now, a minute before their credential recovers.
	clock.Store(now.UnixNano())
	manager.mu.Lock()
	for _, account := range accounts {
		manager.auths[account.ID].Quota = reserveQuota(now.Add(-time.Minute), 90, time.Hour)
	}
	coolReserveAuth(manager.auths[accounts[0].ID], now.Add(2*time.Minute))
	manager.mu.Unlock()
	selected, errPick := pick("rotating-bucket-2")
	assertReserveCooldown(t, selected, errPick, time.Hour)
	// Execution agrees: once the credential recovers, after the binding expired, the
	// session needs a new selection, which the reserves refuse.
	clock.Store(now.Add(2*time.Minute + time.Second).UnixNano())
	manager.mu.Lock()
	manager.auths[accounts[0].ID].Quota = reserveQuota(now.Add(-time.Minute), 90, time.Hour)
	manager.mu.Unlock()
	if selected, errPick = pick("rotating-bucket-3"); errPick == nil {
		t.Fatalf("pick after the binding expired selected %s; want the reserves to refuse it", selected.ID)
	}
}

// Without a Pick that refreshes them, a session's bindings expire on their own, each at
// its own time, so the replay reads each one only until it does: once the session's own
// binding expires, Pick resolves the session through the binding of its fallback ID,
// and serves it when that binding's credential recovers, not when the expired binding's
// credential does (which its hard reserve then keeps from a new selection).
func TestBoundRecoveryReadsEachBindingUntilItExpires(t *testing.T) {
	const model = "per-binding-expiry-model"
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	t.Cleanup(selector.Stop)
	now := time.Now()
	var clock atomic.Int64
	selector.cache.Stop()
	selector.cache = newSessionCacheWithOptions(time.Hour, defaultMaxSessionEntries, func() time.Time { return time.Unix(0, clock.Load()) })
	manager := NewManager(nil, selector, nil)
	newAuth := func(id string, cooldown time.Duration) *Auth {
		auth := reserveSpecAuth(id, reserveSpec{mode: QuotaReserveModeHard, used: 90, reset: time.Hour}, now.Add(-time.Minute))
		coolReserveAuth(auth, now.Add(cooldown))
		return auth
	}
	primaryBound, fallbackBound := newAuth("per-binding-expiry-primary", 2*time.Minute), newAuth("per-binding-expiry-fallback", 10*time.Minute)
	payload := []byte(`{"conversation":{"id":"per-binding-expiry-conversation"},"prompt_cache_key":"per-binding-expiry-bucket"}`)
	primaryID, fallbackID, _ := extractExplicitSessionIDsWithAliases(nil, payload, map[string]any{})
	if primaryID == "" || fallbackID == "" {
		t.Fatalf("request has session %q and fallback %q; want both", primaryID, fallbackID)
	}
	bind := func(sessionID, authID string, expiresIn time.Duration) {
		clock.Store(now.Add(expiresIn - time.Hour).UnixNano())
		selector.cache.Set(sessionAffinityCacheKey("codex", cliproxysession.BoundSessionIdentity(sessionID), canonicalModelKey(model), ""), authID)
	}
	bind(primaryID, primaryBound.ID, time.Minute)
	bind(fallbackID, fallbackBound.ID, 20*time.Minute)
	clock.Store(now.UnixNano())
	opts := cliproxyexecutor.Options{OriginalRequest: payload, Metadata: map[string]any{}}
	if got, after := recoveryBoundID(manager, selector, []*Auth{primaryBound, fallbackBound}, "codex", model, opts, now); got != fallbackBound.ID || after != 10*time.Minute {
		t.Fatalf("recovery serves the session after %s on binding %q, want after 10m on %q", after, got, fallbackBound.ID)
	}
	// Pick agrees: once the session's own binding expired, the credential it named
	// serves the session only through a new selection, which its reserve refuses.
	clock.Store(now.Add(2*time.Minute + time.Second).UnixNano())
	recovered := primaryBound.Clone()
	recovered.Quota = reserveQuota(now.Add(-time.Minute), 90, time.Hour)
	if picked, errPick := selector.Pick(context.Background(), "codex", model, opts, []*Auth{recovered}); errPick == nil {
		t.Fatalf("Pick(%s) after its binding expired = %s; want the reserve to refuse it", recovered.ID, picked.ID)
	}
}
