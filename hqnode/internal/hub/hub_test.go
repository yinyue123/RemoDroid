package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestHubRemoteVolumeSyncAndSafetyCap(t *testing.T) {
	h := NewHub(nil, "")
	h.preferredTarget = "f50"

	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		h.RegisterDevice("f50", "F50-Audio", ws)
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	devWS, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial device ws: %v", err)
	}
	defer devWS.Close()

	cmds := make(chan map[string]any, 16)
	go func() {
		for {
			_, raw, err := devWS.ReadMessage()
			if err != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(raw, &m) == nil {
				cmds <- m
			}
		}
	}()

	time.Sleep(40 * time.Millisecond)

	sendState := func(vol int, known bool) {
		t.Helper()
		if err := devWS.WriteJSON(map[string]any{
			"type":              "state",
			"status":            "playing",
			"volume":            vol,
			"volume_known":      known,
			"avrcp_volume":      true,
			"max_remote_volume": 60,
			"bt_connected":      true,
			"a2dp_ready":        true,
		}); err != nil {
			t.Fatalf("write device state: %v", err)
		}
		time.Sleep(30 * time.Millisecond)
	}

	readCmd := func() map[string]any {
		t.Helper()
		select {
		case m := <-cmds:
			return m
		case <-time.After(500 * time.Millisecond):
			t.Fatalf("expected command on device ws, timed out")
			return nil
		}
	}

	expectNoCmd := func() {
		t.Helper()
		select {
		case m := <-cmds:
			t.Fatalf("expected NO command sent to device, got: %v", m)
		case <-time.After(120 * time.Millisecond):
		}
	}

	// 1. Startup/connect must NEVER push default volume to the car.
	expectNoCmd()

	// 2. Car reports 27% -> Hub snapshot syncs to 27% and advertises cap=50.
	sendState(27, true)
	snap := h.Snapshot()
	if snap.Target != "f50" || snap.Volume != 27 || snap.MaxRemoteVolume != MaxRemoteDeviceVolume {
		t.Fatalf("unexpected snapshot after car pull: target=%s vol=%d max=%d", snap.Target, snap.Volume, snap.MaxRemoteVolume)
	}

	// 3. Car muted (0%) must also sync accurately.
	sendState(0, true)
	if got := h.Snapshot().Volume; got != 0 {
		t.Fatalf("muted car volume = %d, want 0", got)
	}

	// 4. Web UI requests 80% while car is at 0% -> MUST be clamped to 60%!
	h.Command("volume", 80)
	cmd := readCmd()
	if cmd["type"] != "set_volume" || int(cmd["volume"].(float64)) != 60 {
		t.Fatalf("expected clamped set_volume=60, got %v", cmd)
	}
	if got := h.Snapshot().Volume; got != 60 {
		t.Fatalf("snapshot volume after clamped write = %d, want 60", got)
	}

	// 5. User manually raises car volume on steering wheel to 70% -> Web UI reflects 70%.
	sendState(70, true)
	if got := h.Snapshot().Volume; got != 70 {
		t.Fatalf("manual car volume = %d, want 70", got)
	}

	// 6. Web UI tries to push 85% while car is manually at 70% -> must NOT send set_volume!
	h.Command("volume", 85)
	expectNoCmd()
	if got := h.Snapshot().Volume; got != 70 {
		t.Fatalf("manual car volume overwritten to %d, want 70", got)
	}

	// 7. Web UI lowers volume to 35% (<=60%) -> allowed and forwarded.
	h.Command("volume", 35)
	cmd = readCmd()
	if cmd["type"] != "set_volume" || int(cmd["volume"].(float64)) != 35 {
		t.Fatalf("expected set_volume=35, got %v", cmd)
	}

	// 8. Quality mode defaults to auto and forwards manual selection to F50.
	if got := h.Snapshot().QualityMode; got != "auto" {
		t.Fatalf("default quality_mode = %q, want auto", got)
	}
	h.SetQualityMode("high")
	cmd = readCmd()
	if cmd["type"] != "set_quality" || cmd["quality"] != "high" {
		t.Fatalf("expected set_quality=high, got %v", cmd)
	}
	if got := h.Snapshot().QualityMode; got != "high" {
		t.Fatalf("updated quality_mode = %q, want high", got)
	}
}
