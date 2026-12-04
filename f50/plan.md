# HQNode & F50 YouTube Music Streaming Architecture Plan

## 1. Overview & Goals

Build a split-architecture YouTube Music playback system consisting of:

1. **`hqnode` (Containerized Server on `sx2`)**:
   - Runs in Docker on `sx2` and is exposed via port mapping (or reverse proxy / Tailscale).
   - Handles YouTube / YouTube Music search, playlist resolution, audio extraction (`yt-dlp`), disk caching, and transcoding (`ffmpeg`).
   - Hosts a responsive Web UI that supports **two playback targets**:
     - **Web Mode**: Plays audio directly in the browser (`<audio>`).
     - **F50 Cast Mode**: Acts as a remote controller while `hqnode` streams audio to the connected F50 device for Tesla Bluetooth A2DP playback.

2. **`f50-bt` Receiver (OpenWrt Daemon on ZTE F50)**:
   - Initiates an **outbound** connection to `hqnode` (no public IP or inbound port forwarding needed on F50 behind 4G/5G CGNAT or iPhone Hotspot).
   - Receives playback commands over WebSocket, pulls compressed audio streams over HTTP, decodes via local `ffmpeg`, encodes to SBC, and streams over the existing BlueZ A2DP `MediaEndpoint1` to the car head unit.
   - Integrates cleanly with existing F50 features: LuCI configuration, Bluetooth disconnect handling, and cellular/hotspot network switching.

---

## 2. System Architecture

```text
                       ┌───────────────────────────────────────────────┐
                       │          hqnode (Docker on sx2)               │
                       │                                               │
  Browser (PC/Phone) ──┼──► HTTP/WS (Web UI + Direct Audio Stream)     │
   - Search / Queue    │     ├─ yt-dlp (Search / Extract / Playlists)  │
   - Direct Playback   │     ├─ Audio Cache (LRU Opus/M4A on disk)     │
   - Remote Control    │     ├─ ffmpeg (On-the-fly transcode/remux)    │
                       │     └─ Session & Queue Manager (SQLite)       │
                       │                     ▲                         │
                       └─────────────────────┼─────────────────────────┘
                                             │ Outbound WS (Control)
                                             │ + HTTP GET (Audio Stream)
                                             │ (Traverses 4G/5G CGNAT)
                                             ▼
                       ┌───────────────────────────────────────────────┐
                       │         ZTE F50 (OpenWrt / f50-bt)            │
                       │                                               │
                       │  hqclient (WS + HTTP) ──► ffmpeg (Decode/SBC) │
                       │                                 │             │
                       │  LuCI Web UI (Server URL/Token) ▼             │
                       │                         BlueZ A2DP Source     │
                       │                         (+ AVRCP Metadata)    │
                       └─────────────────────────────┬─────────────────┘
                                                     │ Bluetooth BR/EDR
                                                     ▼
                                            Tesla Head Unit
```

### Why Outbound WebSocket + HTTP Audio Pull?
- **NAT Traversal**: F50 runs on cellular (`sipa_eth8`) or iPhone hotspot (`wlan0`), both behind carrier/mobile NAT. Outbound WebSocket + HTTP from F50 to `sx2` works everywhere without VPNs or port forwarding on the car side.
- **Cellular Resilience**: Sending compressed **Opus (128–192 kbps)** or **AAC (192 kbps)** over HTTP instead of raw PCM/SBC cuts mobile data usage by ~60–75% and leverages TCP + local `ffmpeg` buffering to absorb cellular handoff jitter.
- **Instant Seeking & Track Switching**: HTTP Range / start-offset requests (`?start=<sec>`) let F50 jump cleanly without stale audio in UDP/RTP pipes.
- **Zero-Cost Dual Mode**: The exact same `hqnode` audio cache and HTTP stream endpoint serves both the browser `<audio>` element and F50.

---

## 3. `hqnode` Container Design (`sx2`)

### 3.1 Tech Stack
- **Backend**: Go (`net/http`, `nhooyr.io/websocket` or `gorilla/websocket`, `modernc.org/sqlite` or JSON store) — single lightweight static binary with the Web UI embedded (`embed.FS`).
- **Media Engine**:
  - `ytmusicapi` (Python helper) for native YouTube Music library access (**Liked Songs**, **Library Playlists**, clean song-only search, and watch-radio auto-queue) using browser cookies.
  - `yt-dlp` (with `node` JS runtime) for high-speed Opus/M4A audio extraction and playlist fallback, sharing the same uploaded `cookies.txt`.
  - `ffmpeg` for normalizing/transcoding streams (e.g., Opus/M4A/MP3) and supporting arbitrary seek offsets.
- **Frontend (Web UI)**:
  - Lightweight mobile-friendly SPA (vanilla JS or Preact/Alpine, zero heavy build chain required) served directly by `hqnode`.
  - Features: Search bar (YouTube Music songs/albums/playlists), URL paste (single video or playlist), Up Next queue, favorites/playlists, playback bar (play/pause/seek/next/prev/volume), and an **Output Device Switcher** (`This Browser` vs `F50-Audio`).

### 3.2 Audio Caching & Prefetch Pipeline
1. When a track is requested (`videoId`):
   - Check `/data/cache/<videoId>.opus` (or `.m4a`).
   - If cached: serve immediately with HTTP `206 Partial Content` (Range) support.
   - If not cached: start `yt-dlp` download into a temp file (or stream-while-downloading for fast start < 2s), atomically move to `/data/cache/` when complete.
2. **Prefetch Next Track**: While track `N` is playing, `hqnode` automatically pre-downloads track `N+1` in the queue so car track transitions are near-instant with zero buffering delay.
3. **LRU Eviction**: Configurable max cache size (e.g., `HQNODE_CACHE_MB=2048`) automatically prunes least-recently-played files.

### 3.3 Authentication & Exposure
- Single shared secret `HQNODE_TOKEN` configured via environment variable.
- Web UI prompts once for the token (stored in `HttpOnly` cookie or `localStorage`).
- F50 authenticates using `Authorization: Bearer <token>` (or `?token=<token>`) on both WebSocket and HTTP audio stream requests.
- `sx2` exposes a single HTTP port (e.g., `8090`), optionally fronted by Caddy/Nginx/Cloudflare Tunnel for HTTPS/WSS.

---

## 4. Control & Streaming Protocol (`hqnode` ↔ `f50-bt`)

### 4.1 WebSocket Endpoint
- URL: `ws(s)://<sx2-host>:<port>/ws/device?id=f50&name=F50-Audio`
- Header: `Authorization: Bearer <token>`
- Keepalive: Ping every 15s; reconnect with exponential backoff (2s → 5s → 10s → max 30s).
- Network-switch awareness: When F50 switches between Cellular (`1001`) and iPhone Hotspot (`1002`), `hqclient` immediately triggers a fast reconnect.

### 4.2 Server → F50 Commands (JSON)
```json
{
  "type": "play",
  "track_id": "dQw4w9WgXcQ",
  "title": "Song Title",
  "artist": "Artist Name",
  "album": "Album Name",
  "duration": 213,
  "position": 0,
  "stream_url": "https://<sx2>/api/device/stream/dQw4w9WgXcQ?start=0&format=opus"
}
```
Other command types:
- `{"type": "pause"}`
- `{"type": "resume"}`
- `{"type": "seek", "position": 65, "stream_url": "...?start=65"}`
- `{"type": "stop"}`
- `{"type": "set_volume", "volume": 80}`

### 4.3 F50 → Server Events (JSON)
```json
{
  "type": "state",
  "status": "playing",
  "track_id": "dQw4w9WgXcQ",
  "position": 42,
  "volume": 80,
  "bt_connected": true,
  "a2dp_ready": true,
  "net_mode": "cellular"
}
```
Other event types:
- `{"type": "track_ended", "track_id": "dQw4w9WgXcQ"}` — tells `hqnode` to advance the queue and send the next `play` command.
- `{"type": "error", "track_id": "...", "message": "A2DP not connected"}`
- `{"type": "remote_control", "action": "next" | "prev" | "play" | "pause"}` — forwarded from Tesla steering-wheel AVRCP buttons (Phase 3).

---

## 5. F50 Client (`f50-bt`) Changes

### 5.1 New Package: `f50/internal/hqclient/`
- **Config file**: `/etc/f50-bt/hqnode.json`
  ```json
  {
    "enabled": true,
    "server_url": "http://sx2.example.com:8090",
    "token": "secret-token",
    "device_name": "F50-Audio"
  }
  ```
- **Connection Manager**:
  - Maintains the persistent WebSocket connection to `hqnode`.
  - Reports periodic playback state (every 2s while playing, or immediately on state change).
  - Exposes `Reconnect()` so `netmode` can poke it immediately after switching between Cellular and iPhone Hotspot.
- **Playback Bridge to `a2dp.Endpoint`**:
  - Enhances `a2dp.Streamer.PlayInput()` to accept:
    - Custom HTTP headers (`Authorization: Bearer <token>`).
    - Completion callback (`onFinish(err)`) to distinguish natural track end (`track_ended` → auto-advance queue) from manual `stop`/`pause`.
    - Accurate elapsed-time tracking for progress bar sync in the Web UI.
  - Automatically pauses/stops playback if Bluetooth A2DP disconnects so F50 does not waste cellular data streaming to nowhere.

### 5.2 LuCI UI (`Services → Bluetooth`)
Add a **YouTube Music (HQNode)** section to `f50/luci/www/luci-static/resources/view/f50-bt.js`:
- Enable/Disable toggle
- Server URL input (`http(s)://...`)
- Auth Token input (password field)
- Live connection status (`Connected to sx2` / `Disconnected` / `Disabled`) + currently playing track
- Save & Reconnect button
- Corresponding `ubus` / `rpcd` methods (`set_hqnode`) in `f50bt` and ACL JSON.

### 5.3 Car Head Unit Integration (AVRCP — Phase 3)
- Export BlueZ `org.bluez.MediaPlayer1` (or AVRCP target metadata) from `f50-bt`:
  - Displays YouTube Music **Title / Artist / Album / Duration** directly on the Tesla screen.
  - Maps Tesla steering-wheel **Next / Previous / Play / Pause** controls to `remote_control` WebSocket events back to `hqnode`.

---

## 6. Docker Deployment on `sx2`

Planned repository layout for the server:

```text
hqnode/
├── Dockerfile
├── docker-compose.yml
├── go.mod
├── cmd/hqnode/main.go
├── internal/
│   ├── ytdlp/        # YouTube Music search, playlist & stream extraction
│   ├── cache/        # Disk LRU audio cache & prefetch worker
│   ├── hub/          # Playback queue, Web UI sync & F50 WebSocket hub
│   └── api/          # REST API + WebSocket handlers + auth middleware
└── web/              # Embedded mobile-first Web UI (HTML/CSS/JS)
```

Example `docker-compose.yml` for `sx2`:

```yaml
services:
  hqnode:
    build: .
    container_name: hqnode
    restart: unless-stopped
    ports:
      - "8090:8090"
    environment:
      - HQNODE_ADDR=:8090
      - HQNODE_TOKEN=change-me
      - HQNODE_CACHE_MB=2048
      - TZ=Asia/Shanghai
    volumes:
      - ./data/cache:/data/cache
      - ./data/config:/data/config
```

Runtime notes for YouTube reliability:
- Mount `/data/config/cookies.txt` (optional, uploadable via Web UI) for YouTube Music Premium / age-restricted / anti-bot resilience.
- Include a lightweight maintenance endpoint or cron inside the container to update `yt-dlp` (`yt-dlp -U`) when YouTube changes signatures.

---

## 7. Phased Implementation Roadmap

### Phase 1 — `hqnode` Core & Web Direct Playback
- Scaffold `hqnode/` Go server + `Dockerfile` + `docker-compose.yml`.
- Implement `yt-dlp` search, playlist import, audio caching, and HTTP Range streaming.
- Build the embedded Web UI with search, queue management, and direct browser `<audio>` playback.
- Verify deployment on `sx2` with port mapping.

### Phase 2 — F50 Streaming Bridge (`hqclient`)
- Add WebSocket device hub & Remote Cast mode to `hqnode` (switch target between Browser and F50).
- Implement `f50/internal/hqclient/` in `f50-bt` and hook into `a2dp.Streamer` with track-end callbacks and auth headers.
- Add HQNode settings to `f50-bt` HTTP API, `rpcd`, ACL, and LuCI UI.
- Verify end-to-end playback: search on Web UI → cast to F50 → hear music on Tesla via A2DP.

### Phase 3 — Car UX Polish & Reliability
- Implement next-track prefetching on `hqnode` for gapless car playback.
- Trigger fast WebSocket reconnect on F50 cellular ↔ iPhone hotspot network switches.
- Add BlueZ AVRCP metadata & steering-wheel button control (`Next` / `Prev` / `Play` / `Pause`).
- Add optional `cookies.txt` upload and `yt-dlp` health check in `hqnode` Web UI.
