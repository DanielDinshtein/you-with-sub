# you-with-sub

Download a YouTube video with **subtitles embedded in your chosen language** - even when the video is in another language - as a **QuickTime-compatible** MP4.

A small Go web server you deploy to Fly.io or any VPS: paste a URL, pick a subtitle language and quality, watch live progress, and the finished MP4 downloads to your browser. Password-protected. Ships as a Docker image with `yt-dlp`, `ffmpeg` (libass for burn-in), `node` (solves YouTube's player challenges), `curl_cffi` (browser TLS impersonation), and `deep-translator` (local subtitle translation) baked in.

---

## How subtitles work (important)

YouTube **blocks on-the-fly caption translation** (the `tlang=` endpoint) with HTTP 429 - cookies, IP, and impersonation make no difference. Native-language captions, however, download fine. So this app never asks YouTube to translate:

1. It downloads the video's **native-language** captions (e.g. English).
2. If your target language differs, it **translates the subtitle locally** with `deep-translator` (Google backend, no API key, no cost).
3. It cleans YouTube's "rolling" auto-caption format (which otherwise looks duplicated and out of sync) into clean, sequential cues.
4. It embeds the result as a soft `mov_text` track (or burns it in).

If the video is already in your target language, translation is skipped. Translation is machine-quality - good for tutorials and talks, not a human translator.

---

## The datacenter-IP caveat

YouTube rate-limits downloads from datacenter IPs (Fly, Render, DigitalOcean, AWS, ...). Upload a `cookies.txt` exported from a logged-in browser to reduce this; **server-side cookies expire faster than at home**, so re-upload when downloads start failing. The image bundles `node` + fetches yt-dlp's EJS challenge-solver from GitHub at runtime (`--remote-components ejs:github`), so the container needs outbound internet (any normal host has it).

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

> **Fly trial note:** without a card on file, Fly stops the machine after 5 minutes, which cuts off longer downloads. Add a card at https://fly.io/trial to remove the cap (light personal use stays within the free allowance).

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
3. Paste a URL, pick a language (Hebrew default) and quality (720p default), click **Download**.
4. Progress streams live; the file downloads when done.

## UI options

- **Subtitle language** - the language you want embedded. The app fetches the native captions and translates to this if needed.
- **Quality** - caps resolution: `1080p` / `720p` (default) / `480p` / `Best available`. Lower = smaller files. See [File size](#file-size).
- **Burn-in subtitles** - render subs into the pixels (always visible, re-encodes, slower). Needs libass - the bundled image has it.
- **No subtitles** - skip subtitles entirely.
- **Keep original codec** - don't force H.264/AAC. Smaller/higher quality but may not play in QuickTime.

## Configuration (env vars)

| Var | Default | Description |
|---|---|---|
| `APP_PASSWORD` | *(none)* | Basic-Auth password. **If unset, the server is open to anyone.** Always set it. |
| `PORT` | `8080` | Listen port. |
| `DATA_DIR` | `/data` | Persistent dir for `cookies.txt`. Back with a volume so cookies survive restarts. |
| `WORK_DIR` | `/tmp/yws-jobs` | Scratch dir for in-progress downloads. Cleared on startup; finished jobs are removed after ~1h. |
| `TRANSLATE_SCRIPT` | `/app/translate_srt.py` | Path to the subtitle clean/translate script (set in the image). |

---

## File size

Downloads force H.264/AAC for QuickTime compatibility (larger than YouTube's VP9/AV1, which QuickTime can't play). The **Quality** dropdown caps resolution; rough sizes for a 5-minute clip:

| Quality | ~Size |
|---|---|
| 1080p | ~150 MB |
| **720p (default)** | ~50 MB |
| 480p | ~25 MB |
| Best | uncapped (up to 4K) |

## Subtitles: soft vs burn-in

- **Soft (default):** the track lives *inside* the MP4. Tiny size impact. Some players (QuickTime, Windows Movies & TV) need you to **manually enable** them - **View -> Subtitles -> Hebrew**.
- **Burn-in:** rendered into the pixels. Always visible, no toggle. Re-encodes, so slower and a bit larger.

---

## Troubleshooting

### "Sign in to confirm you're not a bot" / HTTP 429 on the video
Upload a fresh `cookies.txt` via the Cookies section. Re-export from a browser logged into YouTube.

### Subtitles came back empty / "subtitles unavailable"
The video had no native captions, or YouTube briefly rate-limited even the native caption endpoint. The video is still delivered; re-run the same URL a bit later to get subtitles.

### Subtitles don't show in QuickTime
They're embedded but off by default: **View -> Subtitles -> Hebrew**. For always-on, tick **Burn-in**.

### Translation looks rough
It's machine translation (Google, via `deep-translator`). Fine for gist/tutorials; not a human translator.

### Download got cut off partway (Fly)
The 5-minute trial machine cap. Add a card at https://fly.io/trial.

---

## How it works (pipeline)

1. **Download video** (`yt-dlp`, H.264+AAC, resolution-capped) - reliable; isolated from subtitles.
2. **Detect** the native caption language (`yt-dlp --print %(language)s`).
3. **Download native captions** (no translation -> no 429).
4. **Clean + translate** the `.srt` locally (`translate_srt.py` -> `deep-translator`); skip translation if already in the target language.
5. **Embed** as `mov_text` (or **burn in** with libass).
6. Serve the finished MP4 to the browser; the job's scratch dir is cleaned up afterward.

Subtitle failure never fails the job - the video is delivered regardless.

---

## Development

```bash
go build ./...
APP_PASSWORD=dev DATA_DIR=./data WORK_DIR=./work TRANSLATE_SCRIPT=./translate_srt.py go run .
# open http://localhost:8080
```

Requires `yt-dlp`, `ffmpeg`, and `python3` with `deep-translator` on PATH locally. Note: Homebrew's ffmpeg may lack libass, so burn-in fails locally with a clear message - it works in the Docker image, which bundles a libass-enabled ffmpeg. Local yt-dlp may also pull `curl_cffi` 0.15+, which this yt-dlp rejects for impersonation; the image pins `curl_cffi<0.15`.

---

## License

Personal use. No warranty. `yt-dlp`, `ffmpeg`, and the translation backend carry their own licenses and terms.
