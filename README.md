# IdolHub

A self-hosted archive for media from X (Twitter), Instagram, TikTok and YouTube Shorts. Add the accounts you follow, and IdolHub downloads their posts on a schedule and shows them in a web gallery.

## What it downloads

| Platform | Media | Cookies |
| --- | --- | --- |
| X (Twitter) | photos at original resolution, videos | required |
| Instagram | timeline photos and videos | required |
| TikTok | videos | only for age-restricted or private videos |
| YouTube | Shorts only | only if YouTube bot-checks your host |

## Features

- Scheduled syncs with quiet hours and a limit on parallel syncs
- Per-account options: photos or videos only, keyword filters, start date, post limit, separate cookies, pause
- Gallery with year, month and hashtag filters, plus search across accounts
- Optional post text storage, which enables the Posts view and caption search
- Bulk ZIP download and delete
- Account list export and import, without cookies
- Live progress and logs in the browser

## Quick start

The published image is `linux/amd64`. Create `compose.yaml`:

```yaml
services:
  idolhub:
    image: ghcr.io/rawizhere/idolhub:latest
    restart: unless-stopped
    ports:
      - "127.0.0.1:8080:8080"
    environment:
      - TZ=Europe/Moscow
    volumes:
      - ./configs:/app/configs
      - ./downloads:/app/downloads
```

```bash
docker compose up -d
```

Open http://localhost:8080, paste your cookies in Settings, and add an account. Automatic sync is off until you pick an interval.

> **IdolHub has no login.** Anyone who can reach the port can browse and delete your archive. Keep it on localhost or a private network, or put it behind a reverse proxy with authentication.

## Cookies

Log in to the site in your browser, export its cookies in Netscape format with an extension such as Cookie-Editor, and paste the whole export into Settings.

IdolHub stores cookies unencrypted in `configs/idolhub.db`, so protect that file and its backups. The platform may limit or block an account whose session you use for scraping.

## Instagram browser sidecar

By default, IdolHub calls Instagram directly. The optional sidecar sends those requests through [Camoufox](https://camoufox.com), a Firefox-based browser. [docker-compose.example.yml](deployments/docker-compose.example.yml) includes it.

1. Set `IG_USER_AGENT` to the User-Agent of the browser you exported the Instagram cookies from.
2. Set the sidecar URL in Settings to `http://camoufox:9100`.

Accounts with their own cookies skip the sidecar. Do not publish port 9100, because the sidecar has no authentication either.

## YouTube PO tokens

YouTube may refuse downloads without a proof-of-origin (PO) token. The image includes the yt-dlp plugin for [bgutil](https://github.com/Brainicism/bgutil-ytdlp-pot-provider). The plugin gets tokens from the `bgutil-pot` service and does not need cookies. `docker-compose.yml` and `docker-compose.example.yml` in [deployments](deployments) already run that service. To add it to the quick start file:

```yaml
services:
  idolhub:
    environment:
      - BGUTIL_POT_URL=http://bgutil-pot:4416

  bgutil-pot:
    image: brainicism/bgutil-ytdlp-pot-provider:2.0.2-node
    restart: unless-stopped
```

If you build from source, install the plugin for yt-dlp yourself.

## TikTok originals

TikTok's web page only offers compressed versions of a video. For each new video, IdolHub therefore asks [tikwm.com](https://www.tikwm.com), a third-party service, for the original upload, and falls back to yt-dlp when that fails. The next syncs look for the missing originals again. The service gets the public link of the video and your IP address, never your cookies.

Originals are often H.265 and up to 4K, and IdolHub keeps them as they are. Safari plays H.265. Chrome and Firefox play it only if the system or the graphics card supports it.

To replace the videos you already have, back up `configs` and `downloads`, set `TIKTOK_UPGRADE=1` and restart. IdolHub replaces a file only when the original is complete, matches the old video and has better quality. It continues after a restart and does not check finished videos again. Videos that failed are tried again at the next two starts. Remove the variable when the log says `TikTok original migration finished`.

## Data

| Path | Contents |
| --- | --- |
| `configs/idolhub.db` | accounts, settings, cookies, post text, sync history |
| `downloads/<platform>/<username>/` | media files |
| `downloads/.quarantine/` | incomplete files set aside by the integrity check |

Back up both directories. Set `PORT` (default `8080`), `TZ`, `BGUTIL_POT_URL` and `TIKTOK_UPGRADE` as environment variables. Change everything else in Settings.

## Build from source

You need Go (version in `go.mod`), Node.js 22 and ffmpeg. IdolHub downloads yt-dlp on startup if it is not in `PATH`.

```bash
mkdir -p configs
make run
```

See [AGENTS.md](AGENTS.md) for development notes.
