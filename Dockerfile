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
# cuts down on bot-checks / 429s; ca-certificates for HTTPS.
RUN apk add --no-cache ffmpeg python3 py3-pip nodejs ca-certificates \
    && pip install --no-cache-dir --break-system-packages yt-dlp curl_cffi

COPY --from=build /out/you-with-sub /usr/local/bin/you-with-sub

ENV PORT=8080 \
    DATA_DIR=/data \
    WORK_DIR=/tmp/yws-jobs
VOLUME ["/data"]
EXPOSE 8080

# yt-dlp self-updates can be triggered at runtime; the image ships a fresh one.
ENTRYPOINT ["/usr/local/bin/you-with-sub"]
