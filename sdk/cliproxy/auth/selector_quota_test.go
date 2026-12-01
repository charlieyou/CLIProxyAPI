package auth

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func quotaTestSettings() QuotaRefreshSettings {
	return QuotaRefreshSettings{Enabled: true, StaleThreshold: time.Hour, EnabledProviders: []string{"codex"}}
}

func TestFillFirstSelectorPick_QuotaRanking(t *testing.T) {
	t.Parallel()

	now := time.Now()
	auths := []*Auth{{ID: "a", Provider: "codex"}, {ID: "b", Provider: "codex"}, {ID: "c", Provider: "codex"}, {ID: "d", Provider: "codex"}}
	snapshots := map[string]QuotaWindowState{
		// Known, resets late.
		"a": {LastFetchedAt: now, Windows: []QuotaWindow{{Name: "secondary", ResetAt: now.Add(72 * time.Hour), UsedPercent: 10}}},
		// Known, resets soonest: drained first.
		"b": {LastFetchedAt: now, Windows: []QuotaWindow{{Name: "secondary", ResetAt: now.Add(24 * time.Hour), UsedPercent: 90}}},
		// Stale data counts as unknown.
		"c": {LastFetchedAt: now.Add(-2 * time.Hour), Windows: []QuotaWindow{{Name: "secondary", ResetAt: now.Add(time.Hour)}}},
	}
	ctx := WithQuotaSnapshots(context.Background(), snapshots)

	got, err := NewFillFirstSelector(quotaTestSettings()).Pick(ctx, "codex", "", cliproxyexecutor.Options{}, auths)
	if err != nil || got == nil || got.ID != "b" {
		t.Fatalf("Pick() = %+v, %v; want b", got, err)
	}

	// Disabled, read-only, or missing snapshots keep upstream's deterministic order.
	for name, tc := range map[string]struct {
		settings QuotaRefreshSettings
		ctx      context.Context
	}{
		"disabled":          {QuotaRefreshSettings{}, ctx},
		"read-only":         {QuotaRefreshSettings{Enabled: true, ReadOnlyMode: true, EnabledProviders: []string{"codex"}}, ctx},
		"missing snapshots": {quotaTestSettings(), context.Background()},
	} {
		got, err = NewFillFirstSelector(tc.settings).Pick(tc.ctx, "codex", "", cliproxyexecutor.Options{}, auths)
		if err != nil || got == nil || got.ID != "a" {
			t.Fatalf("%s: Pick() = %+v, %v; want a", name, got, err)
		}
	}
}

func TestFillFirstSelectorPick_PrefersLongWindow(t *testing.T) {
	t.Parallel()

	now := time.Now()
	auths := []*Auth{{ID: "a", Provider: "codex"}, {ID: "b", Provider: "codex"}}
	snapshots := map[string]QuotaWindowState{
		"a": {LastFetchedAt: now, Windows: []QuotaWindow{
			{Name: "primary", ResetAt: now.Add(time.Hour)},
			{Name: "secondary", ResetAt: now.Add(96 * time.Hour)},
		}},
		"b": {LastFetchedAt: now, Windows: []QuotaWindow{
			{Name: "primary", ResetAt: now.Add(4 * time.Hour)},
			{Name: "secondary", ResetAt: now.Add(48 * time.Hour)},
		}},
	}
	got, err := NewFillFirstSelector(quotaTestSettings()).Pick(WithQuotaSnapshots(context.Background(), snapshots), "codex", "", cliproxyexecutor.Options{}, auths)
	if err != nil || got == nil || got.ID != "b" {
		t.Fatalf("Pick() = %+v, %v; want b (soonest secondary reset)", got, err)
	}
}

func TestManagerSelectAuth_QuotaAwareFillFirstUsesLegacySnapshots(t *testing.T) {
	now := time.Now()
	manager := NewManager(nil, NewFillFirstSelector(quotaTestSettings()), nil)
	manager.SetQuotaRefreshSettings(quotaTestSettings())
	manager.executors["codex"] = schedulerTestExecutor{}
	for _, auth := range []*Auth{
		{ID: "a", Provider: "codex", QuotaWindows: QuotaWindowState{LastFetchedAt: now, Windows: []QuotaWindow{{Name: "secondary", ResetAt: now.Add(72 * time.Hour)}}}},
		{ID: "b", Provider: "codex", QuotaWindows: QuotaWindowState{LastFetchedAt: now, Windows: []QuotaWindow{{Name: "secondary", ResetAt: now.Add(24 * time.Hour)}}}},
	} {
		if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
			t.Fatalf("Register(%s) error = %v", auth.ID, errRegister)
		}
	}
	if manager.useSchedulerFastPath() {
		t.Fatal("useSchedulerFastPath() = true, want false while quota refresh is enabled")
	}
	got, errSelect := manager.SelectAuth(context.Background(), "codex", "", cliproxyexecutor.Options{})
	if errSelect != nil || got == nil || got.ID != "b" {
		t.Fatalf("SelectAuth() = %+v, %v; want b", got, errSelect)
	}

	manager.SetQuotaRefreshSettings(QuotaRefreshSettings{})
	if !manager.useSchedulerFastPath() {
		t.Fatal("useSchedulerFastPath() = false, want true once quota refresh is disabled")
	}
}

// Fable's allowance is 50% of the weekly limit and its usage counts toward it, so
// other models stop on a credential once weekly usage would leave too little for
// the unused Fable allowance, and return to it only when every credential is there.
func TestManagerSelectAuth_ClaudeHoldsBackWeeklyForFable(t *testing.T) {
	now := time.Now()
	type usage struct{ weekly, fable float64 }
	pick := func(t *testing.T, model string, mixed bool, accounts ...usage) string {
		t.Helper()
		settings := QuotaRefreshSettings{Enabled: true, StaleThreshold: time.Hour, EnabledProviders: []string{"claude"}}
		manager := NewManager(nil, NewFillFirstSelector(settings), nil)
		manager.SetQuotaRefreshSettings(settings)
		manager.executors["claude"] = schedulerTestExecutor{}
		for i, u := range accounts {
			// Accounts are listed in reset order: the first resets soonest.
			resetAt := now.Add(time.Duration(24*(i+1)) * time.Hour)
			auth := &Auth{ID: fmt.Sprintf("%s-%d", t.Name(), i), Provider: "claude", Status: StatusActive,
				QuotaWindows: QuotaWindowState{LastFetchedAt: now, Windows: []QuotaWindow{
					{Name: "seven_day", ResetAt: resetAt, UsedPercent: u.weekly},
					{Name: "seven_day_fable", ResetAt: resetAt, UsedPercent: u.fable, WeeklySharePercent: 50},
				}}}
			registry.GetGlobalRegistry().RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}, {ID: "claude-fable-5-2"}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
			if _, errRegister := manager.Register(WithSkipPersist(context.Background()), auth); errRegister != nil {
				t.Fatal(errRegister)
			}
		}
		var got *Auth
		var errPick error
		if mixed {
			got, _, _, errPick = manager.pickNextMixed(context.Background(), []string{"claude"}, model, cliproxyexecutor.Options{}, nil)
		} else {
			got, errPick = manager.SelectAuth(context.Background(), "claude", model, cliproxyexecutor.Options{})
		}
		if errPick != nil || got == nil {
			t.Fatalf("pick(%s) = %+v, %v", model, got, errPick)
		}
		return strings.TrimPrefix(got.ID, t.Name()+"-")
	}

	for _, tc := range []struct {
		name     string
		model    string
		accounts []usage
		want     string
	}{
		{"opus below the reserve stays on the soonest reset", "claude-opus-5-5", []usage{{49, 0}, {10, 0}}, "0"},
		{"opus at the reserve moves to the next credential", "claude-opus-5-5", []usage{{50, 0}, {10, 0}}, "1"},
		// 40% of Fable used is 20% of the weekly limit; the other 30% stays free, so the cap is 70%.
		{"used Fable shrinks the reserve", "claude-opus-5-5", []usage{{69, 40}, {10, 0}}, "0"},
		{"used Fable reserve reached", "claude-opus-5-5", []usage{{70, 40}, {10, 0}}, "1"},
		{"Fable exhausted holds nothing back", "claude-opus-5-5", []usage{{90, 100}, {10, 0}}, "0"},
		{"every credential at the reserve returns to the soonest reset", "claude-opus-5-5", []usage{{60, 0}, {75, 50}, {50, 0}}, "0"},
		{"Fable itself keeps the soonest reset", "claude-fable-5-2", []usage{{50, 0}, {10, 0}}, "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := pick(t, tc.model, false, tc.accounts...); got != tc.want {
				t.Fatalf("SelectAuth(%s) picked account %s, want %s", tc.model, got, tc.want)
			}
		})
	}
	t.Run("a credential without usage data ranks before a capped one", func(t *testing.T) {
		resetAt := now.Add(24 * time.Hour)
		snapshots := map[string]QuotaWindowState{
			"capped": {LastFetchedAt: now, Windows: []QuotaWindow{
				{Name: "seven_day", ResetAt: resetAt, UsedPercent: 50},
				{Name: "seven_day_fable", ResetAt: resetAt, WeeklySharePercent: 50},
			}},
			"unknown": {LastFetchedAt: now},
		}
		settings := QuotaRefreshSettings{Enabled: true, StaleThreshold: time.Hour, EnabledProviders: []string{"claude"}}
		ranked := rankAuthsByQuota([]*Auth{{ID: "capped", Provider: "claude"}, {ID: "unknown", Provider: "claude"}}, snapshots, settings, "claude-opus-5-5", now)
		if ranked[0].ID != "unknown" {
			t.Fatalf("rankAuthsByQuota() ranked %s first, want unknown", ranked[0].ID)
		}
	})
	t.Run("mixed providers", func(t *testing.T) {
		if got := pick(t, "claude-opus-5-5", true, usage{50, 0}, usage{10, 0}); got != "1" {
			t.Fatalf("pickNextMixed picked account %s, want 1", got)
		}
	})
}

func TestCompareQuotaMetrics_NearbyResetsStayInSameCohort(t *testing.T) {
	t.Parallel()

	earliest := 10*time.Hour + 21*time.Second
	later := earliest + 47*time.Second
	lowerUsage := quotaMetrics{timeToReset: later, usedPercent: 65, hasExpiration: true}
	higherUsage := quotaMetrics{timeToReset: earliest, usedPercent: 67, hasExpiration: true}

	if got := compareQuotaMetrics(lowerUsage, higherUsage, earliest); got != -1 {
		t.Fatalf("compareQuotaMetrics() = %d, want -1 for lower usage in same reset cohort", got)
	}

	// Advancing time across an old duration-based bucket boundary must not change selection.
	advance := 30 * time.Second
	lowerUsage.timeToReset -= advance
	higherUsage.timeToReset -= advance
	if got := compareQuotaMetrics(lowerUsage, higherUsage, earliest-advance); got != -1 {
		t.Fatalf("compareQuotaMetrics() after time advance = %d, want -1", got)
	}

	lowerUsage.timeToReset = earliest + 5*time.Minute - time.Nanosecond
	if got := compareQuotaMetrics(lowerUsage, higherUsage, earliest); got != -1 {
		t.Fatalf("compareQuotaMetrics() just inside cohort boundary = %d, want -1", got)
	}

	lowerUsage.timeToReset = earliest + 5*time.Minute
	if got := compareQuotaMetrics(lowerUsage, higherUsage, earliest); got != 1 {
		t.Fatalf("compareQuotaMetrics() at next cohort boundary = %d, want 1", got)
	}
}

func TestFillFirstSelectorPick_NearbyQuotaResetsStayInSameCohort(t *testing.T) {
	t.Parallel()

	now := time.Now()
	snapshots := map[string]QuotaWindowState{
		"hey": {
			LastFetchedAt: now,
			Windows:       []QuotaWindow{{Name: "seven_day", ResetAt: now.Add(10 * time.Hour), UsedPercent: 67}},
		},
		"rwa": {
			LastFetchedAt: now,
			Windows:       []QuotaWindow{{Name: "seven_day", ResetAt: now.Add(10*time.Hour + 47*time.Second), UsedPercent: 65}},
		},
		"plus": {
			LastFetchedAt: now,
			Windows:       []QuotaWindow{{Name: "seven_day", ResetAt: now.Add(34 * time.Hour), UsedPercent: 0}},
		},
	}
	ctx := WithQuotaSnapshots(context.Background(), snapshots)

	for _, auths := range [][]*Auth{
		{{ID: "hey", Provider: "codex"}, {ID: "rwa", Provider: "codex"}, {ID: "plus", Provider: "codex"}},
		{{ID: "plus", Provider: "codex"}, {ID: "rwa", Provider: "codex"}, {ID: "hey", Provider: "codex"}},
	} {
		got, err := NewFillFirstSelector(quotaTestSettings()).Pick(ctx, "codex", "gpt-5.6-sol", cliproxyexecutor.Options{}, auths)
		if err != nil {
			t.Fatalf("Pick() error = %v", err)
		}
		if got.ID != "rwa" {
			t.Fatalf("Pick() auth.ID = %q, want %q", got.ID, "rwa")
		}
	}
}

func TestFillFirstSelectorPick_AntigravityPrefersGeminiWeekly(t *testing.T) {
	t.Parallel()

	now := time.Now()
	snapshots := map[string]QuotaWindowState{
		// Weekly bucket just reset, so Antigravity omits its reset time; the 5-hour
		// window still carries earlier usage. Nothing weekly is about to expire here.
		"fresh": {LastFetchedAt: now, Windows: []QuotaWindow{
			{Name: "gemini-weekly"},
			{Name: "gemini-5h", ResetAt: now.Add(150 * time.Minute), UsedPercent: 40},
		}},
		// Fetched before its weekly reset passed: the bucket has refilled since.
		"rolled": {LastFetchedAt: now.Add(-6 * time.Hour), Windows: []QuotaWindow{
			{Name: "gemini-weekly", ResetAt: now.Add(-time.Hour), UsedPercent: 95},
			{Name: "gemini-5h", ResetAt: now.Add(-2 * time.Hour), UsedPercent: 10},
		}},
		// Soonest 5-hour reset, but the weekly bucket resets later.
		"a": {LastFetchedAt: now, Windows: []QuotaWindow{
			{Name: "gemini-weekly", ResetAt: now.Add(96 * time.Hour), UsedPercent: 30},
			{Name: "gemini-5h", ResetAt: now.Add(time.Hour), UsedPercent: 30},
		}},
		// Idle for longer than stale_threshold: its weekly reset time is still valid,
		// so it must keep ranking first instead of becoming "unknown".
		"idle": {LastFetchedAt: now.Add(-5 * time.Hour), Windows: []QuotaWindow{
			{Name: "gemini-weekly", ResetAt: now.Add(48 * time.Hour), UsedPercent: 60},
			{Name: "gemini-5h", ResetAt: now.Add(-4 * time.Hour), UsedPercent: 10},
		}},
	}
	settings := QuotaRefreshSettings{Enabled: true, StaleThreshold: time.Hour, EnabledProviders: []string{"antigravity"}}
	auths := []*Auth{{ID: "fresh", Provider: "antigravity"}, {ID: "rolled", Provider: "antigravity"}, {ID: "a", Provider: "antigravity"}, {ID: "idle", Provider: "antigravity"}}
	ranked := rankAuthsByQuota(auths, snapshots, settings, "", now)
	got := make([]string, len(ranked))
	for i, auth := range ranked {
		got[i] = auth.ID
	}
	// Soonest weekly reset first; full buckets (0% used, tied, so by ID) last.
	if want := []string{"idle", "a", "fresh", "rolled"}; !slices.Equal(got, want) {
		t.Fatalf("rankAuthsByQuota() = %v, want %v", got, want)
	}
}

// capacityTestExecutor gives each credential `slots` reservations that are
// held until the test calls release.
type capacityTestExecutor struct {
	schedulerTestExecutor
	limited  bool
	slots    int
	mu       sync.Mutex
	reserved map[string]int
	changed  chan struct{}
	waiting  chan struct{}
}

func newCapacityTestExecutor(slots int) *capacityTestExecutor {
	return &capacityTestExecutor{
		schedulerTestExecutor: schedulerTestExecutor{provider: "antigravity"},
		limited:               true,
		slots:                 slots,
		reserved:              map[string]int{},
		changed:               make(chan struct{}),
		waiting:               make(chan struct{}, 8),
	}
}

func (e *capacityTestExecutor) CapacityLimited() bool { return e.limited }

func (e *capacityTestExecutor) ReserveCapacity(_ context.Context, auth *Auth, _ string, force bool) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !force && e.reserved[auth.ID] >= e.slots {
		return false
	}
	e.reserved[auth.ID]++
	return true
}

func (e *capacityTestExecutor) WaitCapacity(ctx context.Context, auths []*Auth) error {
	for {
		e.mu.Lock()
		for _, auth := range auths {
			if e.reserved[auth.ID] < e.slots {
				e.mu.Unlock()
				return nil
			}
		}
		changed := e.changed
		e.mu.Unlock()
		e.waiting <- struct{}{}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}

func (e *capacityTestExecutor) release(id string) {
	e.mu.Lock()
	e.reserved[id]--
	close(e.changed)
	e.changed = make(chan struct{})
	e.mu.Unlock()
}

func (e *capacityTestExecutor) reservedSnapshot() map[string]int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return maps.Clone(e.reserved)
}

func TestManagerSelectAuth_FillFirstSpillsOverBusyCredential(t *testing.T) {
	exec := newCapacityTestExecutor(1)
	manager := NewManager(nil, NewFillFirstSelector(QuotaRefreshSettings{}), nil)
	manager.executors["antigravity"] = exec
	for _, id := range []string{"a", "b", "c"} {
		if _, errRegister := manager.Register(context.Background(), &Auth{ID: id, Provider: "antigravity"}); errRegister != nil {
			t.Fatalf("Register(%s) error = %v", id, errRegister)
		}
	}
	if manager.useSchedulerFastPath() {
		t.Fatal("useSchedulerFastPath() = true, want false while a capacity cap is configured")
	}

	// Three picks before any request starts, as when a burst arrives at once:
	// each must see the earlier picks' slots as taken.
	for i, want := range []string{"a", "b", "c"} {
		got, errSelect := manager.SelectAuth(context.Background(), "antigravity", "", cliproxyexecutor.Options{})
		if errSelect != nil || got == nil || got.ID != want {
			t.Fatalf("pick %d: SelectAuth() = %v, %v; want %s", i+1, authIDOrNil(got), errSelect, want)
		}
	}

	// A pick whose request takes no slot, such as a token count, neither waits
	// nor reserves.
	got, errSelect := manager.SelectAuth(withoutCapacityWait(context.Background()), "antigravity", "", cliproxyexecutor.Options{})
	if errSelect != nil || got == nil || got.ID != "a" {
		t.Fatalf("no-wait pick: SelectAuth() = %v, %v; want a", authIDOrNil(got), errSelect)
	}
	if got := exec.reservedSnapshot(); !maps.Equal(got, map[string]int{"a": 1, "b": 1, "c": 1}) {
		t.Fatalf("reserved = %v, want one slot on each credential", got)
	}

	// With every slot taken, the next pick waits on all three credentials and
	// takes the first to free a slot, here not the first in fill-first order,
	// instead of queueing behind the first credential.
	type pick struct {
		auth *Auth
		err  error
	}
	overflow := make(chan pick, 1)
	go func() {
		got, errSelect := manager.SelectAuth(context.Background(), "antigravity", "", cliproxyexecutor.Options{})
		overflow <- pick{got, errSelect}
	}()
	select {
	case got := <-overflow:
		t.Fatalf("overflow pick returned %v, %v before any slot freed; want it to wait", authIDOrNil(got.auth), got.err)
	case <-exec.waiting:
	}
	exec.release("b")
	if got := <-overflow; got.err != nil || got.auth == nil || got.auth.ID != "b" {
		t.Fatalf("overflow pick: SelectAuth() = %v, %v; want b", authIDOrNil(got.auth), got.err)
	}
	if got := exec.reservedSnapshot(); !maps.Equal(got, map[string]int{"a": 1, "b": 1, "c": 1}) {
		t.Fatalf("reserved = %v, want one slot on each credential", got)
	}

	// A waiting pick ends when its request is canceled.
	ctx, cancel := context.WithCancel(context.Background())
	canceled := make(chan error, 1)
	go func() {
		_, errSelect := manager.SelectAuth(ctx, "antigravity", "", cliproxyexecutor.Options{})
		canceled <- errSelect
	}()
	<-exec.waiting
	cancel()
	if errSelect := <-canceled; !errors.Is(errSelect, context.Canceled) {
		t.Fatalf("canceled overflow pick: SelectAuth() error = %v, want context.Canceled", errSelect)
	}

	exec.limited = false
	if !manager.useSchedulerFastPath() {
		t.Fatal("useSchedulerFastPath() = false, want true without a capacity cap")
	}
}

func authIDOrNil(auth *Auth) any {
	if auth == nil {
		return nil
	}
	return auth.ID
}
