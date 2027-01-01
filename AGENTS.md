# AGENTS.md

IdolHub is a Go web app that downloads media from social platforms, stores state in SQLite, and serves an embedded web UI.

## Structure

- `cmd/parser`: entry point, HTTP handlers and the web UI (`web/templates` for templ, `web/static` for JS and CSS)
- `internal/orchestrator`: sync queue, scheduler, session pauses, progress events
- `internal/scraper`: platform list, platform scrapers, media file migrations
- `internal/library`: media folders on disk (paths, clear, rename, delete, thumbnails, quarantine, yt-dlp archive)
- `internal/xscraper`, `internal/igbrowser`: X client and Instagram sidecar client
- `internal/download`: file downloads, ffmpeg work, integrity checks
- `internal/gallery`: media index, search, posts and filters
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
- `ErrAuthExpired` from X or Instagram pauses every account that uses the same session. Return it only when the session is rejected, not for rate limits or network errors.
- `internal/scraper/platform.go` lists the platforms. The API and the UI read it, through `/api/platforms` and `static/js/platforms.js`. A new platform also needs a `<platform>_cookies` field in `config.Settings`, its `fields()` map and `configDTO`, a link pattern in `accounts.js`, and its help text and colors in `static/js`. If it downloads through yt-dlp, teach `library.VideoID` its file names.
- New TikTok videos come from tikwm.com (`tikwm.go`), and yt-dlp only lists them and downloads what tikwm cannot deliver. Send tikwm nothing but the public video link. The `tiktok_originals` table marks the originals; they stay in H.265, so do not transcode them.
- The bgutil plugin version in `deployments/Dockerfile` must match the `bgutil-pot` image tag in the compose files and README.

### Data

- Media lives in `downloads/<platform>/<username>/`. Get its paths from `internal/library`, which checks the names. The gallery reads dates from the `YYYY-MM-DD_HH-MM-SS_` file name prefix.
- The gallery and the storage report answer from memory, not from the disk. After changing an account's files or posts, call `Removed`, `Settled`, `Cleared` or `Renamed` on `gallery.Index` when the change is known, and `Invalidate` otherwise; it rescans the folder and returns when the views are fresh.
- `downloads/.idolhub` marks the real media disk. `library.CheckDisk` returns `ErrUnavailable` when the marker is missing, even if media is there; call it before treating a missing file as deleted.
- Folders starting with a dot hold quarantined or temporary files. Skip them when walking `downloads/`.
- Media migrations run at startup and must be safe to repeat.
- Add new schema migrations instead of editing existing ones. SQL and Go migrations share one number sequence, and `00005` is a Go file.
- Change the account list through `config.UpdateAccounts` and other settings through `config.UpdateSettings`.
- Change or move an account's files inside `orchestrator.WhileIdle`, so no sync runs at the same time. Background jobs use `WhenIdle`, which waits for the account. Startup migrations that run before `orchestrator.Open` need neither.
- Save every media item of a post with its file name, also when that media type is switched off. The gallery uses it to match files to posts.

### Secrets and logs

- The API never returns cookies, only their status.
- Cookie parsing errors must not include the cookie line.
- Raw yt-dlp output can contain cookies. Log it through `ytdlpFailure`.
- Add `user` and `platform` attributes to `slog` calls about an account, so the UI shows them in its log.

### Frontend

- The UI uses plain ES modules without a bundler.
- The CSP blocks inline and third-party scripts. Put libraries in `static/vendor` and list them in `VENDORS.md`.
- Add new external image hosts to `img-src` in `securityHeaders`.
