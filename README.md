# ai-usage-bot

A small Telegram bot that keeps **one message** up to date with your AI subscription limits — Claude Code, Codex and other CodexBar providers (Kimi, …) — plus today's OpenAI API spend and the providers' public status, and warns you before a limit runs out.

[![CI](https://github.com/voknil/ai-usage-bot/actions/workflows/ci.yml/badge.svg)](https://github.com/voknil/ai-usage-bot/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

The opening lines are written for the chat list, so you can read the numbers without opening the chat:

```text
🟢 Claude · 5h 19% · week 34%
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
✅ Updated: 09:20 (5m ago)
```

An inline **↻ Refresh** button refreshes everything on demand. When a provider's credentials are missing or rejected (logged out, expired token, HTTP 401), a **🔑 Claude**, **🔑 Codex** or **🔑 Kimi** button appears too — never on plain network errors. Everything is done from the chat, without shell access:

- **Claude**: the bot sends an OAuth link; open it on any device and send the confirmation code back. The bot deletes the code message and passes it to `claude auth login`.
- **Codex**: the bot starts `codex login --device-auth` and sends the link and one-time code; confirm on your phone, nothing to send back.
- **Kimi**: open the Kimi Code console, create an API key and send it back; the bot deletes the message and pipes the key to `codexbar config set-api-key --stdin`.

`/cancel` aborts a pending sign-in.

## Features

- **One message, edited in place** — no stream of notifications; it is only edited when something changed.
- **Every provider is optional.** Only have Claude Code, only Codex, or only an OpenAI key? The bot detects what is installed and shows just that; with nothing found it still shows the providers' public status. Set `PROVIDERS` to override the detection.
- **Claude Code** limits (session, week, per-model) and **extra usage credits** from the OAuth usage API (credentials file, or the macOS login keychain with `CLAUDE_KEYCHAIN`), falling back to `claude /usage`.
- **Codex** 5-hour and weekly limits through [CodexBar](https://codexbar.app), and **OpenAI API spend** for today through the organization costs API. Each part is optional and independent.
- **Additional providers** enabled in CodexBar appear automatically when CodexBar is installed. The bot shows any quota windows they report.
- **Threshold alerts** (85% and 95% by default) appear in the status and as separate Telegram messages. Tap **Dismiss** to delete a warning. Warnings are also retracted when the quota resets.
- **Public status** of Anthropic, OpenAI and Kimi (Moonshot AI); components and incidents are listed only when something is wrong.
- **One static binary**, no dependencies, no runtime other than the tools it reads from. A failing source keeps its last good value instead of blanking the message.
- **Safe by default**: the bot token is never logged, only the owner's chat can press the button, state files are private (`0600`), the `.env` file is parsed, not executed.
- **`doctor`** command to see which source works without sending anything.

## Quick start

1. Create a bot with [@BotFather](https://t.me/BotFather) and copy the token.
2. Get the binary — download from [Releases](https://github.com/voknil/ai-usage-bot/releases) or build it:

   ```bash
   git clone https://github.com/voknil/ai-usage-bot && cd ai-usage-bot
   make build            # -> bin/ai-usage-bot
   ```

3. Configure:

   ```bash
   cp .env.example .env
   $EDITOR .env          # set TELEGRAM_BOT_TOKEN
   ```

4. Check that the sources work (sends nothing):

   ```bash
   ./bin/ai-usage-bot doctor
   ```

5. Run it, then open your bot in Telegram and send `/start`:

   ```bash
   ./bin/ai-usage-bot run
   ```

The first private chat that sends `/start` becomes the owner. To avoid depending on who writes first, set `CHAT_ID` in `.env` (your ID is stored in `state/telegram-message.json` after the first `/start`).

### Run it permanently

**macOS (launchd)** — copy `deploy/launchd/ai-usage-bot.plist`, replace `INSTALL_DIR` with the folder holding the binary, `.env` and `state/`, then:

```bash
cp deploy/launchd/ai-usage-bot.plist ~/Library/LaunchAgents/com.example.ai-usage-bot.plist
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.example.ai-usage-bot.plist
```

**Linux (systemd, user service)** — copy `deploy/systemd/ai-usage-bot.service`, replace `INSTALL_DIR`, then:

```bash
mkdir -p ~/.config/systemd/user
cp deploy/systemd/ai-usage-bot.service ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now ai-usage-bot
loginctl enable-linger "$USER"      # keep it running after logout
```

Coming from the shell version? See [docs/migration.md](docs/migration.md) — your message, alerts and button keep working.

### Supported providers

| Provider | What is read | Needs |
|---|---|---|
| Claude Code | session, weekly, per-model and extra-usage credit limits | the `claude` CLI, its OAuth credentials file, or the macOS login keychain (`CLAUDE_KEYCHAIN`) |
| Codex (ChatGPT) and other CodexBar providers | 5-hour, weekly and monthly quota windows | the [CodexBar](https://codexbar.app) CLI |
| OpenAI API | today's spend, by model | `OPENAI_ADMIN_KEY` |
| Anthropic / OpenAI / Kimi status | overall health, degraded components, incidents | nothing |

Providers enabled in CodexBar (such as Kimi or Gemini) appear automatically; use `PROVIDER_ORDER` to arrange them. For a native integration, see [CONTRIBUTING.md](CONTRIBUTING.md) and [docs/architecture.md](docs/architecture.md), or open a feature request with a link to where the provider exposes its usage.

## Commands

| Command | Does |
|---|---|
| `ai-usage-bot run` | Refresh on a schedule and answer the button. The long-running mode. |
| `ai-usage-bot once` | Refresh the message one time and exit. |
| `ai-usage-bot doctor` | Read every source, print the result and a preview. Sends nothing. |
| `ai-usage-bot version` | Print the version. |

In the chat: `/start` (re)creates the status message, `/status` does the same, `/cancel` aborts a pending sign-in (Claude, Codex or Kimi).

## Configuration

Settings come from the environment and an optional `.env` file (`BOT_ENV` points elsewhere); the environment wins.

| Variable | Default | Meaning |
|---|---|---|
| `TELEGRAM_BOT_TOKEN` | — *(required)* | Token from BotFather |
| `CHAT_ID` | *(first `/start`)* | Pin the bot to one chat. Alias: `CLAUDE_STATUS_CHAT_ID` |
| `STATE_DIR` | `state` | Where the small state files live |
| `REFRESH_INTERVAL` | `1m` | How often to refresh |
| `CACHE_TTL` | `4m` | How long a fetched value is reused |
| `ALERT_THRESHOLDS` | `85,95` | Percentages that trigger a warning |
| `MONTHLY_ALERT_THRESHOLDS` | *(from `ALERT_THRESHOLDS`)* | Separate percentages for monthly pools and budgets, e.g. `70,90` |
| `PROVIDERS` | `auto` | `auto` detects what is installed; or list exactly `claude`, `openai` (comma-separated) |
| `PROVIDER_ORDER` | *(default order)* | Order of providers in the message, e.g. `kimi,codex,claude`. Unlisted providers keep their place after the listed ones; providers in a warning still float to the top of the preview |
| `CLAUDE_BIN` | *(from `PATH`)* | The `claude` executable |
| `CLAUDE_CREDENTIALS_FILE` | `~/.claude/.credentials.json` | Where the OAuth token is read from, if present |
| `CLAUDE_KEYCHAIN` | `false` | macOS only: also read Claude Code's OAuth token from the login keychain when the credentials file has none. Switches Claude from `claude /usage` to the usage API, which adds per-model limits (e.g. Fable) and the **extra usage (credits)** line |
| `CODEXBAR_BIN` | *(from `PATH`)* | The `codexbar` executable; without it the Codex lines are skipped |
| `OPENAI_ADMIN_KEY` | *(empty)* | Enables API spend. Needs an **Admin** key with only `api.usage.read` |
| `BOT_ENV` | `.env` | Path to the dotenv file. Alias: `CLAUDE_STATUS_BOT_ENV` |
| `LOG_LEVEL` / `LOG_FORMAT` | `info` / `text` | `debug…error`; `text` or `json` |

## How it works

```
 claude (API → CLI)  ─┐
 codexbar / costs API ├─▶ cache ─▶ render ─▶ one Telegram message (edited in place)
 status pages ────────┘      │
                             └─▶ alerts ─▶ warning messages (deleted on reset or Dismiss)
 Telegram updates ─▶ /start, /cancel, refresh and sign-in buttons
```

One process does everything: a ticker refreshes stale sources, the update loop long-polls Telegram, and a mutex keeps the two from racing. Details and design decisions are in [docs/architecture.md](docs/architecture.md).

## Security

- The bot token is only ever part of the request URL to `api.telegram.org` (Telegram's design) and is scrubbed from every error message.
- Button presses and commands are accepted from the owner's chat only.
- Sign-in buttons appear only on authentication errors, never on transient network failures. Pasted OAuth codes and API keys are deleted from the chat and passed to the provider CLI over stdin, never as command-line arguments.
- `OPENAI_ADMIN_KEY` should be scoped to `api.usage.read`: it can read usage, not spend money or change settings.
- `.env`, `state/` and `logs/` are git-ignored. Do not commit them.
- Report vulnerabilities as described in [SECURITY.md](SECURITY.md).

## Development

```bash
make check     # vet + golangci-lint + tests with the race detector
make cover     # coverage summary
make doctor    # build and run the doctor against your real sources
```

Go 1.22 or newer. Every provider is a small package with its own parser tests; the Telegram flow is tested end to end against a fake Bot API. See [CONTRIBUTING.md](CONTRIBUTING.md) to add a provider.

## License

MIT. See [LICENSE](LICENSE).
