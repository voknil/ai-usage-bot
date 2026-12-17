# Architecture

```
main.go                  commands (run, once, doctor, version), wiring
internal/config          environment + .env → Config
internal/claude          Claude Code usage: OAuth API (credentials file or macOS Keychain), `claude /usage` fallback
internal/openai          Codex and other CodexBar providers, API spend via the costs API
internal/statuspage      Atlassian Statuspage summaries (Anthropic, OpenAI, Kimi)
internal/usage           the data types providers produce
internal/render          data → message text (pure functions)
internal/alerts          threshold bookkeeping (pure, no I/O)
internal/telegram        minimal Bot API client
internal/state           atomic JSON/int files
internal/bot             orchestration: cache, publish, updates, in-chat sign-in (login.go)
```

The dependency direction is one-way: providers know nothing about Telegram, `render` and `alerts` know nothing about I/O, and only `bot` and `main` connect them. That is what makes almost everything testable without a network.

## Refresh cycle

1. **Fetch.** Each source has a cached value and a timestamp. A source is refetched when its value is older than `CACHE_TTL` or when the user pressed the button. A failure is logged and the previous value is kept, so a hiccup turns into a "stale" marker in the footer instead of an empty message.
2. **Alerts.** The latest percentages go through `alerts.Evaluate`, which returns what to send and what to delete. Monthly pools and budgets can use their own `MONTHLY_ALERT_THRESHOLDS`. The bot performs those Telegram calls and reports the new message IDs back with `Sent` and confirmed deletions with `Deleted` (failed deletions are retried on the next cycle), then persists the state. **Dismiss** deletes a warning on demand without waiting for a reset.
3. **Publish.** The text is rendered; if it equals the last published text nothing is sent. Otherwise the message is edited. "Message is not modified" is success; "message to edit not found" creates a new message and stores its ID.

## Decisions

**One process instead of cron plus a poller.** The shell version ran a status job every minute and a separate long-polling loop, which shared state through files. One process with a mutex removes the races and halves the moving parts.

**Claude: API first, CLI second.** The OAuth usage endpoint is cheap and structured and also reports extra-usage credits, but its token is not always in `~/.claude/.credentials.json` (on macOS it often lives in the login keychain, read when `CLAUDE_KEYCHAIN` is set). `claude /usage` always works where Claude Code is installed, at the cost of parsing text, which the parser tests pin down. The CLI's reset times carry no year; the parser takes it from the clock and rolls into the next year for a date that would otherwise be far in the past.

**In-chat sign-in.** Sign-in buttons are shown only when a source reports an authentication error (missing token, HTTP 401), never on a network timeout. One session runs at a time with a 5-minute timeout (15 minutes for Codex device auth); `/cancel` aborts it. Claude runs `claude auth login` with `BROWSER=/usr/bin/true` so no browser opens on the host, sends the OAuth link to the chat and writes the pasted code to the CLI's stdin. Codex runs `codex login --device-auth` and sends the link and one-time code. Kimi pipes the pasted API key to `codexbar config set-api-key --provider kimi --stdin`. Pasted codes and keys are deleted from the chat and never passed as process arguments. Shutdown cancels any pending sign-in and waits for in-flight sign-in goroutines to finish writing state.

**Reset detection by usage drop, not by timestamp.** Some sources report a reset time that drifts on every poll, so "the reset time changed" would retract alerts constantly. A drop of more than five points between readings is a real reset.

**Alert state is compatible with the shell version.** `usage-alerts.json`, `telegram-message.json` and `telegram-updates.offset` keep their names and layout, so switching versions keeps the status message and the alert history.

**Owner chat.** The first private `/start` claims the bot unless `CHAT_ID` pins it. After that, other chats are ignored: the bot answers only its owner.

**No dependencies.** The standard library covers HTTP, JSON, logging and process execution. Fewer moving parts, a trustworthy `govulncheck`, a tiny binary.

## Adding a provider

1. Add a package under `internal/` with a client and a `Fetch(ctx)` method returning a type from `internal/usage` (add one if needed). Put the parsing in its own function and test it against a real sample.
2. Wire it into `sources()` in `main.go` and into `bot.Sources` (`Sources.Additional` covers extra CodexBar providers).
3. Add a section to `render` (with a golden test and a `PROVIDER_ORDER` rank) and, if it has rate-limit windows, a line in `Bot.targets` so alerts cover it (`usage.IsMonthly` windows pick up `MONTHLY_ALERT_THRESHOLDS`).
