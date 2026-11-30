package quota

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestClaudeProviderUsageResetWindows(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		windows     string
		wantNames   []string
		wantPercent []float64
		wantShare   []float64
	}{
		{name: "actual zero", windows: `"five_hour":{"utilization":0,"resets_at":"2027-01-02T03:04:05Z"}`, wantNames: []string{"five_hour"}, wantPercent: []float64{0}},
		{name: "low usage is a percentage", windows: `"five_hour":{"utilization":1,"resets_at":"2027-01-02T03:04:05Z"}`, wantNames: []string{"five_hour"}, wantPercent: []float64{1}},
		{name: "missing is not zero", windows: `"five_hour":{"resets_at":"2027-01-02T03:04:05Z"}`},
		{name: "null is not zero", windows: `"five_hour":{"utilization":null,"resets_at":"2027-01-02T03:04:05Z"}`},
		{name: "negative is not zero", windows: `"five_hour":{"utilization":-1,"resets_at":"2027-01-02T03:04:05Z"}`},
		{name: "model specific windows", windows: `"seven_day_opus":{"utilization":0.5,"resets_at":"2027-01-02T03:04:05Z"},"seven_day_sonnet":{"utilization":100,"resets_at":"2027-01-03T03:04:05Z"}`, wantNames: []string{"seven_day_opus", "seven_day_sonnet"}, wantPercent: []float64{0.5, 100}},
		// Trimmed from a live response: Fable is a scoped weekly limit worth 50% of the weekly limit.
		{name: "scoped weekly limit", windows: `"seven_day":{"utilization":97.0,"resets_at":"2026-12-01T08:59:59.665521+00:00"},"limits":[{"kind":"weekly_all","group":"weekly","percent":97,"resets_at":"2026-12-01T08:59:59.665521+00:00","scope":null},{"kind":"weekly_scoped","group":"weekly","percent":7,"resets_at":"2026-12-01T08:59:59.665708+00:00","scope":{"model":{"id":null,"display_name":"Fable"},"surface":null}}],"weekly_scoped_shares":[{"limit_index":1,"used_percent_of_weekly":4,"allowance_percent_of_weekly":50}]`, wantNames: []string{"seven_day", "seven_day_fable"}, wantPercent: []float64{97, 7}, wantShare: []float64{0, 50}},
		{name: "scoped weekly limit without a reset time", windows: `"seven_day":{"utilization":3,"resets_at":"2026-12-01T08:59:59Z"},"limits":[{"kind":"session","percent":0,"resets_at":null},{"kind":"weekly_scoped","percent":0,"resets_at":null,"scope":{"model":{"display_name":"Fable"}}}],"weekly_scoped_shares":[{"limit_index":1,"allowance_percent_of_weekly":50}]`, wantNames: []string{"seven_day", "seven_day_fable"}, wantPercent: []float64{3, 0}, wantShare: []float64{0, 50}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprintf(w, "{%s}", tc.windows)
			}))
			t.Cleanup(srv.Close)
			target, err := url.Parse(srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			provider := NewClaudeQuotaProvider()
			provider.client = &http.Client{Transport: &rewriteHostTransport{target: target, base: http.DefaultTransport}}
			windows, err := provider.FetchWindows(context.Background(), &auth.Auth{ID: "usage-window-fixture", Metadata: map[string]any{"access_token": "fixture-only"}}, "")
			if len(tc.wantNames) == 0 {
				if !errors.Is(err, auth.ErrQuotaSchemaMismatch) {
					t.Fatalf("unusable usage should not become healthy zero: windows=%+v err=%v", windows, err)
				}
				return
			}
			if err != nil || len(windows) != len(tc.wantNames) {
				t.Fatalf("windows=%+v err=%v", windows, err)
			}
			for i, window := range windows {
				if window.Name != tc.wantNames[i] || window.UsedPercent != tc.wantPercent[i] {
					t.Fatalf("window=%+v, want %s at %v%%", window, tc.wantNames[i], tc.wantPercent[i])
				}
				if tc.wantShare != nil && window.WeeklySharePercent != tc.wantShare[i] {
					t.Fatalf("window=%+v, want weekly share %v%%", window, tc.wantShare[i])
				}
				if !window.ResetAt.After(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)) {
					t.Fatalf("window=%+v has no reset time", window)
				}
			}
		})
	}
}
