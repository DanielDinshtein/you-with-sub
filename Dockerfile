# ---- build stage ----------------------------------------------------------
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY *.go ./
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o /out/you-with-sub .

# ---- runtime stage --------------------------------------------------------
FROM alpine:3.20
# ffmpeg for muxing/transcoding (Alpine's build includes libass, so the
# subtitles burn-in filter works); python3 + pip for a current yt-dlp;
# nodejs is the JS runtime yt-dlp uses to solve YouTube's player challenges
# (without a supported runtime, extraction is degraded and many videos fail -
# Alpine's deno is too old, so we use node and pass --js-runtimes node);
# curl_cffi lets yt-dlp impersonate a real browser's TLS fingerprint, which
# cuts down on bot-checks / 429s (notably on the subtitle endpoint). It must
# be pinned <0.15: this yt-dlp marks curl_cffi 0.15+ "unsupported" and then
# refuses to load the impersonation handler at all. ca-certificates for HTTPS.
# deep-translator translates native captions into the target language locally,
# because YouTube blocks its own on-the-fly caption translation with HTTP 429.
RUN apk add --no-cache ffmpeg python3 py3-pip nodejs ca-certificates \
    && pip install --no-cache-dir --break-system-packages yt-dlp 'curl_cffi>=0.11,<0.15' deep-translator

COPY --from=build /out/you-with-sub /usr/local/bin/you-with-sub
COPY translate_srt.py /app/translate_srt.py

ENV PORT=8080 \
    DATA_DIR=/data \
    WORK_DIR=/tmp/yws-jobs \
    TRANSLATE_SCRIPT=/app/translate_srt.py
VOLUME ["/data"]
EXPOSE 8080

# yt-dlp self-updates can be triggered at runtime; the image ships a fresh one.
ENTRYPOINT ["/usr/local/bin/you-with-sub"]
