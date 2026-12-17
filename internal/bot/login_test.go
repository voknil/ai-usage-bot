package bot

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/voknil/ai-usage-bot/internal/claude"
	"github.com/voknil/ai-usage-bot/internal/openai"
	"github.com/voknil/ai-usage-bot/internal/telegram"
	"github.com/voknil/ai-usage-bot/internal/usage"
)

func waitForText(t *testing.T, h *harness, want string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(strings.Join(h.fake.texts(), "\n"), want) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("missing %q in messages:\n%s", want, strings.Join(h.fake.texts(), "\n"))
}

func TestButtonsOnlyOnAuthFailure(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, 1)
	h.bot.src.Claude = func(context.Context) (*usage.Claude, error) { return nil, errors.New("network timeout") }
	h.bot.src.OpenAI = func(context.Context) (*usage.OpenAI, error) { return nil, errors.New("boom") }
	h.bot.src.Additional = func(context.Context) (*[]usage.Provider, error) {
		return &[]usage.Provider{{Key: "kimi", Name: "Kimi", Err: "HTTP 500"}}, nil
	}
	must(t, h.bot.Refresh(ctx, false))
	if strings.Contains(h.fake.markup[101], "login_") {
		t.Fatalf("transient failures must not show sign-in buttons: %s", h.fake.markup[101])
	}

	h.now = h.now.Add(10 * time.Minute)
	h.bot.src.Claude = func(context.Context) (*usage.Claude, error) { return nil, claude.ErrUnauthorized }
	h.bot.src.OpenAI = func(context.Context) (*usage.OpenAI, error) { return nil, openai.ErrCodexAuth }
	h.bot.src.Additional = func(context.Context) (*[]usage.Provider, error) {
		return &[]usage.Provider{{Key: "kimi", Name: "Kimi", Err: "Kimi auth token is invalid or expired", AuthErr: true}}, nil
	}
	must(t, h.bot.Refresh(ctx, false))
	for _, cb := range []string{callbackLoginClaude, callbackLoginCodex, callbackLoginKimi} {
		if !strings.Contains(h.fake.markup[101], cb) {
			t.Errorf("missing %s on auth failure: %s", cb, h.fake.markup[101])
		}
	}
}

func TestClaudeLoginFlow(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, 1)
	h.bot.src.Claude = func(context.Context) (*usage.Claude, error) { return nil, claude.ErrNoToken }
	must(t, h.bot.Refresh(ctx, false))

	codeCh := make(chan string, 1)
	h.bot.startClaudeCmd = func(_ context.Context, onPrompt func(string)) (*loginProcess, error) {
		onPrompt("🔑 Sign in to Claude:\nhttps://claude.com/cai/oauth/authorize?state=test")
		r, w := io.Pipe()
		done := make(chan error, 1)
		go func() {
			defer close(done)
			buf := make([]byte, 256)
			n, err := r.Read(buf)
			if err != nil {
				done <- err
				return
			}
			codeCh <- string(buf[:n])
			done <- nil
		}()
		return &loginProcess{stdin: w, done: done}, nil
	}

	h.bot.handle(ctx, telegram.Update{CallbackQuery: &telegram.CallbackQuery{
		ID: "cb", Data: callbackLoginClaude,
		Message: &telegram.Message{ID: 101, Chat: telegram.Chat{ID: 999, Type: "private"}},
	}})
	if h.bot.login != nil {
		t.Fatal("another chat must not start sign-in")
	}
	h.bot.handle(ctx, telegram.Update{CallbackQuery: &telegram.CallbackQuery{
		ID: "cb", Data: callbackLoginClaude,
		Message: &telegram.Message{ID: 101, Chat: telegram.Chat{ID: 1, Type: "private"}},
	}})
	waitForText(t, h, "https://claude.com/cai/oauth/authorize?state=test")

	send := func(id, chat int64, text string) {
		h.bot.handle(ctx, telegram.Update{Message: &telegram.Message{
			ID: id, Text: text, Chat: telegram.Chat{ID: chat, Type: "private"},
		}})
	}
	send(50, 1, "two words")
	if len(codeCh) != 0 {
		t.Fatal("a code with spaces must not be submitted")
	}
	send(51, 999, "foreign-code")
	if len(codeCh) != 0 {
		t.Fatal("another chat must not submit a code")
	}
	send(52, 1, "secret-code")
	select {
	case got := <-codeCh:
		if got != "secret-code\n" {
			t.Fatalf("submitted code = %q", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("code was not submitted to the login process")
	}
	waitForText(t, h, "✅ Signed in to Claude.")
	if h.bot.login != nil {
		t.Fatal("login session was not cleared after completion")
	}
	if h.fake.count("deleteMessage") < 1 {
		t.Error("the message with the code must be deleted from the chat")
	}
}

func TestCodexDeviceAuthFlow(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, 1)
	h.bot.src.OpenAI = func(context.Context) (*usage.OpenAI, error) { return nil, openai.ErrCodexAuth }
	must(t, h.bot.Refresh(ctx, false))

	h.bot.startCodexCmd = func(_ context.Context, onPrompt func(string)) (*loginProcess, error) {
		onPrompt("🔑 Sign in to Codex:\n1. Open https://auth.openai.com/codex/device\n2. Enter this one-time code: ABCD-1234")
		done := make(chan error, 1)
		go func() {
			time.Sleep(30 * time.Millisecond)
			done <- nil
			close(done)
		}()
		return &loginProcess{done: done}, nil
	}
	h.bot.handle(ctx, telegram.Update{CallbackQuery: &telegram.CallbackQuery{
		ID: "cb", Data: callbackLoginCodex,
		Message: &telegram.Message{ID: 101, Chat: telegram.Chat{ID: 1, Type: "private"}},
	}})
	waitForText(t, h, "ABCD-1234")
	waitForText(t, h, "✅ Signed in to Codex.")
	if h.bot.login != nil {
		t.Fatal("codex login session was not cleared")
	}
}

func TestKimiAPIKeyFlow(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, 1)
	h.bot.src.Additional = func(context.Context) (*[]usage.Provider, error) {
		return &[]usage.Provider{{Key: "kimi", Name: "Kimi", Err: "Kimi auth token is invalid or expired", AuthErr: true}}, nil
	}
	must(t, h.bot.Refresh(ctx, false))

	keyCh := make(chan string, 1)
	h.bot.setKimiKey = func(_ context.Context, key string) error {
		keyCh <- key
		return nil
	}
	h.bot.handle(ctx, telegram.Update{CallbackQuery: &telegram.CallbackQuery{
		ID: "cb", Data: callbackLoginKimi,
		Message: &telegram.Message{ID: 101, Chat: telegram.Chat{ID: 1, Type: "private"}},
	}})
	waitForText(t, h, "https://www.kimi.ai/code/console")
	h.bot.handle(ctx, telegram.Update{Message: &telegram.Message{
		ID: 60, Text: "sk-kimi-new-key", Chat: telegram.Chat{ID: 1, Type: "private"},
	}})
	select {
	case got := <-keyCh:
		if got != "sk-kimi-new-key" {
			t.Fatalf("saved key = %q", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Kimi key was not saved")
	}
	waitForText(t, h, "✅ Kimi API key updated.")
	if h.fake.count("deleteMessage") < 1 {
		t.Error("the message with the API key must be deleted")
	}
}

func TestCodexPromptStripsANSI(t *testing.T) {
	raw := "\x1b[94mhttps://auth.openai.com/codex/device\x1b[0m\n" +
		"2. Enter this one-time code \x1b[90m(expires in 15 minutes)\x1b[0m\n" +
		"   \x1b[94mWXYZ-9876\x1b[0m\n"
	prompt, ok := codexPrompt(raw)
	if !ok || !strings.Contains(prompt, "https://auth.openai.com/codex/device") || !strings.Contains(prompt, "WXYZ-9876") {
		t.Fatalf("codexPrompt(%q) = %q, %v", raw, prompt, ok)
	}
}

func TestLoginTimeoutNotifies(t *testing.T) {
	h := newHarness(t, 1)
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	done := make(chan error, 1)
	done <- context.DeadlineExceeded
	close(done)
	h.bot.waitLogin(ctx, 1, &loginSession{kind: loginClaude, cancel: cancel}, &loginProcess{done: done})
	if !strings.Contains(strings.Join(h.fake.texts(), "\n"), "Sign-in to Claude timed out") {
		t.Errorf("timeout notice missing: %q", h.fake.texts())
	}
}

func TestLoginFailureNotifies(t *testing.T) {
	h := newHarness(t, 1)
	done := make(chan error, 1)
	done <- errors.New("exit status 1")
	close(done)
	_, cancel := context.WithCancel(context.Background())
	h.bot.waitLogin(context.Background(), 1, &loginSession{kind: loginCodex, cancel: cancel}, &loginProcess{done: done})
	if !strings.Contains(strings.Join(h.fake.texts(), "\n"), "Sign-in to Codex failed or was cancelled") {
		t.Errorf("failure notice missing: %q", h.fake.texts())
	}
}

func TestStartClaudeLoginProcess(t *testing.T) {
	dir := t.TempDir()
	script := `#!/bin/sh
echo "Opening browser to sign in…"
echo "If the browser didn't open, visit: https://claude.com/cai/oauth/authorize?code_challenge=abc&state=xyz"
read -r code
if [ "$code" = "good-code" ] && [ "$BROWSER" = "/usr/bin/true" ]; then
  exit 0
fi
exit 1
`
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)

	promptCh := make(chan string, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	proc, err := startClaudeLogin(ctx, func(p string) { promptCh <- p })
	if err != nil {
		t.Fatal(err)
	}
	select {
	case p := <-promptCh:
		if !strings.Contains(p, "https://claude.com/cai/oauth/authorize?code_challenge=abc&state=xyz") {
			t.Fatalf("prompt = %q", p)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("OAuth prompt was not reported")
	}
	if err := proc.submit("good-code"); err != nil {
		t.Fatal(err)
	}
	if err := <-proc.done; err != nil {
		t.Fatalf("expected success, got %v", err)
	}

	proc, err = startClaudeLogin(ctx, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	_ = proc.submit("wrong-code")
	if err := <-proc.done; err == nil {
		t.Fatal("non-zero exit must be reported")
	}
}
