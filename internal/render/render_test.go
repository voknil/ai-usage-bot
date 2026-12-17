package render

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/voknil/ai-usage-bot/internal/alerts"
	"github.com/voknil/ai-usage-bot/internal/claude"
	"github.com/voknil/ai-usage-bot/internal/usage"
)

var (
	msk = time.FixedZone("MSK", 3*3600)
	now = time.Date(2026, 11, 3, 9, 25, 0, 0, msk) // Tue
)

func at(h, m int, day int) time.Time { return time.Date(2026, 11, day, h, m, 0, 0, msk) }

func full() Snapshot {
	return Snapshot{
		ClaudeEnabled: true,
		Claude: &usage.Claude{
			CapturedAt: at(9, 20, 3),
			Session:    &usage.Window{Label: "Current session", Percent: 19, ResetsAt: at(11, 30, 3)},
			Week:       &usage.Window{Label: "All models", Percent: 34, ResetsAt: at(8, 0, 6)},
			Others:     []usage.Window{{Label: "Fable", Percent: 0, ResetsAt: at(8, 0, 6)}},
		},
		OpenAI: &usage.OpenAI{
			Codex: &usage.Codex{
				Session:    &usage.Window{Percent: 0, ResetsAt: at(13, 0, 3)},
				Week:       &usage.Window{Percent: 16, ResetsAt: at(11, 0, 4)},
				FreeResets: 2,
			},
			Billing: &usage.Billing{TodayUSD: 2.19, ByModel: []usage.ModelCost{{Model: "gpt-a", USD: 2.15}, {Model: "gpt-b", USD: 0.03}}},
		},
		Services: []ServiceView{
			{Name: "Anthropic", Svc: &usage.Service{Indicator: "none", Summary: "All Systems Operational"}},
			{Name: "OpenAI", Svc: &usage.Service{Indicator: "none", Summary: "All Systems Operational"}},
		},
	}
}

func TestStatusGolden(t *testing.T) {
	want := `🟢 Claude · 5h 19% · week 34%
🟢 Codex · 5h 0% · week 16%

◆ Claude Code
🟢 5h · 19% · resets 11:30
🟢 Weekly · 34% · resets Fri 08:00
🟢 Fable · 0% · resets Fri 08:00

◆ OpenAI / Codex
🟢 5h · 0% · resets 13:00
🟢 Weekly · 16% · resets Wed 11:00
Free resets: 2
API billing today: $2.19 (gpt-a $2.15, gpt-b $0.03)

🌐 Anthropic: ✅ All Systems Operational
🌐 OpenAI: ✅ All Systems Operational
✅ Updated: 09:20 (5m ago)`
	if got := Status(full(), now, msk); got != want {
		t.Errorf("status mismatch\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
}

func TestPreviewLinesComeFirst(t *testing.T) {
	lines := strings.SplitN(Status(full(), now, msk), "\n", 3)
	if lines[0] != "🟢 Claude · 5h 19% · week 34%" || lines[1] != "🟢 Codex · 5h 0% · week 16%" {
		t.Errorf("preview lines wrong: %q", lines[:2])
	}
}

func TestNoClaudeData(t *testing.T) {
	got := Status(Snapshot{ClaudeEnabled: true}, now, msk)
	want := "Claude —\n\n◆ Claude Code\nLimits temporarily unavailable\n✅ Updated: never"
	if got != want {
		t.Errorf("got\n%s", got)
	}
}

func TestMissingWindows(t *testing.T) {
	s := Snapshot{ClaudeEnabled: true, Claude: &usage.Claude{CapturedAt: at(9, 20, 3)}}
	got := Status(s, now, msk)
	for _, must := range []string{"5h · no data", "Weekly · no data"} {
		if !strings.Contains(got, must) {
			t.Errorf("missing %q in\n%s", must, got)
		}
	}
}

func TestStaleFooter(t *testing.T) {
	s := full()
	s.Claude.CapturedAt = at(8, 40, 3)
	if got := Status(s, now, msk); !strings.HasSuffix(got, "✅ Updated: 08:40 (45m ago) stale") {
		t.Errorf("footer wrong:\n%s", got)
	}
}

func TestServiceProblemsListed(t *testing.T) {
	s := Snapshot{Services: []ServiceView{
		{Name: "Anthropic", Svc: &usage.Service{
			Indicator: "major", Summary: "Partial System Outage",
			Components: []usage.Component{{Name: "API", Status: "operational"}, {Name: "Chat", Status: "partial_outage"}, {Name: "Login", Status: "under_maintenance"}},
			Incidents: []usage.Incident{
				{Name: "Old", Status: "resolved"}, {Name: "One", Status: "investigating"}, {Name: "Two", Status: "identified"},
				{Name: "Three", Status: "monitoring"}, {Name: "Four", Status: "investigating"}, {Name: "Pm", Status: "postmortem"},
			},
		}},
		{Name: "OpenAI"},
	}}
	got := Status(s, now, msk)
	for _, must := range []string{
		"🌐 Anthropic: 🟠 Partial System Outage",
		"  🟠 Chat: partial outage", "  🔧 Login: under maintenance",
		"  ⚠️ Incident: One", "  ⚠️ Incident: Three",
		"🌐 OpenAI: ❔ status temporarily unavailable",
	} {
		if !strings.Contains(got, must) {
			t.Errorf("missing %q in\n%s", must, got)
		}
	}
	for _, mustNot := range []string{"API:", "Incident: Old", "Incident: Four", "Incident: Pm"} {
		if strings.Contains(got, mustNot) {
			t.Errorf("unexpected %q in\n%s", mustNot, got)
		}
	}
}

func TestOpenAIErrorsAndEmpty(t *testing.T) {
	got := Status(Snapshot{OpenAI: &usage.OpenAI{CodexErr: true, BillingErr: true}}, now, msk)
	if !strings.Contains(got, "Codex (subscription): read error") || !strings.Contains(got, "API billing: read error") {
		t.Errorf("errors not shown:\n%s", got)
	}
	if got := Status(Snapshot{OpenAI: &usage.OpenAI{}}, now, msk); strings.Contains(got, "OpenAI") {
		t.Errorf("an empty OpenAI section must be omitted:\n%s", got)
	}
}

func TestProgressBarBounds(t *testing.T) {
	for p, want := range map[float64]string{
		-5: "[------------------]", 0: "[------------------]",
		50: "[#########---------]", 100: "[##################]", 250: "[##################]",
	} {
		if got := progressBar(p); got != want {
			t.Errorf("progressBar(%v) = %s, want %s", p, got, want)
		}
	}
}

func TestResetFormatting(t *testing.T) {
	r := renderer{now: now, loc: msk}
	if got := r.resetShort(time.Time{}); got != "?" {
		t.Errorf("zero reset = %q", got)
	}
	if got := r.resetLong(now.Add(-time.Hour)); got != "08:25 (in 0m)" {
		t.Errorf("past reset must clamp to 0m, got %q", got)
	}
	// Same instant in another zone renders in the configured one.
	if got := r.resetShort(time.Date(2026, 11, 3, 8, 30, 0, 0, time.UTC)); got != "11:30" {
		t.Errorf("zone conversion: %q", got)
	}
	// More than a week away names the date without a clock time.
	if got := r.resetShort(time.Date(2027, 1, 12, 0, 0, 0, 0, time.UTC)); got != "Jan 12" {
		t.Errorf("distant reset: %q", got)
	}
}

func TestAlertText(t *testing.T) {
	n := alerts.Notice{Label: "Claude 5h", Threshold: 85, Percent: 91, ResetsAt: at(11, 30, 3)}
	if got := Alert(n, msk); !strings.HasPrefix(got, "⚠️ Claude 5h · 91% used · resets ") {
		t.Errorf("alert = %q", got)
	}
	if got := Alert(alerts.Notice{Label: "X", Threshold: 85, Percent: 92.5}, msk); got != "⚠️ X · 92.5% used" {
		t.Errorf("alert without reset = %q", got)
	}
}

func codexOnly() Snapshot {
	return Snapshot{
		OpenAI: &usage.OpenAI{
			CapturedAt: at(9, 20, 3),
			Codex: &usage.Codex{
				Session:    &usage.Window{Percent: 4, ResetsAt: at(13, 0, 3)},
				Week:       &usage.Window{Percent: 16, ResetsAt: at(11, 0, 4)},
				FreeResets: 1,
			},
			Billing: &usage.Billing{TodayUSD: 1.5},
		},
	}
}

// A user with only OpenAI must not see anything about Claude, and the chat
// preview must show the Codex numbers instead.
func TestOnlyOpenAI(t *testing.T) {
	want := `🟢 Codex · 5h 4% · week 16%

◆ OpenAI / Codex
🟢 5h · 4% · resets 13:00
🟢 Weekly · 16% · resets Wed 11:00
Free resets: 1
API billing today: $1.50
✅ Updated: 09:20 (5m ago)`
	got := Status(codexOnly(), now, msk)
	if got != want {
		t.Errorf("got\n%s\n--- want ---\n%s", got, want)
	}
	for _, mustNot := range []string{"Claude", "5h: ?", "waiting"} {
		if strings.Contains(got, mustNot) {
			t.Errorf("unexpected %q in\n%s", mustNot, got)
		}
	}
}

func TestOnlyClaude(t *testing.T) {
	s := full()
	s.OpenAI = nil
	s.Services = nil
	got := Status(s, now, msk)
	if !strings.HasPrefix(got, "🟢 Claude · 5h 19%") || strings.Contains(got, "OpenAI") || strings.Contains(got, "Codex") {
		t.Errorf("claude-only message wrong:\n%s", got)
	}
}

func TestNothingConfigured(t *testing.T) {
	got := Status(Snapshot{}, now, msk)
	if !strings.Contains(got, "No data sources are configured") || strings.Contains(got, "Updated") {
		t.Errorf("got %q", got)
	}
}

func TestOnlyStatusPages(t *testing.T) {
	s := Snapshot{Services: full().Services}
	got := Status(s, now, msk)
	want := "🌐 Anthropic: ✅ All Systems Operational\n🌐 OpenAI: ✅ All Systems Operational\n✅ Updated: 09:25"
	if got != want {
		t.Errorf("got\n%s", got)
	}
}

func f64(v float64) *float64 { return &v }

func TestExtraUsageCredits(t *testing.T) {
	s := full()
	s.Claude.Extra = &usage.Extra{Enabled: true, Currency: "USD", Used: 27.14, Limit: f64(50), Percent: f64(54), Balance: f64(12.5), EverEnabled: true}
	got := Status(s, now, msk)
	for _, want := range []string{"💳 Extra usage (credits)", "54% used", "$27.14 of $50.00 this month", "Balance: $12.50"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	// It belongs to the Claude section, before OpenAI.
	if strings.Index(got, "Extra usage") > strings.Index(got, "OpenAI") {
		t.Errorf("extra usage should come before the OpenAI section:\n%s", got)
	}
}

func TestExtraUsageNoCapAndOtherCurrency(t *testing.T) {
	s := full()
	s.Claude.Extra = &usage.Extra{Enabled: true, Currency: "EUR", Used: 12.4}
	got := Status(s, now, msk)
	if !strings.Contains(got, "12.40 EUR this month · no monthly cap") {
		t.Errorf("got:\n%s", got)
	}
}

func TestExtraUsageOffShownOnlyWhenEverUsed(t *testing.T) {
	s := full()
	s.Claude.Extra = &usage.Extra{Enabled: false, EverEnabled: true, Reason: "turned off"}
	if got := Status(s, now, msk); !strings.Contains(got, "💳 Extra usage: off (turned off)") {
		t.Errorf("off state missing:\n%s", got)
	}
	s.Claude.Extra = &usage.Extra{Enabled: false, EverEnabled: false}
	if got := Status(s, now, msk); strings.Contains(got, "Extra usage") {
		t.Errorf("an account that never used credits must not see the line:\n%s", got)
	}
	s.Claude.Extra = nil
	if got := Status(s, now, msk); strings.Contains(got, "Extra usage") {
		t.Errorf("no data must render nothing:\n%s", got)
	}
}

func TestPreviewPrioritizesActualQuotaWarnings(t *testing.T) {
	s := full()
	s.Thresholds = []float64{85, 95}
	s.Claude.Others[0].Percent = 89
	s.OpenAI.Codex.Week.Percent = 96
	got := Status(s, now, msk)
	want := "🔴 Codex · week 96% · 5h 0%\n⚠️ Claude · Fable 89% · week 34%\n"
	if !strings.HasPrefix(got, want) {
		t.Fatalf("expected %q at the start of %q", want, got)
	}
}

// A weekly warning must not push the 5-hour share out of the preview line.
func TestPreviewWarningKeepsSessionWindow(t *testing.T) {
	s := full()
	s.Thresholds = []float64{85, 95}
	s.Claude.Session.Percent = 45
	s.Claude.Week.Percent = 87
	got := Status(s, now, msk)
	want := "⚠️ Claude · week 87% · 5h 45%\n"
	if !strings.HasPrefix(got, want) {
		t.Fatalf("expected %q at the start of %q", want, got)
	}
}

// PROVIDER_ORDER rearranges both the preview lines and the detail sections;
// providers that are not listed keep their place after the listed ones.
func TestProviderOrder(t *testing.T) {
	s := full()
	s.Order = []string{"kimi", "codex", "claude"}
	s.Providers = []usage.Provider{
		{Key: "kimi", Name: "Kimi Code", Windows: []usage.Window{{Key: "1", Label: "5h", Percent: 70}}},
		{Key: "gemini", Name: "Gemini", Windows: []usage.Window{{Key: "1", Label: "1d", Percent: 10}}},
	}
	got := Status(s, now, msk)
	want := "🟢 Kimi Code · 5h 70%\n🟢 Codex · 5h 0% · week 16%\n🟢 Claude · 5h 19% · week 34%\n🟢 Gemini · 1d 10%\n"
	if !strings.HasPrefix(got, want) {
		t.Fatalf("expected preview\n%q at the start of\n%s", want, got)
	}
	for _, pair := range [][2]string{{"◆ Kimi Code", "◆ OpenAI / Codex"}, {"◆ OpenAI / Codex", "◆ Claude Code"}, {"◆ Claude Code", "◆ Gemini"}} {
		if strings.Index(got, pair[0]) > strings.Index(got, pair[1]) {
			t.Errorf("%s must come before %s:\n%s", pair[0], pair[1], got)
		}
	}
}

// Without an order the riskiest preview stays on top regardless of sections.
func TestNoOrderKeepsWarningPriority(t *testing.T) {
	s := full()
	s.Thresholds = []float64{85, 95}
	s.Claude.Week.Percent = 96
	s.Providers = []usage.Provider{{Key: "kimi", Name: "Kimi Code", Windows: []usage.Window{{Key: "1", Label: "5h", Percent: 70}}}}
	got := Status(s, now, msk)
	if !strings.HasPrefix(got, "🔴 Claude · week 96% · 5h 19%\n") {
		t.Fatalf("warning must lead the preview:\n%s", got)
	}
	if strings.Index(got, "◆ Claude Code") > strings.Index(got, "◆ Kimi Code") {
		t.Errorf("sections keep the default order without Order:\n%s", got)
	}
}

// With PROVIDER_ORDER set, a warning still floats to the top of the preview,
// while the detail sections keep the configured order.
func TestProviderOrderWarningsFloatInPreview(t *testing.T) {
	s := full()
	s.Thresholds = []float64{85, 95}
	s.Claude.Week.Percent = 87
	s.Order = []string{"kimi", "codex", "claude"}
	s.Providers = []usage.Provider{{Key: "kimi", Name: "Kimi Code", Windows: []usage.Window{{Key: "1", Label: "5h", Percent: 70}}}}
	got := Status(s, now, msk)
	want := "⚠️ Claude · week 87% · 5h 19%\n🟢 Kimi Code · 5h 70%\n🟢 Codex · 5h 0% · week 16%\n"
	if !strings.HasPrefix(got, want) {
		t.Fatalf("expected preview\n%q at the start of\n%s", want, got)
	}
	if strings.Index(got, "◆ Kimi Code") >= strings.Index(got, "◆ OpenAI / Codex") || strings.Index(got, "◆ OpenAI / Codex") >= strings.Index(got, "◆ Claude Code") {
		t.Errorf("sections must keep configured order:\n%s", got)
	}
}

// Footer takes the newest timestamp across all usage sources, including Kimi.
func TestFooterIncludesAdditionalProviders(t *testing.T) {
	s := Snapshot{
		OpenAIEnabled: true,
		OpenAI:        &usage.OpenAI{CapturedAt: at(9, 20, 3)},
		Providers:     []usage.Provider{{Key: "kimi", Name: "Kimi Code", CapturedAt: at(9, 24, 3), Windows: []usage.Window{{Label: "5h", Percent: 10}}}},
	}
	if got := Status(s, now, msk); !strings.HasSuffix(got, "✅ Updated: 09:24 (1m ago)") {
		t.Errorf("footer must use the newest provider timestamp:\n%s", got)
	}
	if got := Status(Snapshot{ClaudeEnabled: true, Providers: []usage.Provider{{Key: "kimi", Name: "Kimi", CapturedAt: at(9, 24, 3), Windows: []usage.Window{{Label: "5h", Percent: 10}}}}}, now, msk); !strings.HasSuffix(got, "✅ Updated: 09:24 (1m ago)") {
		t.Errorf("providers alone must set the footer:\n%s", got)
	}
}

// Monthly windows use MonthlyThresholds while short windows use Thresholds.
func TestMonthlyThresholds(t *testing.T) {
	s := full()
	s.Thresholds = []float64{85, 95}
	s.MonthlyThresholds = []float64{70, 90}
	s.Claude.Session.Percent = 70
	s.Claude.Week.Percent = 70
	s.Claude.Extra = &usage.Extra{Enabled: true, Currency: "USD", Used: 15, Limit: f64(20), Percent: f64(75)}
	s.Providers = []usage.Provider{{Key: "kimi", Name: "Kimi Code", Windows: []usage.Window{
		{Key: "1", Label: "5h", Percent: 70},
		{Key: "x0", Label: "monthly", Percent: 75},
	}}}
	got := Status(s, now, msk)
	for _, want := range []string{
		"⚠️ Claude · monthly budget 75% · 5h 70%",
		"⚠️ Kimi Code · monthly 75% · 5h 70%",
		"🟢 5h · 70%",
		"🟢 Weekly · 70%",
		"⚠️ monthly · 75%",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in\n%s", want, got)
		}
	}
}

// Signed-in account emails appear under the provider's section header.
func TestAccountLinesShown(t *testing.T) {
	s := full()
	s.Claude.Account = "claude@example.com"
	s.OpenAI.Codex.Account = "codex@example.com"
	got := Status(s, now, msk)
	for _, want := range []string{
		"◆ Claude Code\n👤 claude@example.com\n🟢 5h",
		"◆ OpenAI / Codex\n👤 codex@example.com\n🟢 5h",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in\n%s", want, got)
		}
	}
	if strings.Contains(Status(full(), now, msk), "👤") {
		t.Error("no account line when emails are empty")
	}
	loggedOut := Snapshot{ClaudeEnabled: true, ClaudeErr: claude.ErrNoToken, ClaudeAccount: "last@example.com"}
	if got := Status(loggedOut, now, msk); !strings.Contains(got, "◆ Claude Code\n👤 last@example.com\nNo OAuth token") {
		t.Errorf("configured Claude email must show even when logged out:\n%s", got)
	}
}

// Source failures show a short, single-line reason instead of log dumps.
func TestUnavailableReasons(t *testing.T) {
	s := Snapshot{
		ClaudeEnabled: true,
		ClaudeErr:     fmt.Errorf("claude usage unavailable: %w", claude.ErrNoToken),
		OpenAIEnabled: true,
		OpenAIErr:     errors.New("usage api: HTTP 401"),
		Providers: []usage.Provider{
			{Key: "kimi", Name: "Kimi Code", Err: "invalid API key\n(401)"},
			{Key: "gemini", Name: "Gemini"},
		},
	}
	got := Status(s, now, msk)
	for _, want := range []string{
		"No OAuth token — run `claude auth login`",
		"Usage API error: HTTP 401",
		"Limits temporarily unavailable: invalid API key (401)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in\n%s", want, got)
		}
	}
	if strings.Contains(got, "invalid API key\n") {
		t.Errorf("provider error must be collapsed to one line:\n%s", got)
	}
}
