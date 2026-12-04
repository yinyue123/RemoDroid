FROM public.ecr.aws/docker/library/golang:1.26-alpine AS builder

ENV GOPROXY=https://goproxy.cn,direct
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o /out/hqnode ./cmd/hqnode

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
COPY --from=builder /out/hqnode /app/hqnode
COPY scripts/ytm_helper.py /app/scripts/ytm_helper.py
RUN chmod +x /app/hqnode /app/scripts/ytm_helper.py && mkdir -p /data/cache /data/config

ENV HQNODE_ADDR=:8090 \
    HQNODE_DATA_DIR=/data \
    HQNODE_HELPER=/app/scripts/ytm_helper.py \
    HQNODE_CACHE_MB=2048

VOLUME ["/data"]
EXPOSE 8090

ENTRYPOINT ["/app/hqnode"]
