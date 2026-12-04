# HQNode — YouTube Music Server & F50 Cast Hub

Containerized YouTube Music server designed to run on `sx2`, serving both direct browser playback and outbound-connected ZTE F50 Bluetooth A2DP playback.

## Features

- **YouTube Music Library (`ytmusicapi`)**: Search songs/videos, browse **Liked Music**, browse **Library Playlists**, import any playlist URL, and launch **Similar Radio**.
- **Audio Caching & Streaming (`yt-dlp` + `ffmpeg`)**: On-demand Opus/M4A download with LRU disk cache, next-track prefetching, HTTP Range seeking for browsers, and `?start=<sec>` seeking for F50.
- **Dual Output Mode**: Play directly in any browser or cast seamlessly to an online `F50-Audio` device over WebSocket.
- **Single-Step Cookies Setup**: Paste either a Netscape `cookies.txt` or a raw browser `Cookie:` header in the Web UI **Settings** tab—shared automatically by both `ytmusicapi` and `yt-dlp`.

## Deploy on `sx2`

```bash
cd hqnode
# Edit HQNODE_TOKEN in docker-compose.yml (or leave empty to disable auth)
docker compose up -d --build
```

Open `http://<sx2-ip>:8090` in your browser.
