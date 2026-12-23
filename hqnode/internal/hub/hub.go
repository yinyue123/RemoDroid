package hub

import (
	"encoding/json"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"hqnode/internal/cache"
	"hqnode/internal/ytm"
)

// MaxRemoteDeviceVolume is the hard safety ceiling (0..100%) for Web UI volume control
// on remote car/Bluetooth devices. Volumes above this must be adjusted manually on the car.
const MaxRemoteDeviceVolume = 60

type LoadInfo struct {
	TrackID   string `json:"track_id,omitempty"`
	Stage     string `json:"stage,omitempty"` // "downloading", "streaming", "cached"
	Percent   int    `json:"percent"`         // 0..100, or -1 if unknown
	SpeedBPS  int64  `json:"speed_bps"`       // bytes/sec
	Buffering bool   `json:"buffering"`
	Stalled   bool   `json:"stalled"`
}

type AudioSpec struct {
	Codec       string `json:"codec,omitempty"`        // "aac", "sbc", "opus"
	SampleRate  int    `json:"sample_rate,omitempty"`  // e.g. 48000
	Bitrate     int    `json:"bitrate,omitempty"`      // bps, e.g. 256000
	QualityMode string `json:"quality_mode,omitempty"` // "auto", "high", "balanced", "stable"
	QualityTier int    `json:"quality_tier"`           // 0=high, 1=balanced, 2=stable
	LinkQuality int    `json:"link_quality"`           // BT LQ 0..255 (-1 if N/A)
}

type DeviceInfo struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Status          string `json:"status"` // idle, playing, paused, buffering
	TrackID         string `json:"track_id,omitempty"`
	Position        int    `json:"position"`
	Volume          int    `json:"volume"`
	VolumeKnown     bool   `json:"volume_known"`
	AVRCPVolume     bool   `json:"avrcp_volume"`
	MaxRemoteVolume int    `json:"max_remote_volume"`
	BTConnected     bool   `json:"bt_connected"`
	A2DPReady       bool   `json:"a2dp_ready"`
	NetMode         string `json:"net_mode,omitempty"`
	Codec           string `json:"codec,omitempty"`
	SampleRate      int    `json:"sample_rate,omitempty"`
	Bitrate         int    `json:"bitrate,omitempty"`
	QualityMode     string `json:"quality_mode,omitempty"`
	QualityTier     int    `json:"quality_tier"`
	LinkQuality     int    `json:"link_quality"`
	LoadPct         int    `json:"load_pct"`
	LoadBPS         int64  `json:"load_bps"`
	Buffering       bool   `json:"buffering"`
	Stalled         bool   `json:"stalled"`
	LastSeen        int64  `json:"last_seen"`
}

type StateSnapshot struct {
	Target          string       `json:"target"` // "web" or device ID (e.g. "f50")
	Queue           []ytm.Track  `json:"queue"`
	Index           int          `json:"index"`
	Status          string       `json:"status"` // idle, playing, paused, buffering
	Position        int          `json:"position"`
	Volume          int          `json:"volume"`
	MaxRemoteVolume int          `json:"max_remote_volume"`
	QualityMode     string       `json:"quality_mode"`
	Audio           *AudioSpec   `json:"audio,omitempty"`
	Load            *LoadInfo    `json:"load,omitempty"`
	Prefetch        *LoadInfo    `json:"prefetch,omitempty"`
	Devices         []DeviceInfo `json:"devices"`
}

type deviceConn struct {
	info DeviceInfo
	ws   *websocket.Conn
	wmu  sync.Mutex
}

func (d *deviceConn) sendJSON(v any) error {
	d.wmu.Lock()
	defer d.wmu.Unlock()
	_ = d.ws.SetWriteDeadline(time.Now().Add(8 * time.Second))
	return d.ws.WriteJSON(v)
}

type webClient struct {
	ws  *websocket.Conn
	wmu sync.Mutex
}

func (c *webClient) sendJSON(v any) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_ = c.ws.SetWriteDeadline(time.Now().Add(8 * time.Second))
	return c.ws.WriteJSON(v)
}

type persistedState struct {
	PreferredTarget   string      `json:"preferred_target"`
	Volume            int         `json:"volume"`
	QualityMode       string      `json:"quality_mode,omitempty"`
	Queue             []ytm.Track `json:"queue,omitempty"`
	Index             int         `json:"index"`
	Position          int         `json:"position"`
	LastResumeTrackID string      `json:"last_resume_track_id,omitempty"`
	LastResumePos     int         `json:"last_resume_pos,omitempty"`
}

type Hub struct {
	mu        sync.Mutex
	cacheMgr  *cache.Manager
	stateFile string

	extMatch         func(string) bool
	extPrefetch      func(string)
	extNotifyPlaying func(currentID, nextID string)
	extDuration      func(string) int
	extProgress      func(string) (cache.DownloadProgress, bool)

	target            string
	preferredTarget   string
	queue             []ytm.Track
	index             int
	status            string
	position          int
	lastSavedPos      int
	lastResumeTrackID string
	lastResumePos     int
	consecSkips       int
	volume            int
	qualityMode       string

	devices           map[string]*deviceConn
	webClients        map[*webClient]bool
	serverLoad        map[string]cache.DownloadProgress
	lastPrefetchID    string
	lastPrefetchPct   int
	lastPrefetchStage string
}

func normalizeQualityMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "high", "balanced", "stable":
		return strings.ToLower(strings.TrimSpace(mode))
	default:
		return "auto"
	}
}

func NewHub(cacheMgr *cache.Manager, stateFile string) *Hub {
	h := &Hub{
		cacheMgr:        cacheMgr,
		stateFile:       stateFile,
		target:          "web",
		preferredTarget: "web",
		queue:           []ytm.Track{},
		index:           -1,
		status:          "idle",
		volume:          30,
		qualityMode:     "auto",
		devices:         map[string]*deviceConn{},
		webClients:      map[*webClient]bool{},
		serverLoad:      map[string]cache.DownloadProgress{},
	}
	h.loadState()
	if cacheMgr != nil {
		cacheMgr.SetOnProgress(h.onCacheProgress)
		go h.fillMissingDurations()
	}
	return h
}

// SetExternalAudio registers an alternate audio provider (e.g. cv.11100.top Listening chapters)
// so prefetching, cached duration lookup, and progress reporting bypass yt-dlp for matching IDs.
func (h *Hub) SetExternalAudio(
	match func(string) bool,
	prefetch func(string),
	duration func(string) int,
	progress func(string) (cache.DownloadProgress, bool),
) {
	h.mu.Lock()
	h.extMatch = match
	h.extPrefetch = prefetch
	h.extDuration = duration
	h.extProgress = progress
	h.mu.Unlock()
	go h.fillMissingDurations()
}

// SetExternalNotifyPlaying registers an optional hook notified with (currentTrackID, nextTrackID)
// whenever playback starts or resumes, allowing external providers (such as Resume Listening) to
// serialize foreground synthesis before background preloading the next chapter into R2.
func (h *Hub) SetExternalNotifyPlaying(fn func(currentID, nextID string)) {
	h.mu.Lock()
	h.extNotifyPlaying = fn
	h.mu.Unlock()
}

func (h *Hub) triggerPrefetchForCurrent(curID, nextID string) {
	if curID == "" {
		return
	}
	h.mu.Lock()
	extMatch := h.extMatch
	extPrefetch := h.extPrefetch
	extNotify := h.extNotifyPlaying
	cacheMgr := h.cacheMgr
	h.mu.Unlock()

	curIsExt := extMatch != nil && extMatch(curID)
	nextIsExt := nextID != "" && extMatch != nil && extMatch(nextID)

	if curIsExt && extNotify != nil {
		extNotify(curID, nextID)
		if nextID != "" && !nextIsExt && cacheMgr != nil {
			cacheMgr.Prefetch(nextID)
		}
		return
	}
	if nextID != "" {
		if nextIsExt {
			if extPrefetch != nil {
				extPrefetch(nextID)
			}
		} else if cacheMgr != nil {
			cacheMgr.Prefetch(nextID)
		}
	}
}

// OnExternalProgress forwards download/synthesis progress from an external audio provider to Web UI clients.
func (h *Hub) OnExternalProgress(p cache.DownloadProgress) {
	h.onCacheProgress(p)
}

// ResumeProgress returns the last played Resume Listening chapter track ID and playback position (seconds).
func (h *Hub) ResumeProgress() (trackID string, position int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lastResumeTrackID, h.lastResumePos
}

func isResumeListeningTrackID(id string) bool {
	return strings.HasPrefix(id, "cv_listen_")
}

// SetTrackDuration updates the exact duration for any matching track in the queue (even if an estimate >0 was present).
func (h *Hub) SetTrackDuration(videoID string, durationSec int) {
	if videoID == "" || durationSec <= 0 {
		return
	}
	h.mu.Lock()
	changed := false
	for i := range h.queue {
		if h.queue[i].ID == videoID && h.queue[i].Duration != durationSec {
			h.queue[i].Duration = durationSec
			changed = true
		}
	}
	if changed {
		h.saveStateLocked()
		h.broadcastLocked()
	}
	h.mu.Unlock()
}

// UpdateTrackDuration fills in missing (<=0) duration for any matching track in the queue
// once ffprobe resolves the real length of the cached audio file.
func (h *Hub) UpdateTrackDuration(videoID string, durationSec int) {
	if videoID == "" || durationSec <= 0 {
		return
	}
	h.mu.Lock()
	changed := false
	for i := range h.queue {
		if h.queue[i].ID == videoID && h.queue[i].Duration <= 0 {
			h.queue[i].Duration = durationSec
			changed = true
		}
	}
	if changed {
		h.saveStateLocked()
		h.broadcastLocked()
	}
	h.mu.Unlock()
}

func (h *Hub) fillMissingDurations() {
	h.mu.Lock()
	cacheMgr := h.cacheMgr
	extMatch := h.extMatch
	extDuration := h.extDuration
	var ids []string
	seen := map[string]bool{}
	for _, t := range h.queue {
		if t.ID == "" || seen[t.ID] {
			continue
		}
		isExt := extMatch != nil && extMatch(t.ID)
		if t.Duration <= 0 || isExt {
			seen[t.ID] = true
			ids = append(ids, t.ID)
		}
	}
	h.mu.Unlock()
	for _, id := range ids {
		if extMatch != nil && extMatch(id) {
			if extDuration != nil {
				if d := extDuration(id); d > 0 {
					h.SetTrackDuration(id, d)
				}
			}
			continue
		}
		if cacheMgr != nil {
			if d := cacheMgr.DurationForCached(id); d > 0 {
				h.UpdateTrackDuration(id, d)
			}
		}
	}
}

func (h *Hub) onCacheProgress(p cache.DownloadProgress) {
	h.mu.Lock()
	curID := ""
	if h.index >= 0 && h.index < len(h.queue) {
		curID = h.queue[h.index].ID
	}
	if p.Stage == "" {
		delete(h.serverLoad, p.VideoID)
		if h.lastPrefetchID == p.VideoID {
			h.lastPrefetchID = ""
			h.lastPrefetchPct = -1
			h.lastPrefetchStage = ""
			h.broadcastLocked()
		} else if curID == p.VideoID {
			h.broadcastLocked()
		}
		h.mu.Unlock()
		return
	}

	h.serverLoad[p.VideoID] = p
	if curID == p.VideoID {
		h.broadcastLocked()
		h.mu.Unlock()
		return
	}

	pct := int(math.Round(p.Percent))
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	shouldBroadcast := p.VideoID != h.lastPrefetchID || p.Stage != h.lastPrefetchStage || pct != h.lastPrefetchPct
	h.lastPrefetchID = p.VideoID
	h.lastPrefetchPct = pct
	h.lastPrefetchStage = p.Stage
	if shouldBroadcast {
		h.broadcastLocked()
	}
	h.mu.Unlock()
}

func (h *Hub) loadState() {
	if h.stateFile == "" {
		return
	}
	b, err := os.ReadFile(h.stateFile)
	if err != nil {
		return
	}
	var ps persistedState
	if json.Unmarshal(b, &ps) != nil {
		return
	}
	if ps.PreferredTarget != "" {
		h.preferredTarget = ps.PreferredTarget
	}
	if ps.Volume >= 0 && ps.Volume <= 100 {
		h.volume = ps.Volume
	}
	h.qualityMode = normalizeQualityMode(ps.QualityMode)
	if len(ps.Queue) > 0 {
		h.queue = ps.Queue
		if ps.Index >= 0 && ps.Index < len(h.queue) {
			h.index = ps.Index
		} else {
			h.index = 0
		}
		if ps.Position > 0 {
			h.position = ps.Position
			h.lastSavedPos = ps.Position
		}
	}
	if ps.LastResumeTrackID != "" {
		h.lastResumeTrackID = ps.LastResumeTrackID
		if ps.LastResumePos > 0 {
			h.lastResumePos = ps.LastResumePos
		}
	}
	log.Printf("hub: restored state (preferred_target=%s, volume=%d, queue=%d, index=%d, pos=%ds)", h.preferredTarget, h.volume, len(h.queue), h.index, h.position)
}

func (h *Hub) saveStateLocked() {
	if h.stateFile == "" {
		return
	}
	ps := persistedState{
		PreferredTarget:   h.preferredTarget,
		Volume:            h.volume,
		QualityMode:       h.qualityMode,
		Queue:             h.queue,
		Index:             h.index,
		Position:          h.position,
		LastResumeTrackID: h.lastResumeTrackID,
		LastResumePos:     h.lastResumePos,
	}
	h.lastSavedPos = h.position
	b, err := json.MarshalIndent(ps, "", "  ")
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(h.stateFile), 0755)
	_ = os.WriteFile(h.stateFile, b, 0644)
}

func (h *Hub) Snapshot() StateSnapshot {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.snapshotLocked()
}

func (h *Hub) snapshotLocked() StateSnapshot {
	q := make([]ytm.Track, len(h.queue))
	copy(q, h.queue)
	devs := make([]DeviceInfo, 0, len(h.devices))
	for _, d := range h.devices {
		devs = append(devs, d.info)
	}
	sort.Slice(devs, func(i, j int) bool { return devs[i].ID < devs[j].ID })
	maxVol := 100
	if h.target != "web" {
		maxVol = MaxRemoteDeviceVolume
		if dc, ok := h.devices[h.target]; ok && dc.info.MaxRemoteVolume > 0 && dc.info.MaxRemoteVolume < maxVol {
			maxVol = dc.info.MaxRemoteVolume
		}
	}
	var load *LoadInfo
	if h.index >= 0 && h.index < len(h.queue) {
		curID := h.queue[h.index].ID
		if p, ok := h.serverLoad[curID]; ok && p.Stage == "downloading" {
			pct := int(math.Round(p.Percent))
			if pct < 0 {
				pct = 0
			}
			if pct > 100 {
				pct = 100
			}
			load = &LoadInfo{
				TrackID:   curID,
				Stage:     "downloading",
				Percent:   pct,
				SpeedBPS:  p.SpeedBPS,
				Buffering: true,
				Stalled:   p.SpeedBPS < 64*1024 && pct < 100,
			}
		} else if h.target != "web" {
			if dc, ok := h.devices[h.target]; ok && dc.info.TrackID == curID {
				stage := "streaming"
				if dc.info.LoadPct >= 100 && !dc.info.Buffering {
					stage = "cached"
				}
				load = &LoadInfo{
					TrackID:   curID,
					Stage:     stage,
					Percent:   dc.info.LoadPct,
					SpeedBPS:  dc.info.LoadBPS,
					Buffering: dc.info.Buffering,
					Stalled:   dc.info.Stalled,
				}
			}
		}
		if load == nil && h.extMatch != nil && h.extMatch(curID) && h.extProgress != nil {
			if p, ok := h.extProgress(curID); ok {
				pct := int(math.Round(p.Percent))
				load = &LoadInfo{
					TrackID:   curID,
					Stage:     p.Stage,
					Percent:   pct,
					SpeedBPS:  p.SpeedBPS,
					Buffering: p.Stage == "downloading",
				}
			}
		}
		if load == nil && h.cacheMgr != nil && (h.extMatch == nil || !h.extMatch(curID)) {
			if p, ok := h.cacheMgr.GetProgress(curID); ok {
				pct := int(math.Round(p.Percent))
				load = &LoadInfo{
					TrackID:   curID,
					Stage:     p.Stage,
					Percent:   pct,
					SpeedBPS:  p.SpeedBPS,
					Buffering: p.Stage == "downloading",
				}
			}
		}
	}
	var audioSpec *AudioSpec
	if h.target != "web" {
		if dc, ok := h.devices[h.target]; ok && (dc.info.SampleRate > 0 || dc.info.Codec != "") {
			qMode := dc.info.QualityMode
			if qMode == "" {
				qMode = h.qualityMode
			}
			audioSpec = &AudioSpec{
				Codec:       dc.info.Codec,
				SampleRate:  dc.info.SampleRate,
				Bitrate:     dc.info.Bitrate,
				QualityMode: qMode,
				QualityTier: dc.info.QualityTier,
				LinkQuality: dc.info.LinkQuality,
			}
		}
	}
	var prefetch *LoadInfo
	curTrackID := ""
	if h.index >= 0 && h.index < len(h.queue) {
		curTrackID = h.queue[h.index].ID
	}
	if h.lastPrefetchID != "" && h.lastPrefetchID != curTrackID {
		if p, ok := h.serverLoad[h.lastPrefetchID]; ok && p.Stage != "" {
			pct := int(math.Round(p.Percent))
			if pct < 0 {
				pct = 0
			}
			if pct > 100 {
				pct = 100
			}
			prefetch = &LoadInfo{
				TrackID:   h.lastPrefetchID,
				Stage:     p.Stage,
				Percent:   pct,
				SpeedBPS:  p.SpeedBPS,
				Buffering: p.Stage == "downloading",
			}
		}
	}
	return StateSnapshot{
		Target:          h.target,
		Queue:           q,
		Index:           h.index,
		Status:          h.status,
		Position:        h.position,
		Volume:          h.volume,
		MaxRemoteVolume: maxVol,
		QualityMode:     h.qualityMode,
		Audio:           audioSpec,
		Load:            load,
		Prefetch:        prefetch,
		Devices:         devs,
	}
}

func (h *Hub) broadcastLocked() {
	snap := h.snapshotLocked()
	msg := map[string]any{"type": "state", "state": snap}
	for wc := range h.webClients {
		go func(c *webClient) {
			if err := c.sendJSON(msg); err != nil {
				h.RemoveWebClient(c)
			}
		}(wc)
	}
}

func (h *Hub) AddWebClient(ws *websocket.Conn) *webClient {
	wc := &webClient{ws: ws}
	h.mu.Lock()
	h.webClients[wc] = true
	snap := h.snapshotLocked()
	h.mu.Unlock()
	_ = wc.sendJSON(map[string]any{"type": "state", "state": snap})
	return wc
}

func (h *Hub) RemoveWebClient(wc *webClient) {
	h.mu.Lock()
	if h.webClients[wc] {
		delete(h.webClients, wc)
		_ = wc.ws.Close()
	}
	h.mu.Unlock()
}

func (h *Hub) RegisterDevice(id, name string, ws *websocket.Conn) {
	if id == "" {
		id = "f50"
	}
	if name == "" {
		name = "F50-Audio"
	}
	dc := &deviceConn{
		info: DeviceInfo{
			ID:              id,
			Name:            name,
			Status:          "idle",
			Volume:          0,
			VolumeKnown:     false,
			MaxRemoteVolume: MaxRemoteDeviceVolume,
			QualityMode:     "auto",
			LinkQuality:     -1,
			LoadPct:         -1,
			LastSeen:        time.Now().Unix(),
		},
		ws: ws,
	}

	h.mu.Lock()
	if old, ok := h.devices[id]; ok {
		_ = old.ws.Close()
	}
	h.devices[id] = dc
	// Auto-select this device if it matches the saved preferred target
	if h.preferredTarget == id {
		h.target = id
	}
	savedQuality := h.qualityMode
	h.broadcastLocked()
	h.mu.Unlock()
	if savedQuality != "" && savedQuality != "auto" {
		go dc.sendJSON(map[string]any{"type": "set_quality", "quality": savedQuality})
	}
	log.Printf("hub: device connected id=%s name=%s (target=%s preferred=%s)", id, name, h.target, h.preferredTarget)

	defer func() {
		h.mu.Lock()
		if cur, ok := h.devices[id]; ok && cur == dc {
			delete(h.devices, id)
			if h.target == id {
				h.target = "web"
				h.status = "paused"
			}
			h.broadcastLocked()
		}
		h.mu.Unlock()
		_ = ws.Close()
		log.Printf("hub: device disconnected id=%s", id)
	}()

	for {
		_, raw, err := ws.ReadMessage()
		if err != nil {
			return
		}
		h.handleDeviceMessage(id, raw)
	}
}

func (h *Hub) handleDeviceMessage(devID string, raw []byte) {
	var msg struct {
		Type            string `json:"type"`
		Status          string `json:"status"`
		TrackID         string `json:"track_id"`
		Position        int    `json:"position"`
		Volume          int    `json:"volume"`
		VolumeKnown     bool   `json:"volume_known"`
		AVRCPVolume     bool   `json:"avrcp_volume"`
		MaxRemoteVolume int    `json:"max_remote_volume"`
		BTConnected     bool   `json:"bt_connected"`
		A2DPReady       bool   `json:"a2dp_ready"`
		NetMode         string `json:"net_mode"`
		Codec           string `json:"codec"`
		SampleRate      int    `json:"sample_rate"`
		Bitrate         int    `json:"bitrate"`
		QualityMode     string `json:"quality_mode"`
		QualityTier     int    `json:"quality_tier"`
		LinkQuality     *int   `json:"link_quality"`
		LoadPct         *int   `json:"load_pct"`
		LoadBPS         int64  `json:"load_bps"`
		Buffering       bool   `json:"buffering"`
		Stalled         bool   `json:"stalled"`
		Action          string `json:"action"`
		Message         string `json:"message"`
		Skip            bool   `json:"skip"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		return
	}

	h.mu.Lock()
	dc, ok := h.devices[devID]
	if !ok {
		h.mu.Unlock()
		return
	}
	dc.info.LastSeen = time.Now().Unix()

	switch msg.Type {
	case "ping":
		h.mu.Unlock()
		_ = dc.sendJSON(map[string]any{"type": "pong"})
		return

	case "state":
		if msg.Status != "" {
			dc.info.Status = msg.Status
		}
		dc.info.TrackID = msg.TrackID
		dc.info.Position = msg.Position
		if msg.MaxRemoteVolume > 0 && msg.MaxRemoteVolume <= MaxRemoteDeviceVolume {
			dc.info.MaxRemoteVolume = msg.MaxRemoteVolume
		}
		volSynced := msg.VolumeKnown || msg.Volume > 0
		if volSynced {
			v := msg.Volume
			if v < 0 {
				v = 0
			}
			if v > 100 {
				v = 100
			}
			dc.info.Volume = v
			dc.info.VolumeKnown = true
			dc.info.AVRCPVolume = msg.AVRCPVolume
		}
		dc.info.BTConnected = msg.BTConnected
		dc.info.A2DPReady = msg.A2DPReady
		dc.info.NetMode = msg.NetMode
		if msg.Codec != "" {
			dc.info.Codec = msg.Codec
		}
		if msg.SampleRate > 0 {
			dc.info.SampleRate = msg.SampleRate
		}
		if msg.Bitrate > 0 {
			dc.info.Bitrate = msg.Bitrate
		}
		if msg.QualityMode != "" {
			dc.info.QualityMode = normalizeQualityMode(msg.QualityMode)
		}
		dc.info.QualityTier = msg.QualityTier
		if msg.LinkQuality != nil {
			dc.info.LinkQuality = *msg.LinkQuality
		} else {
			dc.info.LinkQuality = -1
		}
		if msg.LoadPct != nil {
			dc.info.LoadPct = *msg.LoadPct
		} else {
			dc.info.LoadPct = -1
		}
		dc.info.LoadBPS = msg.LoadBPS
		dc.info.Buffering = msg.Buffering
		dc.info.Stalled = msg.Stalled
		var resumeCurID, resumeNextID string
		if h.target == devID {
			prevStatus := h.status
			h.status = dc.info.Status
			// Preserve saved playback position when a freshly-booted idle device reports track_id="" and position=0.
			if msg.TrackID != "" || msg.Position > 0 {
				if h.status == "playing" && dc.info.Position > 0 {
					h.consecSkips = 0
				}
				h.position = dc.info.Position
				if isResumeListeningTrackID(msg.TrackID) {
					h.lastResumeTrackID = msg.TrackID
					h.lastResumePos = h.position
				}
				diff := h.position - h.lastSavedPos
				if diff < 0 {
					diff = -diff
				}
				if diff >= 5 || (prevStatus != "paused" && h.status == "paused") {
					h.saveStateLocked()
				}
				if prevStatus != "playing" && h.status == "playing" {
					resumeCurID = msg.TrackID
					if resumeCurID == "" && h.index >= 0 && h.index < len(h.queue) {
						resumeCurID = h.queue[h.index].ID
					}
					if h.index >= 0 && h.index+1 < len(h.queue) {
						resumeNextID = h.queue[h.index+1].ID
					}
				}
			}
			if volSynced {
				h.volume = dc.info.Volume
			}
		}
		h.broadcastLocked()
		h.mu.Unlock()
		if resumeCurID != "" {
			h.triggerPrefetchForCurrent(resumeCurID, resumeNextID)
		}
		return

	case "track_ended":
		h.consecSkips = 0
		shouldAdvance := h.target == devID && h.index >= 0 && h.index+1 < len(h.queue)
		nextIdx := h.index + 1
		if !shouldAdvance && h.target == devID {
			h.status = "idle"
			h.position = 0
			h.broadcastLocked()
		}
		h.mu.Unlock()
		if shouldAdvance {
			h.PlayIndex(nextIdx, 0)
		}
		return

	case "remote_control":
		h.mu.Unlock()
		switch msg.Action {
		case "next":
			h.Next()
		case "prev":
			h.Prev()
		case "pause":
			h.Command("pause", 0)
		case "play":
			h.Command("resume", 0)
		}
		return

	case "error":
		log.Printf("hub: device %s reported error: %s (skip=%v)", devID, msg.Message, msg.Skip)
		devName := dc.info.Name
		shouldSkip := false
		nextIdx := h.index + 1
		if h.target == devID {
			if msg.Skip && h.index >= 0 && nextIdx < len(h.queue) && h.consecSkips < 10 {
				h.consecSkips++
				shouldSkip = true
				log.Printf("hub: auto-skipping failed track %d -> %d (consecSkips=%d)", h.index, nextIdx, h.consecSkips)
			} else {
				h.status = "paused"
				h.broadcastLocked()
			}
		}
		errMsg := map[string]any{"type": "error", "device": devName, "message": msg.Message}
		for wc := range h.webClients {
			go func(c *webClient) {
				_ = c.sendJSON(errMsg)
			}(wc)
		}
		h.mu.Unlock()
		if shouldSkip {
			h.PlayIndex(nextIdx, 0)
		}
		return
	}
	h.mu.Unlock()
}

func (h *Hub) SetTarget(target string) bool {
	h.mu.Lock()
	if target != "web" {
		if _, ok := h.devices[target]; !ok {
			h.mu.Unlock()
			return false
		}
	}
	prevTarget := h.target
	if prevTarget != "web" && prevTarget != target {
		if oldDev, ok := h.devices[prevTarget]; ok {
			go oldDev.sendJSON(map[string]any{"type": "stop"})
		}
	}
	h.target = target
	h.preferredTarget = target
	if target != "web" {
		if dev, ok := h.devices[target]; ok && dev.info.VolumeKnown {
			h.volume = dev.info.Volume
		}
	}
	h.saveStateLocked()
	shouldDispatch := target != "web" && h.index >= 0 && h.index < len(h.queue) && h.status == "playing"
	idx := h.index
	pos := h.position
	h.broadcastLocked()
	h.mu.Unlock()

	if shouldDispatch {
		h.PlayIndex(idx, pos)
	}
	return true
}

func (h *Hub) SetQueue(tracks []ytm.Track, startIndex int) {
	h.SetQueueAt(tracks, startIndex, 0)
}

func (h *Hub) SetQueueAt(tracks []ytm.Track, startIndex int, startPos int) {
	if startPos < 0 {
		startPos = 0
	}
	h.mu.Lock()
	h.queue = make([]ytm.Track, len(tracks))
	copy(h.queue, tracks)
	if startIndex < 0 || startIndex >= len(h.queue) {
		if len(h.queue) > 0 {
			startIndex = 0
		} else {
			startIndex = -1
		}
	}
	h.index = startIndex
	h.position = startPos
	h.consecSkips = 0
	h.saveStateLocked()
	h.broadcastLocked()
	h.mu.Unlock()

	go h.fillMissingDurations()
	if startIndex >= 0 {
		h.PlayIndex(startIndex, startPos)
	}
}

func (h *Hub) AppendQueue(tracks []ytm.Track) {
	h.mu.Lock()
	wasEmpty := len(h.queue) == 0
	h.queue = append(h.queue, tracks...)
	if wasEmpty && len(h.queue) > 0 {
		h.index = 0
	}
	var curID, nextID string
	if h.status == "playing" && h.index >= 0 && h.index < len(h.queue) {
		curID = h.queue[h.index].ID
		if h.index+1 < len(h.queue) {
			nextID = h.queue[h.index+1].ID
		}
	}
	h.saveStateLocked()
	h.broadcastLocked()
	h.mu.Unlock()
	go h.fillMissingDurations()
	if curID != "" {
		h.triggerPrefetchForCurrent(curID, nextID)
	}
}

func (h *Hub) ClearQueue() {
	h.mu.Lock()
	h.queue = []ytm.Track{}
	h.index = -1
	h.status = "idle"
	h.position = 0
	h.saveStateLocked()
	if h.target != "web" {
		if dc, ok := h.devices[h.target]; ok {
			go dc.sendJSON(map[string]any{"type": "stop"})
		}
	}
	h.broadcastLocked()
	h.mu.Unlock()
}

func (h *Hub) PlayIndex(idx, startSec int) {
	h.mu.Lock()
	if idx < 0 || idx >= len(h.queue) {
		h.mu.Unlock()
		return
	}
	h.index = idx
	h.position = startSec
	h.status = "playing"
	track := h.queue[idx]
	if isResumeListeningTrackID(track.ID) {
		h.lastResumeTrackID = track.ID
		h.lastResumePos = startSec
	}
	h.saveStateLocked()
	isExtTrack := h.extMatch != nil && h.extMatch(track.ID)
	if isExtTrack && h.extDuration != nil {
		if d := h.extDuration(track.ID); d > 0 && d != track.Duration {
			h.queue[idx].Duration = d
			track.Duration = d
			h.saveStateLocked()
		}
	} else if track.Duration <= 0 && h.cacheMgr != nil {
		if d := h.cacheMgr.DurationForCached(track.ID); d > 0 {
			h.queue[idx].Duration = d
			track.Duration = d
			h.saveStateLocked()
		}
	}
	target := h.target
	var dc *deviceConn
	if target != "web" {
		dc = h.devices[target]
	}
	var nextID string
	if idx+1 < len(h.queue) {
		nextID = h.queue[idx+1].ID
	}
	h.broadcastLocked()
	h.mu.Unlock()

	// Prefetch next track in background for gapless playback (serialized after current chapter for TTS listening)
	h.triggerPrefetchForCurrent(track.ID, nextID)

	if dc != nil {
		_ = dc.sendJSON(map[string]any{
			"type":       "play",
			"track_id":   track.ID,
			"title":      track.Title,
			"artist":     track.Artist,
			"album":      track.Album,
			"duration":   track.Duration,
			"position":   startSec,
			"stream_url": "/api/stream/" + track.ID,
		})
	}
}

func (h *Hub) Next() {
	h.mu.Lock()
	if len(h.queue) == 0 {
		h.mu.Unlock()
		return
	}
	next := (h.index + 1) % len(h.queue)
	h.mu.Unlock()
	h.PlayIndex(next, 0)
}

func (h *Hub) Prev() {
	h.mu.Lock()
	if len(h.queue) == 0 {
		h.mu.Unlock()
		return
	}
	prev := h.index - 1
	if prev < 0 {
		prev = len(h.queue) - 1
	}
	h.mu.Unlock()
	h.PlayIndex(prev, 0)
}

func (h *Hub) Command(action string, value int) {
	h.mu.Lock()
	target := h.target
	var dc *deviceConn
	if target != "web" {
		dc = h.devices[target]
	}

	var resumeCurID, resumeNextID string
	switch action {
	case "pause":
		h.status = "paused"
		if dc != nil {
			go dc.sendJSON(map[string]any{"type": "pause"})
		}
	case "resume":
		if h.index >= 0 && h.index < len(h.queue) {
			h.status = "playing"
			resumeCurID = h.queue[h.index].ID
			if h.index+1 < len(h.queue) {
				resumeNextID = h.queue[h.index+1].ID
			}
			if dc != nil {
				go dc.sendJSON(map[string]any{"type": "resume"})
			}
		}
	case "stop":
		h.status = "idle"
		h.position = 0
		if dc != nil {
			go dc.sendJSON(map[string]any{"type": "stop"})
		}
	case "pos":
		if h.target == "web" && value >= 0 {
			h.position = value
			if h.index >= 0 && h.index < len(h.queue) && isResumeListeningTrackID(h.queue[h.index].ID) {
				h.lastResumeTrackID = h.queue[h.index].ID
				h.lastResumePos = value
			}
			h.saveStateLocked()
		}
		h.mu.Unlock()
		return
	case "seek":
		if value < 0 {
			value = 0
		}
		h.position = value
		if h.index >= 0 && h.index < len(h.queue) {
			track := h.queue[h.index]
			if isResumeListeningTrackID(track.ID) {
				h.lastResumeTrackID = track.ID
				h.lastResumePos = value
				h.saveStateLocked()
			}
			if dc != nil {
				go dc.sendJSON(map[string]any{
					"type":       "seek",
					"track_id":   track.ID,
					"position":   value,
					"stream_url": "/api/stream/" + track.ID,
				})
			}
		}
	case "volume":
		if value < 0 {
			value = 0
		}
		if value > 100 {
			value = 100
		}
		if dc != nil {
			maxVol := MaxRemoteDeviceVolume
			if dc.info.MaxRemoteVolume > 0 && dc.info.MaxRemoteVolume < maxVol {
				maxVol = dc.info.MaxRemoteVolume
			}
			if value > maxVol {
				// If the car was manually turned above the web safety ceiling, do not override it.
				if dc.info.VolumeKnown && dc.info.Volume > maxVol {
					h.volume = dc.info.Volume
					break
				}
				value = maxVol
			}
			h.volume = value
			dc.info.Volume = value
			dc.info.VolumeKnown = true
			h.saveStateLocked()
			go dc.sendJSON(map[string]any{"type": "set_volume", "volume": value})
		} else {
			h.volume = value
			h.saveStateLocked()
		}
	}

	h.broadcastLocked()
	h.mu.Unlock()
	if resumeCurID != "" {
		h.triggerPrefetchForCurrent(resumeCurID, resumeNextID)
	}
}

// SetQualityMode sets the audio quality policy ("auto", "high", "balanced", "stable")
// and forwards it to the active remote playback device if connected.
func (h *Hub) SetQualityMode(mode string) {
	norm := normalizeQualityMode(mode)
	h.mu.Lock()
	h.qualityMode = norm
	h.saveStateLocked()
	var dc *deviceConn
	if h.target != "web" {
		dc = h.devices[h.target]
		if dc != nil {
			dc.info.QualityMode = norm
		}
	}
	h.broadcastLocked()
	h.mu.Unlock()
	if dc != nil {
		go dc.sendJSON(map[string]any{"type": "set_quality", "quality": norm})
	}
}
