# Music — YouTube Music Server & F50 Cast Hub

Containerized YouTube Music server (`music`), serving both direct browser playback and outbound-connected ZTE F50 Bluetooth A2DP playback.

## Features

- **YouTube Music Library (`ytmusicapi`)**: Search songs/videos, browse **Liked Music**, browse **Library Playlists**, import any playlist URL, and launch **Similar Radio**.
- **Audio Caching & Streaming (`yt-dlp` + `ffmpeg`)**: On-demand Opus/M4A download with LRU disk cache, next-track prefetching, HTTP Range seeking for browsers, and `?start=<sec>` seeking for F50.
- **Dual Output Mode**: Play directly in any browser or cast seamlessly to an online `F50-Audio` device over WebSocket.
- **Single-Step Cookies Setup**: Paste either a Netscape `cookies.txt` or a raw browser `Cookie:` header in the Web UI **Settings** tab—shared automatically by both `ytmusicapi` and `yt-dlp`.

## Deploy on HQNode

Run `./deploy.sh archive` from this directory on the host. It rebuilds the Go
server and Python helper on the local Podman image and prints the archive name
under `/var/hqnode/upload`. Use `./deploy.sh archive --full` to rebuild the Alpine
dependencies too. The archive contains no live configuration.

For a new installation, create `music` in the HQNode panel from that archive.
Use host networking so the server can reach the configured tunnel interfaces.
The sx2 installation uses 2 CPUs, 2 GiB of RAM, a 4 GiB root disk and a 40 GiB
persistent `/data` disk. The audio and video caches together can use 25 GiB.

1. Copy `music.env.example` to `music.env`, set a nonempty token, and keep the
   file private. Quote shell metacharacters. BusyBox loads it inside the container.
2. For migration, back up the old `/data`, copy `config/` and `cache/` to the new
   disk with the disk owner's UID and GID, then stop the old service and copy
   any last changes. Verify checksums against the stopped source and backup.
   Keep the old container and its bind mount for rollback.
3. Reserve TCP 8890 with `hqnode publish music 8890 --public 8890` once the
   previous listener has stopped. Install the configuration as `/data/music.env`
   with mode 0600 and the disk owner's UID and GID. The service waits for
   this file and HQNode host networking before starting.
4. Check `hqnode ports music`, `curl -fsS http://127.0.0.1:8890/healthz`, and
   the authenticated playback queue and audio in the web UI.

For routine Go, web UI and helper changes on an existing installation,
`./deploy.sh update` stages a release on the data disk and restarts `music`.
It leaves the persistent configuration, queue and cache in place. The image
itself remains available by removing the `/data/.music-current` symlink inside
the container and restarting it. Use a new archive for init or dependency changes.

## Deploy with Docker Compose

```bash
cd music
# Edit MUSIC_TOKEN in docker-compose.yml (or leave empty to disable auth)
docker compose up -d --build
```

Open `http://<server-ip>:8890` in your browser.
