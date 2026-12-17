# Changelog

All notable changes to this project are documented here.
The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and
the project adheres to [Semantic Versioning](https://semver.org/).

## [Unreleased]

### Added
- `PROVIDERS` setting to choose providers explicitly instead of detecting them.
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

### Fixed
- Pressing the refresh button after the status message was deleted recreates it even when the usage numbers have not changed.
- Alert messages are retried on the next refresh when deleting them from Telegram fails after a window reset, instead of being forgotten while still visible in the chat.
- Per-model Claude weekly limits (Opus, Sonnet, …) now trigger threshold alerts too.
- Providers are optional: with no Claude Code installed the bot no longer shows "waiting for Claude Code data"
  and `doctor` no longer fails. The chat preview shows Codex when Claude is absent, and a message with no usage
  provider shows the public status pages (or a hint to run `doctor`).

State files keep their names and layout, so existing installations keep their message and alert history
(see [docs/migration.md](docs/migration.md)).
