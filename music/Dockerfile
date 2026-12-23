FROM public.ecr.aws/docker/library/golang:1.26-alpine AS builder

ENV GOPROXY=https://goproxy.cn,direct
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o /out/music ./cmd/music

FROM public.ecr.aws/docker/library/alpine:3.22

RUN sed -i 's/dl-cdn.alpinelinux.org/mirrors.tuna.tsinghua.edu.cn/g' /etc/apk/repositories \
    && apk add --no-cache \
    ca-certificates \
    curl \
    ffmpeg \
    nodejs \
    python3 \
    py3-pip \
    tzdata \
    && pip3 install --no-cache-dir --break-system-packages -i https://pypi.tuna.tsinghua.edu.cn/simple ytmusicapi yt-dlp

WORKDIR /app
COPY --from=builder /out/music /app/music
COPY scripts/ytm_helper.py /app/scripts/ytm_helper.py
RUN chmod +x /app/music /app/scripts/ytm_helper.py && mkdir -p /data/cache /data/config

ENV MUSIC_ADDR=:8090 \
    MUSIC_DATA_DIR=/data \
    MUSIC_HELPER=/app/scripts/ytm_helper.py \
    MUSIC_CACHE_MB=2048

VOLUME ["/data"]
EXPOSE 8090

ENTRYPOINT ["/app/music"]
