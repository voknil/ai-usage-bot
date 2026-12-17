# Changelog

All notable changes to this project are documented here.
The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and
the project adheres to [Semantic Versioning](https://semver.org/).

## [Unreleased]

### Added
- `MONTHLY_ALERT_THRESHOLDS` setting for separate warning levels on monthly pools and budgets.
- `PROVIDER_ORDER` setting to order providers in both the preview and the sections (e.g. `kimi,codex,claude`); providers in a warning still float to the top of the preview.
- Extra quota pools reported by CodexBar (`extraRateWindows` and `details`), such as Kimi's monthly Total usage (shown as `monthly`).
- Moonshot AI (Kimi) public status page (`status.moonshot.cn`) alongside Anthropic and OpenAI.
- Signed-in account email under the Claude and Codex sections when reported.
- Claude Code extra usage (credits) line and per-model limits via the macOS login keychain (`CLAUDE_KEYCHAIN`).
- Sign-in buttons (**🔑 Claude**, **🔑 Codex**, **🔑 Kimi**) on the status message when a provider's credentials are missing or rejected (not on transient network errors), without shell access: Claude via OAuth link + pasted code, Codex via `codex login --device-auth`, Kimi via an API key piped to `codexbar config set-api-key --stdin`. Pasted codes and keys are deleted from the chat; `/cancel` aborts.
- **Dismiss** button on threshold warnings to delete them before the window resets.

### Fixed
- The preview line no longer hides the other windows when one crosses a threshold: the riskiest window is
  shown alongside the next-most-exhausted one (e.g. `week 87% · 5h 45%`).
- Resets more than a week away name the date (`Jan 12`) instead of just the weekday and clock time.
- The footer timestamp accounts for additional CodexBar providers too, not only Claude and OpenAI.
- Empty provider sections show a short failure reason (logged out, HTTP error, provider error) instead of a generic message.
- Pressing the refresh button after the status message was deleted recreates it even when the usage numbers have not changed.
- Alert messages are retried on the next refresh when deleting them from Telegram fails after a window reset, instead of being forgotten while still visible in the chat.
- Per-model Claude weekly limits (Opus, Sonnet, …) now trigger threshold alerts too.

## [0.1.1] - 2026-11-03

### Added
- `PROVIDERS` setting to choose providers explicitly instead of detecting them.

### Fixed
- Providers are optional: with no Claude Code installed the bot no longer shows "waiting for Claude Code data"
  and `doctor` no longer fails. The chat preview shows Codex when Claude is absent, and a message with no usage
  provider shows the public status pages (or a hint to run `doctor`).

## [0.1.0] - 2026-11-03

### Added
- `doctor` command: reads every source and prints a preview without sending anything.
- Tests for parsers, rendering, alert logic and the whole Telegram flow against a fake Bot API.
- CI (lint, tests on Linux and macOS, `govulncheck`), release automation, Dependabot, `SECURITY.md`.
- `ALERT_THRESHOLDS`, `REFRESH_INTERVAL`, `CACHE_TTL`, `STATE_DIR` settings.
- `/status` command; commands and buttons are accepted from the owner's chat only.

### Changed
- **Rewritten in Go.** One static binary (`run`, `once`, `doctor`, `version`) replaces the shell scripts,
  Python and `jq`; the two background jobs become a single process.
- The first source that works wins for Claude usage (OAuth API, then `claude /usage`).
- A failing source keeps its last good value instead of dropping its section.
- The `.env` file is parsed, not executed.

### Removed
- Claude Code `statusLine` capture script.

State files keep their names and layout, so existing installations keep their message and alert history
(see [docs/migration.md](docs/migration.md)).

[Unreleased]: https://github.com/voknil/ai-usage-bot/compare/v0.1.1...HEAD
[0.1.1]: https://github.com/voknil/ai-usage-bot/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/voknil/ai-usage-bot/releases/tag/v0.1.0
