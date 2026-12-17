package openai

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const codexSample = `[{"provider":"codex","usage":{"accountEmail":"me@example.com",
"primary":{"usedPercent":12,"resetsAt":"2026-11-03T10:00:12Z","windowMinutes":300},
"secondary":{"usedPercent":41.5,"resetsAt":"2026-11-04T08:00:14Z","windowMinutes":10080},
"codexResetCredits":{"availableCount":2}},"credits":{"remaining":5}}]`

func TestParseCodex(t *testing.T) {
	c, err := ParseCodex([]byte(codexSample))
	if err != nil {
		t.Fatal(err)
	}
	if c.Session.Percent != 12 || c.Week.Percent != 41.5 || c.FreeResets != 2 || c.Account != "me@example.com" {
		t.Errorf("unexpected: %+v session=%+v week=%+v", c, c.Session, c.Week)
	}
	if c.Session.ResetsAt.IsZero() {
		t.Error("reset time not parsed")
	}
	for _, bad := range []string{`[]`, `{}`, `[{"usage":{}}]`} {
		if _, err := ParseCodex([]byte(bad)); err == nil {
			t.Errorf("ParseCodex(%s) must fail", bad)
		}
	}
}

func TestParseCostsSortsByModel(t *testing.T) {
	b, err := ParseCosts([]byte(`{"data":[{"results":[
		{"amount":{"value":0.03},"line_item":"gpt-b, input"},
		{"amount":{"value":2.0},"line_item":"gpt-a, output"},
		{"amount":{"value":0.15},"line_item":"gpt-a, input"},
		{"amount":{"value":0.01},"line_item":""}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if b.TodayUSD < 2.18 || b.TodayUSD > 2.20 {
		t.Errorf("total = %v", b.TodayUSD)
	}
	if len(b.ByModel) != 3 || b.ByModel[0].Model != "gpt-a" || b.ByModel[2].Model != "other" {
		t.Errorf("by model = %+v", b.ByModel)
	}
}

func TestFetchIndependentHalves(t *testing.T) {
	var gotAuth, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotQuery = r.Header.Get("Authorization"), r.URL.RawQuery
		_, _ = w.Write([]byte(`{"data":[{"results":[{"amount":{"value":1.5},"line_item":"gpt-a, x"}]}]}`))
	}))
	defer srv.Close()

	c := New("/fake/codexbar", "sk-admin")
	c.Endpoint = srv.URL
	c.Now = func() time.Time { return time.Date(2026, 11, 3, 15, 4, 5, 0, time.UTC) }
	c.Run = func(context.Context, string, ...string) ([]byte, error) { return []byte(codexSample), nil }
	o, err := c.Fetch(context.Background())
	if err != nil || o.Codex == nil || o.Billing == nil {
		t.Fatalf("both halves: %+v %v", o, err)
	}
	if gotAuth != "Bearer sk-admin" {
		t.Errorf("auth = %q", gotAuth)
	}
	if want := "start_time=1793664000"; !strings.Contains(gotQuery, want) {
		t.Errorf("query %q lacks %q (UTC midnight)", gotQuery, want)
	}

	// Codex broken, billing fine: still a result, with the error flagged.
	c.Run = func(context.Context, string, ...string) ([]byte, error) { return []byte("garbage"), nil }
	o, err = c.Fetch(context.Background())
	if err != nil || o.Codex != nil || !o.CodexErr || o.Billing == nil {
		t.Fatalf("partial: %+v %v", o, err)
	}

	// Billing rejected, Codex fine.
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	defer bad.Close()
	c.Endpoint = bad.URL
	c.Run = func(context.Context, string, ...string) ([]byte, error) { return []byte(codexSample), nil }
	o, err = c.Fetch(context.Background())
	if err != nil || o.Codex == nil || !o.BillingErr {
		t.Fatalf("billing failure: %+v %v", o, err)
	}

	// Everything broken is an error.
	c.Run = func(context.Context, string, ...string) ([]byte, error) { return nil, context.DeadlineExceeded }
	if _, err := c.Fetch(context.Background()); err == nil {
		t.Fatal("expected an error when nothing could be read")
	}
}

func TestCodexAuthErrorClassification(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want bool
	}{
		{"auth kind", `[{"provider":"codex","error":{"code":1,"kind":"auth","message":"Not logged in"}}]`, true},
		{"login message", `[{"provider":"codex","error":{"code":1,"kind":"provider","message":"Login required"}}]`, true},
		{"network error", `[{"provider":"codex","error":{"code":1,"kind":"provider","message":"connection timed out"}}]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseCodex([]byte(tc.body))
			if err == nil {
				t.Fatal("expected an error")
			}
			if got := errors.Is(err, ErrCodexAuth); got != tc.want {
				t.Errorf("Is(ErrCodexAuth) = %v, want %v (%v)", got, tc.want, err)
			}
		})
	}
}

func TestNotConfigured(t *testing.T) {
	c := New("", "")
	c.CodexBarBin = ""
	t.Setenv("PATH", t.TempDir())
	if c.Configured() {
		t.Error("no codexbar and no key must report not configured")
	}
	if _, err := c.Fetch(context.Background()); err == nil {
		t.Error("fetch without configuration must fail")
	}
}

func TestAdditionalUsageOnlyQueriesEnabledProviders(t *testing.T) {
	c := New("codexbar", "")
	c.Run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		switch strings.Join(args, " ") {
		case "config providers --json":
			return []byte(`[{"provider":"codex","enabled":true},
{"provider":"claude","enabled":true},{"provider":"cursor","enabled":false},
{"provider":"gemini","displayName":"Gemini","enabled":true}]`), nil
		case "usage --provider gemini --format json":
			return []byte(`[{"usage":{"primary":{"usedPercent":96,"windowMinutes":1440,
"resetsAt":"2026-11-29T00:00:00Z"}}}]`), nil
		default:
			t.Errorf("unexpected command: %v", args)
			return nil, nil
		}
	}
	got, err := c.AdditionalUsage(context.Background())
	if err != nil || len(*got) != 1 {
		t.Fatalf("providers = %v, err = %v", got, err)
	}
	p := (*got)[0]
	if p.Name != "Gemini" || len(p.Windows) != 1 || p.Windows[0].Percent != 96 || p.Windows[0].Label != "1d" || p.Windows[0].ResetsAt.IsZero() {
		t.Fatalf("provider = %+v", p)
	}
}

// Kimi reports the 5-hour limit as the secondary window and the monthly Total
// usage pool both as a window (with reset time) and as a details card; the
// card must not double-report the pool.
func TestAdditionalUsageParsesExtraRateWindows(t *testing.T) {
	c := New("codexbar", "")
	c.Run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		switch strings.Join(args, " ") {
		case "config providers --json":
			return []byte(`[{"provider":"kimi","displayName":"Kimi","enabled":true}]`), nil
		case "usage --provider kimi --format json":
			return []byte(`[{"usage":{"primary":null,
"secondary":{"usedPercent":61,"windowMinutes":300,"resetsAt":"2026-12-13T11:02:30Z"},
"tertiary":null,
"extraRateWindows":[{"id":"kimi-monthly","title":"Total usage",
"window":{"usedPercent":14.87,"windowMinutes":43200,"resetsAt":"2027-01-12T00:00:00Z"}}],
"details":[{"title":"Total usage","rows":[
{"label":"Kimi Code","progress":{"total":1,"used":0.1341}},
{"label":"Other features","progress":{"total":1,"used":0.0016}}]}]}}]`), nil
		default:
			t.Errorf("unexpected command: %v", args)
			return nil, nil
		}
	}
	got, err := c.AdditionalUsage(context.Background())
	if err != nil || len(*got) != 1 {
		t.Fatalf("providers = %v, err = %v", got, err)
	}
	w := (*got)[0].Windows
	if len(w) != 2 || w[0].Label != "5h" || w[0].Percent != 61 {
		t.Fatalf("windows = %+v", w)
	}
	if w[1].Label != "monthly" || w[1].Percent != 14.87 || w[1].ResetsAt.IsZero() {
		t.Fatalf("monthly pool = %+v", w[1])
	}
	if (*got)[0].CapturedAt.IsZero() {
		t.Error("provider must record when it was captured")
	}
}

// A provider error from CodexBar is kept as a short reason for the message.
func TestAdditionalUsageSurfacesProviderError(t *testing.T) {
	c := New("codexbar", "")
	c.Run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		switch strings.Join(args, " ") {
		case "config providers --json":
			return []byte(`[{"provider":"kimi","displayName":"Kimi","enabled":true}]`), nil
		case "usage --provider kimi --format json":
			return []byte(`[{"provider":"kimi","error":{"code":1,"kind":"provider","message":"Kimi auth token is invalid or expired\nplease re-login"},"source":"auto"}]`), nil
		default:
			t.Errorf("unexpected command: %v", args)
			return nil, nil
		}
	}
	got, err := c.AdditionalUsage(context.Background())
	if err != nil || len(*got) != 1 {
		t.Fatalf("providers = %v, err = %v", got, err)
	}
	p := (*got)[0]
	if p.Err != "Kimi auth token is invalid or expired please re-login" || len(p.Windows) != 0 {
		t.Fatalf("provider = %+v", p)
	}
	if !p.AuthErr {
		t.Error("expired Kimi token must set AuthErr")
	}
}

// Without the window form the monthly pool still shows, named after the card.
func TestAdditionalUsageFallsBackToDetailCards(t *testing.T) {
	c := New("codexbar", "")
	c.Run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		switch strings.Join(args, " ") {
		case "config providers --json":
			return []byte(`[{"provider":"kimi","displayName":"Kimi","enabled":true}]`), nil
		case "usage --provider kimi --format json":
			return []byte(`[{"usage":{
"details":[{"title":"Total usage","rows":[
{"id":"kimi-monthly-code","label":"Kimi Code","progress":{"total":1,"used":0.1341}}]}]}}]`), nil
		default:
			t.Errorf("unexpected command: %v", args)
			return nil, nil
		}
	}
	got, err := c.AdditionalUsage(context.Background())
	if err != nil || len(*got) != 1 {
		t.Fatalf("providers = %v, err = %v", got, err)
	}
	w := (*got)[0].Windows
	if len(w) != 1 || w[0].Label != "monthly" || math.Abs(w[0].Percent-13.41) > 0.001 {
		t.Fatalf("windows = %+v", w)
	}
}
