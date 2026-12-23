package hqclient

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"f50-bt/internal/a2dp"
	"f50-bt/internal/phone"
)

const (
	ConfigFile       = "/etc/f50-bt/hqnode.json"
	CatalogCacheFile = "/etc/f50-bt/catalog_cache.json"
	CallsCacheFile   = "/etc/f50-bt/calls_cache.json"

	defaultPrimaryFailThreshold = 5
	defaultPrimaryRetryInterval = 10 * time.Second
	defaultPrimaryProbeInterval = 2 * time.Minute
	defaultBackupRetryInterval  = 10 * time.Second
)

type Config struct {
	Enabled         bool   `json:"enabled"`
	ServerURL       string `json:"server_url"`
	BackupServerURL string `json:"backup_server_url,omitempty"`
	Token           string `json:"token"`
	DeviceID        string `json:"device_id"`
	DeviceName      string `json:"device_name"`
}

type Status struct {
	Enabled         bool   `json:"enabled"`
	ServerURL       string `json:"server_url"`
	BackupServerURL string `json:"backup_server_url,omitempty"`
	ActiveServerURL string `json:"active_server_url,omitempty"`
	OnBackup        bool   `json:"on_backup"`
	HasToken        bool   `json:"has_token"`
	DeviceName      string `json:"device_name"`
	Connected       bool   `json:"connected"`
	PlayStatus      string `json:"play_status"` // idle, playing, paused, buffering
	TrackID         string `json:"track_id,omitempty"`
	Title           string `json:"title,omitempty"`
	Artist          string `json:"artist,omitempty"`
	Position        int    `json:"position"`
	LastError       string `json:"last_error,omitempty"`
}

type catalogEntry struct {
	Kind  string
	ID    string
	Title string
}

type Client struct {
	ep         *a2dp.Endpoint
	avrcp      *a2dp.AVRCPPlayer
	pbap       *phone.PBAPServer
	getNetMode func() string
	onNotify   func(string)

	mu          sync.Mutex
	cfg         Config
	ws          *websocket.Conn
	wmu         sync.Mutex
	connected   bool
	usingBackup bool
	failbackNow bool
	playStatus  string
	trackID     string
	title       string
	artist      string
	album       string
	duration    int
	streamPath  string
	basePos     int
	playGen     uint64
	lastErr     string
	catalog     map[string]catalogEntry
	callCount   int
	autoPlayRun bool

	// Failover tuning (overridable in tests)
	primaryFailThreshold int
	primaryRetryInterval time.Duration
	primaryProbeInterval time.Duration
	backupRetryInterval  time.Duration
	catalogCachePath     string
	callsCachePath       string
	stopCh               chan struct{}
	stopOnce             sync.Once

	reconnectCh chan struct{}
}

func NewClient(ep *a2dp.Endpoint, pbap *phone.PBAPServer, getNetMode func() string, onNotify func(string)) *Client {
	c := &Client{
		ep:                   ep,
		pbap:                 pbap,
		getNetMode:           getNetMode,
		onNotify:             onNotify,
		playStatus:           "idle",
		catalog:              map[string]catalogEntry{},
		reconnectCh:          make(chan struct{}, 1),
		stopCh:               make(chan struct{}),
		primaryFailThreshold: defaultPrimaryFailThreshold,
		primaryRetryInterval: defaultPrimaryRetryInterval,
		primaryProbeInterval: defaultPrimaryProbeInterval,
		backupRetryInterval:  defaultBackupRetryInterval,
		catalogCachePath:     CatalogCacheFile,
		callsCachePath:       CallsCacheFile,
		cfg: Config{
			DeviceID:   "f50",
			DeviceName: "F50-Audio",
		},
	}
	c.avrcp = a2dp.NewAVRCPPlayer(c.SendRemoteControl)
	if ep != nil {
		ep.SetOnVolumeChanged(func(vol int) {
			c.pushState()
		})
	}
	c.loadConfig()
	c.loadCachedCatalog()
	c.loadCachedCalls()
	go c.runLoop()
	return c
}

func (c *Client) Close() {
	c.stopOnce.Do(func() {
		if c.stopCh != nil {
			close(c.stopCh)
		}
		c.mu.Lock()
		ws := c.ws
		c.mu.Unlock()
		if ws != nil {
			_ = ws.Close()
		}
	})
}

func (c *Client) activeServerURLLocked() string {
	if c.usingBackup && c.cfg.BackupServerURL != "" {
		return c.cfg.BackupServerURL
	}
	return c.cfg.ServerURL
}

func (c *Client) activeConfig() Config {
	c.mu.Lock()
	defer c.mu.Unlock()
	cfg := c.cfg
	cfg.ServerURL = c.activeServerURLLocked()
	return cfg
}

type cachedCatalog struct {
	Map      map[string]catalogEntry `json:"map"`
	Contacts []phone.Contact         `json:"contacts"`
}

func (c *Client) loadCachedCatalog() {
	if c.catalogCachePath == "" {
		return
	}
	b, err := os.ReadFile(c.catalogCachePath)
	if err != nil {
		return
	}
	var cc cachedCatalog
	if json.Unmarshal(b, &cc) != nil || len(cc.Contacts) == 0 {
		return
	}
	c.mu.Lock()
	c.catalog = cc.Map
	c.mu.Unlock()
	if c.pbap != nil {
		c.pbap.SetContacts(cc.Contacts)
	}
	log.Printf("hqclient: loaded %d cached catalog contacts from disk", len(cc.Contacts))
}

func (c *Client) saveCachedCatalog(m map[string]catalogEntry, contacts []phone.Contact) {
	if len(contacts) == 0 || c.catalogCachePath == "" {
		return
	}
	_ = os.MkdirAll(filepath.Dir(c.catalogCachePath), 0755)
	if b, err := json.Marshal(cachedCatalog{Map: m, Contacts: contacts}); err == nil {
		_ = os.WriteFile(c.catalogCachePath, b, 0644)
	}
}

func (c *Client) loadCachedCalls() {
	if c.callsCachePath == "" {
		return
	}
	b, err := os.ReadFile(c.callsCachePath)
	if err != nil {
		return
	}
	var items []phone.Contact
	if json.Unmarshal(b, &items) != nil || len(items) == 0 {
		return
	}
	c.mu.Lock()
	c.callCount = len(items)
	c.mu.Unlock()
	if c.pbap != nil {
		c.pbap.SetRecentCalls(items)
	}
	log.Printf("hqclient: loaded %d cached call tracks from disk", len(items))
}

func (c *Client) saveCachedCalls(items []phone.Contact) {
	if c.callsCachePath == "" {
		return
	}
	_ = os.MkdirAll(filepath.Dir(c.callsCachePath), 0755)
	if b, err := json.Marshal(items); err == nil {
		_ = os.WriteFile(c.callsCachePath, b, 0644)
	}
}

// SendRemoteControl forwards car steering-wheel AVRCP commands (next/prev/play/pause) to HQNode.
func (c *Client) SendRemoteControl(action string) {
	if err := c.sendJSON(map[string]any{
		"type":   "remote_control",
		"action": action,
	}); err != nil {
		log.Printf("hqclient: remote_control(%s) send failed: %v", action, err)
	}
}

func (c *Client) loadConfig() {
	b, err := os.ReadFile(ConfigFile)
	if err != nil {
		return
	}
	var cfg Config
	if json.Unmarshal(b, &cfg) != nil {
		return
	}
	cfg.ServerURL = strings.TrimRight(strings.TrimSpace(cfg.ServerURL), "/")
	cfg.BackupServerURL = strings.TrimRight(strings.TrimSpace(cfg.BackupServerURL), "/")
	if cfg.BackupServerURL == cfg.ServerURL {
		cfg.BackupServerURL = ""
	}
	if cfg.DeviceID == "" {
		cfg.DeviceID = "f50"
	}
	if cfg.DeviceName == "" {
		cfg.DeviceName = "F50-Audio"
	}
	c.mu.Lock()
	c.cfg = cfg
	c.mu.Unlock()
}

func (c *Client) SaveConfig(cfg Config) error {
	cfg.ServerURL = strings.TrimRight(strings.TrimSpace(cfg.ServerURL), "/")
	cfg.BackupServerURL = strings.TrimRight(strings.TrimSpace(cfg.BackupServerURL), "/")
	cfg.Token = strings.TrimSpace(cfg.Token)
	if cfg.DeviceID == "" {
		cfg.DeviceID = "f50"
	}
	if cfg.DeviceName == "" {
		cfg.DeviceName = "F50-Audio"
	}
	// Preserve existing token and backup URL if UI left those fields empty while keeping the same primary server.
	c.mu.Lock()
	if cfg.Token == "" && c.cfg.Token != "" && cfg.ServerURL == c.cfg.ServerURL {
		cfg.Token = c.cfg.Token
	}
	if cfg.BackupServerURL == "" && c.cfg.BackupServerURL != "" && cfg.ServerURL == c.cfg.ServerURL {
		cfg.BackupServerURL = c.cfg.BackupServerURL
	}
	if cfg.BackupServerURL == cfg.ServerURL {
		cfg.BackupServerURL = ""
	}
	c.mu.Unlock()

	if err := os.MkdirAll(filepath.Dir(ConfigFile), 0755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(ConfigFile, b, 0600); err != nil {
		return err
	}

	c.mu.Lock()
	c.cfg = cfg
	c.usingBackup = false
	c.failbackNow = false
	ws := c.ws
	c.mu.Unlock()
	if ws != nil {
		_ = ws.Close()
	}
	c.Reconnect()
	return nil
}

func (c *Client) Reconnect() {
	select {
	case c.reconnectCh <- struct{}{}:
	default:
	}
}

func (c *Client) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	pos := c.basePos
	if c.playStatus == "playing" && c.ep != nil {
		pos += c.ep.ElapsedSec()
	}
	return Status{
		Enabled:         c.cfg.Enabled,
		ServerURL:       c.cfg.ServerURL,
		BackupServerURL: c.cfg.BackupServerURL,
		ActiveServerURL: c.activeServerURLLocked(),
		OnBackup:        c.usingBackup && c.cfg.BackupServerURL != "",
		HasToken:        c.cfg.Token != "",
		DeviceName:      c.cfg.DeviceName,
		Connected:       c.connected,
		PlayStatus:      c.playStatus,
		TrackID:         c.trackID,
		Title:           c.title,
		Artist:          c.artist,
		Position:        pos,
		LastError:       c.lastErr,
	}
}

func (c *Client) sendJSON(v any) error {
	c.mu.Lock()
	ws := c.ws
	c.mu.Unlock()
	if ws == nil {
		return fmt.Errorf("not connected")
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_ = ws.SetWriteDeadline(time.Now().Add(8 * time.Second))
	return ws.WriteJSON(v)
}

func (c *Client) pushState() {
	var epSt a2dp.Status
	var load a2dp.StreamLoad
	if c.ep != nil {
		epSt = c.ep.Status()
		load = c.ep.LoadState()
	}
	netMode := "cellular"
	if c.getNetMode != nil {
		netMode = c.getNetMode()
	}
	c.mu.Lock()
	status := c.playStatus
	trackID := c.trackID
	title := c.title
	artist := c.artist
	album := c.album
	duration := c.duration
	basePos := c.basePos
	pos := basePos
	if status == "playing" && c.ep != nil {
		pos += c.ep.ElapsedSec()
	}
	c.mu.Unlock()

	if c.avrcp != nil {
		c.avrcp.UpdateState(status, a2dp.TrackMetadata{
			TrackID:     trackID,
			Title:       title,
			Artist:      artist,
			Album:       album,
			DurationSec: duration,
		}, pos)
	}

	loadPct := load.Percent
	if load.Active && loadPct < 0 && duration > 0 && load.Loaded > 0 {
		// Seek streams (?start=N) omit Content-Length; estimate buffered % from 160 kbps Opus (~20 KB/s).
		loadedSec := float64(basePos) + float64(load.Loaded)/20000.0
		p := int(loadedSec * 100.0 / float64(duration))
		if p < 0 {
			p = 0
		}
		if p > 100 {
			p = 100
		}
		loadPct = p
	}

	_ = c.sendJSON(map[string]any{
		"type":              "state",
		"status":            status,
		"track_id":          trackID,
		"position":          pos,
		"volume":            epSt.Volume,
		"volume_known":      epSt.VolumeKnown,
		"avrcp_volume":      epSt.AVRCPVolume,
		"max_remote_volume": epSt.MaxRemoteVolume,
		"bt_connected":      epSt.Connected,
		"a2dp_ready":        epSt.Connected,
		"net_mode":          netMode,
		"codec":             epSt.Codec,
		"sample_rate":       epSt.SampleRate,
		"bitrate":           epSt.Bitrate,
		"quality_mode":      epSt.QualityMode,
		"quality_tier":      epSt.QualityTier,
		"link_quality":      epSt.LinkQuality,
		"load_pct":          loadPct,
		"load_bps":          load.SpeedBPS,
		"buffering":         load.Buffering,
		"stalled":           load.Stalled,
	})
}

func probeHQNodeHealth(serverURL, token string) error {
	endpoint := strings.TrimRight(strings.TrimSpace(serverURL), "/") + "/healthz"
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	hc := &http.Client{Timeout: 8 * time.Second}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

func (c *Client) waitOrWake(d time.Duration) (stopped bool, woken bool) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-c.stopCh:
		return true, false
	case <-c.reconnectCh:
		return false, true
	case <-t.C:
		return false, false
	}
}

func (c *Client) runLoop() {
	backoff := 2 * time.Second
	primaryFails := 0
	lastPrimaryProbe := time.Now()
	for {
		select {
		case <-c.stopCh:
			return
		default:
		}

		c.mu.Lock()
		cfg := c.cfg
		onBackup := c.usingBackup && cfg.BackupServerURL != ""
		activeURL := c.activeServerURLLocked()
		c.failbackNow = false
		c.mu.Unlock()

		if !cfg.Enabled || cfg.ServerURL == "" {
			c.mu.Lock()
			c.connected = false
			c.usingBackup = false
			c.lastErr = ""
			c.mu.Unlock()
			primaryFails = 0
			stopped, _ := c.waitOrWake(5 * time.Second)
			if stopped {
				return
			}
			continue
		}

		activeCfg := cfg
		activeCfg.ServerURL = activeURL
		wsURL, err := buildWSURL(activeCfg)
		if err != nil {
			c.setError("invalid server URL: " + err.Error())
			stopped, _ := c.waitOrWake(10 * time.Second)
			if stopped {
				return
			}
			continue
		}

		headers := http.Header{}
		if cfg.Token != "" {
			headers.Set("Authorization", "Bearer "+cfg.Token)
		}

		dialer := websocket.Dialer{
			HandshakeTimeout: 12 * time.Second,
		}
		ws, _, err := dialer.Dial(wsURL, headers)
		if err != nil {
			c.setError(err.Error())
			if !onBackup && cfg.BackupServerURL != "" {
				primaryFails++
				log.Printf("hqclient: connect to primary %s failed (%d/%d): %v",
					cfg.ServerURL, primaryFails, c.primaryFailThreshold, err)
				if primaryFails >= c.primaryFailThreshold {
					c.mu.Lock()
					c.usingBackup = true
					c.mu.Unlock()
					primaryFails = 0
					lastPrimaryProbe = time.Now()
					log.Printf("hqclient: primary %s failed %d consecutive times; failing over to backup %s",
						cfg.ServerURL, c.primaryFailThreshold, cfg.BackupServerURL)
					if c.onNotify != nil {
						c.onNotify("Primary unreachable — switched to backup: " + cfg.BackupServerURL)
					}
					continue
				}
				stopped, woken := c.waitOrWake(c.primaryRetryInterval)
				if stopped {
					return
				}
				if woken {
					primaryFails = 0
				}
				continue
			}

			if onBackup {
				log.Printf("hqclient: connect to backup %s failed: %v", activeURL, err)
				if time.Since(lastPrimaryProbe) >= c.primaryProbeInterval {
					lastPrimaryProbe = time.Now()
					if pErr := probeHQNodeHealth(cfg.ServerURL, cfg.Token); pErr == nil {
						log.Printf("hqclient: primary %s recovered; switching back from backup", cfg.ServerURL)
						c.mu.Lock()
						c.usingBackup = false
						c.mu.Unlock()
						primaryFails = 0
						continue
					}
				}
				stopped, woken := c.waitOrWake(c.backupRetryInterval)
				if stopped {
					return
				}
				if woken {
					primaryFails = 0
				}
				continue
			}

			log.Printf("hqclient: connect to %s failed: %v", activeURL, err)
			stopped, woken := c.waitOrWake(backoff)
			if stopped {
				return
			}
			if woken {
				backoff = 2 * time.Second
			} else if backoff < 20*time.Second {
				backoff += 3 * time.Second
			}
			continue
		}

		backoff = 2 * time.Second
		if !onBackup {
			primaryFails = 0
		} else {
			lastPrimaryProbe = time.Now()
		}
		c.mu.Lock()
		c.ws = ws
		c.connected = true
		c.lastErr = ""
		c.mu.Unlock()
		role := "primary"
		if onBackup {
			role = "backup"
		}
		log.Printf("hqclient: connected to %s (%s)", activeURL, role)
		if c.onNotify != nil {
			c.onNotify(fmt.Sprintf("Connected to HQNode (%s): %s", role, activeURL))
		}
		go c.SyncCatalog()

		var stopProbe chan struct{}
		if onBackup {
			stopProbe = make(chan struct{})
			go c.probePrimaryLoop(stopProbe, ws, cfg.ServerURL, cfg.Token)
		}

		c.serveConn(ws)

		if stopProbe != nil {
			close(stopProbe)
		}

		c.mu.Lock()
		if c.ws == ws {
			c.ws = nil
			c.connected = false
		}
		failbackNow := c.failbackNow
		c.failbackNow = false
		c.mu.Unlock()
		_ = ws.Close()
		if failbackNow {
			log.Printf("hqclient: switching immediately back to primary %s", cfg.ServerURL)
			primaryFails = 0
			continue
		}
		log.Printf("hqclient: disconnected from %s (%s); will reconnect", activeURL, role)

		stopped, _ := c.waitOrWake(backoff)
		if stopped {
			return
		}
	}
}

func (c *Client) probePrimaryLoop(stopProbe <-chan struct{}, ws *websocket.Conn, primaryURL, token string) {
	ticker := time.NewTicker(c.primaryProbeInterval)
	defer ticker.Stop()
	for {
		select {
		case <-c.stopCh:
			return
		case <-stopProbe:
			return
		case <-ticker.C:
			if err := probeHQNodeHealth(primaryURL, token); err == nil {
				log.Printf("hqclient: primary %s recovered during %s probe; failing back immediately",
					primaryURL, c.primaryProbeInterval)
				c.mu.Lock()
				c.usingBackup = false
				c.failbackNow = true
				c.mu.Unlock()
				_ = ws.Close()
				return
			} else {
				log.Printf("hqclient: primary %s still down during %s probe: %v",
					primaryURL, c.primaryProbeInterval, err)
			}
		}
	}
}

func (c *Client) setError(msg string) {
	c.mu.Lock()
	c.lastErr = msg
	c.mu.Unlock()
}

func (c *Client) serveConn(ws *websocket.Conn) {
	stopTick := make(chan struct{})
	defer close(stopTick)

	c.pushState()

	go func() {
		pingTick := time.NewTicker(15 * time.Second)
		stateTick := time.NewTicker(1 * time.Second)
		defer pingTick.Stop()
		defer stateTick.Stop()
		for {
			select {
			case <-stopTick:
				return
			case <-pingTick.C:
				_ = c.sendJSON(map[string]any{"type": "ping"})
			case <-stateTick.C:
				c.pushState()
			}
		}
	}()

	for {
		_, raw, err := ws.ReadMessage()
		if err != nil {
			return
		}
		c.handleCommand(raw)
	}
}

func (c *Client) handleCommand(raw []byte) {
	var cmd struct {
		Type      string `json:"type"`
		TrackID   string `json:"track_id"`
		Title     string `json:"title"`
		Artist    string `json:"artist"`
		Album     string `json:"album"`
		Duration  int    `json:"duration"`
		Position  int    `json:"position"`
		Volume    int    `json:"volume"`
		Quality   string `json:"quality"`
		StreamURL string `json:"stream_url"`
	}
	if json.Unmarshal(raw, &cmd) != nil {
		return
	}

	switch cmd.Type {
	case "pong":
		return

	case "play":
		c.startPlayback(cmd.TrackID, cmd.Title, cmd.Artist, cmd.Album, cmd.Duration, cmd.StreamURL, cmd.Position)

	case "seek":
		c.mu.Lock()
		tid := c.trackID
		title := c.title
		artist := c.artist
		album := c.album
		dur := c.duration
		sp := c.streamPath
		if cmd.TrackID != "" {
			tid = cmd.TrackID
		}
		if cmd.StreamURL != "" {
			sp = cmd.StreamURL
		}
		c.mu.Unlock()
		if tid != "" && sp != "" {
			c.startPlayback(tid, title, artist, album, dur, sp, cmd.Position)
		}

	case "pause":
		c.mu.Lock()
		c.playGen++
		if c.playStatus == "playing" {
			c.basePos += c.ep.ElapsedSec()
		}
		c.playStatus = "paused"
		c.mu.Unlock()
		c.ep.Stop()
		c.pushState()

	case "resume":
		c.mu.Lock()
		tid := c.trackID
		title := c.title
		artist := c.artist
		album := c.album
		dur := c.duration
		sp := c.streamPath
		pos := c.basePos
		c.mu.Unlock()
		if tid != "" && sp != "" {
			c.startPlayback(tid, title, artist, album, dur, sp, pos)
		}

	case "stop":
		c.mu.Lock()
		c.playGen++
		c.playStatus = "idle"
		c.basePos = 0
		c.mu.Unlock()
		c.ep.Stop()
		c.pushState()

	case "set_volume":
		c.ep.SetVolume(cmd.Volume)
		c.pushState()

	case "set_quality":
		prevMode := c.ep.QualityMode()
		newMode := c.ep.SetQualityMode(cmd.Quality)
		if newMode == prevMode {
			c.pushState()
			return
		}
		c.mu.Lock()
		wasPlaying := c.playStatus == "playing"
		tid := c.trackID
		title := c.title
		artist := c.artist
		album := c.album
		dur := c.duration
		sp := c.streamPath
		pos := c.basePos
		if wasPlaying {
			pos += c.ep.ElapsedSec()
		}
		c.mu.Unlock()
		if wasPlaying && tid != "" && sp != "" {
			c.startPlayback(tid, title, artist, album, dur, sp, pos)
		} else {
			c.pushState()
		}
	}
}

func isA2DPUnavailableErr(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "no a2dp audio device connected")
}

func (c *Client) startPlayback(trackID, title, artist, album string, duration int, streamPath string, startSec int) {
	if startSec < 0 {
		startSec = 0
	}
	c.mu.Lock()
	c.playGen++
	myGen := c.playGen
	c.trackID = trackID
	c.title = title
	c.artist = artist
	c.album = album
	c.duration = duration
	c.streamPath = streamPath
	c.basePos = startSec
	c.playStatus = "playing"
	c.lastErr = ""
	cfg := c.cfg
	cfg.ServerURL = c.activeServerURLLocked()
	c.mu.Unlock()

	fullURL := resolveStreamURL(cfg.ServerURL, streamPath, startSec)
	log.Printf("hqclient: playing %q (%s) from %ds", title, trackID, startSec)
	c.pushState()

	go func() {
		const maxAttempts = 3
		const maxBackpressureSwitches = 2
		var completed bool
		var err error
		curStartSec := startSec
		curURL := fullURL
		backpressureSwitches := 0
		for attempt := 1; attempt <= maxAttempts; {
			completed, err = c.ep.PlayHTTPStream(curURL, cfg.Token)
			c.mu.Lock()
			stillMine := c.playGen == myGen
			c.mu.Unlock()
			if !stillMine {
				return
			}
			if err == nil || isA2DPUnavailableErr(err) {
				break
			}
			if errors.Is(err, a2dp.ErrBTBackpressure) && backpressureSwitches < maxBackpressureSwitches {
				backpressureSwitches++
				resumeSec := curStartSec + c.ep.ElapsedSec()
				curStartSec = resumeSec
				curURL = resolveStreamURL(cfg.ServerURL, streamPath, resumeSec)
				c.mu.Lock()
				if c.playGen == myGen {
					c.basePos = resumeSec
				}
				c.mu.Unlock()
				log.Printf("hqclient: BT congestion on %s at %ds; seamlessly resuming at lower SBC tier (%d/%d)",
					trackID, resumeSec, backpressureSwitches, maxBackpressureSwitches)
				continue
			}
			log.Printf("hqclient: playback attempt %d/%d failed for %s: %v", attempt, maxAttempts, trackID, err)
			if attempt < maxAttempts {
				time.Sleep(1500 * time.Millisecond)
			}
			attempt++
		}

		c.mu.Lock()
		stillMine := c.playGen == myGen
		if stillMine {
			if err != nil {
				c.playStatus = "paused"
				c.lastErr = err.Error()
			} else if completed {
				c.playStatus = "idle"
				c.basePos = 0
			}
		}
		c.mu.Unlock()

		if !stillMine {
			return
		}
		if err != nil {
			if isA2DPUnavailableErr(err) {
				log.Printf("hqclient: A2DP not connected for %s; pausing without skipping", trackID)
				_ = c.sendJSON(map[string]any{
					"type":     "error",
					"track_id": trackID,
					"message":  err.Error(),
					"skip":     false,
				})
				c.pushState()
				return
			}
			log.Printf("hqclient: playback failed after %d attempts for %s: %v; requesting next track", maxAttempts, trackID, err)
			_ = c.sendJSON(map[string]any{
				"type":     "error",
				"track_id": trackID,
				"message":  fmt.Sprintf("%v (retried %dx, skipping)", err, maxAttempts),
				"skip":     true,
			})
			c.pushState()
			return
		}
		if completed {
			log.Printf("hqclient: track ended %s; notifying server", trackID)
			_ = c.sendJSON(map[string]any{
				"type":     "track_ended",
				"track_id": trackID,
			})
			c.pushState()
		}
	}()
}

// OnBluetoothConnected auto-plays YouTube Music Home recommendations when the car A2DP link connects,
// unless something is already playing.
func (c *Client) OnBluetoothConnected(mac string) {
	c.mu.Lock()
	if strings.Contains(strings.ToLower(c.lastErr), "a2dp") {
		c.lastErr = ""
	}
	if c.autoPlayRun {
		c.mu.Unlock()
		return
	}
	c.autoPlayRun = true
	c.mu.Unlock()
	c.pushState()
	defer func() {
		c.mu.Lock()
		c.autoPlayRun = false
		c.mu.Unlock()
	}()

	// Wait briefly for car A2DP sink to settle, and wait up to 25s for HQNode WebSocket if booting.
	time.Sleep(1500 * time.Millisecond)
	deadline := time.Now().Add(25 * time.Second)
	for time.Now().Before(deadline) {
		if !c.ep.Status().Connected {
			return
		}
		c.mu.Lock()
		wsReady := c.connected && c.cfg.ServerURL != ""
		playing := c.playStatus == "playing"
		c.mu.Unlock()
		if playing || c.ep.Status().Streaming {
			log.Printf("hqclient: bluetooth connected (%s), already playing — skipping auto-play Home", mac)
			return
		}
		if wsReady {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}

	c.mu.Lock()
	cfg := c.cfg
	cfg.ServerURL = c.activeServerURLLocked()
	wsReady := c.connected && cfg.ServerURL != ""
	playing := c.playStatus == "playing"
	localTrackID := c.trackID
	localPos := c.basePos
	c.mu.Unlock()
	if !wsReady || !c.ep.Status().Connected || playing || c.ep.Status().Streaming {
		return
	}

	// First try to resume HQNode's previous queue, track, and playback position.
	if c.resumePreviousQueue(cfg, mac, localTrackID, localPos) {
		return
	}

	log.Printf("hqclient: bluetooth connected (%s) with empty queue — auto-playing Home recommendations", mac)
	c.openCatalogEntry(cfg, catalogEntry{Kind: "home", ID: "", Title: "Home"}, false)
}

func (c *Client) resumePreviousQueue(cfg Config, mac, localTrackID string, localPos int) bool {
	endpoint := strings.TrimRight(cfg.ServerURL, "/") + "/api/state"
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return false
	}
	if cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.Token)
	}
	hc := &http.Client{Timeout: 10 * time.Second}
	resp, err := hc.Do(req)
	if err != nil {
		log.Printf("hqclient: resumePreviousQueue /api/state failed: %v", err)
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return false
	}
	var st struct {
		Queue []struct {
			ID     string `json:"id"`
			Title  string `json:"title"`
			Artist string `json:"artist"`
		} `json:"queue"`
		Index    int `json:"index"`
		Position int `json:"position"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil || len(st.Queue) == 0 {
		return false
	}

	idx := st.Index
	if idx < 0 || idx >= len(st.Queue) {
		idx = 0
	}
	pos := st.Position
	if pos < 0 {
		pos = 0
	}
	if localTrackID != "" && localTrackID == st.Queue[idx].ID && localPos > pos {
		pos = localPos
	}

	// Restore previous queue into Car Calls (och.vcf) as well.
	var callItems []phone.Contact
	for i, t := range st.Queue {
		if i >= 998 {
			break
		}
		callItems = append(callItems, phone.Contact{
			Name:   formatCallTrackLabel(i, t.Title, t.Artist),
			Number: fmt.Sprintf("%d", 5001+i),
		})
	}
	c.mu.Lock()
	c.callCount = len(callItems)
	c.mu.Unlock()
	c.saveCachedCalls(callItems)
	if c.pbap != nil {
		c.pbap.SetRecentCalls(callItems)
	}

	log.Printf("hqclient: bluetooth connected (%s) — resuming previous queue (%d tracks, index=%d %q, pos=%ds)",
		mac, len(st.Queue), idx, st.Queue[idx].Title, pos)
	_ = c.postJSON(cfg, "/api/player/target", map[string]any{"target": cfg.DeviceID}, nil)
	if err := c.postJSON(cfg, "/api/player/play", map[string]any{"index": idx, "position": pos}, nil); err != nil {
		log.Printf("hqclient: resumePreviousQueue /api/player/play failed: %v", err)
		return false
	}
	return true
}

// OnBluetoothDisconnected stops active playback when car Bluetooth drops.
func (c *Client) OnBluetoothDisconnected() {
	c.PausePlayback()
}

// PausePlayback pauses any active A2DP stream (e.g. when starting a Gemini voice call).
func (c *Client) PausePlayback() {
	c.mu.Lock()
	wasPlaying := c.playStatus == "playing"
	if wasPlaying {
		c.playGen++
		c.basePos += c.ep.ElapsedSec()
		c.playStatus = "paused"
	}
	c.mu.Unlock()
	if wasPlaying {
		c.ep.Stop()
		c.pushState()
	}
}

// GeminiWSInfo builds the HQNode /ws/gemini WebSocket URL and auth token.
func (c *Client) GeminiWSInfo() (string, string, error) {
	cfg := c.activeConfig()
	if cfg.ServerURL == "" {
		return "", "", fmt.Errorf("HQNode server URL not configured")
	}
	u, err := url.Parse(cfg.ServerURL)
	if err != nil {
		return "", "", err
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/ws/gemini"
	q := u.Query()
	if cfg.Token != "" {
		q.Set("token", cfg.Token)
	}
	u.RawQuery = q.Encode()
	return u.String(), cfg.Token, nil
}

// SyncCatalog pulls YouTube Music Playlists, Albums, and Artists from HQNode
// and populates them into F50's Bluetooth PBAP Contacts (pb.vcf).
func (c *Client) SyncCatalog() {
	c.SyncCatalogMode("library")
}

// SyncCatalogMode switches F50's PBAP Contacts to the requested mode ("home", "explore", "library", or "youtube").
func (c *Client) SyncCatalogMode(mode string) {
	if c.pbap == nil {
		return
	}
	for attempt := 1; attempt <= 3; attempt++ {
		if c.syncCatalogOnce(mode) {
			return
		}
		if attempt < 3 {
			time.Sleep(5 * time.Second)
		}
	}
}

func (c *Client) syncCatalogOnce(mode string) bool {
	cfg := c.activeConfig()
	if cfg.ServerURL == "" {
		return true
	}

	endpoint := strings.TrimRight(cfg.ServerURL, "/") + "/api/device/catalog"
	if mode != "" && mode != "library" {
		endpoint += "?mode=" + url.QueryEscape(mode)
	}
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return false
	}
	if cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.Token)
	}
	hc := &http.Client{Timeout: 35 * time.Second}
	resp, err := hc.Do(req)
	if err != nil {
		log.Printf("hqclient: SyncCatalog request failed: %v", err)
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		log.Printf("hqclient: SyncCatalog HTTP %d", resp.StatusCode)
		return false
	}

	var data struct {
		Playlists    []catalogPlaylistItem `json:"playlists"`
		Albums       []catalogAlbumItem    `json:"albums"`
		Artists      []catalogArtistItem   `json:"artists"`
		YTPlaylists  []catalogPlaylistItem `json:"yt_playlists"`
		ResumeGroups []catalogPlaylistItem `json:"resume_groups"`
		PlaylistKind string                `json:"playlist_kind"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		log.Printf("hqclient: SyncCatalog decode error: %v", err)
		return false
	}

	ytPls := data.YTPlaylists
	resumeGroups := data.ResumeGroups
	pls := data.Playlists
	if data.PlaylistKind == "yt_playlist" || mode == "youtube" {
		ytPls = append(ytPls, pls...)
		pls = nil
	} else if data.PlaylistKind == "resume_group" || mode == "resume" {
		resumeGroups = append(resumeGroups, pls...)
		pls = nil
	}
	newMap, contacts := buildStableCatalogWithResume(pls, data.Albums, data.Artists, ytPls, resumeGroups, c.snapshotCatalog())

	if len(contacts) == 0 {
		log.Printf("hqclient: SyncCatalog returned 0 items; keeping existing PBAP contacts")
		return false
	}

	c.mu.Lock()
	c.catalog = newMap
	c.mu.Unlock()
	c.saveCachedCatalog(newMap, contacts)
	c.pbap.SetContacts(contacts)
	log.Printf("hqclient: synced catalog to PBAP Contacts (playlists=%d albums=%d artists=%d yt_playlists=%d resume_groups=%d, total_map=%d)",
		len(pls), len(data.Albums), len(data.Artists), len(ytPls), len(resumeGroups), len(newMap))
	return true
}

// loadYouTubePlaylistsIntoCalls fetches the user's YouTube playlists from HQNode,
// registers their 6xxxxxx numbers in c.catalog, and populates Car Calls (och.vcf)
// so Tesla immediately displays all YouTube playlists after dialing D YouTube (1014).
func (c *Client) loadYouTubePlaylistsIntoCalls(cfg Config) {
	endpoint := strings.TrimRight(cfg.ServerURL, "/") + "/api/device/catalog?mode=youtube"
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return
	}
	if cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.Token)
	}
	hc := &http.Client{Timeout: 25 * time.Second}
	resp, err := hc.Do(req)
	if err != nil {
		log.Printf("hqclient: loadYouTubePlaylistsIntoCalls request failed: %v", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		log.Printf("hqclient: loadYouTubePlaylistsIntoCalls HTTP %d", resp.StatusCode)
		return
	}
	var data struct {
		Playlists []catalogPlaylistItem `json:"playlists"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		log.Printf("hqclient: loadYouTubePlaylistsIntoCalls decode error: %v", err)
		return
	}
	newMap, ytContacts := buildStableCatalogFull(nil, nil, nil, data.Playlists, c.snapshotCatalog())
	if len(ytContacts) == 0 {
		return
	}
	c.mu.Lock()
	c.catalog = newMap
	c.mu.Unlock()

	callItems := make([]phone.Contact, 0, len(ytContacts))
	for i, ct := range ytContacts {
		if i >= 99 {
			break
		}
		title := strings.TrimPrefix(ct.Name, "Y ")
		callItems = append(callItems, phone.Contact{
			Name:   fmt.Sprintf("%02d %s", i+1, title),
			Number: ct.Number,
		})
	}
	c.mu.Lock()
	c.callCount = len(callItems)
	c.mu.Unlock()
	c.saveCachedCalls(callItems)
	if c.pbap != nil {
		c.pbap.SetRecentCalls(callItems)
	}
	if c.onNotify != nil {
		c.onNotify(fmt.Sprintf("Loaded %d YouTube playlists into Car Calls", len(callItems)))
	}
	log.Printf("hqclient: loaded %d YouTube playlists into Car Calls (och.vcf)", len(callItems))
}

type catalogPlaylistItem struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

type catalogAlbumItem struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Artist string `json:"artist"`
}

type catalogArtistItem struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func (c *Client) snapshotCatalog() map[string]catalogEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]catalogEntry, len(c.catalog))
	for k, v := range c.catalog {
		out[k] = v
	}
	return out
}

func canonicalCatalogID(kind, id string) string {
	id = strings.TrimSpace(id)
	if kind == "artist" {
		id = strings.TrimPrefix(id, "MPLA")
	}
	return id
}

func stableCatalogNumber(kind, canonID string, used map[string]bool) string {
	prefix := "2"
	switch kind {
	case "album":
		prefix = "3"
	case "artist":
		prefix = "4"
	case "yt_playlist":
		prefix = "6"
	case "resume_group":
		prefix = "7"
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(kind))
	_, _ = h.Write([]byte(":"))
	_, _ = h.Write([]byte(canonID))
	slot := h.Sum32() % 1000000
	for i := uint32(0); i < 1000000; i++ {
		num := fmt.Sprintf("%s%06d", prefix, (slot+i)%1000000)
		if !used[num] {
			used[num] = true
			return num
		}
	}
	return fmt.Sprintf("%s%06d", prefix, slot)
}

// buildStableCatalog assigns deterministic 7-digit phone numbers (2xxxxxx/3xxxxxx/4xxxxxx/6xxxxxx)
// derived from each item's canonical YouTube/YouTube Music ID so that PBAP contact numbers never shift
// when the server changes list order or adds/removes items. Existing lookup mappings in prev
// are preserved for items temporarily absent from the latest catalog response.
func buildStableCatalog(
	playlists []catalogPlaylistItem,
	albums []catalogAlbumItem,
	artists []catalogArtistItem,
	prev map[string]catalogEntry,
) (map[string]catalogEntry, []phone.Contact) {
	return buildStableCatalogFull(playlists, albums, artists, nil, prev)
}

func buildStableCatalogFull(
	playlists []catalogPlaylistItem,
	albums []catalogAlbumItem,
	artists []catalogArtistItem,
	ytPlaylists []catalogPlaylistItem,
	prev map[string]catalogEntry,
) (map[string]catalogEntry, []phone.Contact) {
	return buildStableCatalogWithResume(playlists, albums, artists, ytPlaylists, nil, prev)
}

func buildStableCatalogWithResume(
	playlists []catalogPlaylistItem,
	albums []catalogAlbumItem,
	artists []catalogArtistItem,
	ytPlaylists []catalogPlaylistItem,
	resumeGroups []catalogPlaylistItem,
	prev map[string]catalogEntry,
) (map[string]catalogEntry, []phone.Contact) {
	type item struct {
		kind    string
		canonID string
		title   string
		label   string
	}

	seen := map[string]bool{}
	var items []item

	addItems := func(kind, prefixLabel string, raw []struct{ id, title string }) {
		count := 0
		for _, r := range raw {
			if count >= 99 {
				break
			}
			canon := canonicalCatalogID(kind, r.id)
			if canon == "" {
				continue
			}
			key := kind + ":" + canon
			if seen[key] {
				continue
			}
			seen[key] = true
			items = append(items, item{
				kind:    kind,
				canonID: canon,
				title:   r.title,
				label:   prefixLabel + r.title,
			})
			count++
		}
	}

	rawPl := make([]struct{ id, title string }, len(playlists))
	for i, p := range playlists {
		rawPl[i] = struct{ id, title string }{id: p.ID, title: p.Title}
	}
	rawAl := make([]struct{ id, title string }, len(albums))
	for i, a := range albums {
		rawAl[i] = struct{ id, title string }{id: a.ID, title: a.Title}
	}
	rawAr := make([]struct{ id, title string }, len(artists))
	for i, ar := range artists {
		rawAr[i] = struct{ id, title string }{id: ar.ID, title: ar.Name}
	}

	rawYT := make([]struct{ id, title string }, len(ytPlaylists))
	for i, p := range ytPlaylists {
		rawYT[i] = struct{ id, title string }{id: p.ID, title: p.Title}
	}
	rawResume := make([]struct{ id, title string }, len(resumeGroups))
	for i, g := range resumeGroups {
		rawResume[i] = struct{ id, title string }{id: g.ID, title: g.Title}
	}

	addItems("playlist", "P ", rawPl)
	addItems("album", "M ", rawAl)
	addItems("artist", "S ", rawAr)
	addItems("yt_playlist", "Y ", rawYT)
	addItems("resume_group", "R ", rawResume)

	// Assign numbers in canonical (kind, canonID) order so even hash-collision probing is order-independent.
	order := make([]int, len(items))
	for i := range items {
		order[i] = i
	}
	sort.Slice(order, func(i, j int) bool {
		a, b := items[order[i]], items[order[j]]
		if a.kind != b.kind {
			return a.kind < b.kind
		}
		return a.canonID < b.canonID
	})

	newMap := make(map[string]catalogEntry, len(items)+len(prev))
	for k, v := range prev {
		newMap[k] = v
	}

	used := make(map[string]bool, len(items))
	assigned := make([]string, len(items))
	for _, idx := range order {
		it := items[idx]
		num := stableCatalogNumber(it.kind, it.canonID, used)
		assigned[idx] = num
		newMap[num] = catalogEntry{
			Kind:  it.kind,
			ID:    it.canonID,
			Title: it.title,
		}
	}

	contacts := make([]phone.Contact, 0, len(items))
	for i, it := range items {
		contacts = append(contacts, phone.Contact{
			Name:   it.label,
			Number: assigned[i],
		})
	}
	return newMap, contacts
}

// HandleDial processes car HFP dials for catalog items (2xxx/3xxx/4xxx -> open & update Calls list)
// and track entries (5xxx -> play specific track from the opened album/playlist).
// Returns true if the number was handled by HQNode.
func (c *Client) HandleDial(number string) bool {
	c.mu.Lock()
	cfg := c.cfg
	cfg.ServerURL = c.activeServerURLLocked()
	entry, isCatalog := c.catalog[number]
	callCount := c.callCount
	c.mu.Unlock()

	if cfg.ServerURL == "" {
		return false
	}

	// 1016=Resume Listening (https://cv.11100.top/listening): resume last chapter/position & load all 120 chapters into Car Calls (och.vcf)
	if number == "1016" {
		c.openCatalogEntry(cfg, catalogEntry{Kind: "resume", ID: "", Title: "Resume Listening"}, true)
		return true
	}

	// 1015=YouTube Home: load YouTube Home feed videos into queue & Car Calls (och.vcf) and play
	if number == "1015" {
		c.openCatalogEntry(cfg, catalogEntry{Kind: "yt_home", ID: "", Title: "YouTube Home"}, true)
		return true
	}

	// 1014=YouTube Playlists: populate Car Calls (och.vcf) immediately with all YouTube playlists
	// (Tesla only auto-refreshes Calls/och.vcf after a dial, not Contacts/pb.vcf).
	if number == "1014" {
		c.loadYouTubePlaylistsIntoCalls(cfg)
		return true
	}

	// 1011=Home, 1012=Explore, 1013=Library: quick mode switch at top of Contacts
	if mode, ok := map[string]string{
		"1011": "home",
		"1012": "explore",
		"1013": "library",
	}[number]; ok {
		entry = catalogEntry{Kind: mode, ID: "", Title: strings.ToUpper(mode[:1]) + mode[1:]}
		isCatalog = true
		go c.SyncCatalogMode(mode)
	}

	// 1011-1014 / 2xxxxxx-4xxxxxx,6xxxxxx: Open home/explore/library/youtube/playlist/album/artist -> start playing & populate Calls (och.vcf)
	if isCatalog {
		c.openCatalogEntry(cfg, entry, true)
		return true
	}

	// 5xxx: Dialed a track from the Car Calls (och.vcf) list -> jump straight to that track
	if strings.HasPrefix(number, "5") && len(number) == 4 {
		n, err := strconv.Atoi(number)
		if err == nil && n >= 5001 && (callCount == 0 || n-5001 < callCount) {
			var prevSeq uint64
			if c.ep != nil {
				prevSeq = c.ep.PlaybackSeq()
			}
			idx := n - 5001
			log.Printf("hqclient: dial %s -> playing track index %d", number, idx)
			c.postJSON(cfg, "/api/player/target", map[string]any{"target": cfg.DeviceID}, nil)
			if err := c.postJSON(cfg, "/api/player/play", map[string]any{"index": idx, "position": 0}, nil); err == nil && c.ep != nil {
				c.ep.WaitNextPlaybackStart(prevSeq, 15*time.Second)
			}
			return true
		}
	}

	return false
}

func (c *Client) openCatalogEntry(cfg Config, entry catalogEntry, waitStart bool) {
	var prevSeq uint64
	if c.ep != nil {
		prevSeq = c.ep.PlaybackSeq()
	}
	log.Printf("hqclient: opening %s %q (%s)", entry.Kind, entry.Title, entry.ID)
	c.postJSON(cfg, "/api/player/target", map[string]any{"target": cfg.DeviceID}, nil)

	var openResp struct {
		Title  string `json:"title"`
		Tracks []struct {
			ID     string `json:"id"`
			Title  string `json:"title"`
			Artist string `json:"artist"`
		} `json:"tracks"`
	}
	if err := c.postJSON(cfg, "/api/device/open", map[string]any{
		"kind": entry.Kind,
		"id":   entry.ID,
	}, &openResp); err != nil {
		log.Printf("hqclient: open %s (%s) failed: %v", entry.Kind, entry.ID, err)
		return
	}

	var callItems []phone.Contact
	for i, t := range openResp.Tracks {
		if i >= 998 {
			break
		}
		callItems = append(callItems, phone.Contact{
			Name:   formatCallTrackLabel(i, t.Title, t.Artist),
			Number: fmt.Sprintf("%d", 5001+i),
		})
	}
	c.mu.Lock()
	c.callCount = len(callItems)
	c.mu.Unlock()
	c.saveCachedCalls(callItems)
	if c.pbap != nil {
		c.pbap.SetRecentCalls(callItems)
	}
	if c.onNotify != nil {
		c.onNotify(fmt.Sprintf("Loaded %q (%d tracks) into Car Calls", entry.Title, len(callItems)))
	}
	if waitStart && len(callItems) > 0 && c.ep != nil {
		c.ep.WaitNextPlaybackStart(prevSeq, 15*time.Second)
	}
}

func hasLeadingNumberPrefix(title string) bool {
	j := 0
	for j < len(title) && title[j] >= '0' && title[j] <= '9' {
		j++
	}
	return j > 0 && j+1 < len(title) && title[j] == '.' && title[j+1] == ' '
}

func formatCallTrackLabel(index int, title, artist string) string {
	title = strings.TrimSpace(title)
	var label string
	if hasLeadingNumberPrefix(title) {
		label = title
	} else {
		label = fmt.Sprintf("%02d %s", index+1, title)
	}
	if artist != "" {
		label += " - " + artist
	}
	return label
}

func (c *Client) postJSON(cfg Config, path string, body any, out any) error {
	b, _ := json.Marshal(body)
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(cfg.ServerURL, "/")+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.Token)
	}
	hc := &http.Client{Timeout: 25 * time.Second}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

func buildWSURL(cfg Config) (string, error) {
	u, err := url.Parse(cfg.ServerURL)
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("unsupported scheme %q", u.Scheme)
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/ws/device"
	q := u.Query()
	q.Set("id", cfg.DeviceID)
	q.Set("name", cfg.DeviceName)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func resolveStreamURL(serverURL, streamPath string, startSec int) string {
	base := streamPath
	if !strings.HasPrefix(streamPath, "http://") && !strings.HasPrefix(streamPath, "https://") {
		base = strings.TrimRight(serverURL, "/") + "/" + strings.TrimLeft(streamPath, "/")
	}
	if startSec > 0 {
		sep := "?"
		if strings.Contains(base, "?") {
			sep = "&"
		}
		base += fmt.Sprintf("%sstart=%d", sep, startSec)
	}
	return base
}
