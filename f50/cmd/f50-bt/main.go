package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"f50-bt/internal/a2dp"
	"f50-bt/internal/bluetooth"
	"f50-bt/internal/hqclient"
	"f50-bt/internal/netmode"
	"f50-bt/internal/phone"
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
	Phone          phone.HFPStatus        `json:"phone"`
	Network        netmode.Status         `json:"network"`
	HQNode         hqclient.Status        `json:"hqnode"`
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

	var bt *bluetooth.Manager
	setNotice := func(msg string) {
		if bt != nil {
			bt.SetNotice(msg)
		}
	}

	ep := a2dp.NewEndpoint()
	netMgr := netmode.NewManager(setNotice)
	pbapSrv := phone.NewPBAPServer()
	// Load cached contacts/calls into PBAP before Bluetooth powers on or auto-connects.
	hqCli := hqclient.NewClient(ep, pbapSrv, netMgr.Mode, setNotice)
	ep.SetOnConnected(func(mac string) {
		hqCli.OnBluetoothConnected(mac)
	})

	var hfpSrv *phone.HFPServer
	hfpSrv = phone.NewHFPServer(
		func(mac, number string) {
			log.Printf("main: HFP dial command from %s: %s", mac, number)
			switch number {
			case "1001":
				if err := netMgr.SwitchToCellular("dial 1001"); err != nil {
					ep.PlayTone("error")
				} else {
					hqCli.Reconnect()
					ep.PlayTone("cellular")
				}
			case "1002":
				if err := netMgr.SwitchToHotspot("dial 1002"); err != nil {
					ep.PlayTone("error")
				} else {
					hqCli.Reconnect()
					ep.PlayTone("hotspot")
				}
			case "1004":
				healthURL := ""
				if u := strings.TrimRight(hqCli.Status().ServerURL, "/"); u != "" {
					healthURL = u + "/healthz"
				}
				switched, err := netMgr.ReconnectIfOffline(healthURL, "dial 1004")
				if err != nil {
					ep.PlayTone("error")
				} else {
					hqCli.Reconnect()
					if switched {
						ep.PlayTone("hotspot")
					} else {
						ep.PlayTone("cellular")
					}
				}
			default:
				if !hqCli.HandleDial(number) {
					setNotice(fmt.Sprintf("Dialed %s (1001=Cellular, 1002=Hotspot, 1011-1016=Modes, 2xxx-4xxx/6xxx-7xxx=Catalog, 5xxx=Track)", number))
				}
			}
		},
		func(mac string) {
			setNotice("Car phone link connected (" + mac + ")")
		},
		func(mac string) {
			hqCli.OnBluetoothDisconnected()
			log.Printf("main: HFP disconnected from %s; checking auto-revert to AP & Cellular", mac)
			time.Sleep(4 * time.Second)
			_, stillConn, _, _ := hfpSrv.Status()
			if !stillConn && netMgr.Mode() != netmode.ModeCellular {
				log.Printf("main: Bluetooth still disconnected; reverting to Cellular & AP")
				_ = netMgr.SwitchToCellular("bluetooth disconnected")
				hqCli.Reconnect()
			}
		},
	)

	hfpSrv.SetVoiceCallHandler(func(ctx context.Context, mac, number string, onConnected func()) error {
		hqCli.PausePlayback()
		wsURL, token, err := hqCli.GeminiWSInfo()
		if err != nil {
			setNotice("Gemini call failed: " + err.Error())
			return err
		}
		setNotice("Calling Gemini Live...")
		err = phone.RunGeminiSCOCall(ctx, mac, wsURL, token, func() {
			setNotice("Gemini Live connected (" + mac + ")")
			if onConnected != nil {
				onConnected()
			}
		})
		if err != nil {
			setNotice("Gemini call ended: " + err.Error())
		} else {
			setNotice("Gemini Live call ended")
		}
		return err
	})

	// Wait briefly for PBAP PSE registration before powering on / auto-connecting Bluetooth
	// so Tesla always sees UUID 0x112F in SDP on initial connection.
	if !pbapSrv.WaitRegistered(5 * time.Second) {
		log.Printf("main: PBAP profile not yet registered after 5s; continuing startup")
	}
	bt = bluetooth.NewManager()
	bt.SetAudioReadyCheck(func() bool {
		return ep.Status().Connected
	})

	// Network watchdog: while connected to the car, auto-reconnect to the configured phone hotspot
	// if hotspot drops or if cellular has no internet for ~30s. After 5 consecutive failed attempts,
	// stop auto-trying and stay in F50 Wi-Fi AP + Cellular mode so F50 remains manageable over Wi-Fi.
	go func() {
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		offlineCount := 0
		failCount := 0
		var lastAutoAttempt time.Time
		for range ticker.C {
			_, hfpConn, _, _ := hfpSrv.Status()
			if !hfpConn && !ep.Status().Connected {
				offlineCount = 0
				failCount = 0
				continue
			}
			netSt := netMgr.Status()
			if netSt.Mode == netmode.ModeSwitching || netSt.Hotspot.SSID == "" {
				continue
			}
			hqSt := hqCli.Status()
			healthURL := ""
			if u := strings.TrimRight(hqSt.ServerURL, "/"); u != "" {
				healthURL = u + "/healthz"
			}
			if hqSt.Connected || netMgr.HasInternet(healthURL) {
				offlineCount = 0
				failCount = 0
				continue
			}
			if failCount >= 5 {
				continue
			}
			offlineCount++
			if offlineCount < 2 {
				continue
			}
			cooldown := 45 * time.Second
			if netSt.Mode == netmode.ModeCellular {
				cooldown = 3 * time.Minute
			}
			if time.Since(lastAutoAttempt) < cooldown {
				continue
			}
			lastAutoAttempt = time.Now()
			offlineCount = 0
			reason := "no internet auto-fallback"
			attempts := 1
			retryDelay := time.Duration(0)
			if netSt.Mode == netmode.ModeHotspot {
				// Phone hotspot dropped: wait and retry up to 5 consecutive times before restoring F50 Wi-Fi AP.
				reason = "hotspot auto-reconnect"
				attempts = 5
				retryDelay = 15 * time.Second
			}
			log.Printf("main: watchdog detected no internet in %s mode; attempting phone hotspot (%s, max_attempts=%d)", netSt.Mode, reason, attempts)
			if err := netMgr.SwitchToHotspotWithRetries(reason, attempts, retryDelay); err == nil {
				failCount = 0
				hqCli.Reconnect()
				ep.PlayTone("hotspot")
			} else {
				if netSt.Mode == netmode.ModeHotspot {
					failCount = 5
				} else {
					failCount++
				}
				if failCount >= 5 {
					log.Printf("main: watchdog failed 5 consecutive times; keeping F50 Wi-Fi AP + Cellular mode until next connect")
				}
			}
		}
	}()

	mux := http.NewServeMux()

	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		adapter := bt.AdapterInfo()
		devices := bt.ListDevices()
		epStatus := ep.Status()
		hfpReg, hfpConn, hfpMAC, lastDial := hfpSrv.Status()
		pbapReg, pbapSynced := pbapSrv.Status()

		sinkLabel := ""
		if epStatus.Connected {
			sinkLabel = fmt.Sprintf("%s (%d Hz %s)", epStatus.DeviceMAC, epStatus.SampleRate, strings.ToUpper(epStatus.Codec))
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
			Phone: phone.HFPStatus{
				Registered: hfpReg,
				Connected:  hfpConn,
				DeviceMAC:  hfpMAC,
				LastDialed: lastDial,
				PBAPReady:  pbapReg,
				PBAPSynced: pbapSynced,
			},
			Network:        netMgr.Status(),
			HQNode:         hqCli.Status(),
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
		if netMgr.Mode() != netmode.ModeCellular {
			go func() {
				_ = netMgr.SwitchToCellular("manual bluetooth disconnect")
			}()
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

	mux.HandleFunc("/api/network/hotspot", func(w http.ResponseWriter, r *http.Request) {
		var cfg netmode.HotspotConfig
		if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid json"})
			return
		}
		if err := netMgr.SaveConfig(cfg); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true})
	})

	mux.HandleFunc("/api/network/mode", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Mode string `json:"mode"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid json"})
			return
		}
		switch req.Mode {
		case netmode.ModeHotspot:
			if netMgr.Status().Hotspot.SSID == "" {
				writeJSON(w, 400, map[string]string{"error": "please save phone hotspot SSID first"})
				return
			}
			// Run asynchronously so the HTTP response returns before wlan0 AP drops.
			go func() {
				time.Sleep(300 * time.Millisecond)
				if err := netMgr.SwitchToHotspot("web UI"); err != nil {
					ep.PlayTone("error")
				} else {
					hqCli.Reconnect()
					ep.PlayTone("hotspot")
				}
			}()
			writeJSON(w, 200, map[string]any{"ok": true, "switching": true})
		case netmode.ModeCellular:
			go func() {
				time.Sleep(200 * time.Millisecond)
				if err := netMgr.SwitchToCellular("web UI"); err != nil {
					ep.PlayTone("error")
				} else {
					hqCli.Reconnect()
					ep.PlayTone("cellular")
				}
			}()
			writeJSON(w, 200, map[string]any{"ok": true, "switching": true})
		default:
			writeJSON(w, 400, map[string]string{"error": "invalid mode (use cellular or hotspot)"})
		}
	})

	mux.HandleFunc("/api/hqnode/config", func(w http.ResponseWriter, r *http.Request) {
		var cfg hqclient.Config
		if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid json"})
			return
		}
		if err := hqCli.SaveConfig(cfg); err != nil {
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
