package listening

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"hqnode/internal/cache"
	"hqnode/internal/ytm"
)

const (
	DefaultSiteURL  = "https://cv.11100.top"
	DefaultPassword = "yinyue"
	TrackPrefix     = "cv_listen_"
	CoverURLPath    = "/api/listening/cover.png"

	rawBytesPerSec = 4000  // Raw TTS: CBR 32 kbps, 24 kHz mono MP3 -> 4 bytes = 1 ms
	rawFrameBytes  = 96    // 24 ms per raw MP3 frame
	ampBytesPerSec = 12000 // Amplified: CBR 96 kbps, 24 kHz 2ch MP3 -> 12 bytes = 1 ms

	// Broadcast podcast/car voice chain: removes sub-75Hz rumble, compresses quiet syllables,
	// adds clean makeup gain to ~ -12.5 LUFS (matching YouTube Music), brickwall-limits peaks at -0.4 dBFS,
	// and outputs dual-mono stereo (1.0 on L & R) to prevent F50's -3 dB mono->stereo downmix loss.
	voiceAmplifyFilter = "highpass=f=75,acompressor=threshold=-22dB:ratio=3.5:attack=5:release=90:makeup=5.5dB,volume=6.5dB,alimiter=limit=0.96:level=false:attack=3:release=40,pan=stereo|c0=c0|c1=c0"
)

var (
	scriptSrcRe = regexp.MustCompile(`src="((?:listening|interview)/[\w.-]+\.js(?:\?[^"]*)?)"`)
	quietFrame  = func() [rawFrameBytes]byte {
		var f [rawFrameBytes]byte
		f[0], f[1], f[2], f[3] = 0xff, 0xf3, 0x44, 0xc4
		return f
	}()
)

// nodeExtractScript evaluates voices.js, script.js, and all chapter scripts inside an isolated
// node:vm context (identical to resume/listening/load.mjs) and prints JSON for all chapters.
const nodeExtractScript = `
const fs = require("node:fs");
const vm = require("node:vm");
const crypto = require("node:crypto");

const input = JSON.parse(fs.readFileSync(0, "utf8"));
const window = {};
window.window = window;
const ctx = vm.createContext(window);
for (const f of input.files) {
  vm.runInContext(f.code, ctx, { filename: f.name });
}

const groupOrder = new Map();
const chapters = (window.LISTENING || []).map(ch => {
  if (!groupOrder.has(ch.group)) {
    groupOrder.set(ch.group, groupOrder.size + 1);
  }
  const gIdx = groupOrder.get(ch.group);
  const groupId = "group_" + String(gIdx).padStart(2, "0");
  const link = "listening-" + String(ch.n).padStart(2, "0");
  const clips = window.listeningClips(ch, true);
  const uniq = [...new Map(clips.map(c => [c.voice + "|" + c.text, c])).values()];
  const sum = crypto.createHash("sha256")
    .update(uniq.map(c => c.voice + "|" + c.text).join("\n"))
    .digest("hex")
    .slice(0, 32);

  let estMs = 0;
  for (const c of clips) {
    const cps = c.voice.startsWith("cmn") ? 4.2 : 14.5;
    estMs += (c.gap || 0) + Math.round((c.text.length / cps) * 1000);
  }

  return {
    n: ch.n,
    title: ch.title,
    group: ch.group,
    group_id: groupId,
    group_index: gIdx,
    range: ch.range,
    q_name: ch.pair.q.name,
    q_sex: ch.pair.q.sex,
    a_name: ch.pair.a.name,
    a_sex: ch.pair.a.sex,
    link,
    file_key: link + "/" + sum,
    est_duration: Math.max(30, Math.round(estMs / 1000)),
    items: ch.items,
    clips
  };
});

process.stdout.write(JSON.stringify({ chapters }));
`

type Group struct {
	ID        string `json:"id"`
	Index     int    `json:"index"`
	Title     string `json:"title"`
	Range     string `json:"range"`
	Count     int    `json:"count"`
	Thumbnail string `json:"thumbnail"`
}

type WordNote struct {
	En  string `json:"en"`
	Def string `json:"def,omitempty"`
	Zh  string `json:"zh"`
}

type Item struct {
	Kind   string    `json:"kind"` // "part", "line", "word"
	Who    string    `json:"who,omitempty"`
	En     string    `json:"en"`
	Zh     string    `json:"zh,omitempty"`
	Word   *WordNote `json:"word,omitempty"`
	Think  float64   `json:"think,omitempty"`
	Spoken bool      `json:"spoken,omitempty"`
}

type Clip struct {
	Item  int    `json:"item"`
	Kind  string `json:"kind"` // "title", "part", "line", "teach", "again", "word"
	Voice string `json:"voice"`
	Text  string `json:"text"`
	Gap   int    `json:"gap"`
}

type Chapter struct {
	N           int    `json:"n"`
	ID          string `json:"id"`
	Title       string `json:"title"`
	Group       string `json:"group"`
	GroupID     string `json:"group_id"`
	GroupIndex  int    `json:"group_index"`
	Range       string `json:"range"`
	QName       string `json:"q_name"`
	QSex        string `json:"q_sex"`
	AName       string `json:"a_name"`
	ASex        string `json:"a_sex"`
	Link        string `json:"link"`
	FileKey     string `json:"file_key"`
	EstDuration int    `json:"est_duration"`
	Items       []Item `json:"items"`
	Clips       []Clip `json:"clips"`
}

type ChapterTrack struct {
	ytm.Track
	Chapter int    `json:"chapter"`
	Group   string `json:"group"`
	GroupID string `json:"group_id"`
	Range   string `json:"range"`
	Ready   bool   `json:"ready"`
}

type CatalogResponse struct {
	SiteURL string         `json:"site_url"`
	Groups  []Group        `json:"groups"`
	Tracks  []ChapterTrack `json:"tracks"`
}

func TrackID(chapterNum int) string {
	return fmt.Sprintf("%s%03d", TrackPrefix, chapterNum)
}

func IsTrackID(id string) bool {
	_, ok := ParseTrackID(id)
	return ok
}

func ParseTrackID(id string) (int, bool) {
	if !strings.HasPrefix(id, TrackPrefix) {
		return 0, false
	}
	numStr := strings.TrimPrefix(id, TrackPrefix)
	if len(numStr) < 1 || len(numStr) > 4 {
		return 0, false
	}
	n, err := strconv.Atoi(numStr)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

func clipKey(voice, text string) string {
	return voice + "|" + text
}

func shortSHA256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:16])
}

func validMP3Clip(b []byte) bool {
	return len(b) >= rawFrameBytes && len(b)%rawFrameBytes == 0 && b[0] == 0xff && (b[1]&0xe0) == 0xe0
}

func hasFFmpeg() bool {
	_, err := exec.LookPath("ffmpeg")
	return err == nil
}

func amplifyMP3Bytes(ctx context.Context, rawMP3 []byte) ([]byte, bool) {
	if !hasFFmpeg() || len(rawMP3) == 0 {
		return rawMP3, false
	}
	actx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(actx, "ffmpeg",
		"-hide_banner", "-loglevel", "error",
		"-f", "mp3", "-i", "pipe:0",
		"-vn",
		"-af", voiceAmplifyFilter,
		"-c:a", "libmp3lame", "-b:a", "96k", "-ar", "24000", "-ac", "2", "-write_xing", "0",
		"-f", "mp3", "pipe:1",
	)
	cmd.Stdin = bytes.NewReader(rawMP3)
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil || out.Len() < 1024 {
		log.Printf("listening: ffmpeg amplify failed (%v: %s); falling back to raw MP3", err, strings.TrimSpace(stderr.String()))
		return rawMP3, false
	}
	return out.Bytes(), true
}

type chapterBuild struct {
	mu           sync.Mutex
	notifyCh     chan struct{}
	cancel       context.CancelFunc
	foreground   bool
	modeResolved bool
	fromFile     bool
	filePath     string
	buf          []byte
	done         bool
	canceled     bool
	err          error
	durationSec  int
}

func newChapterBuild(foreground bool, cancel context.CancelFunc) *chapterBuild {
	return &chapterBuild{
		notifyCh:   make(chan struct{}),
		cancel:     cancel,
		foreground: foreground,
	}
}

func (b *chapterBuild) broadcastLocked() {
	close(b.notifyCh)
	b.notifyCh = make(chan struct{})
}

type clipFlight struct {
	done   chan struct{}
	bytes  []byte
	source string
	err    error
}

type Manager struct {
	siteURL    string
	password   string
	audioDir   string
	workDir    string
	clipsDir   string
	srcDir     string
	nodeBin    string
	httpClient *http.Client

	authMu     sync.Mutex
	authCookie string

	catMu          sync.Mutex
	chapters       []Chapter
	chapterByNum   map[int]*Chapter
	groups         []Group
	r2ReadyKeys    map[string]bool
	catalogFetched time.Time
	catLoading     chan struct{}

	buildMu          sync.Mutex
	builds           map[string]*chapterBuild
	activeTrackID    string
	activeSetAt      time.Time
	queuedPrefetchID string
	r2Uploading      map[string]bool
	liveProgress     map[string]cache.DownloadProgress
	clipMu           sync.Mutex
	clipFlight       map[string]*clipFlight

	onProgress func(cache.DownloadProgress)
	onDuration func(trackID string, durationSec int)

	rootCtx    context.Context
	rootCancel context.CancelFunc
	closed     bool
	bgWG       sync.WaitGroup
}

type Config struct {
	SiteURL     string
	Password    string
	AudioDir    string // shared or dedicated directory for cached .mp3 chapters
	WorkDir     string // metadata, scripts, lyrics & individual TTS clip cache
	NodeBin     string
	DialContext func(ctx context.Context, network, addr string) (net.Conn, error)
}

func NewManager(cfg Config) *Manager {
	site := strings.TrimRight(strings.TrimSpace(cfg.SiteURL), "/")
	if site == "" {
		site = DefaultSiteURL
	}
	pw := strings.TrimSpace(cfg.Password)
	if pw == "" {
		pw = DefaultPassword
	}
	nodeBin := strings.TrimSpace(cfg.NodeBin)
	if nodeBin == "" {
		nodeBin = "node"
	}
	workDir := cfg.WorkDir
	if workDir == "" {
		workDir = filepath.Join(cfg.AudioDir, "listening")
	}
	clipsDir := filepath.Join(workDir, "clips")
	srcDir := filepath.Join(workDir, "src")
	_ = os.MkdirAll(cfg.AudioDir, 0755)
	_ = os.MkdirAll(clipsDir, 0755)
	_ = os.MkdirAll(srcDir, 0755)

	tr := &http.Transport{
		DialContext:           cfg.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   12 * time.Second,
		ResponseHeaderTimeout: 45 * time.Second,
	}

	rootCtx, rootCancel := context.WithCancel(context.Background())
	m := &Manager{
		siteURL:      site,
		password:     pw,
		audioDir:     cfg.AudioDir,
		workDir:      workDir,
		clipsDir:     clipsDir,
		srcDir:       srcDir,
		nodeBin:      nodeBin,
		httpClient:   &http.Client{Transport: tr, Timeout: 60 * time.Second},
		chapterByNum: map[int]*Chapter{},
		r2ReadyKeys:  map[string]bool{},
		builds:       map[string]*chapterBuild{},
		r2Uploading:  map[string]bool{},
		liveProgress: map[string]cache.DownloadProgress{},
		clipFlight:   map[string]*clipFlight{},
		rootCtx:      rootCtx,
		rootCancel:   rootCancel,
	}
	m.loadDiskCatalogCache()
	return m
}

// Close cancels in-flight background preloads/uploads and waits for background goroutines to finish.
func (m *Manager) Close() {
	m.buildMu.Lock()
	if !m.closed {
		m.closed = true
		if m.rootCancel != nil {
			m.rootCancel()
		}
		for _, b := range m.builds {
			b.mu.Lock()
			cancel := b.cancel
			b.canceled = true
			b.mu.Unlock()
			if cancel != nil {
				cancel()
			}
		}
	}
	m.buildMu.Unlock()
	m.bgWG.Wait()
}

func (m *Manager) goBg(fn func()) {
	m.buildMu.Lock()
	if m.closed {
		m.buildMu.Unlock()
		return
	}
	m.bgWG.Add(1)
	m.buildMu.Unlock()
	go func() {
		defer m.bgWG.Done()
		fn()
	}()
}

func (m *Manager) SetOnProgress(fn func(cache.DownloadProgress)) {
	m.buildMu.Lock()
	m.onProgress = fn
	m.buildMu.Unlock()
}

func (m *Manager) SetOnDuration(fn func(trackID string, durationSec int)) {
	m.buildMu.Lock()
	m.onDuration = fn
	m.buildMu.Unlock()
}

func (m *Manager) emitProgress(p cache.DownloadProgress) {
	p.UpdatedAt = time.Now().UnixMilli()
	m.buildMu.Lock()
	if p.VideoID != "" {
		if p.Stage == "" || p.Stage == "cached" {
			delete(m.liveProgress, p.VideoID)
		} else {
			m.liveProgress[p.VideoID] = p
		}
	}
	cb := m.onProgress
	m.buildMu.Unlock()
	if cb != nil {
		cb(p)
	}
}

func (m *Manager) emitDuration(trackID string, sec int) {
	if sec <= 0 {
		return
	}
	m.buildMu.Lock()
	cb := m.onDuration
	m.buildMu.Unlock()
	if cb != nil {
		cb(trackID, sec)
	}
}

func (m *Manager) mp3Path(trackID string) string {
	return filepath.Join(m.audioDir, trackID+"_v2.mp3")
}

func (m *Manager) legacyMP3Path(trackID string) string {
	return filepath.Join(m.audioDir, trackID+".mp3")
}

func (m *Manager) rawMP3DurationSec(rawBytes int) int {
	sec := int(math.Round(float64(rawBytes) / float64(rawBytesPerSec)))
	if sec <= 0 {
		sec = 1
	}
	return sec
}

func (m *Manager) lyricsPath(trackID string) string {
	return filepath.Join(m.workDir, trackID+".lyrics.json")
}

func (m *Manager) catalogCachePath() string {
	return filepath.Join(m.workDir, "catalog.json")
}

func (m *Manager) coverCachePath() string {
	return filepath.Join(m.workDir, "cover.png")
}

func (m *Manager) cachedMP3Duration(trackID string) (string, int, bool) {
	p := m.mp3Path(trackID)
	info, err := os.Stat(p)
	if err != nil || info.Size() < rawFrameBytes {
		return "", 0, false
	}
	bps := ampBytesPerSec
	if !hasFFmpeg() {
		bps = rawBytesPerSec
	}
	sec := int(math.Round(float64(info.Size()) / float64(bps)))
	if sec <= 0 {
		sec = 1
	}
	return p, sec, true
}

type persistedCatalog struct {
	Chapters    []Chapter       `json:"chapters"`
	R2ReadyKeys map[string]bool `json:"r2_ready_keys"`
	UpdatedAt   time.Time       `json:"updated_at"`
}

func (m *Manager) loadDiskCatalogCache() {
	raw, err := os.ReadFile(m.catalogCachePath())
	if err != nil {
		return
	}
	var pc persistedCatalog
	if json.Unmarshal(raw, &pc) != nil || len(pc.Chapters) == 0 {
		return
	}
	m.catMu.Lock()
	m.applyChaptersLocked(pc.Chapters, pc.R2ReadyKeys)
	m.catalogFetched = pc.UpdatedAt
	m.catMu.Unlock()
}

func (m *Manager) saveDiskCatalogCache(chapters []Chapter, r2Keys map[string]bool) {
	pc := persistedCatalog{
		Chapters:    chapters,
		R2ReadyKeys: r2Keys,
		UpdatedAt:   time.Now(),
	}
	if raw, err := json.Marshal(pc); err == nil {
		tmp := m.catalogCachePath() + ".tmp"
		if os.WriteFile(tmp, raw, 0644) == nil {
			_ = os.Rename(tmp, m.catalogCachePath())
		}
	}
}

func (m *Manager) applyChaptersLocked(chapters []Chapter, r2Keys map[string]bool) {
	sort.Slice(chapters, func(i, j int) bool { return chapters[i].N < chapters[j].N })
	byNum := make(map[int]*Chapter, len(chapters))
	groupMap := map[string]*Group{}
	var groupOrder []string

	for i := range chapters {
		chapters[i].ID = TrackID(chapters[i].N)
		ch := &chapters[i]
		byNum[ch.N] = ch
		g, exists := groupMap[ch.GroupID]
		if !exists {
			g = &Group{
				ID:        ch.GroupID,
				Index:     ch.GroupIndex,
				Title:     ch.Group,
				Range:     ch.Range,
				Thumbnail: CoverURLPath,
			}
			groupMap[ch.GroupID] = g
			groupOrder = append(groupOrder, ch.GroupID)
		}
		g.Count++
	}

	groups := make([]Group, 0, len(groupOrder))
	for _, gid := range groupOrder {
		groups = append(groups, *groupMap[gid])
	}

	m.chapters = chapters
	m.chapterByNum = byNum
	m.groups = groups
	if r2Keys != nil {
		m.r2ReadyKeys = r2Keys
	}
}

// ensureCookie authenticates with cv.11100.top/api/interview-auth and returns the interview_auth cookie.
func (m *Manager) ensureCookie(ctx context.Context, forceRefresh bool) (string, error) {
	m.authMu.Lock()
	if !forceRefresh && m.authCookie != "" {
		c := m.authCookie
		m.authMu.Unlock()
		return c, nil
	}
	m.authMu.Unlock()

	body, _ := json.Marshal(map[string]string{"password": m.password})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.siteURL+"/api/interview-auth", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("listening auth failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("listening auth HTTP %d", resp.StatusCode)
	}

	var cookieKV string
	for _, c := range resp.Cookies() {
		if c.Name == "interview_auth" && c.Value != "" {
			cookieKV = c.Name + "=" + c.Value
			break
		}
	}
	if cookieKV == "" {
		// Fallback raw header parse
		for _, raw := range resp.Header.Values("Set-Cookie") {
			part := strings.TrimSpace(strings.Split(raw, ";")[0])
			if strings.HasPrefix(part, "interview_auth=") {
				cookieKV = part
				break
			}
		}
	}
	if cookieKV == "" {
		return "", errors.New("listening auth returned no interview_auth cookie")
	}

	m.authMu.Lock()
	m.authCookie = cookieKV
	m.authMu.Unlock()
	return cookieKV, nil
}

func (m *Manager) authedDo(ctx context.Context, method, pathOrURL string, contentType string, payload []byte) (*http.Response, error) {
	target := pathOrURL
	if !strings.HasPrefix(target, "http://") && !strings.HasPrefix(target, "https://") {
		target = m.siteURL + "/" + strings.TrimLeft(target, "/")
	}
	for attempt := 0; attempt < 2; attempt++ {
		cookie, err := m.ensureCookie(ctx, attempt > 0)
		if err != nil {
			return nil, err
		}
		var bodyReader io.Reader
		if payload != nil {
			bodyReader = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(ctx, method, target, bodyReader)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Cookie", cookie)
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		resp, err := m.httpClient.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			_ = resp.Body.Close()
			continue
		}
		return resp, nil
	}
	return nil, errors.New("listening request unauthorized")
}

func (m *Manager) fetchScriptText(ctx context.Context, relSrc string) (string, error) {
	cacheName := shortSHA256Hex(relSrc) + ".js"
	cacheFile := filepath.Join(m.srcDir, cacheName)
	if strings.Contains(relSrc, "?v=") {
		if b, err := os.ReadFile(cacheFile); err == nil && len(b) > 0 {
			return string(b), nil
		}
	}

	resp, err := m.authedDo(ctx, http.MethodGet, relSrc, "", nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("fetch %s: HTTP %d", relSrc, resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return "", err
	}
	if strings.Contains(relSrc, "?v=") {
		_ = os.WriteFile(cacheFile, b, 0644)
	}
	return string(b), nil
}

func (m *Manager) fetchR2ReadyKeys(ctx context.Context) map[string]bool {
	rctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	resp, err := m.authedDo(rctx, http.MethodGet, "/api/listening-file", "", nil)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var res struct {
		Files []string `json:"files"`
	}
	if json.NewDecoder(resp.Body).Decode(&res) != nil {
		return nil
	}
	out := make(map[string]bool, len(res.Files))
	for _, f := range res.Files {
		out[f] = true
	}
	return out
}

func (m *Manager) ensureCatalog(ctx context.Context, forceRefresh bool) error {
	m.catMu.Lock()
	hasCached := len(m.chapters) > 0
	freshEnough := hasCached && time.Since(m.catalogFetched) < 15*time.Minute
	if !forceRefresh && freshEnough {
		m.catMu.Unlock()
		return nil
	}
	if m.catLoading != nil {
		wait := m.catLoading
		m.catMu.Unlock()
		select {
		case <-wait:
			m.catMu.Lock()
			ok := len(m.chapters) > 0
			m.catMu.Unlock()
			if ok {
				return nil
			}
			return errors.New("listening catalog load failed")
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	wait := make(chan struct{})
	m.catLoading = wait
	m.catMu.Unlock()

	defer func() {
		m.catMu.Lock()
		m.catLoading = nil
		close(wait)
		m.catMu.Unlock()
	}()

	chapters, r2Keys, err := m.fetchAndParseCatalog(ctx)
	if err != nil {
		if hasCached {
			log.Printf("listening: refresh catalog failed (%v); serving cached %d chapters", err, len(m.chapters))
			return nil
		}
		return err
	}

	m.catMu.Lock()
	m.applyChaptersLocked(chapters, r2Keys)
	m.catalogFetched = time.Now()
	m.catMu.Unlock()
	m.saveDiskCatalogCache(chapters, r2Keys)
	log.Printf("listening: loaded %d chapters across %d groups from %s (r2_bundles=%d)",
		len(chapters), len(m.groups), m.siteURL, len(r2Keys))
	return nil
}

func (m *Manager) fetchAndParseCatalog(ctx context.Context) ([]Chapter, map[string]bool, error) {
	resp, err := m.authedDo(ctx, http.MethodGet, "/listening", "", nil)
	if err != nil {
		return nil, nil, err
	}
	htmlBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	_ = resp.Body.Close()
	if readErr != nil {
		return nil, nil, readErr
	}
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("fetch /listening: HTTP %d", resp.StatusCode)
	}

	matches := scriptSrcRe.FindAllStringSubmatch(string(htmlBytes), -1)
	var srcs []string
	for _, m0 := range matches {
		s := m0[1]
		pathOnly := strings.Split(s, "?")[0]
		if strings.HasSuffix(pathOnly, "/app.js") {
			continue
		}
		srcs = append(srcs, s)
	}
	if len(srcs) < 3 {
		return nil, nil, fmt.Errorf("unexpected /listening HTML: found %d script tags", len(srcs))
	}

	type scriptItem struct {
		Name string `json:"name"`
		Code string `json:"code"`
	}
	files := make([]scriptItem, len(srcs))
	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
		sem      = make(chan struct{}, 8)
	)
	for i, src := range srcs {
		wg.Add(1)
		go func(idx int, rel string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()

			code, err := m.fetchScriptText(ctx, rel)
			if err != nil {
				errMu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				errMu.Unlock()
				return
			}
			files[idx] = scriptItem{
				Name: strings.Split(rel, "?")[0],
				Code: code,
			}
		}(i, src)
	}

	var r2Keys map[string]bool
	wg.Add(1)
	go func() {
		defer wg.Done()
		r2Keys = m.fetchR2ReadyKeys(ctx)
	}()
	wg.Wait()
	if firstErr != nil {
		return nil, nil, firstErr
	}
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}

	inJSON, err := json.Marshal(map[string]any{"files": files})
	if err != nil {
		return nil, nil, err
	}
	nodeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(nodeCtx, m.nodeBin, "-e", nodeExtractScript)
	cmd.Stdin = bytes.NewReader(inJSON)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, nil, fmt.Errorf("parse listening scripts via node: %s", msg)
	}

	var parsed struct {
		Chapters []Chapter `json:"chapters"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &parsed); err != nil {
		return nil, nil, fmt.Errorf("decode parsed chapters: %w", err)
	}
	if len(parsed.Chapters) == 0 {
		return nil, nil, errors.New("parsed 0 listening chapters")
	}
	return parsed.Chapters, r2Keys, nil
}

func (m *Manager) chapterToTrack(ch *Chapter, r2Ready map[string]bool) ChapterTrack {
	dur := ch.EstDuration
	_, diskDur, onDisk := m.cachedMP3Duration(ch.ID)
	if onDisk && diskDur > 0 {
		dur = diskDur
	}
	ready := onDisk || (r2Ready != nil && r2Ready[ch.FileKey])
	return ChapterTrack{
		Track: ytm.Track{
			ID:        ch.ID,
			Title:     fmt.Sprintf("%02d. %s", ch.N, ch.Title),
			Artist:    fmt.Sprintf("%s · %s & %s", ch.Group, ch.QName, ch.AName),
			Album:     "Resume Listening",
			Duration:  dur,
			Thumbnail: CoverURLPath,
		},
		Chapter: ch.N,
		Group:   ch.Group,
		GroupID: ch.GroupID,
		Range:   ch.Range,
		Ready:   ready,
	}
}

// Catalog returns all groups and chapters (optionally refreshing from cv.11100.top).
func (m *Manager) Catalog(ctx context.Context, refresh bool) (*CatalogResponse, error) {
	if err := m.ensureCatalog(ctx, refresh); err != nil {
		return nil, err
	}
	if refresh {
		if keys := m.fetchR2ReadyKeys(ctx); keys != nil {
			m.catMu.Lock()
			m.r2ReadyKeys = keys
			m.catMu.Unlock()
		}
	}

	m.catMu.Lock()
	groups := make([]Group, len(m.groups))
	copy(groups, m.groups)
	tracks := make([]ChapterTrack, 0, len(m.chapters))
	for i := range m.chapters {
		tracks = append(tracks, m.chapterToTrack(&m.chapters[i], m.r2ReadyKeys))
	}
	m.catMu.Unlock()

	return &CatalogResponse{
		SiteURL: m.siteURL,
		Groups:  groups,
		Tracks:  tracks,
	}, nil
}

// CachedCatalog returns the in-memory/disk cached catalog immediately without network calls.
func (m *Manager) CachedCatalog() (*CatalogResponse, bool) {
	m.catMu.Lock()
	defer m.catMu.Unlock()
	if len(m.chapters) == 0 {
		return nil, false
	}
	groups := make([]Group, len(m.groups))
	copy(groups, m.groups)
	tracks := make([]ChapterTrack, 0, len(m.chapters))
	for i := range m.chapters {
		tracks = append(tracks, m.chapterToTrack(&m.chapters[i], m.r2ReadyKeys))
	}
	return &CatalogResponse{
		SiteURL: m.siteURL,
		Groups:  groups,
		Tracks:  tracks,
	}, true
}

// GroupsForContacts returns playlist-style entries for F50 PBAP Contacts (R 01 Technical (1–12), ...).
func (m *Manager) GroupsForContacts(ctx context.Context) ([]ytm.Playlist, error) {
	if err := m.ensureCatalog(ctx, false); err != nil {
		return nil, err
	}
	m.catMu.Lock()
	defer m.catMu.Unlock()
	out := make([]ytm.Playlist, 0, len(m.groups))
	for _, g := range m.groups {
		label := fmt.Sprintf("%02d %s (%s)", g.Index, g.Title, strings.ReplaceAll(g.Range, "–", "-"))
		out = append(out, ytm.Playlist{
			ID:        g.ID,
			Title:     label,
			Count:     fmt.Sprintf("%d chapters", g.Count),
			Thumbnail: CoverURLPath,
		})
	}
	return out, nil
}

// TracksForGroup returns playable ytm.Tracks for all chapters (groupID == "") or a specific groupID.
func (m *Manager) TracksForGroup(ctx context.Context, groupID string) (string, []ytm.Track, error) {
	if err := m.ensureCatalog(ctx, false); err != nil {
		return "", nil, err
	}
	m.catMu.Lock()
	defer m.catMu.Unlock()

	title := "Resume Listening"
	if groupID != "" {
		for _, g := range m.groups {
			if g.ID == groupID || strings.EqualFold(g.Title, groupID) {
				title = fmt.Sprintf("%s (%s)", g.Title, g.Range)
				groupID = g.ID
				break
			}
		}
	}

	var tracks []ytm.Track
	for i := range m.chapters {
		ch := &m.chapters[i]
		if groupID != "" && ch.GroupID != groupID {
			continue
		}
		tracks = append(tracks, m.chapterToTrack(ch, m.r2ReadyKeys).Track)
	}
	if len(tracks) == 0 {
		return "", nil, fmt.Errorf("listening group %q not found", groupID)
	}
	return title, tracks, nil
}

func (m *Manager) getChapter(ctx context.Context, chapterNum int) (*Chapter, error) {
	if err := m.ensureCatalog(ctx, false); err != nil {
		return nil, err
	}
	m.catMu.Lock()
	defer m.catMu.Unlock()
	ch, ok := m.chapterByNum[chapterNum]
	if !ok {
		return nil, fmt.Errorf("listening chapter %d not found", chapterNum)
	}
	cp := *ch
	return &cp, nil
}

// ServeCover proxies and caches listening/cover.png from cv.11100.top.
func (m *Manager) ServeCover(w http.ResponseWriter, r *http.Request) {
	fp := m.coverCachePath()
	if info, err := os.Stat(fp); err == nil && info.Size() > 128 {
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		http.ServeFile(w, r, fp)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	resp, err := m.authedDo(ctx, http.MethodGet, "/listening/cover.png", "", nil)
	if err == nil {
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
		_ = resp.Body.Close()
		if readErr == nil && resp.StatusCode == http.StatusOK && len(data) > 128 {
			_ = os.WriteFile(fp, data, 0644)
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Cache-Control", "public, max-age=86400")
			_, _ = w.Write(data)
			return
		}
	}
	http.Redirect(w, r, "/icon-512.png", http.StatusTemporaryRedirect)
}

func uniqueClips(clips []Clip) []Clip {
	seen := make(map[string]bool, len(clips))
	out := make([]Clip, 0, len(clips))
	for _, c := range clips {
		k := clipKey(c.Voice, c.Text)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, c)
	}
	return out
}

type lyricBuilder struct {
	ch            *Chapter
	lines         []ytm.LyricLine
	lastPartAdded int
}

func newLyricBuilder(ch *Chapter) *lyricBuilder {
	return &lyricBuilder{
		ch:            ch,
		lastPartAdded: -1,
	}
}

func (lb *lyricBuilder) addClip(c Clip, startMs, endMs int) {
	ch := lb.ch
	if c.Item < 0 {
		lb.lines = append(lb.lines, ytm.LyricLine{
			Text:    fmt.Sprintf("Chapter %d · %s", ch.N, ch.Title),
			StartMs: startMs,
			EndMs:   endMs,
		})
		return
	}
	if c.Item >= len(ch.Items) {
		return
	}

	// Emit any unspoken section heading ("# Basics") that precedes this item right inside the section-break silence.
	for idx := lb.lastPartAdded + 1; idx < c.Item; idx++ {
		if ch.Items[idx].Kind == "part" && !ch.Items[idx].Spoken {
			partStart := startMs - 600
			if partStart < 0 {
				partStart = 0
			}
			if len(lb.lines) > 0 && partStart <= lb.lines[len(lb.lines)-1].StartMs {
				partStart = startMs
			}
			lb.lines = append(lb.lines, ytm.LyricLine{
				Text:    "── " + ch.Items[idx].En + " ──",
				StartMs: partStart,
				EndMs:   startMs,
			})
			lb.lastPartAdded = idx
		}
	}
	if c.Item > lb.lastPartAdded {
		lb.lastPartAdded = c.Item
	}

	it := ch.Items[c.Item]
	speaker := ch.AName
	if it.Who == "q" {
		speaker = ch.QName
	}

	switch c.Kind {
	case "part":
		lb.lines = append(lb.lines, ytm.LyricLine{
			Text:    "── " + it.En + " ──",
			StartMs: startMs,
			EndMs:   endMs,
		})
	case "line":
		lb.lines = append(lb.lines, ytm.LyricLine{
			Text:    speaker + ": " + it.En,
			StartMs: startMs,
			EndMs:   endMs,
		})
	case "teach":
		text := ""
		if it.Word != nil {
			text = fmt.Sprintf("💡 %s — %s (%s)", it.Word.En, it.Word.Def, it.Word.Zh)
		} else {
			text = "💡 " + c.Text
		}
		// Merge consecutive EN + ZH teach clips for the same word into one timed line.
		if n := len(lb.lines); n > 0 && lb.lines[n-1].Text == text {
			lb.lines[n-1].EndMs = endMs
			return
		}
		lb.lines = append(lb.lines, ytm.LyricLine{
			Text:    text,
			StartMs: startMs,
			EndMs:   endMs,
		})
	case "again":
		lb.lines = append(lb.lines, ytm.LyricLine{
			Text:    "↻ " + speaker + ": " + it.En,
			StartMs: startMs,
			EndMs:   endMs,
		})
	case "word":
		text := fmt.Sprintf("📖 %s — %s", it.En, it.Zh)
		if n := len(lb.lines); n > 0 && lb.lines[n-1].Text == text {
			lb.lines[n-1].EndMs = endMs
			return
		}
		lb.lines = append(lb.lines, ytm.LyricLine{
			Text:    text,
			StartMs: startMs,
			EndMs:   endMs,
		})
	}
}

func (lb *lyricBuilder) build(trackID string, synced bool) *ytm.LyricsData {
	plainParts := make([]string, 0, len(lb.lines))
	for _, ln := range lb.lines {
		plainParts = append(plainParts, ln.Text)
	}
	src := fmt.Sprintf("Listening · cv.11100.top · %s & %s", lb.ch.QName, lb.ch.AName)
	lines := lb.lines
	if !synced {
		lines = []ytm.LyricLine{}
	}
	return &ytm.LyricsData{
		VideoID:       trackID,
		Lyrics:        strings.Join(plainParts, "\n"),
		Lines:         lines,
		HasTimestamps: synced && len(lines) > 0,
		Source:        src,
	}
}

// Lyrics returns synchronized (if audio assembled) or plain dialogue transcript + vocabulary cards for trackID.
func (m *Manager) Lyrics(ctx context.Context, trackID string, refresh bool) (*ytm.LyricsData, error) {
	n, ok := ParseTrackID(trackID)
	if !ok {
		return nil, fmt.Errorf("invalid listening track id: %q", trackID)
	}
	if !refresh {
		if raw, err := os.ReadFile(m.lyricsPath(trackID)); err == nil {
			var ld ytm.LyricsData
			if json.Unmarshal(raw, &ld) == nil && (len(ld.Lines) > 0 || ld.Lyrics != "") {
				return &ld, nil
			}
		}
	}

	ch, err := m.getChapter(ctx, n)
	if err != nil {
		return nil, err
	}

	// Build plain transcript immediately if audio has not finished assembling yet.
	lb := newLyricBuilder(ch)
	curMs := 0
	for _, c := range ch.Clips {
		curMs += c.Gap
		cps := 14.5
		if strings.HasPrefix(c.Voice, "cmn") {
			cps = 4.2
		}
		durMs := int(math.Round(float64(len([]rune(c.Text))) / cps * 1000))
		if durMs < 400 {
			durMs = 400
		}
		lb.addClip(c, curMs, curMs+durMs)
		curMs += durMs
	}
	return lb.build(trackID, false), nil
}

func (m *Manager) saveLyrics(trackID string, ld *ytm.LyricsData) {
	if ld == nil {
		return
	}
	if raw, err := json.Marshal(ld); err == nil {
		tmp := m.lyricsPath(trackID) + ".tmp"
		if os.WriteFile(tmp, raw, 0644) == nil {
			_ = os.Rename(tmp, m.lyricsPath(trackID))
		}
	}
}

func (m *Manager) clipDiskPath(voice, text string) string {
	return filepath.Join(m.clipsDir, shortSHA256Hex(clipKey(voice, text))+".mp3")
}

func (m *Manager) readCachedClip(voice, text string) ([]byte, bool) {
	b, err := os.ReadFile(m.clipDiskPath(voice, text))
	if err != nil || !validMP3Clip(b) {
		return nil, false
	}
	return b, true
}

func (m *Manager) writeCachedClip(voice, text string, data []byte) {
	if !validMP3Clip(data) {
		return
	}
	fp := m.clipDiskPath(voice, text)
	tmp := fmt.Sprintf("%s.tmp.%d", fp, time.Now().UnixNano())
	if os.WriteFile(tmp, data, 0644) == nil {
		_ = os.Rename(tmp, fp)
	}
}

func (m *Manager) fetchSingleClip(ctx context.Context, voice, text, link string) ([]byte, string, error) {
	if b, ok := m.readCachedClip(voice, text); ok {
		return b, "disk", nil
	}

	key := clipKey(voice, text)
	m.clipMu.Lock()
	if fl, ok := m.clipFlight[key]; ok {
		m.clipMu.Unlock()
		select {
		case <-fl.done:
			return fl.bytes, fl.source, fl.err
		case <-ctx.Done():
			return nil, "", ctx.Err()
		}
	}
	fl := &clipFlight{done: make(chan struct{})}
	m.clipFlight[key] = fl
	m.clipMu.Unlock()

	go func() {
		defer func() {
			m.clipMu.Lock()
			delete(m.clipFlight, key)
			m.clipMu.Unlock()
			close(fl.done)
		}()

		payload, _ := json.Marshal(map[string]string{
			"text":      text,
			"voiceName": voice,
			"link":      link,
		})
		var lastErr error
		for turn := 1; turn <= 8; turn++ {
			reqCtx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
			resp, err := m.authedDo(reqCtx, http.MethodPost, "/api/tts", "application/json", payload)
			if err == nil {
				data, readErr := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
				_ = resp.Body.Close()
				cancel()
				if readErr == nil && resp.StatusCode == http.StatusOK && validMP3Clip(data) {
					src := resp.Header.Get("X-Sound-From")
					if src == "" {
						src = "r2"
					}
					m.writeCachedClip(voice, text, data)
					fl.bytes = data
					fl.source = src
					return
				}
				if resp.StatusCode == http.StatusUnauthorized {
					fl.err = errors.New("cv.11100.top TTS unauthorized")
					return
				}
				lastErr = fmt.Errorf("TTS HTTP %d", resp.StatusCode)
			} else {
				cancel()
				lastErr = err
			}
			if turn < 8 {
				time.Sleep(time.Duration(2*turn) * time.Second)
			}
		}
		fl.err = lastErr
	}()

	select {
	case <-fl.done:
		return fl.bytes, fl.source, fl.err
	case <-ctx.Done():
		return nil, "", ctx.Err()
	}
}

func (m *Manager) tryFetchR2ChapterBundle(ctx context.Context, ch *Chapter) (map[string][]byte, error) {
	u := "/api/listening-file?name=" + url.QueryEscape(ch.FileKey)
	rctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	resp, err := m.authedDo(rctx, http.MethodGet, u, "", nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 25*1024*1024))
	if err != nil {
		return nil, err
	}
	nl := bytes.IndexByte(data, '\n')
	if nl <= 0 {
		return nil, errors.New("invalid chapter bundle header")
	}
	var sizes []int
	if err := json.Unmarshal(data[:nl], &sizes); err != nil {
		return nil, err
	}
	uniq := uniqueClips(ch.Clips)
	if len(sizes) != len(uniq) {
		return nil, fmt.Errorf("bundle clip count mismatch: got %d want %d", len(sizes), len(uniq))
	}
	total := 0
	for _, s := range sizes {
		if s <= 0 || s%rawFrameBytes != 0 {
			return nil, errors.New("invalid clip frame size in bundle")
		}
		total += s
	}
	if total != len(data)-nl-1 {
		return nil, errors.New("bundle byte length mismatch")
	}

	clipMap := make(map[string][]byte, len(uniq))
	at := nl + 1
	for i, c := range uniq {
		part := data[at : at+sizes[i]]
		at += sizes[i]
		if !validMP3Clip(part) {
			return nil, errors.New("corrupt MP3 frame in bundle")
		}
		clipMap[clipKey(c.Voice, c.Text)] = part
	}
	return clipMap, nil
}

func (m *Manager) isR2Ready(fileKey string) bool {
	if fileKey == "" {
		return false
	}
	m.catMu.Lock()
	ok := m.r2ReadyKeys != nil && m.r2ReadyKeys[fileKey]
	m.catMu.Unlock()
	return ok
}

func (m *Manager) markR2Ready(fileKey string) {
	if fileKey == "" {
		return
	}
	m.catMu.Lock()
	if m.r2ReadyKeys == nil {
		m.r2ReadyKeys = map[string]bool{}
	}
	changed := !m.r2ReadyKeys[fileKey]
	m.r2ReadyKeys[fileKey] = true
	var chaptersCopy []Chapter
	var keysCopy map[string]bool
	if changed && len(m.chapters) > 0 {
		chaptersCopy = make([]Chapter, len(m.chapters))
		copy(chaptersCopy, m.chapters)
		keysCopy = make(map[string]bool, len(m.r2ReadyKeys))
		for k, v := range m.r2ReadyKeys {
			keysCopy[k] = v
		}
	}
	m.catMu.Unlock()
	if len(chaptersCopy) > 0 {
		m.saveDiskCatalogCache(chaptersCopy, keysCopy)
	}
}

func (m *Manager) uploadR2ChapterBundle(ch *Chapter, clipMap map[string][]byte) {
	if ch == nil || ch.FileKey == "" || m.isR2Ready(ch.FileKey) {
		return
	}
	m.buildMu.Lock()
	if m.r2Uploading[ch.FileKey] {
		m.buildMu.Unlock()
		return
	}
	m.r2Uploading[ch.FileKey] = true
	m.buildMu.Unlock()
	defer func() {
		m.buildMu.Lock()
		delete(m.r2Uploading, ch.FileKey)
		m.buildMu.Unlock()
	}()

	uniq := uniqueClips(ch.Clips)
	sizes := make([]int, len(uniq))
	totalAudio := 0
	for i, c := range uniq {
		b := clipMap[clipKey(c.Voice, c.Text)]
		if !validMP3Clip(b) {
			return
		}
		sizes[i] = len(b)
		totalAudio += len(b)
	}
	hdr, err := json.Marshal(sizes)
	if err != nil {
		return
	}
	bundle := make([]byte, 0, len(hdr)+1+totalAudio)
	bundle = append(bundle, hdr...)
	bundle = append(bundle, '\n')
	for _, c := range uniq {
		bundle = append(bundle, clipMap[clipKey(c.Voice, c.Text)]...)
	}

	u := "/api/listening-file?name=" + url.QueryEscape(ch.FileKey)
	for attempt := 1; attempt <= 3; attempt++ {
		if m.rootCtx.Err() != nil {
			return
		}
		ctx, cancel := context.WithTimeout(m.rootCtx, 45*time.Second)
		resp, err := m.authedDo(ctx, http.MethodPut, u, "application/octet-stream", bundle)
		if err == nil {
			_ = resp.Body.Close()
			cancel()
			if resp.StatusCode == http.StatusOK {
				m.markR2Ready(ch.FileKey)
				log.Printf("listening: uploaded whole-chapter R2 bundle %s (%.2f MB)", ch.FileKey, float64(len(bundle))/(1024*1024))
				return
			}
			if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests {
				log.Printf("listening: upload R2 bundle %s HTTP %d", ch.FileKey, resp.StatusCode)
				return
			}
			err = fmt.Errorf("HTTP %d", resp.StatusCode)
		} else {
			cancel()
		}
		if attempt == 3 {
			log.Printf("listening: upload R2 bundle %s failed: %v", ch.FileKey, err)
			return
		}
		time.Sleep(time.Duration(attempt*2) * time.Second)
	}
}

func (m *Manager) assembleAndPersist(ch *Chapter, clipMap map[string][]byte) (string, int, error) {
	var out bytes.Buffer
	lb := newLyricBuilder(ch)
	for _, c := range ch.Clips {
		quietCount := int(math.Round(float64(c.Gap) / 24.0))
		for i := 0; i < quietCount; i++ {
			out.Write(quietFrame[:])
		}
		startMs := out.Len() / 4
		part := clipMap[clipKey(c.Voice, c.Text)]
		if len(part) == 0 {
			return "", 0, fmt.Errorf("missing clip bytes for %q", c.Text)
		}
		out.Write(part)
		endMs := out.Len() / 4
		lb.addClip(c, startMs, endMs)
	}

	rawMP3 := out.Bytes()
	durSec := m.rawMP3DurationSec(len(rawMP3))
	mp3Bytes, _ := amplifyMP3Bytes(context.Background(), rawMP3)

	finalPath := m.mp3Path(ch.ID)
	tmpPath := fmt.Sprintf("%s.tmp.%d", finalPath, time.Now().UnixNano())
	if err := os.WriteFile(tmpPath, mp3Bytes, 0644); err != nil {
		return "", 0, err
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		_ = os.Remove(tmpPath)
		return "", 0, err
	}
	_ = os.Remove(m.legacyMP3Path(ch.ID))

	m.saveLyrics(ch.ID, lb.build(ch.ID, true))
	m.emitDuration(ch.ID, durSec)
	return finalPath, durSec, nil
}

func (m *Manager) cancelBackgroundBuildsLocked(keepIDs ...string) {
	keep := make(map[string]bool, len(keepIDs))
	for _, id := range keepIDs {
		if id != "" {
			keep[id] = true
		}
	}
	for id, b := range m.builds {
		if keep[id] {
			continue
		}
		b.mu.Lock()
		fg := b.foreground
		done := b.done
		cancel := b.cancel
		if !fg && !done {
			b.canceled = true
		}
		b.mu.Unlock()
		if !fg && !done {
			delete(m.builds, id)
			if cancel != nil {
				cancel()
			}
		}
	}
}

func (m *Manager) hasActiveForegroundBuildLocked() bool {
	if m.activeTrackID != "" {
		if b, ok := m.builds[m.activeTrackID]; ok {
			b.mu.Lock()
			done := b.done
			b.mu.Unlock()
			if !done {
				return true
			}
		}
		if _, _, onDisk := m.cachedMP3Duration(m.activeTrackID); !onDisk && time.Since(m.activeSetAt) < 10*time.Second {
			return true
		}
	}
	for _, b := range m.builds {
		b.mu.Lock()
		busy := b.foreground && !b.done
		b.mu.Unlock()
		if busy {
			return true
		}
	}
	return false
}

func (m *Manager) startOrJoinBuild(ch *Chapter, foreground bool) *chapterBuild {
	m.buildMu.Lock()
	if foreground {
		m.cancelBackgroundBuildsLocked(ch.ID)
	}
	if b, ok := m.builds[ch.ID]; ok {
		if foreground {
			b.mu.Lock()
			b.foreground = true
			b.mu.Unlock()
		}
		m.buildMu.Unlock()
		return b
	}
	parentCtx, jobCancel := context.WithCancel(m.rootCtx)
	b := newChapterBuild(foreground, jobCancel)
	m.builds[ch.ID] = b
	m.buildMu.Unlock()

	m.goBg(func() {
		defer func() {
			jobCancel()
			m.buildMu.Lock()
			if cur, ok := m.builds[ch.ID]; ok && cur == b {
				delete(m.builds, ch.ID)
			}
			m.buildMu.Unlock()
			m.goBg(m.triggerQueuedPrefetch)
		}()
		m.runChapterBuild(parentCtx, ch, b)
	})
	return b
}

func (m *Manager) runChapterBuild(parentCtx context.Context, ch *Chapter, b *chapterBuild) {
	ctx, cancel := context.WithTimeout(parentCtx, 6*time.Minute)
	defer cancel()

	m.emitProgress(cache.DownloadProgress{
		VideoID: ch.ID,
		Stage:   "downloading",
		Percent: 2,
	})

	// 1) Fast path: try downloading the prebuilt single-file bundle from cv.11100.top R2.
	if clipMap, err := m.tryFetchR2ChapterBundle(ctx, ch); err == nil {
		fp, durSec, saveErr := m.assembleAndPersist(ch, clipMap)
		if saveErr == nil {
			m.markR2Ready(ch.FileKey)

			b.mu.Lock()
			b.modeResolved = true
			b.fromFile = true
			b.filePath = fp
			b.durationSec = durSec
			b.done = true
			b.broadcastLocked()
			b.mu.Unlock()

			m.emitProgress(cache.DownloadProgress{
				VideoID: ch.ID,
				Stage:   "cached",
				Percent: 100,
			})
			log.Printf("listening: cached %s (%d. %s) from R2 bundle (%ds)", ch.ID, ch.N, ch.Title, durSec)
			return
		}
	}
	if ctx.Err() != nil {
		b.mu.Lock()
		b.err = ctx.Err()
		b.done = true
		b.broadcastLocked()
		b.mu.Unlock()
		m.emitProgress(cache.DownloadProgress{VideoID: ch.ID, Stage: ""})
		return
	}

	// 2) Progressive live-streaming synthesis mode: resolve mode immediately so HTTP callers
	// start streaming clip 0 in <0.5s while remaining clips synthesize in parallel!
	b.mu.Lock()
	b.modeResolved = true
	b.fromFile = false
	b.broadcastLocked()
	b.mu.Unlock()

	totalClips := len(ch.Clips)
	if totalClips == 0 {
		b.mu.Lock()
		b.err = errors.New("chapter has 0 clips")
		b.done = true
		b.broadcastLocked()
		b.mu.Unlock()
		m.emitProgress(cache.DownloadProgress{VideoID: ch.ID, Stage: ""})
		return
	}

	// Fetch clips with 8 workers prioritized in playback order (0, 1, 2, ...),
	// pacing new Google TTS calls (~160/min across 8 workers) while R2/disk hits run full speed.
	const workers = 8
	const newClipMinDur = time.Duration(workers*60000/160) * time.Millisecond // 3000ms per worker on new Google TTS

	type clipResult struct {
		bytes []byte
		err   error
	}
	results := make([]chan clipResult, totalClips)
	for i := range results {
		results[i] = make(chan clipResult, 1)
	}

	jobIdxCh := make(chan int, totalClips)
	for i := 0; i < totalClips; i++ {
		jobIdxCh <- i
	}
	close(jobIdxCh)

	buildCtx, buildCancel := context.WithCancel(ctx)
	defer buildCancel()

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobIdxCh {
				if buildCtx.Err() != nil {
					results[idx] <- clipResult{err: buildCtx.Err()}
					continue
				}
				c := ch.Clips[idx]
				t0 := time.Now()
				data, src, err := m.fetchSingleClip(buildCtx, c.Voice, c.Text, ch.Link)
				results[idx] <- clipResult{bytes: data, err: err}
				if err != nil {
					buildCancel()
					return
				}
				if src == "new" {
					if wait := newClipMinDur - time.Since(t0); wait > 0 {
						select {
						case <-time.After(wait):
						case <-buildCtx.Done():
							return
						}
					}
				}
			}
		}()
	}

	clipMap := make(map[string][]byte, totalClips)
	lb := newLyricBuilder(ch)
	startedAt := time.Now()
	var buildErr error

	for i := 0; i < totalClips; i++ {
		res := <-results[i]
		if res.err != nil {
			buildErr = res.err
			break
		}
		c := ch.Clips[i]
		clipMap[clipKey(c.Voice, c.Text)] = res.bytes

		var seg bytes.Buffer
		quietCount := int(math.Round(float64(c.Gap) / 24.0))
		for q := 0; q < quietCount; q++ {
			seg.Write(quietFrame[:])
		}
		segBytes := seg.Bytes()

		b.mu.Lock()
		startMs := (len(b.buf) + len(segBytes)) / 4
		b.buf = append(b.buf, segBytes...)
		b.buf = append(b.buf, res.bytes...)
		endMs := len(b.buf) / 4
		curBytes := int64(len(b.buf))
		b.broadcastLocked()
		b.mu.Unlock()

		lb.addClip(c, startMs, endMs)

		pct := math.Round(float64(i+1)*1000.0/float64(totalClips)) / 10.0
		var speed int64
		if dt := time.Since(startedAt).Seconds(); dt >= 0.1 {
			speed = int64(float64(curBytes) / dt)
		}
		m.emitProgress(cache.DownloadProgress{
			VideoID:    ch.ID,
			Stage:      "downloading",
			Percent:    pct,
			Downloaded: curBytes,
			SpeedBPS:   speed,
		})
	}

	wg.Wait()

	if buildErr != nil {
		b.mu.Lock()
		wasCanceled := b.canceled || errors.Is(buildErr, context.Canceled)
		b.err = buildErr
		b.done = true
		b.broadcastLocked()
		b.mu.Unlock()
		m.emitProgress(cache.DownloadProgress{VideoID: ch.ID, Stage: ""})
		if !wasCanceled {
			log.Printf("listening: build %s failed: %v", ch.ID, buildErr)
		}
		return
	}

	// Persist completed amplified MP3 + synced transcript to disk, and upload raw whole-chapter bundle to R2.
	b.mu.Lock()
	rawMP3 := make([]byte, len(b.buf))
	copy(rawMP3, b.buf)
	fg := b.foreground
	b.mu.Unlock()

	durSec := m.rawMP3DurationSec(len(rawMP3))
	fullMP3, _ := amplifyMP3Bytes(ctx, rawMP3)

	finalPath := m.mp3Path(ch.ID)
	tmpPath := fmt.Sprintf("%s.tmp.%d", finalPath, time.Now().UnixNano())
	if err := os.WriteFile(tmpPath, fullMP3, 0644); err == nil {
		_ = os.Rename(tmpPath, finalPath)
		_ = os.Remove(m.legacyMP3Path(ch.ID))
	}
	m.saveLyrics(ch.ID, lb.build(ch.ID, true))
	m.emitDuration(ch.ID, durSec)

	if fg {
		m.emitProgress(cache.DownloadProgress{
			VideoID: ch.ID,
			Stage:   "cached",
			Percent: 100,
		})
		b.mu.Lock()
		b.filePath = finalPath
		b.durationSec = durSec
		b.done = true
		b.broadcastLocked()
		b.mu.Unlock()

		log.Printf("listening: synthesized & cached %s (%d. %s, %ds, %.2f MB)",
			ch.ID, ch.N, ch.Title, durSec, float64(len(fullMP3))/(1024*1024))
		m.goBg(func() { m.uploadR2ChapterBundle(ch, clipMap) })
		return
	}

	// Background preload: finish uploading the whole-chapter bundle to R2 before reporting completion.
	m.uploadR2ChapterBundle(ch, clipMap)
	m.emitProgress(cache.DownloadProgress{
		VideoID: ch.ID,
		Stage:   "cached",
		Percent: 100,
	})
	b.mu.Lock()
	b.filePath = finalPath
	b.durationSec = durSec
	b.done = true
	b.broadcastLocked()
	b.mu.Unlock()

	log.Printf("listening: preloaded & cached %s (%d. %s, %ds, %.2f MB) to disk and R2",
		ch.ID, ch.N, ch.Title, durSec, float64(len(fullMP3))/(1024*1024))
}

func (m *Manager) ensureCachedChapterInR2(ch *Chapter) {
	if ch == nil || ch.FileKey == "" || m.isR2Ready(ch.FileKey) {
		return
	}
	m.buildMu.Lock()
	if m.r2Uploading[ch.FileKey] {
		m.buildMu.Unlock()
		return
	}
	m.buildMu.Unlock()

	ctx, cancel := context.WithTimeout(m.rootCtx, 3*time.Minute)
	defer cancel()

	if keys := m.fetchR2ReadyKeys(ctx); keys != nil {
		if keys[ch.FileKey] {
			m.markR2Ready(ch.FileKey)
			return
		}
	} else {
		return
	}

	uniq := uniqueClips(ch.Clips)
	if len(uniq) == 0 {
		return
	}
	clipMap := make(map[string][]byte, len(uniq))
	const newClipPace = 375 * time.Millisecond // <= 160 new TTS calls/min single-worker fallback
	for _, c := range uniq {
		m.buildMu.Lock()
		busy := m.hasActiveForegroundBuildLocked()
		m.buildMu.Unlock()
		if busy {
			return
		}
		t0 := time.Now()
		b, src, err := m.fetchSingleClip(ctx, c.Voice, c.Text, ch.Link)
		if err != nil {
			return
		}
		clipMap[clipKey(c.Voice, c.Text)] = b
		if src == "new" {
			if wait := newClipPace - time.Since(t0); wait > 0 {
				time.Sleep(wait)
			}
		}
	}
	m.uploadR2ChapterBundle(ch, clipMap)
}

func (m *Manager) triggerQueuedPrefetch() {
	m.buildMu.Lock()
	if m.hasActiveForegroundBuildLocked() {
		m.buildMu.Unlock()
		return
	}
	targetID := m.queuedPrefetchID
	if targetID == "" || targetID == m.activeTrackID {
		m.buildMu.Unlock()
		return
	}
	if _, running := m.builds[targetID]; running {
		m.buildMu.Unlock()
		return
	}
	m.buildMu.Unlock()

	n, ok := ParseTrackID(targetID)
	if !ok || m.rootCtx.Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(m.rootCtx, 30*time.Second)
	if err := m.ensureCatalog(ctx, false); err != nil {
		cancel()
		return
	}
	m.catMu.Lock()
	chPtr, exists := m.chapterByNum[n]
	var ch Chapter
	if exists {
		ch = *chPtr
	}
	m.catMu.Unlock()
	cancel()
	if !exists {
		m.buildMu.Lock()
		if m.queuedPrefetchID == targetID {
			m.queuedPrefetchID = ""
		}
		m.buildMu.Unlock()
		return
	}

	if _, _, onDisk := m.cachedMP3Duration(targetID); onDisk {
		m.ensureCachedChapterInR2(&ch)
		return
	}

	m.buildMu.Lock()
	if m.hasActiveForegroundBuildLocked() || m.queuedPrefetchID != targetID {
		m.buildMu.Unlock()
		return
	}
	m.buildMu.Unlock()

	b := m.startOrJoinBuild(&ch, false)
	for {
		b.mu.Lock()
		done := b.done
		wait := b.notifyCh
		b.mu.Unlock()
		if done {
			return
		}
		<-wait
	}
}

// NotifyPlaying informs the listening manager that currentTrackID is now playing (with optional nextTrackID
// from the player queue). Once currentTrackID is cached, the next listening chapter automatically preloads
// into both local disk and Cloudflare R2 without competing with the active foreground stream.
func (m *Manager) NotifyPlaying(currentTrackID, nextTrackID string) {
	curNum, ok := ParseTrackID(currentTrackID)
	if !ok {
		if IsTrackID(nextTrackID) {
			m.Prefetch(nextTrackID)
		}
		return
	}

	wantNext := ""
	if IsTrackID(nextTrackID) && nextTrackID != currentTrackID {
		wantNext = nextTrackID
	} else if nextTrackID == "" {
		wantNext = TrackID(curNum + 1)
	}

	_, _, curOnDisk := m.cachedMP3Duration(currentTrackID)

	m.buildMu.Lock()
	m.activeTrackID = currentTrackID
	m.activeSetAt = time.Now()
	m.queuedPrefetchID = wantNext
	if curOnDisk {
		m.cancelBackgroundBuildsLocked(currentTrackID, wantNext)
	} else {
		m.cancelBackgroundBuildsLocked(currentTrackID)
	}
	m.buildMu.Unlock()

	if curOnDisk {
		m.goBg(func() {
			ctx, cancel := context.WithTimeout(m.rootCtx, 20*time.Second)
			ch, err := m.getChapter(ctx, curNum)
			cancel()
			if err == nil {
				m.ensureCachedChapterInR2(ch)
			}
			m.triggerQueuedPrefetch()
		})
	}
}

// Prefetch warms the disk and R2 cache for trackID in the background, yielding to any active foreground synthesis.
func (m *Manager) Prefetch(trackID string) {
	if !IsTrackID(trackID) {
		return
	}
	m.buildMu.Lock()
	if trackID != m.activeTrackID {
		m.queuedPrefetchID = trackID
		m.cancelBackgroundBuildsLocked(m.activeTrackID, trackID)
	}
	m.buildMu.Unlock()
	m.goBg(m.triggerQueuedPrefetch)
}

// DurationForCached returns exact duration (seconds) if trackID is already cached on disk.
func (m *Manager) DurationForCached(trackID string) int {
	if _, dur, ok := m.cachedMP3Duration(trackID); ok {
		return dur
	}
	return 0
}

// GetProgress returns live synthesis/download progress for trackID.
func (m *Manager) GetProgress(trackID string) (cache.DownloadProgress, bool) {
	if !IsTrackID(trackID) {
		return cache.DownloadProgress{}, false
	}
	m.buildMu.Lock()
	if p, ok := m.liveProgress[trackID]; ok {
		m.buildMu.Unlock()
		return p, true
	}
	m.buildMu.Unlock()
	if _, _, ok := m.cachedMP3Duration(trackID); ok {
		return cache.DownloadProgress{
			VideoID:   trackID,
			Stage:     "cached",
			Percent:   100,
			UpdatedAt: time.Now().UnixMilli(),
		}, true
	}
	return cache.DownloadProgress{}, false
}

func serveAudioFileOrSeek(w http.ResponseWriter, r *http.Request, filePath string, startSec int) {
	if startSec > 0 {
		if hasFFmpeg() {
			w.Header().Set("Content-Type", "audio/ogg")
			w.Header().Set("Cache-Control", "no-store")
			cmd := exec.CommandContext(r.Context(), "ffmpeg",
				"-hide_banner", "-loglevel", "error",
				"-ss", strconv.Itoa(startSec),
				"-i", filePath,
				"-vn", "-c:a", "libopus", "-b:a", "160k", "-f", "ogg", "pipe:1",
			)
			cmd.Stdout = w
			_ = cmd.Run()
			return
		}
		// Fallback when ffmpeg is absent (e.g. unit test environment): slice raw CBR 32 kbps MP3 on 96-byte boundary.
		if strings.HasSuffix(strings.ToLower(filePath), ".mp3") {
			if f, err := os.Open(filePath); err == nil {
				defer f.Close()
				if info, stErr := f.Stat(); stErr == nil {
					byteOff := (int64(startSec) * rawBytesPerSec / rawFrameBytes) * rawFrameBytes
					if byteOff < 0 {
						byteOff = 0
					}
					if byteOff >= info.Size() {
						byteOff = info.Size()
					}
					if _, seekErr := f.Seek(byteOff, io.SeekStart); seekErr == nil {
						rem := info.Size() - byteOff
						w.Header().Set("Content-Type", "audio/mpeg")
						w.Header().Set("Content-Length", strconv.FormatInt(rem, 10))
						w.Header().Set("Cache-Control", "no-store")
						w.WriteHeader(http.StatusOK)
						_, _ = io.Copy(w, f)
						return
					}
				}
			}
		}
		return
	}

	f, err := os.Open(filePath)
	if err != nil {
		http.Error(w, "open cached listening audio failed", http.StatusInternalServerError)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		http.Error(w, "stat cached listening audio failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "audio/mpeg")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	http.ServeContent(w, r, filepath.Base(filePath), info.ModTime(), f)
}

// ServeStream serves a listening chapter over HTTP with 3-tier resolution:
//  1. Local disk MP3 cache (instant, HTTP Range + exact frame-aligned ?start= seeking)
//  2. cv.11100.top R2 single-file chapter bundle (~0.8s download -> disk cache -> HTTP Range)
//  3. Progressive live-streaming TTS synthesis (<0.5s first audio byte while synthesizing remaining clips)
func (m *Manager) ServeStream(w http.ResponseWriter, r *http.Request, trackID string, startSec int) {
	n, ok := ParseTrackID(trackID)
	if !ok {
		http.Error(w, `{"error":"invalid listening track id"}`, http.StatusBadRequest)
		return
	}

	m.buildMu.Lock()
	if m.activeTrackID != trackID {
		m.activeTrackID = trackID
		m.activeSetAt = time.Now()
		m.queuedPrefetchID = TrackID(n + 1)
	} else if m.queuedPrefetchID == "" {
		m.queuedPrefetchID = TrackID(n + 1)
	}
	wantNext := m.queuedPrefetchID
	m.buildMu.Unlock()

	if fp, durSec, ok := m.cachedMP3Duration(trackID); ok {
		m.buildMu.Lock()
		m.cancelBackgroundBuildsLocked(trackID, wantNext)
		m.buildMu.Unlock()
		m.goBg(func() {
			ctx, cancel := context.WithTimeout(m.rootCtx, 20*time.Second)
			ch, err := m.getChapter(ctx, n)
			cancel()
			if err == nil {
				m.ensureCachedChapterInR2(ch)
			}
			m.triggerQueuedPrefetch()
		})
		m.emitDuration(trackID, durSec)
		serveAudioFileOrSeek(w, r, fp, startSec)
		return
	}

	ch, err := m.getChapter(r.Context(), n)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusBadGateway)
		return
	}

	b := m.startOrJoinBuild(ch, true)

	// Wait until R2 bundle probe resolves (either cached to disk or progressive streaming started).
	for {
		b.mu.Lock()
		resolved := b.modeResolved
		fromFile := b.fromFile
		fp := b.filePath
		done := b.done
		bErr := b.err
		wait := b.notifyCh
		b.mu.Unlock()

		if bErr != nil {
			http.Error(w, fmt.Sprintf(`{"error":%q}`, bErr.Error()), http.StatusBadGateway)
			return
		}
		if resolved {
			if fromFile && fp != "" {
				serveAudioFileOrSeek(w, r, fp, startSec)
				return
			}
			if done && fp != "" {
				serveAudioFileOrSeek(w, r, fp, startSec)
				return
			}
			break
		}
		select {
		case <-wait:
		case <-r.Context().Done():
			return
		}
	}

	// Progressive live-streaming mode (frame-aligned raw CBR 32 kbps MP3, amplified live through ffmpeg when available).
	readOff := 0
	if startSec > 0 {
		readOff = (startSec * rawBytesPerSec / rawFrameBytes) * rawFrameBytes
	}

	// Wait for the initial frame at readOff before sending 200 OK headers so upstream errors return 502 cleanly.
	for {
		b.mu.Lock()
		avail := len(b.buf)
		done := b.done
		bErr := b.err
		fp := b.filePath
		wait := b.notifyCh
		b.mu.Unlock()

		if bErr != nil {
			http.Error(w, fmt.Sprintf(`{"error":%q}`, bErr.Error()), http.StatusBadGateway)
			return
		}
		if done && fp != "" && startSec <= 0 {
			serveAudioFileOrSeek(w, r, fp, 0)
			return
		}
		if avail > readOff || done {
			break
		}
		select {
		case <-wait:
		case <-r.Context().Done():
			return
		}
	}

	w.Header().Set("Content-Type", "audio/mpeg")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)

	streamRawChunks := func(dst io.Writer, flushFn func()) {
		for {
			b.mu.Lock()
			var chunk []byte
			if len(b.buf) > readOff {
				chunk = make([]byte, len(b.buf)-readOff)
				copy(chunk, b.buf[readOff:])
				readOff = len(b.buf)
			}
			done := b.done
			wait := b.notifyCh
			b.mu.Unlock()

			if len(chunk) > 0 {
				if _, err := dst.Write(chunk); err != nil {
					return
				}
				if flushFn != nil {
					flushFn()
				}
			}
			if done {
				return
			}
			select {
			case <-wait:
			case <-r.Context().Done():
				return
			}
		}
	}

	if hasFFmpeg() {
		cmd := exec.CommandContext(r.Context(), "ffmpeg",
			"-hide_banner", "-loglevel", "error",
			"-f", "mp3", "-i", "pipe:0",
			"-vn",
			"-af", voiceAmplifyFilter,
			"-c:a", "libmp3lame", "-b:a", "96k", "-ar", "24000", "-ac", "2", "-write_xing", "0",
			"-flush_packets", "1",
			"-f", "mp3", "pipe:1",
		)
		stdin, err1 := cmd.StdinPipe()
		stdout, err2 := cmd.StdoutPipe()
		if err1 == nil && err2 == nil && cmd.Start() == nil {
			go func() {
				defer stdin.Close()
				streamRawChunks(stdin, nil)
			}()
			buf := make([]byte, 8192)
			for {
				n, rErr := stdout.Read(buf)
				if n > 0 {
					if _, wErr := w.Write(buf[:n]); wErr != nil {
						break
					}
					if flusher != nil {
						flusher.Flush()
					}
				}
				if rErr != nil {
					break
				}
			}
			_ = cmd.Wait()
			return
		}
	}

	streamRawChunks(w, func() {
		if flusher != nil {
			flusher.Flush()
		}
	})
}
