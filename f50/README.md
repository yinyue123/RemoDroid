# F50 Bluetooth Audio & LuCI Manager

A lightweight Go daemon and OpenWrt LuCI web interface for ZTE F50 (running `mu300-linux` OpenWrt).

## Features

- **Native BlueZ A2DP Audio Source** (`org.bluez.MediaEndpoint1` via `godbus/dbus/v5`) — registers SBC A2DP Source directly on the host `bluetoothd` with no PulseAudio or container required.
- **RTP/SBC Audio Streamer** (`pion/rtp` + `ffmpeg`) — streams audio over the BlueZ `MediaTransport1` L2CAP socket with sample-accurate pacing.
- **Bluetooth Management** — Classic Bluetooth (BR/EDR) scanning, auto-accepting pairing agent (`DisplayYesNo`) for Tesla/car head units, discoverable mode, and automatic reconnect.
- **Native OpenWrt LuCI UI** — English interface under **Services → Bluetooth** backed by `rpcd` (`ubus`).

## Directory Structure

```text
f50/
├── cmd/f50-bt/              # Daemon entrypoint & local HTTP API (127.0.0.1:8088)
├── internal/
│   ├── a2dp/                # BlueZ MediaEndpoint1 (D-Bus) + ffmpeg/RTP A2DP streamer
│   └── bluetooth/           # BlueZ adapter, pairing agent, device list, auto-reconnect
├── luci/                    # OpenWrt LuCI view, menu, ACL, and rpcd bridge
└── scripts/                 # Build/deploy script and OpenWrt procd init scripts
```

## Deploy to F50

```bash
./scripts/deploy.sh root@192.168.77.1
```
