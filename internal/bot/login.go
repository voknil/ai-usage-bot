package bot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/voknil/ai-usage-bot/internal/claude"
	"github.com/voknil/ai-usage-bot/internal/openai"
	"github.com/voknil/ai-usage-bot/internal/telegram"
)

type loginKind string

const (
	loginClaude loginKind = "claude"
	loginCodex  loginKind = "codex"
	loginKimi   loginKind = "kimi"

	callbackLoginClaude = "login_claude"
	callbackLoginCodex  = "login_codex"
	callbackLoginKimi   = "login_kimi"

	maxCodeLength = 512
)

var (
	reOAuthURL   = regexp.MustCompile(`https://[a-zA-Z0-9.-]*(?:claude\.com|claude\.ai|anthropic\.com)/\S*oauth/authorize\?[^\s"']+`)
	reANSI       = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)
	reHTTPS      = regexp.MustCompile(`https://[^\s"']+`)
	reDeviceCode = regexp.MustCompile(`\b[A-Z0-9]{4}-[A-Z0-9]{4,5}\b`)
)

func (k loginKind) title() string {
	switch k {
	case loginClaude:
		return "Claude"
	case loginCodex:
		return "Codex"
	case loginKimi:
		return "Kimi"
	default:
		return string(k)
	}
}

func (k loginKind) timeout() time.Duration {
	if k == loginCodex {
		return 15 * time.Minute
	}
	return 5 * time.Minute
}

type loginProcess struct {
	stdin io.WriteCloser // nil when the flow needs no pasted input
	done  <-chan error
}

func (p *loginProcess) submit(code string) error {
	if p.stdin == nil {
		return errors.New("this sign-in does not take a code")
	}
	if _, err := io.WriteString(p.stdin, code+"\n"); err != nil {
		return err
	}
	return p.stdin.Close()
}

type loginSession struct {
	kind     loginKind
	cancel   context.CancelFunc
	proc     *loginProcess // nil while a Kimi API key is awaited in chat
	codeSent bool
}

// promptWriter scans subprocess output for a single prompt (an OAuth link, or
// a device-auth link plus one-time code). stdout and stderr write concurrently.
type promptWriter struct {
	mu       sync.Mutex
	buf      string
	sent     bool
	build    func(string) (string, bool)
	onPrompt func(string)
}

func (w *promptWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	var prompt string
	if !w.sent {
		w.buf += reANSI.ReplaceAllString(string(p), "")
		if len(w.buf) > 8192 {
			w.buf = w.buf[len(w.buf)-8192:]
		}
		if text, ok := w.build(w.buf); ok {
			w.sent = true
			prompt = text
		}
	}
	w.mu.Unlock()
	if prompt != "" {
		w.onPrompt(prompt)
	}
	return len(p), nil
}

func claudePrompt(out string) (string, bool) {
	m := reOAuthURL.FindString(reANSI.ReplaceAllString(out, ""))
	if m == "" {
		return "", false
	}
	url := strings.TrimRight(m, ").,;'\"")
	return "🔑 Sign in to Claude:\n" + url + "\n\nOpen the link, sign in, then send the code from the confirmation page here. /cancel aborts.", true
}

func codexPrompt(out string) (string, bool) {
	out = reANSI.ReplaceAllString(out, "")
	url := reHTTPS.FindString(out)
	code := reDeviceCode.FindString(out)
	if url == "" || code == "" {
		return "", false
	}
	return fmt.Sprintf("🔑 Sign in to Codex:\n1. Open %s\n2. Enter this one-time code: %s\n\nConfirm on your phone — nothing to send back here. /cancel aborts.", strings.TrimRight(url, ").,;'"), code), true
}

func runLoginCommand(ctx context.Context, name string, args []string, build func(string) (string, bool), onPrompt func(string)) (*loginProcess, error) {
	bin, err := exec.LookPath(name)
	if err != nil {
		return nil, fmt.Errorf("%s CLI not found on PATH", name)
	}
	cmd := exec.CommandContext(ctx, bin, args...) //nolint:gosec // bin is the operator's CLI resolved via PATH
	if name == "claude" {
		// Do not pop a browser window on the host: the link goes to Telegram.
		cmd.Env = append(os.Environ(), "BROWSER=/usr/bin/true")
	}
	var stdin io.WriteCloser
	if name == "claude" {
		if stdin, err = cmd.StdinPipe(); err != nil {
			return nil, err
		}
	}
	w := &promptWriter{build: build, onPrompt: onPrompt}
	cmd.Stdout = w
	cmd.Stderr = w
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	done := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		done <- err
		close(done)
	}()
	return &loginProcess{stdin: stdin, done: done}, nil
}

func startClaudeLogin(ctx context.Context, onPrompt func(string)) (*loginProcess, error) {
	return runLoginCommand(ctx, "claude", []string{"auth", "login"}, claudePrompt, onPrompt)
}

func startCodexLogin(ctx context.Context, onPrompt func(string)) (*loginProcess, error) {
	return runLoginCommand(ctx, "codex", []string{"login", "--device-auth"}, codexPrompt, onPrompt)
}

// setKimiAPIKey pipes the key to codexbar on stdin so it never appears in
// process arguments.
func setKimiAPIKey(ctx context.Context, key string) error {
	bin, err := exec.LookPath("codexbar")
	if err != nil {
		return errors.New("codexbar not found on PATH")
	}
	cmd := exec.CommandContext(ctx, bin, "config", "set-api-key", "--provider", "kimi", "--stdin") //nolint:gosec // operator CLI
	cmd.Stdin = strings.NewReader(key + "\n")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("codexbar set-api-key: %w (%s)", err, shortLine(string(out)))
	}
	return nil
}

func shortLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 80 {
		s = s[:77] + "..."
	}
	return s
}

func (b *Bot) needsClaudeLoginLocked() bool {
	return b.src.Claude != nil && (errors.Is(b.claudeErr, claude.ErrNoToken) || errors.Is(b.claudeErr, claude.ErrUnauthorized))
}

func (b *Bot) needsCodexLoginLocked() bool {
	if b.openai.val != nil && b.openai.val.CodexAuthErr {
		return true
	}
	return b.src.OpenAI != nil && errors.Is(b.openaiErr, openai.ErrCodexAuth)
}

func (b *Bot) needsKimiLoginLocked() bool {
	if b.additional.val == nil {
		return false
	}
	for _, p := range *b.additional.val {
		if p.Key == "kimi" && p.AuthErr {
			return true
		}
	}
	return false
}

func (b *Bot) keyboard(label string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.keyboardLocked(label)
}

func (b *Bot) keyboardLocked(label string) string {
	rows := [][]telegram.Button{{{Text: label, CallbackData: callbackRefresh}}}
	var signIn []telegram.Button
	if b.needsClaudeLoginLocked() {
		signIn = append(signIn, telegram.Button{Text: "🔑 Claude", CallbackData: callbackLoginClaude})
	}
	if b.needsCodexLoginLocked() {
		signIn = append(signIn, telegram.Button{Text: "🔑 Codex", CallbackData: callbackLoginCodex})
	}
	if b.needsKimiLoginLocked() {
		signIn = append(signIn, telegram.Button{Text: "🔑 Kimi", CallbackData: callbackLoginKimi})
	}
	if len(signIn) > 0 {
		rows = append(rows, signIn)
	}
	return telegram.KeyboardRows(rows...)
}

func (b *Bot) startLogin(ctx context.Context, chatID int64, kind loginKind) {
	b.mu.Lock()
	if b.login != nil {
		b.mu.Unlock()
		_, _ = b.tg.SendMessage(ctx, chatID, "Another sign-in is in progress. Finish it or send /cancel first.", "", true)
		return
	}
	lctx, cancel := context.WithTimeout(ctx, kind.timeout())
	s := &loginSession{kind: kind, cancel: cancel}
	b.login = s
	b.mu.Unlock()

	if kind == loginKimi {
		_, _ = b.tg.SendMessage(ctx, chatID, "🔑 Update the Kimi API key:\n1. Open https://www.kimi.ai/code/console and create an API key.\n2. Send the key here (within 5 minutes). The message is deleted and the key is piped to codexbar. /cancel aborts.", "", false)
		//nolint:gosec // bounded by loginTimeout and cleared on bot shutdown
		b.bg.Add(1)
		go func() {
			defer b.bg.Done()
			b.waitKimiKey(lctx, chatID, s)
		}()
		return
	}

	var start func(context.Context, func(string)) (*loginProcess, error)
	if kind == loginCodex {
		start = b.startCodexCmd
	} else {
		start = b.startClaudeCmd
	}
	proc, err := start(lctx, func(text string) {
		if _, err := b.tg.SendMessage(ctx, chatID, text, "", false); err != nil {
			b.log.Warn("send login prompt", "err", err)
		}
	})
	if err != nil {
		cancel()
		b.mu.Lock()
		if b.login == s {
			b.login = nil
		}
		b.mu.Unlock()
		_, _ = b.tg.SendMessage(ctx, chatID, "Could not start sign-in: "+err.Error(), "", false)
		return
	}

	b.mu.Lock()
	s.proc = proc
	b.mu.Unlock()
	//nolint:gosec // sign-in outlives the update call; bounded by kind.timeout() and bot shutdown
	b.bg.Add(1)
	go func() {
		defer b.bg.Done()
		b.waitLogin(lctx, chatID, s, proc)
	}()
}

func (b *Bot) waitLogin(ctx context.Context, chatID int64, s *loginSession, proc *loginProcess) {
	err := <-proc.done
	b.mu.Lock()
	if b.login == s {
		b.login = nil
	}
	b.mu.Unlock()
	s.cancel()

	notifyCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	switch {
	case ctx.Err() == context.DeadlineExceeded:
		_, _ = b.tg.SendMessage(notifyCtx, chatID, "⌛️ Sign-in to "+s.kind.title()+" timed out. Tap the button to try again.", "", true)
	case err != nil:
		b.log.Warn("sign-in failed", "provider", s.kind, "err", err)
		_, _ = b.tg.SendMessage(notifyCtx, chatID, "❌ Sign-in to "+s.kind.title()+" failed or was cancelled. Tap the button to try again.", "", true)
	default:
		_, _ = b.tg.SendMessage(notifyCtx, chatID, "✅ Signed in to "+s.kind.title()+".", "", false)
		if err := b.Refresh(notifyCtx, true); err != nil {
			b.log.Warn("refresh after sign-in", "err", err)
		}
	}
}

func (b *Bot) waitKimiKey(ctx context.Context, chatID int64, s *loginSession) {
	<-ctx.Done()
	b.mu.Lock()
	stillWaiting := b.login == s
	if stillWaiting {
		b.login = nil
	}
	b.mu.Unlock()
	if stillWaiting && ctx.Err() == context.DeadlineExceeded {
		notifyCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, _ = b.tg.SendMessage(notifyCtx, chatID, "⌛️ Kimi API key update timed out. Tap the button to try again.", "", true)
	}
}

// handleLoginInput consumes a pasted Claude code or Kimi API key while a
// sign-in awaits input. It reports whether the message was handled.
func (b *Bot) handleLoginInput(ctx context.Context, m *telegram.Message) bool {
	text := strings.TrimSpace(m.Text)
	if text == "" || strings.HasPrefix(text, "/") {
		return false
	}
	b.mu.Lock()
	s := b.login
	if s == nil || s.codeSent {
		b.mu.Unlock()
		return false
	}
	if s.kind != loginKimi && s.proc == nil {
		b.mu.Unlock()
		return false
	}
	if len(text) > maxCodeLength || strings.ContainsAny(text, " \t\r\n") {
		b.mu.Unlock()
		_, _ = b.tg.SendMessage(ctx, m.Chat.ID, "That doesn't look like a single value. Paste it on one line, without spaces.", "", true)
		return true
	}
	s.codeSent = true
	kind, proc := s.kind, s.proc
	b.mu.Unlock()

	// Remove the message carrying the code/key so it does not stay in history.
	if err := b.tg.DeleteMessage(ctx, m.Chat.ID, m.ID); err != nil && !telegram.IsGone(err) {
		b.log.Debug("delete login input message", "err", err)
	}
	if kind == loginKimi {
		b.bg.Add(1)
		go func() {
			defer b.bg.Done()
			b.submitKimiKey(ctx, m.Chat.ID, s, text)
		}()
		return true
	}
	if err := proc.submit(text); err != nil {
		b.log.Debug("submit login code", "err", err)
		_, _ = b.tg.SendMessage(ctx, m.Chat.ID, "Could not submit the code — sign-in may have expired. Tap the button to try again.", "", true)
		return true
	}
	_, _ = b.tg.SendMessage(ctx, m.Chat.ID, "⏳ Checking the code…", "", true)
	return true
}

func (b *Bot) submitKimiKey(ctx context.Context, chatID int64, s *loginSession, key string) {
	err := b.setKimiKey(ctx, key)
	b.mu.Lock()
	if b.login == s {
		b.login = nil
	}
	b.mu.Unlock()
	s.cancel()
	if err != nil {
		b.log.Warn("save kimi api key", "err", err)
		_, _ = b.tg.SendMessage(ctx, chatID, "❌ Could not save the Kimi key: "+err.Error(), "", true)
		return
	}
	_, _ = b.tg.SendMessage(ctx, chatID, "✅ Kimi API key updated.", "", false)
	if err := b.Refresh(ctx, true); err != nil {
		b.log.Warn("refresh after kimi key update", "err", err)
	}
}

func (b *Bot) cancelLogin() bool {
	b.mu.Lock()
	s := b.login
	b.login = nil
	b.mu.Unlock()
	if s == nil {
		return false
	}
	s.cancel()
	return true
}
