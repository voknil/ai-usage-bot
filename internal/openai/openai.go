// Package openai reads ChatGPT/Codex subscription usage (through the CodexBar
// CLI) and today's pay-as-you-go API spend (through the organization costs API).
package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/voknil/ai-usage-bot/internal/usage"
)

const costsAPI = "https://api.openai.com/v1/organization/costs"

// Client fetches the OpenAI section.
type Client struct {
	// CodexBarBin is the codexbar executable; empty means look it up on PATH.
	CodexBarBin string
	// AdminKey enables billing; it must be an organization admin key with the
	// api.usage.read scope.
	AdminKey string
	HTTP     *http.Client
	Endpoint string
	Run      func(ctx context.Context, bin string, args ...string) ([]byte, error)
	Now      func() time.Time
}

// New returns a Client with production defaults.
func New(codexBarBin, adminKey string) *Client {
	return &Client{
		CodexBarBin: codexBarBin,
		AdminKey:    adminKey,
		HTTP:        &http.Client{Timeout: 10 * time.Second},
		Endpoint:    costsAPI,
		Run: func(ctx context.Context, bin string, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, bin, args...).Output() //nolint:gosec // bin is operator configuration
		},
		Now: time.Now,
	}
}

// Configured reports whether anything can be fetched at all.
func (c *Client) Configured() bool {
	return c.AdminKey != "" || c.codexBin() != ""
}

func (c *Client) codexBin() string {
	if c.CodexBarBin != "" {
		return c.CodexBarBin
	}
	p, err := exec.LookPath("codexbar")
	if err != nil {
		return ""
	}
	return p
}

// Fetch collects both halves independently. It returns an error only when
// nothing could be read, so a broken billing key does not hide Codex usage.
func (c *Client) Fetch(ctx context.Context) (*usage.OpenAI, error) {
	out := &usage.OpenAI{CapturedAt: c.Now()}
	var errs []error

	if bin := c.codexBin(); bin != "" {
		codex, err := c.fetchCodex(ctx, bin)
		if err != nil {
			out.CodexErr = true
			if errors.Is(err, ErrCodexAuth) {
				out.CodexAuthErr = true
			}
			errs = append(errs, err)
		} else {
			out.Codex = codex
		}
	}
	if c.AdminKey != "" {
		b, err := c.fetchBilling(ctx)
		if err != nil {
			out.BillingErr = true
			errs = append(errs, err)
		} else {
			out.Billing = b
		}
	}
	if out.Codex == nil && out.Billing == nil {
		if len(errs) == 0 {
			return nil, errors.New("openai: nothing configured")
		}
		return nil, fmt.Errorf("openai: %w", errors.Join(errs...))
	}
	return out, nil
}

// ---- Codex via CodexBar ----

type codexWindow struct {
	WindowMinutes int `json:"windowMinutes"`

	UsedPercent *float64 `json:"usedPercent"`
	ResetsAt    string   `json:"resetsAt"`
}

// ErrCodexAuth means the Codex login is missing or has expired.
var ErrCodexAuth = errors.New("codex login required")

func isAuthFailure(kind, msg string) bool {
	if strings.EqualFold(kind, "auth") {
		return true
	}
	m := strings.ToLower(msg)
	for _, kw := range []string{
		"unauthorized", "http 401", "http 403", "not logged in", "login required",
		"log in", "sign in", "token is invalid", "token is expired", "invalid api key",
		"no available fetch strategy",
	} {
		if strings.Contains(m, kw) {
			return true
		}
	}
	return false
}

type codexEntry struct {
	Error *struct {
		Kind    string `json:"kind"`
		Message string `json:"message"`
	} `json:"error"`
	Usage struct {
		AccountEmail string       `json:"accountEmail"`
		Primary      *codexWindow `json:"primary"`
		Secondary    *codexWindow `json:"secondary"`
		ResetCredits struct {
			AvailableCount int `json:"availableCount"`
		} `json:"codexResetCredits"`
	} `json:"usage"`
}

func (w *codexWindow) window(key, label string) *usage.Window {
	if w == nil || w.UsedPercent == nil {
		return nil
	}
	out := &usage.Window{Key: key, Label: label, Percent: *w.UsedPercent}
	if t, err := time.Parse(time.RFC3339, w.ResetsAt); err == nil {
		out.ResetsAt = t
	}
	return out
}

// ParseCodex reads `codexbar usage --provider codex --format json`. CodexBar
// reports two independent rolling windows: primary (5 hours) and secondary
// (weekly).
func ParseCodex(data []byte) (*usage.Codex, error) {
	var entries []codexEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, fmt.Errorf("decode codexbar output: %w", err)
	}
	if len(entries) == 0 {
		return nil, errors.New("codexbar returned no entries")
	}
	e := entries[0]
	c := &usage.Codex{
		Account:    e.Usage.AccountEmail,
		Session:    e.Usage.Primary.window("codex_5h", "Codex 5h"),
		Week:       e.Usage.Secondary.window("codex_week", "Codex week"),
		FreeResets: e.Usage.ResetCredits.AvailableCount,
	}
	if c.Session == nil && c.Week == nil {
		if e.Error != nil {
			if isAuthFailure(e.Error.Kind, e.Error.Message) {
				return nil, fmt.Errorf("%w: %s", ErrCodexAuth, shortReason(e.Error.Message))
			}
			return nil, errors.New(shortReason(e.Error.Message))
		}
		return nil, errors.New("codexbar reported no usage windows")
	}
	return c, nil
}

func (c *Client) fetchCodex(ctx context.Context, bin string) (*usage.Codex, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := c.Run(ctx, bin, "usage", "--provider", "codex", "--format", "json")
	if err != nil {
		return nil, fmt.Errorf("codexbar: %w", err)
	}
	return ParseCodex(out)
}

// ---- Billing ----

type costsResponse struct {
	Data []struct {
		Results []struct {
			Amount struct {
				Value float64 `json:"value"`
			} `json:"amount"`
			LineItem string `json:"line_item"`
		} `json:"results"`
	} `json:"data"`
}

// ParseCosts sums a costs API response by model.
func ParseCosts(data []byte) (*usage.Billing, error) {
	var r costsResponse
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("decode costs response: %w", err)
	}
	var total float64
	byModel := map[string]float64{}
	for _, bucket := range r.Data {
		for _, res := range bucket.Results {
			total += res.Amount.Value
			model, _, _ := strings.Cut(res.LineItem, ",")
			model = strings.TrimSpace(model)
			if model == "" {
				model = "other"
			}
			byModel[model] += res.Amount.Value
		}
	}
	b := &usage.Billing{TodayUSD: total}
	for m, v := range byModel {
		b.ByModel = append(b.ByModel, usage.ModelCost{Model: m, USD: v})
	}
	sort.Slice(b.ByModel, func(i, j int) bool {
		if b.ByModel[i].USD != b.ByModel[j].USD {
			return b.ByModel[i].USD > b.ByModel[j].USD
		}
		return b.ByModel[i].Model < b.ByModel[j].Model
	})
	return b, nil
}

func (c *Client) fetchBilling(ctx context.Context) (*usage.Billing, error) {
	now := c.Now().UTC()
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	q := url.Values{}
	q.Set("start_time", strconv.FormatInt(start.Unix(), 10))
	q.Set("limit", "31")
	q.Set("group_by", "line_item")

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Endpoint+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.AdminKey)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("costs api: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("costs api: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("costs api: HTTP %d", resp.StatusCode)
	}
	return ParseCosts(body)
}

// AdditionalUsage reads enabled CodexBar providers other than the dedicated
// Claude and Codex sources. Entries with no quota remain visible in the status.
func (c *Client) AdditionalUsage(ctx context.Context) (*[]usage.Provider, error) {
	var providers []usage.Provider
	bin := c.codexBin()
	if bin == "" {
		return &providers, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	data, err := c.Run(ctx, bin, "config", "providers", "--json")
	if err != nil {
		return nil, fmt.Errorf("list CodexBar providers: %w", err)
	}
	var configured []struct {
		Key     string `json:"provider"`
		Name    string `json:"displayName"`
		Enabled bool   `json:"enabled"`
	}
	if err := json.Unmarshal(data, &configured); err != nil {
		return nil, err
	}
	at := c.Now()
	for _, p := range configured {
		if p.Enabled && p.Key != "codex" && p.Key != "claude" {
			providers = append(providers, usage.Provider{Key: p.Key, Name: p.Name, CapturedAt: at})
		}
	}
	var wg sync.WaitGroup
	for i := range providers {
		p := &providers[i]
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.Windows, p.Err, p.AuthErr = c.providerWindows(ctx, bin, p.Key)
		}()
	}
	wg.Wait()
	return &providers, nil
}

func (c *Client) providerWindows(ctx context.Context, bin, provider string) ([]usage.Window, string, bool) {
	data, err := c.Run(ctx, bin, "usage", "--provider", provider, "--format", "json")
	if err != nil {
		return nil, "codexbar read error", false
	}
	var entries []struct {
		Error *struct {
			Kind    string `json:"kind"`
			Message string `json:"message"`
		} `json:"error"`
		Usage struct {
			Primary   *codexWindow `json:"primary"`
			Secondary *codexWindow `json:"secondary"`
			Tertiary  *codexWindow `json:"tertiary"`
			// ExtraRateWindows carries pools outside the primary/secondary/
			// tertiary slots, e.g. Kimi's monthly Total usage. Its window form
			// carries the reset time the details cards lack.
			ExtraRateWindows []struct {
				ID     string       `json:"id"`
				Title  string       `json:"title"`
				Window *codexWindow `json:"window"`
			} `json:"extraRateWindows"`
			// Details carries the same pools as UI cards with disjoint share
			// rows; a fallback for providers that emit no window form.
			Details []struct {
				Title string `json:"title"`
				Rows  []struct {
					ID       string `json:"id"`
					Label    string `json:"label"`
					Progress *struct {
						Used float64 `json:"used"`
					} `json:"progress"`
				} `json:"rows"`
			} `json:"details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, "unreadable codexbar output", false
	}
	if len(entries) == 0 {
		return nil, "", false
	}
	var windows []usage.Window
	e := entries[0].Usage
	for i, w := range []*codexWindow{e.Primary, e.Secondary, e.Tertiary} {
		if w == nil {
			continue
		}
		label := windowLabel(w.WindowMinutes, []string{"Primary limit", "Secondary limit", "Tertiary limit"}[i])
		if window := w.window(strconv.Itoa(i), label); window != nil {
			windows = append(windows, *window)
		}
	}
	// A detail card's rows are disjoint shares of one limit, so they sum into
	// a single window named after the card (or "monthly" for a monthly pool).
	covered := map[string]bool{}
	for i, x := range e.ExtraRateWindows {
		if x.Window == nil {
			continue
		}
		label := windowLabel(x.Window.WindowMinutes, "extra")
		if strings.Contains(strings.ToLower(x.ID), "monthly") {
			label = "monthly"
		}
		if w := x.Window.window("x"+strconv.Itoa(i), label); w != nil {
			windows = append(windows, *w)
			if x.Title != "" {
				covered[x.Title] = true
			}
		}
	}
	for i, card := range e.Details {
		if covered[card.Title] {
			continue
		}
		var used float64
		var rows int
		var monthly bool
		for _, row := range card.Rows {
			if row.Progress != nil {
				used += row.Progress.Used
				rows++
			}
			if strings.Contains(strings.ToLower(row.ID), "monthly") {
				monthly = true
			}
		}
		if rows == 0 || card.Title == "" {
			continue
		}
		label := card.Title
		if monthly {
			label = "monthly"
		}
		windows = append(windows, usage.Window{Key: "d" + strconv.Itoa(i), Label: label, Percent: used * 100})
	}
	if len(windows) == 0 && entries[0].Error != nil {
		e := entries[0].Error
		return nil, shortReason(e.Message), isAuthFailure(e.Kind, e.Message)
	}
	return windows, "", false
}

// shortReason trims a provider error to one short line for the status message.
func shortReason(msg string) string {
	msg = strings.Join(strings.Fields(msg), " ")
	if len(msg) > 80 {
		msg = msg[:77] + "..."
	}
	return msg
}

// windowLabel names a window after its duration ("5h", "7d", "30d"); a
// non-positive duration falls back to the provider's own caption.
func windowLabel(windowMinutes int, fallback string) string {
	if windowMinutes <= 0 {
		return fallback
	}
	switch {
	case windowMinutes%1440 == 0:
		return fmt.Sprintf("%dd", windowMinutes/1440)
	case windowMinutes%60 == 0:
		return fmt.Sprintf("%dh", windowMinutes/60)
	default:
		return fmt.Sprintf("%dm", windowMinutes)
	}
}
