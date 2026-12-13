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
	"github.com/voknil/ai-usage-bot/internal/telegram"
	"github.com/voknil/ai-usage-bot/internal/usage"
)

func TestTelegramLoginFlow(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, 1)
	h.bot.src.Claude = func(context.Context) (*usage.Claude, error) { return nil, claude.ErrNoToken }
	must(t, h.bot.Refresh(ctx, false))
	if !strings.Contains(h.fake.markup[101], callbackLogin) {
		t.Fatalf("logged-out status must show the sign-in button: %s", h.fake.markup[101])
	}

	codeCh := make(chan string, 1)
	h.bot.startLoginCmd = func(_ context.Context, onURL func(string)) (*loginProcess, error) {
		onURL("https://claude.com/cai/oauth/authorize?state=test")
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

	press := func(chat int64) {
		h.bot.handle(ctx, telegram.Update{CallbackQuery: &telegram.CallbackQuery{
			ID: "cb", Data: callbackLogin,
			Message: &telegram.Message{ID: 101, Chat: telegram.Chat{ID: chat, Type: "private"}},
		}})
	}
	send := func(id, chat int64, text string) {
		h.bot.handle(ctx, telegram.Update{Message: &telegram.Message{
			ID: id, Text: text, Chat: telegram.Chat{ID: chat, Type: "private"},
		}})
	}

	press(999)
	if h.bot.login != nil {
		t.Fatal("another chat must not start sign-in")
	}
	press(1)
	if h.bot.login == nil {
		t.Fatal("owner press must start sign-in")
	}
	if !strings.Contains(strings.Join(h.fake.texts(), "\n"), "https://claude.com/cai/oauth/authorize?state=test") {
		t.Fatalf("OAuth link not sent: %q", h.fake.texts())
	}
	press(1)
	if !strings.Contains(strings.Join(h.fake.texts(), "\n"), "already in progress") {
		t.Error("second press must not start a second process")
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
	case <-time.After(2 * time.Second):
		t.Fatal("code was not submitted to the login process")
	}

	deadline := time.Now().Add(2 * time.Second)
	var joined string
	for time.Now().Before(deadline) {
		joined = strings.Join(h.fake.texts(), "\n")
		if strings.Contains(joined, "✅ Signed in to Claude.") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if h.bot.login != nil {
		t.Fatal("login session was not cleared after completion")
	}
	if !strings.Contains(joined, "✅ Signed in to Claude.") || !strings.Contains(joined, "⏳ Checking the code…") {
		t.Errorf("completion messages missing:\n%s", joined)
	}
	if h.fake.count("deleteMessage") < 1 {
		t.Error("the message with the code must be deleted from the chat")
	}
}

func TestLoginTimeoutNotifies(t *testing.T) {
	h := newHarness(t, 1)
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	done := make(chan error, 1)
	done <- context.DeadlineExceeded
	close(done)
	h.bot.waitLogin(ctx, 1, &loginProcess{done: done})
	if !strings.Contains(strings.Join(h.fake.texts(), "\n"), "Sign-in timed out") {
		t.Errorf("timeout notice missing: %q", h.fake.texts())
	}
}

func TestLoginFailureNotifies(t *testing.T) {
	h := newHarness(t, 1)
	done := make(chan error, 1)
	done <- errors.New("exit status 1")
	close(done)
	h.bot.waitLogin(context.Background(), 1, &loginProcess{done: done})
	if !strings.Contains(strings.Join(h.fake.texts(), "\n"), "Sign-in failed or was cancelled") {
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

	urlCh := make(chan string, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	proc, err := startClaudeLogin(ctx, func(u string) { urlCh <- u })
	if err != nil {
		t.Fatal(err)
	}
	var gotURL string
	select {
	case gotURL = <-urlCh:
	case <-time.After(2 * time.Second):
		t.Fatal("OAuth URL was not reported")
	}
	if gotURL != "https://claude.com/cai/oauth/authorize?code_challenge=abc&state=xyz" {
		t.Fatalf("extracted URL = %q", gotURL)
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
