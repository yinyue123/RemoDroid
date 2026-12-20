package hqclient

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestBuildStableCatalogOrderIndependent(t *testing.T) {
	artists1 := []catalogArtistItem{
		{ID: "UCJrOtniJ0-NWz37R30urifQ", Name: "Alan Walker"},
		{ID: "UCsRM0YB_dabtEPGPTKo-gcw", Name: "Adele"},
		{ID: "UCqECaJ8Gagnn7YCbPEzWH6g", Name: "Taylor Swift"},
	}
	map1, contacts1 := buildStableCatalog(nil, nil, artists1, nil)
	if len(contacts1) != 3 {
		t.Fatalf("expected 3 contacts, got %d", len(contacts1))
	}

	getNum := func(name string, m map[string]catalogEntry) string {
		for num, e := range m {
			if e.Title == name {
				return num
			}
		}
		return ""
	}

	alanNum1 := getNum("Alan Walker", map1)
	adeleNum1 := getNum("Adele", map1)
	if alanNum1 == "" || adeleNum1 == "" {
		t.Fatalf("missing numbers: alan=%q adele=%q", alanNum1, adeleNum1)
	}
	if !strings.HasPrefix(alanNum1, "4") || len(alanNum1) != 7 {
		t.Fatalf("expected 7-digit 4xxxxxx number for artist, got %q", alanNum1)
	}
	if alanNum1 == adeleNum1 {
		t.Fatalf("expected distinct numbers for Alan Walker and Adele, both got %q", alanNum1)
	}

	// Now reorder artists, insert a new artist at the front, and use MPLA prefix for Alan Walker.
	artists2 := []catalogArtistItem{
		{ID: "UC0C-w0YjGpqDXGB8IHb662A", Name: "Ed Sheeran"},
		{ID: "UCsRM0YB_dabtEPGPTKo-gcw", Name: "Adele"},
		{ID: "MPLAUCJrOtniJ0-NWz37R30urifQ", Name: "Alan Walker"},
		{ID: "UCJrOtniJ0-NWz37R30urifQ", Name: "Alan Walker"}, // duplicate with non-MPLA ID
	}
	map2, contacts2 := buildStableCatalog(nil, nil, artists2, map1)
	if len(contacts2) != 3 {
		t.Fatalf("expected 3 deduplicated contacts, got %d", len(contacts2))
	}
	if got := map2[alanNum1]; got.Title != "Alan Walker" || got.ID != "UCJrOtniJ0-NWz37R30urifQ" {
		t.Fatalf("Alan Walker number %s shifted! got %+v", alanNum1, got)
	}
	if got := map2[adeleNum1]; got.Title != "Adele" {
		t.Fatalf("Adele number %s shifted! got %+v", adeleNum1, got)
	}

	// Taylor Swift was temporarily absent from artists2, but her previous number must still resolve!
	taylorNum1 := getNum("Taylor Swift", map1)
	if got := map2[taylorNum1]; got.Title != "Taylor Swift" {
		t.Fatalf("temporarily absent artist Taylor Swift lost mapping: %+v", got)
	}
}

func TestBuildStableCatalogYouTubePlaylists(t *testing.T) {
	ytPlaylists := []catalogPlaylistItem{
		{ID: "LL", Title: "Liked videos"},
		{ID: "WL", Title: "Watch later"},
		{ID: "PLabc123", Title: "DK8s网站搭建"},
	}
	m, contacts := buildStableCatalogFull(nil, nil, nil, ytPlaylists, nil)
	if len(contacts) != 3 {
		t.Fatalf("expected 3 contacts, got %d", len(contacts))
	}
	if contacts[0].Name != "Y Liked videos" || contacts[1].Name != "Y Watch later" {
		t.Fatalf("unexpected contact labels: %+v", contacts)
	}
	for _, c := range contacts {
		if !strings.HasPrefix(c.Number, "6") || len(c.Number) != 7 {
			t.Fatalf("expected 7-digit 6xxxxxx number for yt_playlist, got %q", c.Number)
		}
		entry, ok := m[c.Number]
		if !ok || entry.Kind != "yt_playlist" {
			t.Fatalf("expected yt_playlist entry for %s, got %+v", c.Number, entry)
		}
	}
}

func TestIsA2DPUnavailableErr(t *testing.T) {
	if isA2DPUnavailableErr(nil) {
		t.Fatal("nil error should not match")
	}
	if !isA2DPUnavailableErr(errors.New("no A2DP audio device connected")) {
		t.Fatal("expected A2DP disconnected error to match")
	}
	if isA2DPUnavailableErr(errors.New("stream HTTP 502")) {
		t.Fatal("HTTP error should still be treated as track error")
	}
}

func TestFailoverAfterFiveFailuresAndImmediateFailback(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}

	var primaryUp atomic.Bool
	var primaryAttempts atomic.Int32
	var primaryConnected atomic.Bool
	var backupConnected atomic.Bool

	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			if !primaryUp.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		if r.URL.Path == "/ws/device" {
			primaryAttempts.Add(1)
			if !primaryUp.Load() {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			ws, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			primaryConnected.Store(true)
			defer func() {
				primaryConnected.Store(false)
				_ = ws.Close()
			}()
			for {
				if _, _, err := ws.ReadMessage(); err != nil {
					return
				}
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer primarySrv.Close()

	backupSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ws/device" {
			ws, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			backupConnected.Store(true)
			defer func() {
				backupConnected.Store(false)
				_ = ws.Close()
			}()
			for {
				if _, _, err := ws.ReadMessage(); err != nil {
					return
				}
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer backupSrv.Close()

	c := &Client{
		playStatus:           "idle",
		catalog:              map[string]catalogEntry{},
		reconnectCh:          make(chan struct{}, 1),
		stopCh:               make(chan struct{}),
		primaryFailThreshold: 5,
		primaryRetryInterval: 15 * time.Millisecond,
		primaryProbeInterval: 50 * time.Millisecond,
		backupRetryInterval:  15 * time.Millisecond,
		cfg: Config{
			Enabled:         true,
			ServerURL:       primarySrv.URL,
			BackupServerURL: backupSrv.URL,
			DeviceID:        "f50",
			DeviceName:      "F50-Audio",
		},
	}
	go c.runLoop()
	defer c.Close()

	// Wait for 5 failed attempts against primary -> failover to backup.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st := c.Status()
		if st.Connected && st.OnBackup && backupConnected.Load() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	st := c.Status()
	if !st.Connected || !st.OnBackup || st.ActiveServerURL != backupSrv.URL {
		t.Fatalf("expected failover to backup %s, got %+v", backupSrv.URL, st)
	}
	if got := primaryAttempts.Load(); got != 5 {
		t.Fatalf("expected exactly 5 primary attempts before failover, got %d", got)
	}

	// Bring primary back online -> recovery probe should immediately fail back to primary.
	primaryUp.Store(true)
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st = c.Status()
		if st.Connected && !st.OnBackup && primaryConnected.Load() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	st = c.Status()
	if !st.Connected || st.OnBackup || st.ActiveServerURL != primarySrv.URL {
		t.Fatalf("expected immediate failback to primary %s, got %+v", primarySrv.URL, st)
	}
}

func TestTransientPrimaryFailuresDoNotFailover(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	var primaryAttempts atomic.Int32
	var backupHits atomic.Int32

	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ws/device" {
			n := primaryAttempts.Add(1)
			if n <= 3 {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			ws, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer ws.Close()
			for {
				if _, _, err := ws.ReadMessage(); err != nil {
					return
				}
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer primarySrv.Close()

	backupSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backupHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer backupSrv.Close()

	c := &Client{
		playStatus:           "idle",
		catalog:              map[string]catalogEntry{},
		reconnectCh:          make(chan struct{}, 1),
		stopCh:               make(chan struct{}),
		primaryFailThreshold: 5,
		primaryRetryInterval: 10 * time.Millisecond,
		primaryProbeInterval: 50 * time.Millisecond,
		backupRetryInterval:  10 * time.Millisecond,
		cfg: Config{
			Enabled:         true,
			ServerURL:       primarySrv.URL,
			BackupServerURL: backupSrv.URL,
			DeviceID:        "f50",
			DeviceName:      "F50-Audio",
		},
	}
	go c.runLoop()
	defer c.Close()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if c.Status().Connected {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	st := c.Status()
	if !st.Connected || st.OnBackup {
		t.Fatalf("expected connection on primary after 3 transient failures, got %+v", st)
	}
	if backupHits.Load() != 0 {
		t.Fatalf("backup should not have been touched during transient failure, got %d hits", backupHits.Load())
	}
}
