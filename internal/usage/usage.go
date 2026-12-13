// Package usage defines the data every provider produces.
package usage

import (
	"strings"
	"time"
)

// Window is one rate-limit window: how much of it is used and when it resets.
type Window struct {
	// Key is a stable identifier ("five_hour", "seven_day", "opus", …).
	Key string
	// Label is the human name ("Current session", "All models", "Opus").
	Label string
	// Percent is the share used, 0–100.
	Percent float64
	// ResetsAt is zero when the provider did not say.
	ResetsAt time.Time
}

// Claude is a snapshot of Claude Code subscription limits.
type Claude struct {
	CapturedAt time.Time
	// Source says where the numbers came from ("oauth_api", "cli").
	Source string
	// Account is the signed-in account email, empty when unknown.
	Account string
	// Session is the rolling 5-hour window, Week the all-models weekly one.
	Session *Window
	Week    *Window
	// Others are further weekly limits (per model, extra usage).
	Others []Window
	// Extra is the usage-credit state; nil when the source did not report it.
	Extra *Extra
}

// Extra is Claude's pay-as-you-go "extra usage" (usage credits) that takes over
// once the plan limits are used up.
type Extra struct {
	// Enabled says credits are switched on and can be spent.
	Enabled bool
	// Reason explains why they are off ("turned off", "spend limit reached", …).
	Reason string
	// Currency is an ISO code ("USD"); empty when unknown.
	Currency string
	// Used is the spend this month in major units (dollars).
	Used float64
	// Limit is the monthly cap in major units; nil means no cap.
	Limit *float64
	// Balance is the prepaid balance in major units; nil when not reported.
	Balance *float64
	// Percent is the share of the cap used, 0–100; nil without a cap.
	Percent *float64
	// EverEnabled says the account has used credits before, so an "off" state
	// is worth showing rather than noise.
	EverEnabled bool
}

// Codex is a snapshot of ChatGPT/Codex subscription limits.
type Codex struct {
	Account string
	Session *Window
	Week    *Window
	// FreeResets is the number of free rate-limit resets available.
	FreeResets int
}

// Billing is today's pay-as-you-go OpenAI API spend.
type Billing struct {
	TodayUSD float64
	// ByModel is sorted by descending cost.
	ByModel []ModelCost
}

// ModelCost is spend attributed to one model.
type ModelCost struct {
	Model string
	USD   float64
}

// OpenAI groups what the OpenAI section can show. Each part is independent;
// an Err is shown instead of the part when its fetch failed.
type OpenAI struct {
	CapturedAt time.Time
	Codex      *Codex
	CodexErr   bool
	// CodexAuthErr says Codex failed because its login expired or is missing.
	CodexAuthErr bool
	Billing      *Billing
	BillingErr   bool
}

// Service is a public status-page summary.
type Service struct {
	Name       string
	CapturedAt time.Time
	Indicator  string // none | minor | major | critical
	Summary    string
	Components []Component
	Incidents  []Incident
}

// Component is one part of a service and its status.
type Component struct {
	Name   string
	Status string // operational | degraded_performance | partial_outage | major_outage | under_maintenance
}

// Incident is an open incident on a status page.
type Incident struct {
	Name   string
	Status string
}

// Provider contains the reported quota windows for an additional provider.
type Provider struct {
	Key        string
	Name       string
	CapturedAt time.Time
	// Err is a short read-failure reason shown when Windows is empty.
	Err string
	// AuthErr says the failure is missing or expired credentials.
	AuthErr bool
	Windows []Window
}

// IsMonthly reports whether w is a monthly pool or monthly spend budget, so
// callers can apply monthly thresholds and labels consistently.
func IsMonthly(w Window) bool {
	l := strings.ToLower(w.Label)
	return l == "monthly" || strings.HasPrefix(l, "monthly ")
}
