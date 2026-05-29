# you-with-sub

Download YouTube videos with **embedded subtitles** (including auto-generated and machine-translated ones), as a **QuickTime-compatible** MP4.

A small Go web server you deploy to Fly.io or any VPS: paste a URL, pick a subtitle language, watch live progress, and the finished MP4 downloads to your browser. Password-protected. Ships as a Docker image with `yt-dlp`, `ffmpeg` (with libass for burn-in), and `node` (to solve YouTube's player challenges) baked in.

---

## Read this first: the datacenter-IP problem

YouTube actively blocks downloads from datacenter IP ranges (Fly, Render, DigitalOcean, AWS, etc.) with "Sign in to confirm you're not a bot" and HTTP 429. To work around it you upload a `cookies.txt` exported from a logged-in browser. **Server-side cookies expire faster than on your home machine** - expect to re-upload every so often when downloads start failing. This is inherent to hosting a YouTube downloader on a server; it's not a bug in this app.

The image also bundles `node` and lets yt-dlp fetch its EJS challenge-solver script from GitHub at runtime (`--remote-components ejs:github`), so the container needs outbound internet (it does on any normal host). `curl_cffi` is included for browser TLS impersonation, which further reduces bot-checks.

---

## Deploy to Fly.io

```bash
# one-time
fly apps create you-with-sub                       # or edit the name in fly.toml
fly volume create yws_data --size 3 --region fra   # match primary_region in fly.toml
fly secrets set APP_PASSWORD="pick-a-strong-password"

# deploy
fly deploy
```

Open the URL Fly prints. The browser asks for a username/password - leave the username blank (or type anything), enter your `APP_PASSWORD`.

## Deploy to any VPS (Hetzner, DigitalOcean, ...)

```bash
git clone <this-repo> && cd you-with-sub
APP_PASSWORD="pick-a-strong-password" docker compose up -d --build
```

The app listens on `:8080`. Put it behind HTTPS with Caddy or nginx (recommended - Basic Auth over plain HTTP exposes your password). Minimal Caddyfile:

```
your-domain.com {
    reverse_proxy localhost:8080
}
```

---

## First use

1. Open the URL, authenticate with `APP_PASSWORD`.
2. Expand **Cookies** and upload a `cookies.txt` (export it with the "Get cookies.txt LOCALLY" browser extension while logged into YouTube). The pill turns green.
3. Paste a URL, pick a language (Hebrew is the default), click **Download**.
4. Progress streams live; the file downloads when done.

## Configuration (env vars)

| Var | Default | Description |
|---|---|---|
| `APP_PASSWORD` | *(none)* | Basic-Auth password. **If unset, the server is open to anyone.** Always set it. |
| `PORT` | `8080` | Listen port. |
| `DATA_DIR` | `/data` | Persistent dir for `cookies.txt`. Back this with a volume so cookies survive restarts. |
| `WORK_DIR` | `/tmp/yws-jobs` | Scratch dir for in-progress downloads. |

## UI options

- **Subtitle language** - native track *plus* machine-translated variants (e.g. `iw` also pulls `iw-en` when the video has no native Hebrew).
- **Burn-in subtitles** - render subs into the pixels (always visible, re-encodes, slower). Needs an ffmpeg with libass - the bundled image has it.
- **No subtitles** - skip subtitles.
- **Keep original codec** - don't force H.264/AAC. Smaller/higher quality but may not play in QuickTime.

---

## Subtitles: soft vs burn-in

- **Soft (default):** the subtitle track lives *inside* the MP4. Tiny size impact. Some players (QuickTime, Windows Movies & TV) need you to **manually enable** them.
- **Burn-in:** subtitles rendered into the pixels. Always visible, no toggle. Re-encodes, so slower and a bit larger.

In QuickTime, enable soft subs via **View -> Subtitles -> Hebrew**.

---

## Troubleshooting

### "Sign in to confirm you're not a bot" / HTTP 429
Upload a fresh `cookies.txt` via the Cookies section in the UI. Re-export it from a browser logged into YouTube. This is the single most effective fix for server-side blocking.

### Subtitles don't show in QuickTime
They're embedded but off by default: **View -> Subtitles -> Hebrew**. For always-on subs, tick **Burn-in**.

### Subtitles missing entirely
The video has no captions in your chosen language (or any). Check with `yt-dlp --list-subs <url>`.

### "no embedded subtitle track to burn in"
You asked for burn-in but the video had no subtitles to embed in the first place - so there was nothing to render. Either pick a language the video actually has, or turn off burn-in.

---

## Development

```bash
go build ./...
APP_PASSWORD=dev DATA_DIR=./data WORK_DIR=./work go run .
# open http://localhost:8080
```

Requires `yt-dlp` and `ffmpeg` on PATH locally (`brew install yt-dlp ffmpeg`). Note: Homebrew's ffmpeg may be built without libass, in which case burn-in fails locally with a clear message - it works in the Docker image, which bundles a libass-enabled ffmpeg.

---

## What's been validated

Built and tested against the Docker image (Apple Silicon):
- Auth, the web UI, SSE progress streaming, and browser file download.
- Full download -> merge -> serve pipeline producing a QuickTime-compatible H.264 + AAC MP4.
- yt-dlp JS challenge solving via node + the EJS remote solver.
- Hebrew subtitle detection and the burn-in code path (libass filter present in the image).

Not exercised end-to-end without your cookies: a successful *subtitled* download (the test videos hit YouTube's 429 on the subtitle endpoint from an un-authenticated IP - exactly what uploading `cookies.txt` fixes).

---

## License

Personal use. No warranty. `yt-dlp` and `ffmpeg` carry their own licenses.
