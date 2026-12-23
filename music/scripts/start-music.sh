#!/bin/sh
# BusyBox init supervises this process. The panel boots the image before it
# has its persistent settings, so never open the port with empty credentials.
set -eu
umask 077
cd /app
until [ -s /data/music.env ] && [ -f /etc/hqnode/host-net ]; do sleep 1; done
set -a
# shellcheck disable=SC1091
. /data/music.env
set +a
: "${MUSIC_TOKEN:?set MUSIC_TOKEN in /data/music.env}"
: "${MUSIC_ADDR:?set MUSIC_ADDR in /data/music.env}"
export MUSIC_DATA_DIR=/data
if [ -L /data/.music-current ]; then
    release=$(readlink -f /data/.music-current)
    export MUSIC_HELPER="$release/ytm_helper.py"
    exec "$release/music"
fi
export MUSIC_HELPER=/app/scripts/ytm_helper.py
exec /app/music
