package hqclient

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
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
)

type Config struct {
	Enabled    bool   `json:"enabled"`
	ServerURL  string `json:"server_url"`
	Token      string `json:"token"`
	DeviceID   string `json:"device_id"`
	DeviceName string `json:"device_name"`
}

type Status struct {
	Enabled    bool   `json:"enabled"`
	ServerURL  string `json:"server_url"`
	HasToken   bool   `json:"has_token"`
	DeviceName string `json:"device_name"`
	Connected  bool   `json:"connected"`
	PlayStatus string `json:"play_status"` // idle, playing, paused, buffering
	TrackID    string `json:"track_id,omitempty"`
	Title      string `json:"title,omitempty"`
	Artist     string `json:"artist,omitempty"`
	Position   int    `json:"position"`
	LastError  string `json:"last_error,omitempty"`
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

	mu         sync.Mutex
	cfg        Config
	ws         *websocket.Conn
	wmu        sync.Mutex
	connected  bool
	playStatus string
	trackID    string
	title      string
	artist     string
	album      string
	duration   int
	streamPath string
	basePos    int
	playGen    uint64
	lastErr    string
	catalog    map[string]catalogEntry
	callCount  int

	reconnectCh chan struct{}
}

func NewClient(ep *a2dp.Endpoint, pbap *phone.PBAPServer, getNetMode func() string, onNotify func(string)) *Client {
	c := &Client{
		ep:          ep,
		pbap:        pbap,
		getNetMode:  getNetMode,
		onNotify:    onNotify,
		playStatus:  "idle",
		catalog:     map[string]catalogEntry{},
		reconnectCh: make(chan struct{}, 1),
		cfg: Config{
			DeviceID:   "f50",
			DeviceName: "F50-Audio",
		},
	}
	c.avrcp = a2dp.NewAVRCPPlayer(c.SendRemoteControl)
	c.loadConfig()
	c.loadCachedCatalog()
	c.loadCachedCalls()
	go c.runLoop()
	return c
}

type cachedCatalog struct {
	Map      map[string]catalogEntry `json:"map"`
	Contacts []phone.Contact         `json:"contacts"`
}

func (c *Client) loadCachedCatalog() {
	b, err := os.ReadFile(CatalogCacheFile)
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
	if len(contacts) == 0 {
		return
	}
	_ = os.MkdirAll(filepath.Dir(CatalogCacheFile), 0755)
	if b, err := json.Marshal(cachedCatalog{Map: m, Contacts: contacts}); err == nil {
		_ = os.WriteFile(CatalogCacheFile, b, 0644)
	}
}

func (c *Client) loadCachedCalls() {
	b, err := os.ReadFile(CallsCacheFile)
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
	_ = os.MkdirAll(filepath.Dir(CallsCacheFile), 0755)
	if b, err := json.Marshal(items); err == nil {
		_ = os.WriteFile(CallsCacheFile, b, 0644)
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
	cfg.Token = strings.TrimSpace(cfg.Token)
	if cfg.DeviceID == "" {
		cfg.DeviceID = "f50"
	}
	if cfg.DeviceName == "" {
		cfg.DeviceName = "F50-Audio"
	}
	// Preserve existing token if UI left password box empty while keeping same server
	c.mu.Lock()
	if cfg.Token == "" && c.cfg.Token != "" && cfg.ServerURL == c.cfg.ServerURL {
		cfg.Token = c.cfg.Token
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
	if c.playStatus == "playing" {
		pos += c.ep.ElapsedSec()
	}
	return Status{
		Enabled:    c.cfg.Enabled,
		ServerURL:  c.cfg.ServerURL,
		HasToken:   c.cfg.Token != "",
		DeviceName: c.cfg.DeviceName,
		Connected:  c.connected,
		PlayStatus: c.playStatus,
		TrackID:    c.trackID,
		Title:      c.title,
		Artist:     c.artist,
		Position:   pos,
		LastError:  c.lastErr,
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
	epSt := c.ep.Status()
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
	pos := c.basePos
	if status == "playing" {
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

	_ = c.sendJSON(map[string]any{
		"type":         "state",
		"status":       status,
		"track_id":     trackID,
		"position":     pos,
		"volume":       epSt.Volume,
		"bt_connected": epSt.Connected,
		"a2dp_ready":   epSt.Connected,
		"net_mode":     netMode,
	})
}

func (c *Client) runLoop() {
	backoff := 2 * time.Second
	for {
		c.mu.Lock()
		cfg := c.cfg
		c.mu.Unlock()

		if !cfg.Enabled || cfg.ServerURL == "" {
			c.mu.Lock()
			c.connected = false
			c.lastErr = ""
			c.mu.Unlock()
			select {
			case <-c.reconnectCh:
			case <-time.After(5 * time.Second):
			}
			continue
		}

		wsURL, err := buildWSURL(cfg)
		if err != nil {
			c.setError("invalid server URL: " + err.Error())
			select {
			case <-c.reconnectCh:
			case <-time.After(10 * time.Second):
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
			log.Printf("hqclient: connect to %s failed: %v", cfg.ServerURL, err)
			select {
			case <-c.reconnectCh:
				backoff = 2 * time.Second
			case <-time.After(backoff):
				if backoff < 20*time.Second {
					backoff += 3 * time.Second
				}
			}
			continue
		}

		backoff = 2 * time.Second
		c.mu.Lock()
		c.ws = ws
		c.connected = true
		c.lastErr = ""
		c.mu.Unlock()
		log.Printf("hqclient: connected to %s", cfg.ServerURL)
		if c.onNotify != nil {
			c.onNotify("Connected to HQNode: " + cfg.ServerURL)
		}
		go c.SyncCatalog()

		c.serveConn(ws)

		c.mu.Lock()
		if c.ws == ws {
			c.ws = nil
			c.connected = false
		}
		c.mu.Unlock()
		_ = ws.Close()
		log.Printf("hqclient: disconnected from %s; will reconnect", cfg.ServerURL)

		select {
		case <-c.reconnectCh:
		case <-time.After(backoff):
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
		stateTick := time.NewTicker(2 * time.Second)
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
	}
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
	cfg := c.cfg
	c.mu.Unlock()

	fullURL := resolveStreamURL(cfg.ServerURL, streamPath, startSec)
	log.Printf("hqclient: playing %q (%s) from %ds", title, trackID, startSec)
	c.pushState()

	go func() {
		completed, err := c.ep.PlayHTTPStream(fullURL, cfg.Token)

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
			log.Printf("hqclient: playback error for %s: %v", trackID, err)
			_ = c.sendJSON(map[string]any{
				"type":     "error",
				"track_id": trackID,
				"message":  err.Error(),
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

// OnBluetoothDisconnected stops active playback when car Bluetooth drops.
func (c *Client) OnBluetoothDisconnected() {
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

// SyncCatalog pulls YouTube Music Playlists, Albums, and Artists from HQNode
// and populates them into F50's Bluetooth PBAP Contacts (pb.vcf).
func (c *Client) SyncCatalog() {
	if c.pbap == nil {
		return
	}
	c.mu.Lock()
	cfg := c.cfg
	c.mu.Unlock()
	if cfg.ServerURL == "" {
		return
	}

	req, err := http.NewRequest(http.MethodGet, strings.TrimRight(cfg.ServerURL, "/")+"/api/device/catalog", nil)
	if err != nil {
		return
	}
	if cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.Token)
	}
	hc := &http.Client{Timeout: 35 * time.Second}
	resp, err := hc.Do(req)
	if err != nil {
		log.Printf("hqclient: SyncCatalog request failed: %v", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		log.Printf("hqclient: SyncCatalog HTTP %d", resp.StatusCode)
		return
	}

	var data struct {
		Playlists []struct {
			ID    string `json:"id"`
			Title string `json:"title"`
		} `json:"playlists"`
		Albums []struct {
			ID     string `json:"id"`
			Title  string `json:"title"`
			Artist string `json:"artist"`
		} `json:"albums"`
		Artists []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"artists"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		log.Printf("hqclient: SyncCatalog decode error: %v", err)
		return
	}

	newMap := map[string]catalogEntry{}
	var contacts []phone.Contact

	for i, p := range data.Playlists {
		if i >= 99 {
			break
		}
		num := fmt.Sprintf("%d", 2001+i)
		newMap[num] = catalogEntry{Kind: "playlist", ID: p.ID, Title: p.Title}
		contacts = append(contacts, phone.Contact{
			Name:   "[Playlist] " + p.Title,
			Number: num,
		})
	}
	for i, a := range data.Albums {
		if i >= 99 {
			break
		}
		num := fmt.Sprintf("%d", 3001+i)
		newMap[num] = catalogEntry{Kind: "album", ID: a.ID, Title: a.Title}
		contacts = append(contacts, phone.Contact{
			Name:   "[Album] " + a.Title,
			Number: num,
		})
	}
	for i, ar := range data.Artists {
		if i >= 99 {
			break
		}
		num := fmt.Sprintf("%d", 4001+i)
		newMap[num] = catalogEntry{Kind: "artist", ID: ar.ID, Title: ar.Name}
		contacts = append(contacts, phone.Contact{
			Name:   "[Artist] " + ar.Name,
			Number: num,
		})
	}

	c.mu.Lock()
	c.catalog = newMap
	c.mu.Unlock()
	c.saveCachedCatalog(newMap, contacts)
	c.pbap.SetContacts(contacts)
	log.Printf("hqclient: synced catalog to PBAP Contacts (playlists=%d albums=%d artists=%d)",
		len(data.Playlists), len(data.Albums), len(data.Artists))
}

// HandleDial processes car HFP dials for catalog items (2xxx/3xxx/4xxx -> open & update Calls list)
// and track entries (5xxx -> play specific track from the opened album/playlist).
// Returns true if the number was handled by HQNode.
func (c *Client) HandleDial(number string) bool {
	c.mu.Lock()
	cfg := c.cfg
	entry, isCatalog := c.catalog[number]
	callCount := c.callCount
	c.mu.Unlock()

	if cfg.ServerURL == "" {
		return false
	}

	// 2xxx / 3xxx / 4xxx: Open playlist / album / artist -> start playing & populate Calls (och.vcf)
	if isCatalog {
		prevSeq := c.ep.PlaybackSeq()
		log.Printf("hqclient: dial %s -> opening %s %q (%s)", number, entry.Kind, entry.Title, entry.ID)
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
			log.Printf("hqclient: open %s failed: %v", entry.ID, err)
			return true
		}

		var callItems []phone.Contact
		for i, t := range openResp.Tracks {
			if i >= 99 {
				break
			}
			label := fmt.Sprintf("%02d %s", i+1, t.Title)
			if t.Artist != "" {
				label += " - " + t.Artist
			}
			callItems = append(callItems, phone.Contact{
				Name:   label,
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
		// Keep the virtual call active while buffering; hang up as soon as audio begins playing.
		if len(callItems) > 0 {
			c.ep.WaitNextPlaybackStart(prevSeq, 15*time.Second)
		}
		return true
	}

	// 5xxx: Dialed a track from the Car Calls (och.vcf) list -> jump straight to that track
	if strings.HasPrefix(number, "5") && len(number) == 4 {
		n, err := strconv.Atoi(number)
		if err == nil && n >= 5001 && (callCount == 0 || n-5001 < callCount) {
			prevSeq := c.ep.PlaybackSeq()
			idx := n - 5001
			log.Printf("hqclient: dial %s -> playing track index %d", number, idx)
			c.postJSON(cfg, "/api/player/target", map[string]any{"target": cfg.DeviceID}, nil)
			if err := c.postJSON(cfg, "/api/player/play", map[string]any{"index": idx, "position": 0}, nil); err == nil {
				c.ep.WaitNextPlaybackStart(prevSeq, 15*time.Second)
			}
			return true
		}
	}

	return false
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
