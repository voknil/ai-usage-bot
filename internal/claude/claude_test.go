package claude

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const cliSample = `You are currently using your subscription to power your Claude Code usage

Current session: 19% used · resets Nov 3 at 11:30am (Europe/Moscow)
Current week (all models): 34% used · resets Nov 6 at 8am (Europe/Moscow)
Current week (Fable): 0% used · resets Nov 6 at 8am (Europe/Moscow)

What's contributing to your limits usage?
`

func TestParseCLI(t *testing.T) {
	now := time.Date(2026, 11, 3, 5, 0, 0, 0, time.UTC)
	u, err := ParseCLI(cliSample, now)
	if err != nil {
		t.Fatal(err)
	}
	if u.Session == nil || u.Session.Percent != 19 {
		t.Fatalf("session = %+v", u.Session)
	}
	if want := time.Date(2026, 11, 3, 8, 30, 0, 0, time.UTC); !u.Session.ResetsAt.Equal(want) {
		t.Errorf("session reset = %v, want %v", u.Session.ResetsAt, want)
	}
	if u.Week == nil || u.Week.Percent != 34 {
		t.Fatalf("week = %+v", u.Week)
	}
	if want := time.Date(2026, 11, 6, 5, 0, 0, 0, time.UTC); !u.Week.ResetsAt.Equal(want) {
		t.Errorf("week reset = %v, want %v", u.Week.ResetsAt, want)
	}
	if len(u.Others) != 1 || u.Others[0].Label != "Fable" || u.Others[0].Percent != 0 {
		t.Errorf("others = %+v", u.Others)
	}
}

func TestParseCLIYearRollover(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	u, err := ParseCLI("Current week (all models): 10% used · resets Jan 2 at 8am (UTC)\n", now)
	if err != nil {
		t.Fatal(err)
	}
	if u.Week.ResetsAt.Year() != 2027 {
		t.Errorf("reset year = %d, want 2027", u.Week.ResetsAt.Year())
	}
}

func TestParseCLIMinutesAndGarbage(t *testing.T) {
	now := time.Date(2026, 11, 3, 5, 0, 0, 0, time.UTC)
	u, err := ParseCLI("Current session: 5.5% used · resets Nov 3 at 6:45pm (UTC)\n", now)
	if err != nil || u.Session.Percent != 5.5 || u.Session.ResetsAt.Hour() != 18 || u.Session.ResetsAt.Minute() != 45 {
		t.Fatalf("got %+v, %v", u, err)
	}
	if _, err := ParseCLI("nothing useful here", now); err == nil {
		t.Error("garbage must be rejected")
	}
	u, err = ParseCLI("Current session: 7% used\n", now)
	if err != nil || !u.Session.ResetsAt.IsZero() {
		t.Errorf("a missing reset must leave the time zero: %+v %v", u, err)
	}
}

func TestParseAPI(t *testing.T) {
	body := `{"five_hour":{"utilization":12.5,"resets_at":"2026-11-03T08:30:00Z"},
	"seven_day":{"utilization":40,"resets_at":"2026-11-06T05:00:00Z"},
	"seven_day_opus":{"utilization":3,"resets_at":null},"seven_day_sonnet":null}`
	u, err := ParseAPI([]byte(body), time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	if u.Session.Percent != 12.5 || u.Week.Percent != 40 || len(u.Others) != 1 || u.Others[0].Label != "Opus" {
		t.Errorf("unexpected: %+v", u)
	}
	if _, err := ParseAPI([]byte(`{}`), time.Now()); err == nil {
		t.Error("an empty response must be rejected")
	}
	if _, err := ParseAPI([]byte(`nope`), time.Now()); err == nil {
		t.Error("invalid JSON must be rejected")
	}
}

func credsFile(t *testing.T, token string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "creds.json")
	if err := os.WriteFile(p, []byte(`{"claudeAiOauth":{"accessToken":"`+token+`"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestFetchPrefersAPIAndFallsBackToCLI(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"five_hour":{"utilization":50,"resets_at":"2026-11-03T08:30:00Z"}}`))
	}))
	defer srv.Close()

	c := New("", credsFile(t, "tok"))
	c.Endpoint = srv.URL
	c.Run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if len(args) == 1 && args[0] == "--version" {
			return []byte("2.1.0 (Claude Code)"), nil
		}
		t.Fatal("CLI must not run when the API works")
		return nil, nil
	}
	u, err := c.Fetch(context.Background())
	if err != nil || u.Source != "oauth_api" || u.Session.Percent != 50 || gotAuth != "Bearer tok" {
		t.Fatalf("api path: %+v %v auth=%q", u, err, gotAuth)
	}

	// Without credentials the CLI is used.
	c = New("/fake/claude", filepath.Join(t.TempDir(), "missing.json"))
	c.Run = func(_ context.Context, bin string, args ...string) ([]byte, error) {
		if bin != "/fake/claude" || len(args) != 1 || args[0] != "/usage" {
			t.Errorf("unexpected command %s %v", bin, args)
		}
		return []byte(cliSample), nil
	}
	u, err = c.Fetch(context.Background())
	if err != nil || u.Source != "cli" || u.Week.Percent != 34 {
		t.Fatalf("cli path: %+v %v", u, err)
	}
}

func TestFetchAPIUnauthorized(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "expired", http.StatusUnauthorized)
	}))
	defer srv.Close()
	c := New("", credsFile(t, "tok"))
	c.Endpoint = srv.URL
	if _, err := c.FetchAPI(context.Background()); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("401 must wrap ErrUnauthorized, got %v", err)
	}
}

func TestAccountFromConfigFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".claude.json")
	if err := os.WriteFile(path, []byte(`{"oauthAccount":{"emailAddress":"user@example.com"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c := New("", filepath.Join(t.TempDir(), "missing.json"))
	c.ConfigFile = path
	if got := c.Account(); got != "user@example.com" {
		t.Fatalf("Account() = %q", got)
	}
	c.ConfigFile = filepath.Join(t.TempDir(), "missing.json")
	if got := c.Account(); got != "" {
		t.Fatalf("missing config must return empty account, got %q", got)
	}
}

func TestFetchBothFail(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "no", http.StatusTooManyRequests)
	}))
	defer srv.Close()
	c := New("/fake/claude", credsFile(t, "tok"))
	c.Endpoint = srv.URL
	c.Run = func(context.Context, string, ...string) ([]byte, error) { return []byte("garbage"), nil }
	if _, err := c.Fetch(context.Background()); err == nil {
		t.Fatal("expected an error when every source fails")
	}
}

func TestAvailable(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if New("", filepath.Join(t.TempDir(), "none.json")).Available() {
		t.Error("nothing installed must report unavailable")
	}
	if !New("/x/claude", "").Available() {
		t.Error("a configured binary counts as available")
	}
	if !New("", credsFile(t, "tok")).Available() {
		t.Error("an existing credentials file counts as available")
	}
}

func TestParseAPILimitsAndCreditsOff(t *testing.T) {
	body, err := os.ReadFile("testdata/usage_max_credits_off.json")
	if err != nil {
		t.Fatal(err)
	}
	u, err := ParseAPI(body, time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	if u.Session == nil || u.Session.Percent != 38 || u.Week == nil || u.Week.Percent != 4 {
		t.Fatalf("windows: %+v %+v", u.Session, u.Week)
	}
	// The model-scoped limit lives only in limits[]; the old top-level keys do not carry it.
	if len(u.Others) != 1 || u.Others[0].Label != "Fable" || u.Others[0].Percent != 0 {
		t.Fatalf("others = %+v", u.Others)
	}
	if u.Extra == nil || u.Extra.Enabled || !u.Extra.EverEnabled || u.Extra.Reason != "turned off" {
		t.Fatalf("extra = %+v", u.Extra)
	}
}

func TestParseAPICreditsOn(t *testing.T) {
	body := `{"five_hour":{"utilization":10,"resets_at":"2026-11-03T08:30:00Z"},
	"extra_usage":{"is_enabled":true,"monthly_limit":10000,"used_credits":8000.0,"utilization":80.0,"currency":"USD","decimal_places":2,"credits_ever_enabled":true},
	"spend":{"used":{"amount_minor":8000,"currency":"USD","exponent":2},"limit":{"amount_minor":10000,"currency":"USD","exponent":2},"percent":80,"enabled":true,
	"balance":{"amount_minor":2500,"currency":"USD","exponent":2}}}`
	u, err := ParseAPI([]byte(body), time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	x := u.Extra
	if x == nil || !x.Enabled || x.Currency != "USD" || x.Used != 80 || x.Limit == nil || *x.Limit != 100 || x.Percent == nil || *x.Percent != 80 {
		t.Fatalf("extra = %+v", x)
	}
	if x.Balance == nil || *x.Balance != 25 {
		t.Errorf("balance = %v", x.Balance)
	}
}

func TestParseAPISpendLimitReachedAndNoCap(t *testing.T) {
	u, err := ParseAPI([]byte(`{"five_hour":{"utilization":1},"extra_usage":{"is_enabled":false,"spend_limit_reached":true,"credits_ever_enabled":true,"used_credits":5000,"monthly_limit":5000,"decimal_places":2}}`), time.Unix(0, 0))
	if err != nil || u.Extra == nil || u.Extra.Reason != "spend limit reached" || u.Extra.Used != 50 {
		t.Fatalf("limit reached: %+v %v", u.Extra, err)
	}
	u, err = ParseAPI([]byte(`{"five_hour":{"utilization":1},"extra_usage":{"is_enabled":true,"monthly_limit":null,"used_credits":1240,"decimal_places":2,"currency":"USD"}}`), time.Unix(0, 0))
	if err != nil || u.Extra == nil || u.Extra.Limit != nil || u.Extra.Used != 12.4 {
		t.Fatalf("no cap: %+v %v", u.Extra, err)
	}
}

func TestParseAPIFallsBackToTopLevelWindows(t *testing.T) {
	// Older server variants have no limits array; Sonnet/Opus must still appear once.
	body := `{"five_hour":{"utilization":5},"seven_day":{"utilization":6},"seven_day_sonnet":{"utilization":7},"limits":[]}`
	u, err := ParseAPI([]byte(body), time.Unix(0, 0))
	if err != nil || u.Session.Percent != 5 || u.Week.Percent != 6 || len(u.Others) != 1 || u.Others[0].Label != "Sonnet" {
		t.Fatalf("got %+v %v", u, err)
	}
	// A model present in limits[] must not be duplicated by its top-level key.
	body = `{"five_hour":{"utilization":5},"seven_day_sonnet":{"utilization":7},
	"limits":[{"kind":"weekly_scoped","percent":7,"scope":{"model":{"display_name":"Sonnet"}}}]}`
	u, err = ParseAPI([]byte(body), time.Unix(0, 0))
	if err != nil || len(u.Others) != 1 {
		t.Fatalf("duplicate model rows: %+v %v", u, err)
	}
}

func TestKeychainTokenAndUserAgent(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("keychain lookup is macOS only")
	}
	var gotAuth, gotUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotUA = r.Header.Get("Authorization"), r.Header.Get("User-Agent")
		_, _ = w.Write([]byte(`{"five_hour":{"utilization":50}}`))
	}))
	defer srv.Close()

	c := New("/fake/claude", filepath.Join(t.TempDir(), "missing.json"))
	c.Endpoint = srv.URL
	c.Keychain = true
	c.Run = func(_ context.Context, bin string, args ...string) ([]byte, error) {
		switch bin {
		case "security":
			if got := strings.Join(args, " "); got != "find-generic-password -s Claude Code-credentials -w" {
				t.Errorf("unexpected security args: %q", got)
			}
			return []byte(`{"claudeAiOauth":{"accessToken":"kc-tok"}}`), nil
		case "/fake/claude":
			return []byte("2.1.319 (Claude Code)\n"), nil
		}
		t.Fatalf("unexpected command %s", bin)
		return nil, nil
	}
	u, err := c.Fetch(context.Background())
	if err != nil || u.Source != "oauth_api" || gotAuth != "Bearer kc-tok" || gotUA != "claude-code/2.1.319" {
		t.Fatalf("keychain path: %+v %v auth=%q ua=%q", u, err, gotAuth, gotUA)
	}

	// Keychain disabled: the same setup must not touch it and falls back to the CLI.
	c = New("/fake/claude", filepath.Join(t.TempDir(), "missing.json"))
	c.Endpoint = srv.URL
	c.Run = func(_ context.Context, bin string, args ...string) ([]byte, error) {
		if bin == "security" {
			t.Fatal("keychain must stay untouched unless enabled")
		}
		return []byte(cliSample), nil
	}
	if u, err = c.Fetch(context.Background()); err != nil || u.Source != "cli" {
		t.Fatalf("disabled keychain: %+v %v", u, err)
	}
}
