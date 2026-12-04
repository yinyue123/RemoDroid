package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"time"

	"f50-bt/internal/a2dp"
	"f50-bt/internal/bluetooth"
)

type AudioResponse struct {
	Registered bool   `json:"registered"`
	BluezSink  string `json:"bluez_sink"`
	SampleRate int    `json:"sample_rate"`
	Volume     int    `json:"volume"`
	Streaming  bool   `json:"streaming"`
}

type StatusResponse struct {
	Adapter        bluetooth.AdapterInfo  `json:"adapter"`
	Devices        []bluetooth.DeviceInfo `json:"devices"`
	Audio          AudioResponse          `json:"audio"`
	AutoConnectMAC string                 `json:"auto_connect_mac"`
	AgentNotice    string                 `json:"agent_notice"`
	Scanning       bool                   `json:"scanning"`
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func main() {
	addr := flag.String("addr", "127.0.0.1:8088", "HTTP listen address")
	flag.Parse()

	ep := a2dp.NewEndpoint()
	bt := bluetooth.NewManager()

	mux := http.NewServeMux()

	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		adapter := bt.AdapterInfo()
		devices := bt.ListDevices()
		epStatus := ep.Status()

		sinkLabel := ""
		if epStatus.Connected {
			sinkLabel = fmt.Sprintf("%s (%d Hz SBC)", epStatus.DeviceMAC, epStatus.SampleRate)
		}

		writeJSON(w, 200, StatusResponse{
			Adapter: adapter,
			Devices: devices,
			Audio: AudioResponse{
				Registered: epStatus.Registered,
				BluezSink:  sinkLabel,
				SampleRate: epStatus.SampleRate,
				Volume:     epStatus.Volume,
				Streaming:  epStatus.Streaming,
			},
			AutoConnectMAC: bt.GetAutoConnect(),
			AgentNotice:    bt.GetNotice(),
			Scanning:       bt.IsScanning() || adapter.Discovering,
		})
	})

	mux.HandleFunc("/api/adapter/power", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			On bool `json:"on"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid json"})
			return
		}
		if err := bt.SetPower(req.On); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		time.Sleep(400 * time.Millisecond)
		writeJSON(w, 200, map[string]any{"ok": true})
	})

	mux.HandleFunc("/api/scan", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			On bool `json:"on"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid json"})
			return
		}
		if err := bt.SetScan(req.On); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		time.Sleep(300 * time.Millisecond)
		writeJSON(w, 200, map[string]any{"ok": true, "scanning": req.On})
	})

	mux.HandleFunc("/api/devices/clear", func(w http.ResponseWriter, r *http.Request) {
		removed := bt.ClearUnpaired()
		writeJSON(w, 200, map[string]any{"ok": true, "removed": removed})
	})

	mux.HandleFunc("/api/device/pair", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			MAC string `json:"mac"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid json"})
			return
		}
		if err := bt.PairAndConnect(req.MAC); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true})
	})

	mux.HandleFunc("/api/device/connect", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			MAC string `json:"mac"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid json"})
			return
		}
		if err := bt.Connect(req.MAC); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true})
	})

	mux.HandleFunc("/api/device/disconnect", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			MAC string `json:"mac"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid json"})
			return
		}
		ep.Stop()
		if err := bt.Disconnect(req.MAC); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true})
	})

	mux.HandleFunc("/api/device/remove", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			MAC string `json:"mac"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid json"})
			return
		}
		ep.Stop()
		if err := bt.Remove(req.MAC); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true})
	})

	mux.HandleFunc("/api/device/autoconnect", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			MAC string `json:"mac"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid json"})
			return
		}
		if err := bt.SetAutoConnect(req.MAC); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "auto_connect_mac": bt.GetAutoConnect()})
	})

	mux.HandleFunc("/api/audio/volume", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Volume int `json:"volume"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid json"})
			return
		}
		ep.SetVolume(req.Volume)
		writeJSON(w, 200, map[string]any{"ok": true, "volume": ep.Status().Volume})
	})

	mux.HandleFunc("/api/audio/test", func(w http.ResponseWriter, r *http.Request) {
		if err := ep.PlayTestChime(); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true})
	})

	log.Printf("f50-bt daemon listening on %s", *addr)
	if err := http.ListenAndServe(*addr, mux); err != nil {
		log.Fatal(err)
	}
}
