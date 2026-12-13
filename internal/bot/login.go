package bot

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/voknil/ai-usage-bot/internal/telegram"
)

const (
	buttonLogin   = "🔑 Sign in to Claude"
	loginTimeout  = 5 * time.Minute
	maxCodeLength = 512
)

var reOAuthURL = regexp.MustCompile(`https://[a-zA-Z0-9.-]*(?:claude\.com|claude\.ai|anthropic\.com)/\S*oauth/authorize\?[^\s"']+`)

type loginProcess struct {
	stdin io.WriteCloser
	done  <-chan error
}

func (p *loginProcess) submit(code string) error {
	if _, err := io.WriteString(p.stdin, code+"\n"); err != nil {
		return err
	}
	return p.stdin.Close()
}

type loginSession struct {
	cancel   context.CancelFunc
	proc     *loginProcess
	codeSent bool
}

// oauthURLWriter extracts the OAuth authorize URL from `claude auth login`
// output. stdout and stderr are copied into it from separate goroutines.
type oauthURLWriter struct {
	mu    sync.Mutex
	sent  bool
	onURL func(string)
}

func (w *oauthURLWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	var url string
	if !w.sent {
		if m := reOAuthURL.Find(p); m != nil {
			w.sent = true
			url = strings.TrimRight(string(m), ").,;'\"")
		}
	}
	w.mu.Unlock()
	if url != "" {
		w.onURL(url)
	}
	return len(p), nil
}

// startClaudeLogin runs `claude auth login` without opening a browser on the
// host, reporting the OAuth URL via onURL. The caller writes the pasted code
// to proc.stdin; ctx kills the process when the sign-in window expires.
func startClaudeLogin(ctx context.Context, onURL func(string)) (*loginProcess, error) {
	bin, err := exec.LookPath("claude")
	if err != nil {
		return nil, errors.New("claude CLI not found on PATH")
	}
	cmd := exec.CommandContext(ctx, bin, "auth", "login") //nolint:gosec // bin is the operator's claude CLI resolved via PATH
	cmd.Env = append(os.Environ(), "BROWSER=/usr/bin/true")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	w := &oauthURLWriter{onURL: onURL}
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

func (b *Bot) needsLoginLocked() bool {
	return b.src.Claude != nil && b.claude.val == nil
}

func (b *Bot) keyboard(label string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.keyboardLocked(label)
}

func (b *Bot) keyboardLocked(label string) string {
	btns := []telegram.Button{{Text: label, CallbackData: callbackRefresh}}
	if b.needsLoginLocked() {
		btns = append(btns, telegram.Button{Text: buttonLogin, CallbackData: callbackLogin})
	}
	return telegram.Keyboard(btns...)
}

func (b *Bot) startLogin(ctx context.Context, chatID int64) {
	b.mu.Lock()
	if b.login != nil {
		b.mu.Unlock()
		_, _ = b.tg.SendMessage(ctx, chatID, "Sign-in is already in progress. Send the code here, or wait up to 5 minutes for it to expire.", "", true)
		return
	}
	lctx, cancel := context.WithTimeout(ctx, loginTimeout)
	s := &loginSession{cancel: cancel}
	b.login = s
	b.mu.Unlock()

	proc, err := b.startLoginCmd(lctx, func(url string) {
		text := "🔑 Sign in to Claude:\n" + url + "\n\nOpen the link, sign in, then send the code from the confirmation page here (within 5 minutes). /cancel aborts."
		if _, err := b.tg.SendMessage(ctx, chatID, text, "", false); err != nil {
			b.log.Warn("send login link", "err", err)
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
	//nolint:gosec // sign-in outlives the update call; bounded by loginTimeout and bot shutdown
	go b.waitLogin(lctx, chatID, proc)
}

func (b *Bot) waitLogin(ctx context.Context, chatID int64, proc *loginProcess) {
	err := <-proc.done
	b.mu.Lock()
	if b.login != nil && b.login.proc == proc {
		b.login.cancel()
		b.login = nil
	}
	b.mu.Unlock()

	notifyCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	switch {
	case ctx.Err() == context.DeadlineExceeded:
		_, _ = b.tg.SendMessage(notifyCtx, chatID, "⌛️ Sign-in timed out. Tap "+buttonLogin+" to try again.", "", true)
	case err != nil:
		b.log.Warn("claude sign-in failed", "err", err)
		_, _ = b.tg.SendMessage(notifyCtx, chatID, "❌ Sign-in failed or was cancelled. Tap "+buttonLogin+" to try again.", "", true)
	default:
		_, _ = b.tg.SendMessage(notifyCtx, chatID, "✅ Signed in to Claude.", "", false)
		if err := b.Refresh(notifyCtx, true); err != nil {
			b.log.Warn("refresh after sign-in", "err", err)
		}
	}
}

// handleLoginCode consumes a pasted authorization code while a sign-in is in
// progress. It reports whether the message was handled.
func (b *Bot) handleLoginCode(ctx context.Context, m *telegram.Message) bool {
	text := strings.TrimSpace(m.Text)
	if text == "" || strings.HasPrefix(text, "/") {
		return false
	}
	b.mu.Lock()
	s := b.login
	if s == nil || s.proc == nil {
		b.mu.Unlock()
		return false
	}
	if s.codeSent {
		b.mu.Unlock()
		_, _ = b.tg.SendMessage(ctx, m.Chat.ID, "Code already submitted — waiting for Claude…", "", true)
		return true
	}
	if len(text) > maxCodeLength || strings.ContainsAny(text, " \t\r\n") {
		b.mu.Unlock()
		_, _ = b.tg.SendMessage(ctx, m.Chat.ID, "That doesn't look like a single code. Paste the code on one line, without spaces.", "", true)
		return true
	}
	s.codeSent = true
	proc := s.proc
	b.mu.Unlock()

	// Remove the message carrying the code so it does not stay in chat history.
	if err := b.tg.DeleteMessage(ctx, m.Chat.ID, m.ID); err != nil && !telegram.IsGone(err) {
		b.log.Debug("delete code message", "err", err)
	}
	if err := proc.submit(text); err != nil {
		b.log.Debug("submit login code", "err", err)
		_, _ = b.tg.SendMessage(ctx, m.Chat.ID, "Could not submit the code — sign-in may have expired. Tap "+buttonLogin+" to try again.", "", true)
		return true
	}
	_, _ = b.tg.SendMessage(ctx, m.Chat.ID, "⏳ Checking the code…", "", true)
	return true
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
