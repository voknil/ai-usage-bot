// Package claude reads Claude Code subscription usage, from the OAuth usage
// API when credentials are available and from `claude /usage` otherwise.
package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/voknil/ai-usage-bot/internal/usage"
)

const usageAPI = "https://api.anthropic.com/api/oauth/usage"

// ErrNoToken means Claude Code has no saved OAuth token (logged out).
var ErrNoToken = errors.New("no OAuth access token")

// ErrUnauthorized means the OAuth token was rejected (expired or revoked).
var ErrUnauthorized = errors.New("unauthorized")

// Client fetches Claude usage.
type Client struct {
	// Bin is the claude executable; empty means look it up on PATH.
	Bin             string
	CredentialsFile string
	// ConfigFile is Claude Code's .claude.json, read for the account email.
	ConfigFile string
	// Keychain also looks for the OAuth token in the macOS login keychain
	// (where Claude Code keeps it on macOS) when the credentials file has none.
	Keychain bool
	HTTP     *http.Client
	// Endpoint overrides the usage API URL (tests).
	Endpoint string
	// Run executes the CLI and returns its output (tests inject a fake).
	Run func(ctx context.Context, bin string, args ...string) ([]byte, error)
	Now func() time.Time

	verOnce sync.Once
	version string
}

// New returns a Client with production defaults.
func New(bin, credentialsFile string) *Client {
	return &Client{
		Bin:             bin,
		CredentialsFile: credentialsFile,
		ConfigFile:      defaultConfigFile(),
		HTTP:            &http.Client{Timeout: 8 * time.Second},
		Endpoint:        usageAPI,
		Run:             runCommand,
		Now:             time.Now,
	}
}

func defaultConfigFile() string {
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		return filepath.Join(dir, ".claude.json")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude.json")
}

// Account returns the signed-in account email from .claude.json, or "".
func (c *Client) Account() string {
	if c.ConfigFile == "" {
		return ""
	}
	data, err := os.ReadFile(c.ConfigFile) //nolint:gosec // path is operator configuration
	if err != nil {
		return ""
	}
	var cfg struct {
		OAuthAccount struct {
			EmailAddress string `json:"emailAddress"`
		} `json:"oauthAccount"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return ""
	}
	return cfg.OAuthAccount.EmailAddress
}

// Available reports whether Claude Code looks installed or logged in here:
// the executable is configured or on PATH, or the credentials file exists.
func (c *Client) Available() bool {
	if c.Bin != "" {
		return true
	}
	if _, err := exec.LookPath("claude"); err == nil {
		return true
	}
	if c.CredentialsFile != "" {
		if _, err := os.Stat(c.CredentialsFile); err == nil {
			return true
		}
	}
	return false
}

// Fetch returns current usage: the API first, the CLI as fallback. The error
// joins both failures when neither works.
func (c *Client) Fetch(ctx context.Context) (*usage.Claude, error) {
	u, apiErr := c.FetchAPI(ctx)
	if apiErr == nil {
		u.Account = c.Account()
		return u, nil
	}
	u, cliErr := c.FetchCLI(ctx)
	if cliErr == nil {
		u.Account = c.Account()
		return u, nil
	}
	return nil, fmt.Errorf("claude usage unavailable: %w", errors.Join(apiErr, cliErr))
}

// ---- OAuth API ----

type apiLimit struct {
	Utilization *float64 `json:"utilization"`
	Used        *float64 `json:"used_percentage"`
	ResetsAt    string   `json:"resets_at"`
}

func (l *apiLimit) window(key, label string) *usage.Window {
	if l == nil {
		return nil
	}
	pct := l.Utilization
	if pct == nil {
		pct = l.Used
	}
	if pct == nil {
		return nil
	}
	w := &usage.Window{Key: key, Label: label, Percent: *pct}
	if t, err := time.Parse(time.RFC3339, l.ResetsAt); err == nil {
		w.ResetsAt = t
	}
	return w
}

type apiLimitRow struct {
	Kind     string   `json:"kind"`
	Group    string   `json:"group"`
	Percent  *float64 `json:"percent"`
	ResetsAt string   `json:"resets_at"`
	Scope    *struct {
		Model *struct {
			DisplayName string `json:"display_name"`
		} `json:"model"`
		Surface *struct {
			DisplayName string `json:"display_name"`
		} `json:"surface"`
	} `json:"scope"`
}

type apiExtra struct {
	IsEnabled         bool     `json:"is_enabled"`
	MonthlyLimit      *float64 `json:"monthly_limit"`
	UsedCredits       *float64 `json:"used_credits"`
	Utilization       *float64 `json:"utilization"`
	Currency          string   `json:"currency"`
	DecimalPlaces     *int     `json:"decimal_places"`
	DisabledReason    string   `json:"disabled_reason"`
	UserDisabled      bool     `json:"user_disabled"`
	SpendLimitReached bool     `json:"spend_limit_reached"`
	CreditsEverOn     bool     `json:"credits_ever_enabled"`
}

type apiMoney struct {
	AmountMinor *float64 `json:"amount_minor"`
	Currency    string   `json:"currency"`
	Exponent    *int     `json:"exponent"`
}

type apiSpend struct {
	Used           *apiMoney       `json:"used"`
	Limit          *apiMoney       `json:"limit"`
	Percent        *float64        `json:"percent"`
	Enabled        bool            `json:"enabled"`
	DisabledReason string          `json:"disabled_reason"`
	Balance        json.RawMessage `json:"balance"`
}

type apiResponse struct {
	FiveHour       *apiLimit     `json:"five_hour"`
	SevenDay       *apiLimit     `json:"seven_day"`
	SevenDaySonnet *apiLimit     `json:"seven_day_sonnet"`
	SevenDayOpus   *apiLimit     `json:"seven_day_opus"`
	Limits         []apiLimitRow `json:"limits"`
	ExtraUsage     *apiExtra     `json:"extra_usage"`
	Spend          *apiSpend     `json:"spend"`
}

// minor converts an amount in minor units to major units.
func minor(v float64, exp *int) float64 {
	e := 2
	if exp != nil {
		e = *exp
	}
	for ; e > 0; e-- {
		v /= 10
	}
	return v
}

func (m *apiMoney) major() (float64, bool) {
	if m == nil || m.AmountMinor == nil {
		return 0, false
	}
	return minor(*m.AmountMinor, m.Exponent), true
}

// extra builds the usage-credit state from extra_usage, filled in from spend.
func (r *apiResponse) extra() *usage.Extra {
	if r.ExtraUsage == nil && r.Spend == nil {
		return nil
	}
	x := &usage.Extra{}
	if e := r.ExtraUsage; e != nil {
		x.Enabled = e.IsEnabled
		x.EverEnabled = e.CreditsEverOn
		x.Currency = e.Currency
		if e.UsedCredits != nil {
			x.Used = minor(*e.UsedCredits, e.DecimalPlaces)
		}
		if e.MonthlyLimit != nil {
			l := minor(*e.MonthlyLimit, e.DecimalPlaces)
			x.Limit = &l
		}
		x.Percent = e.Utilization
		switch {
		case e.SpendLimitReached:
			x.Reason = "spend limit reached"
		case e.UserDisabled:
			x.Reason = "turned off"
		case e.DisabledReason != "":
			x.Reason = strings.ReplaceAll(e.DisabledReason, "_", " ")
		}
	}
	if sp := r.Spend; sp != nil {
		if !x.Enabled && sp.Enabled {
			x.Enabled = true
		}
		if x.Currency == "" && sp.Used != nil {
			x.Currency = sp.Used.Currency
		}
		if v, ok := sp.Used.major(); ok && (r.ExtraUsage == nil || r.ExtraUsage.UsedCredits == nil) {
			x.Used = v
		}
		if v, ok := sp.Limit.major(); ok && x.Limit == nil {
			x.Limit = &v
		}
		if x.Percent == nil && x.Limit != nil {
			x.Percent = sp.Percent
		}
		if len(sp.Balance) > 0 && string(sp.Balance) != "null" {
			var b apiMoney
			if json.Unmarshal(sp.Balance, &b) == nil {
				if v, ok := b.major(); ok {
					x.Balance = &v
				}
			}
		}
		if x.Reason == "" && !x.Enabled && sp.DisabledReason != "" {
			x.Reason = strings.ReplaceAll(sp.DisabledReason, "_", " ")
		}
	}
	return x
}

// limitFromRow maps one entry of the limits array to a Window and its role.
func limitFromRow(row apiLimitRow) (role string, w *usage.Window) {
	if row.Percent == nil {
		return "", nil
	}
	w = &usage.Window{Percent: *row.Percent}
	if t, err := time.Parse(time.RFC3339, row.ResetsAt); err == nil {
		w.ResetsAt = t
	}
	switch row.Kind {
	case "session":
		w.Key, w.Label = "five_hour", "Current session"
		return "session", w
	case "weekly_all":
		w.Key, w.Label = "seven_day", "All models"
		return "week", w
	case "weekly_scoped":
		name := ""
		if row.Scope != nil && row.Scope.Model != nil {
			name = row.Scope.Model.DisplayName
		}
		if name == "" && row.Scope != nil && row.Scope.Surface != nil {
			name = row.Scope.Surface.DisplayName
		}
		if name == "" {
			return "", nil
		}
		w.Key, w.Label = strings.ToLower(name), name
		return "other", w
	}
	return "", nil
}

// ParseAPI converts the usage API response. The limits array, when present, is
// the source of truth (it names every model-scoped limit, such as Fable); the
// older top-level windows are the fallback.
func ParseAPI(body []byte, now time.Time) (*usage.Claude, error) {
	var r apiResponse
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("decode usage response: %w", err)
	}
	u := &usage.Claude{CapturedAt: now, Source: "oauth_api"}
	for _, row := range r.Limits {
		switch role, w := limitFromRow(row); role {
		case "session":
			if u.Session == nil {
				u.Session = w
			}
		case "week":
			if u.Week == nil {
				u.Week = w
			}
		case "other":
			u.Others = append(u.Others, *w)
		}
	}
	if u.Session == nil {
		u.Session = r.FiveHour.window("five_hour", "Current session")
	}
	if u.Week == nil {
		u.Week = r.SevenDay.window("seven_day", "All models")
	}
	has := func(label string) bool {
		for _, o := range u.Others {
			if strings.EqualFold(o.Label, label) {
				return true
			}
		}
		return false
	}
	if w := r.SevenDaySonnet.window("sonnet", "Sonnet"); w != nil && !has("Sonnet") {
		u.Others = append(u.Others, *w)
	}
	if w := r.SevenDayOpus.window("opus", "Opus"); w != nil && !has("Opus") {
		u.Others = append(u.Others, *w)
	}
	u.Extra = r.extra()
	if u.Session == nil && u.Week == nil {
		return nil, errors.New("usage response has no limits")
	}
	return u, nil
}

type credentials struct {
	ClaudeAIOAuth struct {
		AccessToken string `json:"accessToken"`
	} `json:"claudeAiOauth"`
}

// keychainService is the macOS login-keychain item Claude Code stores its
// OAuth credentials in.
const keychainService = "Claude Code-credentials"

func tokenFromJSON(data []byte) (string, error) {
	var cred credentials
	if err := json.Unmarshal(data, &cred); err != nil || cred.ClaudeAIOAuth.AccessToken == "" {
		return "", ErrNoToken
	}
	return cred.ClaudeAIOAuth.AccessToken, nil
}

// token finds the OAuth access token: the credentials file first, then (when
// enabled, on macOS) the login keychain.
func (c *Client) token(ctx context.Context) (string, error) {
	var errs []error
	if c.CredentialsFile != "" {
		data, err := os.ReadFile(c.CredentialsFile)
		if err == nil {
			if tok, terr := tokenFromJSON(data); terr == nil {
				return tok, nil
			} else {
				err = terr
			}
		}
		errs = append(errs, fmt.Errorf("credentials file: %w", err))
	}
	if c.Keychain && runtime.GOOS == "darwin" && c.Run != nil {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		out, err := c.Run(ctx, "security", "find-generic-password", "-s", keychainService, "-w")
		if err == nil {
			if tok, terr := tokenFromJSON(out); terr == nil {
				return tok, nil
			} else {
				err = terr
			}
		}
		errs = append(errs, fmt.Errorf("keychain: %w", err))
	}
	if len(errs) == 0 {
		return "", errors.New("credentials: none configured")
	}
	return "", errors.Join(errs...)
}

// userAgent identifies as Claude Code. The usage endpoint puts clients without
// it in a much stricter rate-limit bucket.
func (c *Client) userAgent(ctx context.Context) string {
	c.verOnce.Do(func() {
		bin := c.Bin
		if bin == "" {
			if p, err := exec.LookPath("claude"); err == nil {
				bin = p
			}
		}
		if bin == "" || c.Run == nil {
			return
		}
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if out, err := c.Run(ctx, bin, "--version"); err == nil {
			if f := strings.Fields(string(out)); len(f) > 0 {
				c.version = f[0]
			}
		}
	})
	if c.version == "" {
		return "claude-code"
	}
	return "claude-code/" + c.version
}

// FetchAPI asks the OAuth usage endpoint. It needs the access token Claude
// Code keeps in its credentials file or, on macOS with Keychain enabled, in the
// login keychain; without either the CLI path is used.
func (c *Client) FetchAPI(ctx context.Context) (*usage.Claude, error) {
	tok, err := c.token(ctx)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("anthropic-beta", "oauth-2025-04-20")
	req.Header.Set("User-Agent", c.userAgent(ctx))
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("usage api: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("usage api: %w", err)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("usage api: %w (HTTP %d)", ErrUnauthorized, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("usage api: HTTP %d", resp.StatusCode)
	}
	return ParseAPI(body, c.Now())
}

// ---- CLI ----

var (
	reWindow = regexp.MustCompile(`(?im)^\s*(Current session|Current week \(([^)]+)\)):\s*([0-9]+(?:\.[0-9]+)?)%\s+used(?:.*?resets\s+(.+?))?\s*$`)
	reReset  = regexp.MustCompile(`^([A-Z][a-z]{2})\s+(\d{1,2})\s+at\s+(\d{1,2}(?::\d{2})?)\s*([ap]m)\s+\(([^)]+)\)`)
)

// ParseCLI extracts the limits from `claude /usage` output.
func ParseCLI(text string, now time.Time) (*usage.Claude, error) {
	u := &usage.Claude{CapturedAt: now, Source: "cli"}
	for _, m := range reWindow.FindAllStringSubmatch(text, -1) {
		pct, err := strconv.ParseFloat(m[3], 64)
		if err != nil {
			continue
		}
		w := usage.Window{Percent: pct}
		if m[4] != "" {
			w.ResetsAt = parseCLIReset(m[4], now)
		}
		switch {
		case strings.EqualFold(m[1], "Current session"):
			w.Key, w.Label = "five_hour", "Current session"
			u.Session = &w
		case strings.EqualFold(m[2], "all models"):
			w.Key, w.Label = "seven_day", "All models"
			u.Week = &w
		default:
			w.Key, w.Label = strings.ToLower(m[2]), m[2]
			u.Others = append(u.Others, w)
		}
	}
	if u.Session == nil && u.Week == nil && len(u.Others) == 0 {
		return nil, errors.New("could not parse claude /usage output")
	}
	return u, nil
}

// parseCLIReset reads "Nov 6 at 8am (Europe/Moscow)". The output carries no
// year; it is taken from now, rolling forward when the date would otherwise be
// far in the past (a December capture showing a January reset).
func parseCLIReset(s string, now time.Time) time.Time {
	m := reReset.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return time.Time{}
	}
	loc, err := time.LoadLocation(m[5])
	if err != nil {
		loc = time.UTC
	}
	clock := m[3]
	layout := "2006 Jan 2 3pm"
	if strings.Contains(clock, ":") {
		layout = "2006 Jan 2 3:04pm"
	}
	parse := func(year int) (time.Time, bool) {
		t, err := time.ParseInLocation(layout, fmt.Sprintf("%d %s %s %s%s", year, m[1], m[2], clock, m[4]), loc)
		return t, err == nil
	}
	t, ok := parse(now.In(loc).Year())
	if !ok {
		return time.Time{}
	}
	if t.Before(now.Add(-24 * time.Hour * 31)) {
		if next, ok := parse(t.Year() + 1); ok {
			t = next
		}
	}
	return t.UTC()
}

// FetchCLI runs `claude /usage`.
func (c *Client) FetchCLI(ctx context.Context) (*usage.Claude, error) {
	bin := c.Bin
	if bin == "" {
		p, err := exec.LookPath("claude")
		if err != nil {
			return nil, errors.New("claude executable not found")
		}
		bin = p
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := c.Run(ctx, bin, "/usage")
	if err != nil {
		return nil, fmt.Errorf("claude /usage: %w", err)
	}
	return ParseCLI(string(out), c.Now())
}

func runCommand(ctx context.Context, bin string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, bin, args...).Output() //nolint:gosec // bin is operator configuration
}
