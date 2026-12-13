// Package render turns usage data into the text of the Telegram status message.
package render

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/voknil/ai-usage-bot/internal/alerts"
	"github.com/voknil/ai-usage-bot/internal/claude"
	"github.com/voknil/ai-usage-bot/internal/usage"
)

// staleAfter marks data older than this as stale in the footer.
const staleAfter = 20 * time.Minute

// maxIncidents bounds how many open incidents are listed per service.
const maxIncidents = 3

// ServiceView is one public status page; Svc is nil when it could not be read.
type ServiceView struct {
	Name string
	Svc  *usage.Service
}

// Snapshot is everything the message shows.
type Snapshot struct {
	// ClaudeEnabled says Claude is a configured source; when false its section
	// is left out entirely instead of showing "waiting for data".
	ClaudeEnabled bool
	OpenAIEnabled bool
	Thresholds    []float64
	// MonthlyThresholds applies to monthly pools and budgets; defaults to Thresholds.
	MonthlyThresholds []float64
	// Order lists providers in the order they should appear in the message
	// ("kimi,codex,claude"); empty keeps the default order.
	Order     []string
	Providers []usage.Provider
	Claude    *usage.Claude
	// ClaudeAccount is the configured Claude account email when usage is unavailable.
	ClaudeAccount string
	ClaudeErr     error
	OpenAI        *usage.OpenAI
	OpenAIErr     error
	Services      []ServiceView
}

// Status renders the status message. now and loc fix the clock and time zone.
func Status(s Snapshot, now time.Time, loc *time.Location) string {
	r := renderer{now: now.In(loc), loc: loc}
	return r.status(s)
}

// Alert renders a threshold warning.
func Alert(n alerts.Notice, loc *time.Location) string {
	r := renderer{now: time.Now().In(loc), loc: loc}
	text := fmt.Sprintf("⚠️ %s · %s%% used", n.Label, trimFloat(n.Percent))
	if !n.ResetsAt.IsZero() {
		text += " · resets " + r.resetShort(n.ResetsAt)
	}
	return text
}

type renderer struct {
	now time.Time
	loc *time.Location
}

func (r renderer) status(s Snapshot) string {
	var sections []providerSection
	var codex *usage.Codex
	if s.OpenAI != nil {
		codex = s.OpenAI.Codex
	}
	risk := func(p float64, monthly bool) string {
		th := s.Thresholds
		if monthly && len(s.MonthlyThresholds) > 0 {
			th = s.MonthlyThresholds
		}
		return limitIcon(p, th)
	}
	if s.ClaudeEnabled {
		sec := providerSection{rank: providerRank(s.Order, "claude"), preview: providerPreview{text: "Claude —"}}
		sec.lines = append(sec.lines, "", "◆ Claude Code")
		if s.Claude == nil {
			if s.ClaudeAccount != "" {
				sec.lines = append(sec.lines, "👤 "+s.ClaudeAccount)
			}
			sec.lines = append(sec.lines, unavailableLine(s.ClaudeErr))
		} else {
			c := s.Claude
			if c.Account != "" {
				sec.lines = append(sec.lines, "👤 "+c.Account)
			}
			special := c.Others
			if x := c.Extra; x != nil && x.Enabled && x.Percent != nil {
				special = append(append([]usage.Window(nil), special...), usage.Window{Label: "monthly budget", Percent: *x.Percent})
			}
			sec.preview = summarize("Claude", standardWindows(c.Session, c.Week), special, risk)
			sec.lines = append(sec.lines, r.window("5h", c.Session, risk), r.window("Weekly", c.Week, risk))
			for _, w := range c.Others {
				sec.lines = append(sec.lines, r.window(w.Label, &w, risk))
			}
			sec.lines = append(sec.lines, r.extra(c.Extra, risk)...)
		}
		sections = append(sections, sec)
	}
	if s.OpenAIEnabled || (s.OpenAI != nil && (codex != nil || s.OpenAI.CodexErr || s.OpenAI.Billing != nil || s.OpenAI.BillingErr)) {
		sec := providerSection{rank: providerRank(s.Order, "codex", "openai", "chatgpt")}
		if codex == nil {
			sec.preview = providerPreview{text: "Codex —"}
		} else {
			sec.preview = summarize("Codex", standardWindows(codex.Session, codex.Week), nil, risk)
		}
		sec.lines = append(sec.lines, "", "◆ OpenAI / Codex")
		if codex != nil {
			if codex.Account != "" {
				sec.lines = append(sec.lines, "👤 "+codex.Account)
			}
			sec.lines = append(sec.lines, r.window("5h", codex.Session, risk), r.window("Weekly", codex.Week, risk))
		} else {
			sec.lines = append(sec.lines, unavailableLine(s.OpenAIErr))
		}
		if s.OpenAI != nil {
			sec.lines = append(sec.lines, r.openAI(s.OpenAI)...)
		}
		sections = append(sections, sec)
	}
	for _, p := range s.Providers {
		sec := providerSection{rank: providerRank(s.Order, p.Key, p.Name)}
		sec.lines = append(sec.lines, "", "◆ "+p.Name)
		for _, w := range p.Windows {
			sec.lines = append(sec.lines, r.window(w.Label, &w, risk))
		}
		if len(p.Windows) == 0 {
			var err error
			if p.Err != "" {
				err = errors.New(p.Err)
			}
			sec.lines = append(sec.lines, unavailableLine(err))
		}
		sec.preview = summarize(p.Name, p.Windows, nil, risk)
		sections = append(sections, sec)
	}

	var lines []string
	if len(sections) > 0 {
		sort.SliceStable(sections, func(i, j int) bool { return sections[i].rank < sections[j].rank })
		// The preview floats providers in a warning to the top, then follows
		// the configured order; the sections themselves keep the configured order.
		previews := make([]providerSection, len(sections))
		copy(previews, sections)
		sort.SliceStable(previews, func(i, j int) bool {
			pi, pj := previews[i].preview.priority > 0, previews[j].preview.priority > 0
			if pi != pj {
				return pi
			}
			if previews[i].rank != previews[j].rank {
				return previews[i].rank < previews[j].rank
			}
			return previews[i].preview.priority > previews[j].preview.priority
		})
		header := make([]string, 0, len(previews))
		for _, sec := range previews {
			header = append(header, sec.preview.text)
		}
		lines = append(lines, header...)
		for _, sec := range sections {
			lines = append(lines, sec.lines...)
		}
	}

	if len(s.Services) > 0 {
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		for _, sv := range s.Services {
			lines = append(lines, r.service(sv)...)
		}
	}

	if len(lines) == 0 {
		return "No data sources are configured yet.\nRun `ai-usage-bot doctor` on the host to see what is missing."
	}
	lines = append(lines, r.footer(s))
	return strings.Join(lines, "\n")
}

// providerSection is one provider's part of the message: its detail lines plus
// the one-line preview that opens the message.
type providerSection struct {
	rank    int
	preview providerPreview
	lines   []string
}

// providerRank locates a provider in the configured order. Providers that are
// not listed — and every provider when no order is configured — rank after the
// listed ones and keep their default relative order.
func providerRank(order []string, keys ...string) int {
	for i, want := range order {
		for _, k := range keys {
			if k != "" && strings.EqualFold(want, k) {
				return i
			}
		}
	}
	return len(order)
}

func limitIcon(percent float64, thresholds []float64) string {
	if percent >= 100 {
		return "⛔"
	}
	crossed := 0
	for _, threshold := range thresholds {
		if percent >= threshold {
			crossed++
		}
	}
	if crossed > 1 {
		return "🔴"
	}
	if crossed == 1 {
		return "⚠️"
	}
	return "🟢"
}

type providerPreview struct {
	text     string
	priority float64
}

func standardWindows(session, week *usage.Window) []usage.Window {
	var windows []usage.Window
	for i, w := range []*usage.Window{session, week} {
		if w != nil {
			window := *w
			window.Label = []string{"5h", "week"}[i]
			windows = append(windows, window)
		}
	}
	return windows
}

func summarize(name string, standard, special []usage.Window, risk func(float64, bool) string) providerPreview {
	var highest *usage.Window
	var all []*usage.Window
	for _, windows := range [][]usage.Window{standard, special} {
		for i := range windows {
			w := &windows[i]
			all = append(all, w)
			if highest == nil || w.Percent > highest.Percent {
				highest = w
			}
		}
	}
	if highest == nil {
		return providerPreview{text: name + " —"}
	}
	icon := risk(highest.Percent, usage.IsMonthly(*highest))
	prefix := icon + " " + name
	if icon != "🟢" {
		// A warning must not hide the other windows: pair the triggered one
		// with the next-most-exhausted window (e.g. week 87% + 5h 45%).
		var rest []usage.Window
		for _, w := range all {
			if w != highest {
				rest = append(rest, *w)
			}
		}
		sort.SliceStable(rest, func(i, j int) bool { return rest[i].Percent > rest[j].Percent })
		text := fmt.Sprintf("%s · %s %.0f%%", prefix, highest.Label, highest.Percent)
		if len(rest) > 0 {
			text += fmt.Sprintf(" · %s %.0f%%", rest[0].Label, rest[0].Percent)
		}
		return providerPreview{priority: highest.Percent + 1, text: text}
	}
	if len(standard) == 0 {
		standard = []usage.Window{*highest}
	}
	parts := []string{prefix}
	for _, w := range standard[:min(2, len(standard))] {
		parts = append(parts, fmt.Sprintf("%s %.0f%%", w.Label, w.Percent))
	}
	return providerPreview{text: strings.Join(parts, " · ")}
}

func (r renderer) window(label string, w *usage.Window, risk func(float64, bool) string) string {
	if w == nil {
		return label + " · no data"
	}
	line := fmt.Sprintf("%s %s · %.0f%%", risk(w.Percent, usage.IsMonthly(*w)), label, w.Percent)
	if !w.ResetsAt.IsZero() {
		line += " · resets " + r.resetShort(w.ResetsAt)
	}
	return line
}

// money formats an amount: dollars as $1.23, other currencies as 1.23 EUR.
func money(v float64, currency string) string {
	if currency == "" || strings.EqualFold(currency, "USD") {
		return fmt.Sprintf("$%.2f", v)
	}
	return fmt.Sprintf("%.2f %s", v, strings.ToUpper(currency))
}

// extra renders the usage-credit state. An "off" state is shown only for
// accounts that have used credits before; for everyone else it would be noise.
func (r renderer) extra(x *usage.Extra, risk func(float64, bool) string) []string {
	if x == nil {
		return nil
	}
	if !x.Enabled {
		if !x.EverEnabled {
			return nil
		}
		text := "💳 Extra usage: off"
		if x.Reason != "" {
			text += " (" + x.Reason + ")"
		}
		if x.Balance != nil {
			text += " · balance " + money(*x.Balance, x.Currency)
		}
		return []string{text}
	}
	lines := []string{"💳 Extra usage (credits)"}
	switch {
	case x.Limit != nil && x.Percent != nil:
		lines = append(lines, fmt.Sprintf("%s%s %.0f%% used", risk(*x.Percent, true), progressBar(*x.Percent), *x.Percent),
			fmt.Sprintf("%s of %s this month", money(x.Used, x.Currency), money(*x.Limit, x.Currency)))
	case x.Limit != nil:
		lines = append(lines, fmt.Sprintf("%s of %s this month", money(x.Used, x.Currency), money(*x.Limit, x.Currency)))
	default:
		lines = append(lines, fmt.Sprintf("%s this month · no monthly cap", money(x.Used, x.Currency)))
	}
	if x.Balance != nil {
		lines = append(lines, "Balance: "+money(*x.Balance, x.Currency))
	}
	return lines
}

func (r renderer) openAI(o *usage.OpenAI) []string {
	var lines []string
	if c := o.Codex; c != nil && c.FreeResets > 0 {
		lines = append(lines, fmt.Sprintf("Free resets: %d", c.FreeResets))
	} else if o.CodexErr {
		lines = append(lines, "Codex (subscription): read error")
	}
	if b := o.Billing; b != nil {
		text := fmt.Sprintf("API billing today: $%.2f", b.TodayUSD)
		var top []string
		for i, m := range b.ByModel {
			if i == 3 {
				break
			}
			top = append(top, fmt.Sprintf("%s $%.2f", m.Model, m.USD))
		}
		if len(top) > 0 {
			text += " (" + strings.Join(top, ", ") + ")"
		}
		lines = append(lines, text)
	} else if o.BillingErr {
		lines = append(lines, "API billing: read error")
	}
	if len(lines) == 0 {
		return nil
	}
	return lines
}

var indicatorIcons = map[string]string{"none": "✅", "minor": "⚠️", "major": "🟠", "critical": "🔴"}

var componentIcons = map[string]string{
	"degraded_performance": "⚠️",
	"partial_outage":       "🟠",
	"major_outage":         "🔴",
	"under_maintenance":    "🔧",
}

// service renders one status page: a headline, plus the concrete components and
// incidents only when something is wrong.
func (r renderer) service(sv ServiceView) []string {
	if sv.Svc == nil {
		return []string{fmt.Sprintf("🌐 %s: ❔ status temporarily unavailable", sv.Name)}
	}
	icon, ok := indicatorIcons[strings.ToLower(sv.Svc.Indicator)]
	if !ok {
		icon = "❔"
	}
	summary := sv.Svc.Summary
	if summary == "" {
		summary = "Unknown"
	}
	lines := []string{fmt.Sprintf("🌐 %s: %s %s", sv.Name, icon, summary)}
	for _, c := range sv.Svc.Components {
		if icon, bad := componentIcons[c.Status]; bad {
			lines = append(lines, fmt.Sprintf("  %s %s: %s", icon, c.Name, strings.ReplaceAll(c.Status, "_", " ")))
		}
	}
	shown := 0
	for _, i := range sv.Svc.Incidents {
		if i.Status == "resolved" || i.Status == "postmortem" {
			continue
		}
		if shown == maxIncidents {
			break
		}
		name := i.Name
		if name == "" {
			name = "unknown"
		}
		lines = append(lines, "  ⚠️ Incident: "+name)
		shown++
	}
	return lines
}

// footer shows when the data was captured: the newest of the usage sources.
func (r renderer) footer(s Snapshot) string {
	var at time.Time
	if s.Claude != nil {
		at = s.Claude.CapturedAt
	}
	if s.OpenAI != nil && s.OpenAI.CapturedAt.After(at) {
		at = s.OpenAI.CapturedAt
	}
	for _, p := range s.Providers {
		if p.CapturedAt.After(at) {
			at = p.CapturedAt
		}
	}
	if at.IsZero() {
		if s.ClaudeEnabled {
			return "✅ Updated: never"
		}
		// Only status pages: say when this message was last rendered.
		return "✅ Updated: " + r.now.Format("15:04")
	}
	age := int(r.now.Sub(at).Minutes())
	if age < 0 {
		age = 0
	}
	stale := ""
	if r.now.Sub(at) > staleAfter {
		stale = " stale"
	}
	return fmt.Sprintf("✅ Updated: %s (%dm ago)%s", at.In(r.loc).Format("15:04"), age, stale)
}

// resetShort is "18:20" for today, "Fri 08:00" within a week and
// "Jan 12" beyond that, so distant resets name the date without clock noise.
func (r renderer) resetShort(t time.Time) string {
	if t.IsZero() {
		return "?"
	}
	t = t.In(r.loc)
	y1, m1, d1 := t.Date()
	y2, m2, d2 := r.now.Date()
	if y1 == y2 && m1 == m2 && d1 == d2 {
		return t.Format("15:04")
	}
	if t.Sub(r.now) < 7*24*time.Hour {
		return t.Format("Mon 15:04")
	}
	return t.Format("Jan 2")
}

// unavailableLine turns a source error into one short, user-safe line.
func unavailableLine(err error) string {
	if err == nil {
		return "Limits temporarily unavailable"
	}
	switch {
	case errors.Is(err, claude.ErrNoToken):
		return "No OAuth token — run `claude auth login`"
	case errors.Is(err, context.DeadlineExceeded):
		return "Timed out reading limits"
	default:
		msg := err.Error()
		for _, code := range []string{"HTTP 401", "HTTP 403", "HTTP 429"} {
			if strings.Contains(msg, code) {
				return "Usage API error: " + code
			}
		}
		msg = strings.Join(strings.Fields(msg), " ")
		if len(msg) > 80 {
			msg = msg[:77] + "..."
		}
		if msg != "" {
			return "Limits temporarily unavailable: " + msg
		}
		return "Limits temporarily unavailable"
	}
}

// resetLong is "18:20 (in 1h 5m)".
func (r renderer) resetLong(t time.Time) string {
	mins := int(t.Sub(r.now).Minutes())
	if mins < 0 {
		mins = 0
	}
	h, m := mins/60, mins%60
	local := t.In(r.loc).Format("15:04")
	if h > 0 {
		return fmt.Sprintf("%s (in %dh %dm)", local, h, m)
	}
	return fmt.Sprintf("%s (in %dm)", local, m)
}

const barWidth = 18

func progressBar(p float64) string {
	p = math.Max(0, math.Min(100, p))
	filled := int(math.RoundToEven(barWidth * p / 100))
	return "[" + strings.Repeat("#", filled) + strings.Repeat("-", barWidth-filled) + "]"
}

func trimFloat(f float64) string {
	return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.1f", f), "0"), ".")
}
