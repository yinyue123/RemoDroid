#!/usr/bin/env bash
# Build a Podman archive for the HQNode panel, or update an existing music container.
set -euo pipefail
cd "$(dirname "$0")"
umask 077
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT

build_music() {
    CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o "$work/music" ./cmd/music
    install -m755 scripts/ytm_helper.py "$work/ytm_helper.py"
}

case "${1:-}" in
    archive)
        base=localhost/music:latest
        if [[ ${2:-} == --full ]] || ! podman image exists "$base"; then
            podman build --network host -t "$base" .
        fi
        build_music
        install -m755 scripts/start-music.sh "$work/start-music.sh"
        printf '%s\n' '::respawn:/app/scripts/start-music.sh' > "$work/inittab"
        cat > "$work/Containerfile" <<'IMAGE'
FROM localhost/music:latest
COPY music /app/music
COPY ytm_helper.py start-music.sh /app/scripts/
COPY inittab /etc/inittab
STOPSIGNAL SIGTERM
ENTRYPOINT ["/sbin/init"]
IMAGE
        tag=localhost/music:hqnode
        podman build --network=none --pull=never -t "$tag" "$work"
        upload=${UPLOAD_DIR:-/var/hqnode/upload}
        dst="$upload/music-$(podman image inspect "$tag" --format '{{.ID}}' | cut -c1-12).tar"
        podman save --format docker-archive -o "$work/image.tar" "$tag"
        install -m600 "$work/image.tar" "$dst"
        echo "HQNode archive: $dst"
        ;;
    update)
        # The data disk is separate from the legacy Podman bind mount.
        cid=$(hqnode list | awk '$2=="music" {print $1}')
        [[ $cid =~ ^[a-f0-9]+$ ]] || { echo "No HQNode music container" >&2; exit 1; }
        data="/var/hqnode/containers/$cid/data"
        mountpoint -q "$data"
        hqnode exec "$cid" test -x /app/scripts/start-music.sh
        build_music
        owner=$(stat -c %u "$data")
        release=$(mktemp -d "$data/.release-XXXXXXXX")
        install -m755 -o "$owner" -g "$owner" "$work/music" "$work/ytm_helper.py" "$release/"
        chown "$owner:$owner" "$release"
        # Positional arguments are expanded by the container shell.
        # shellcheck disable=SC2016
        hqnode exec "$cid" sh -ec '
            cd /data
            ln -s "$1" "$1.next"
            mv -Tf "$1.next" .music-current
        ' sh "${release##*/}"
        hqnode restart "$cid"
        for _ in {1..20}; do
            if hqnode exec "$cid" curl -fsS --max-time 3 http://127.0.0.1:8890/healthz; then
                exit 0
            fi
            sleep 1
        done
        echo "Check hqnode logs music" >&2
        exit 1
        ;;
    *) echo "Usage: $0 archive [--full] | update" >&2; exit 2 ;;
esac
