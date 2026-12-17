# <img src="icon.png" width="32"> Usage

Your Claude plan's usage limits in the bottom bar

![Session and week usage percentages in wai's bottom bar](docs/bottom-bar.png)

## What it does

Shows your Claude plan's usage in wai's bottom bar: the session and week percentages (`42% · 67%`), amber at 80% and red at 100%. Hover the item for a card with every window the account reports (session, week, per-model weeks), each with a progress bar and its reset time. Each bar turns yellow from 80% and red at 100%. Click the item to refresh; otherwise it updates every 5 minutes, and soon after a window resets.

## How to use it

In wai: Extensions, **Available**, **Usage**, Install, and review the consent (`process`, `bar`, `network`). It needs wai's extension API 1.24.

From source:

```sh
go build -o bin/wai-usage .
```

Then in wai: Extensions, install from folder, pick this folder. A git URL install does not build the program, so use the folder.

### Your Claude login

wai-usage reads Claude Code's login on every fetch: the macOS Keychain item `Claude Code-credentials`, else `.credentials.json` in `$CLAUDE_CONFIG_DIR` or `~/.claude`. It only reads it: it never refreshes the token and never writes a credentials file, so it cannot log you out of Claude Code. The token goes only to `api.anthropic.com`, in the request header, and is never logged or shown. If the login expired, the item says so; use Claude Code once.

macOS may ask once to let wai-usage's `security` call read the Keychain item.

### Notes

- The usage endpoint (`/api/oauth/usage`) is undocumented and may change; the item shows `Usage ?` if the response is not understood.
- After an error the card keeps the last good values and says when the update failed. On a 429 it waits for `Retry-After`, else 15 minutes.
- wai's own `Usage ok` item stays; hide it with a right click if you prefer this one.

### Release

Set `version` in `wai-extension.toml`, commit, then `git tag v<version> && git push origin v<version>`. The workflow builds the six packages and publishes a release with `index-entry.toml`; replace the wai-usage entry in wai's `extensions/index.toml` with it.

### Tests

```sh
go vet ./... && go test -race ./...
```

They use a local test server and temporary folders, never your Keychain, your `~/.claude` or the real endpoint.

## Requirements

A Claude Code login on this computer (see "Your Claude login").

## Permissions

- `process`: runs the `wai-usage` program that fetches the usage.
- `bar`: puts the usage item in the bottom bar.
- `network`: lets it call `api.anthropic.com` for your usage.

Icon: glyph adapted from Lucide, ISC licence, © Lucide Icons and Contributors
