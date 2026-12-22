# AGENTS.md

IdolHub is a Go web app that downloads media from social platforms, stores state in SQLite, and serves an embedded web UI.

## Structure

- `cmd/parser`: entry point, HTTP handlers and the web UI (`web/templates` for templ, `web/static` for JS and CSS)
- `internal/orchestrator`: sync queue, scheduler, progress events
- `internal/scraper`: platform scrapers and media file migrations
- `internal/xscraper`, `internal/igbrowser`: X client and Instagram sidecar client
- `internal/download`: file downloads, thumbnails, integrity checks
- `internal/gallery`: media index and filters
- `internal/store`: SQLite access and schema migrations
- `internal/config`, `internal/cookies`, `internal/browser`: settings, cookie parsing, shared browser identity
- `deployments`: Docker files and the Python Instagram sidecar (`camoufox`)

## Commands

- `make templ`: generate `*_templ.go`. Run it first in a fresh checkout. Git ignores these files, and the build needs them.
- `make templ css`: rebuild `static/app.css` after changing Tailwind classes. Commit the result. CI fails if it differs from a fresh build.
- `mkdir -p configs && make run`: build and start the app. All paths are relative to the working directory.
- `go test -race ./...` and `make lint`: run both before finishing a change.

`make clean` also deletes the tracked `app.css`.

## Conventions

### Scrapers

- Test with fixtures or `httptest`, not live platform requests.
- `browser.TLS` and `browser.UA` must describe the same Firefox version.
- `ErrAuthExpired` from X or Instagram pauses that whole platform. Return it only when the session is rejected, not for rate limits or network errors.
- Platform-specific lists exist in Go and in `static/js`. When adding a platform, search for an existing one such as `youtube` to find them all.
- The bgutil plugin version in `deployments/Dockerfile` must match the `bgutil-pot` image tag in the compose files and README.

### Data

- Media lives in `downloads/<platform>/<username>/`. The gallery reads dates from the `YYYY-MM-DD_HH-MM-SS_` file name prefix.
- Folders starting with a dot hold quarantined or temporary files. Skip them when walking `downloads/`.
- Media migrations run at startup and must be safe to repeat.
- Add new schema migrations instead of editing existing ones. SQL and Go migrations share one number sequence, and `00005` is a Go file.
- Change the account list through `config.UpdateAccounts`.

### Secrets and logs

- The API never returns cookies, only their status.
- Raw yt-dlp output can contain cookies. Log it through `ytdlpFailure`.
- Add `user` and `platform` attributes to `slog` calls about an account, so the UI shows them in its log.

### Frontend

- The UI uses plain ES modules without a bundler.
- The CSP blocks inline and third-party scripts. Put libraries in `static/vendor` and list them in `VENDORS.md`.
- Add new external image hosts to `img-src` in `securityHeaders`.
