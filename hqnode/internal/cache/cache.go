package cache

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"hqnode/internal/ytm"
)

// DownloadProgress tracks live yt-dlp download progress for a videoID.
type DownloadProgress struct {
	VideoID    string  `json:"video_id"`
	Stage      string  `json:"stage"`      // "downloading", "cached"
	Percent    float64 `json:"percent"`    // 0..100
	Downloaded int64   `json:"downloaded"` // bytes
	Total      int64   `json:"total"`      // bytes (0 if unknown)
	SpeedBPS   int64   `json:"speed_bps"`  // bytes/sec
	UpdatedAt  int64   `json:"updated_at"` // unix ms
}

type inflight struct {
	done chan struct{}
	path string
	err  error
}

type Manager struct {
	dir         string
	maxBytes    int64
	cookiesPath string
	ytdlpBin    string
	envWrapper  func([]string) []string

	mu         sync.Mutex
	inFlight   map[string]*inflight
	progress   map[string]DownloadProgress
	durations  map[string]int
	onProgress func(DownloadProgress)
}

func (m *Manager) SetEnvWrapper(fn func([]string) []string) {
	m.mu.Lock()
	m.envWrapper = fn
	m.mu.Unlock()
}

func (m *Manager) SetOnProgress(fn func(DownloadProgress)) {
	m.mu.Lock()
	m.onProgress = fn
	m.mu.Unlock()
}

// GetProgress returns the current server-side cache/download progress for videoID.
func (m *Manager) GetProgress(videoID string) (DownloadProgress, bool) {
	if !ytm.ValidVideoID(videoID) {
		return DownloadProgress{}, false
	}
	m.mu.Lock()
	if p, ok := m.progress[videoID]; ok {
		m.mu.Unlock()
		return p, true
	}
	m.mu.Unlock()

	if m.findCached(videoID) != "" {
		return DownloadProgress{
			VideoID:   videoID,
			Stage:     "cached",
			Percent:   100,
			UpdatedAt: time.Now().UnixMilli(),
		}, true
	}
	return DownloadProgress{}, false
}

func (m *Manager) emitProgress(p DownloadProgress) {
	p.UpdatedAt = time.Now().UnixMilli()
	m.mu.Lock()
	if p.Stage == "cached" || p.Stage == "" {
		delete(m.progress, p.VideoID)
	} else {
		m.progress[p.VideoID] = p
	}
	cb := m.onProgress
	m.mu.Unlock()
	if cb != nil {
		cb(p)
	}
}

func NewManager(dir string, maxMB int, cookiesPath string) *Manager {
	if maxMB <= 0 {
		maxMB = 2048
	}
	_ = os.MkdirAll(dir, 0755)
	return &Manager{
		dir:         dir,
		maxBytes:    int64(maxMB) * 1024 * 1024,
		cookiesPath: cookiesPath,
		ytdlpBin:    "yt-dlp",
		inFlight:    map[string]*inflight{},
		progress:    map[string]DownloadProgress{},
		durations:   map[string]int{},
	}
}

// ProbeDurationForID returns the duration in whole seconds of a cached audio file using ffprobe,
// memoizing the result per videoID so subsequent calls are instant.
func (m *Manager) ProbeDurationForID(videoID, filePath string) int {
	if videoID == "" || filePath == "" {
		return 0
	}
	m.mu.Lock()
	if d, ok := m.durations[videoID]; ok && d > 0 {
		m.mu.Unlock()
		return d
	}
	m.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ffprobe",
		"-v", "error",
		"-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1",
		filePath,
	).Output()
	if err != nil {
		return 0
	}
	sec := int(math.Round(float64(parseYTDLPInt(string(out)))))
	if sec <= 0 {
		return 0
	}
	m.mu.Lock()
	m.durations[videoID] = sec
	m.mu.Unlock()
	return sec
}

// DurationForCached returns the duration (seconds) if videoID is already cached on disk.
func (m *Manager) DurationForCached(videoID string) int {
	if !ytm.ValidVideoID(videoID) {
		return 0
	}
	m.mu.Lock()
	if d, ok := m.durations[videoID]; ok && d > 0 {
		m.mu.Unlock()
		return d
	}
	m.mu.Unlock()
	p := m.findCached(videoID)
	if p == "" {
		return 0
	}
	return m.ProbeDurationForID(videoID, p)
}

func (m *Manager) findCached(videoID string) string {
	for _, ext := range []string{".webm", ".m4a", ".opus", ".mp3", ".ogg"} {
		p := filepath.Join(m.dir, videoID+ext)
		if info, err := os.Stat(p); err == nil && info.Size() > 1024 {
			now := time.Now()
			_ = os.Chtimes(p, now, now)
			return p
		}
	}
	return ""
}

func ContentTypeForPath(p string) string {
	switch strings.ToLower(filepath.Ext(p)) {
	case ".webm":
		return "audio/webm"
	case ".m4a":
		return "audio/mp4"
	case ".opus", ".ogg":
		return "audio/ogg"
	case ".mp3":
		return "audio/mpeg"
	default:
		return "application/octet-stream"
	}
}

// Ensure guarantees the audio file for videoID is cached on disk and returns its path.
func (m *Manager) Ensure(ctx context.Context, videoID string) (string, error) {
	if !ytm.ValidVideoID(videoID) {
		return "", fmt.Errorf("invalid video id: %q", videoID)
	}
	if p := m.findCached(videoID); p != "" {
		return p, nil
	}

	m.mu.Lock()
	if f, ok := m.inFlight[videoID]; ok {
		m.mu.Unlock()
		select {
		case <-f.done:
			return f.path, f.err
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	f := &inflight{done: make(chan struct{})}
	m.inFlight[videoID] = f
	m.mu.Unlock()

	go func() {
		path, err := m.download(videoID)
		f.path = path
		f.err = err
		close(f.done)

		m.mu.Lock()
		delete(m.inFlight, videoID)
		m.mu.Unlock()

		if err == nil {
			go m.evictLRU()
		}
	}()

	select {
	case <-f.done:
		return f.path, f.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// Prefetch triggers a background download if the track is not already cached.
func (m *Manager) Prefetch(videoID string) {
	if !ytm.ValidVideoID(videoID) || m.findCached(videoID) != "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if _, err := m.Ensure(ctx, videoID); err != nil {
			log.Printf("cache: prefetch %s failed: %v", videoID, err)
		} else {
			log.Printf("cache: prefetched %s", videoID)
		}
	}()
}

func (m *Manager) download(videoID string) (string, error) {
	// Try without cookies first (avoids YouTube web-cookie PO-token format restrictions);
	// fall back to cookies if needed (e.g. age-restricted or private tracks).
	path, err := m.downloadAttempt(videoID, false)
	if err == nil {
		return path, nil
	}
	if m.cookiesPath != "" {
		if _, statErr := os.Stat(m.cookiesPath); statErr == nil {
			log.Printf("cache: anonymous download %s failed (%v); retrying with cookies", videoID, err)
			if path2, err2 := m.downloadAttempt(videoID, true); err2 == nil {
				return path2, nil
			}
		}
	}
	return "", err
}

func (m *Manager) downloadAttempt(videoID string, useCookies bool) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	tmpPrefix := filepath.Join(m.dir, ".tmp_"+videoID)
	outTmpl := tmpPrefix + ".%(ext)s"
	url := "https://www.youtube.com/watch?v=" + videoID

	args := []string{
		"--js-runtimes", "node",
		"--remote-components", "ejs:github",
		"--no-playlist",
		"--no-warnings",
		"--no-part",
		"--newline",
		"--progress",
		"--progress-template", "download:HQPROG|%(progress.downloaded_bytes)s|%(progress.total_bytes)s|%(progress.total_bytes_estimate)s|%(progress.speed)s",
		"-f", "bestaudio[ext=webm]/bestaudio[ext=m4a]/bestaudio/best",
		"-o", outTmpl,
		url,
	}
	if useCookies && m.cookiesPath != "" {
		args = append([]string{"--cookies", m.cookiesPath}, args...)
	}

	m.emitProgress(DownloadProgress{VideoID: videoID, Stage: "downloading", Percent: 0})

	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, m.ytdlpBin, args...)
	m.mu.Lock()
	envFn := m.envWrapper
	m.mu.Unlock()
	if envFn != nil {
		cmd.Env = envFn(os.Environ())
	}
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		m.emitProgress(DownloadProgress{VideoID: videoID, Stage: ""})
		return "", fmt.Errorf("yt-dlp stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		m.emitProgress(DownloadProgress{VideoID: videoID, Stage: ""})
		return "", fmt.Errorf("yt-dlp start %s failed: %w", videoID, err)
	}

	var (
		prevBytes int64
		prevTime  = time.Now()
		lastEmit  time.Time
	)
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 16*1024), 64*1024)
	for scanner.Scan() {
		p, ok := parseYTDLPProgressLine(videoID, scanner.Text())
		if !ok {
			continue
		}
		now := time.Now()
		if p.SpeedBPS <= 0 && p.Downloaded > prevBytes {
			if dt := now.Sub(prevTime).Seconds(); dt >= 0.2 {
				p.SpeedBPS = int64(float64(p.Downloaded-prevBytes) / dt)
			}
		}
		if p.Downloaded > prevBytes && now.Sub(prevTime) >= 400*time.Millisecond {
			prevBytes = p.Downloaded
			prevTime = now
		}
		if now.Sub(lastEmit) >= 250*time.Millisecond || p.Percent >= 100 {
			lastEmit = now
			m.emitProgress(p)
		}
	}

	if err := cmd.Wait(); err != nil {
		m.cleanupTmp(videoID)
		m.emitProgress(DownloadProgress{VideoID: videoID, Stage: ""})
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("yt-dlp download %s failed: %s", videoID, msg)
	}

	matches, _ := filepath.Glob(tmpPrefix + ".*")
	for _, match := range matches {
		ext := strings.ToLower(filepath.Ext(match))
		if ext == "" || ext == ".part" || ext == ".ytdl" {
			continue
		}
		finalPath := filepath.Join(m.dir, videoID+ext)
		if err := os.Rename(match, finalPath); err != nil {
			m.emitProgress(DownloadProgress{VideoID: videoID, Stage: ""})
			return "", err
		}
		m.emitProgress(DownloadProgress{VideoID: videoID, Stage: "cached", Percent: 100})
		log.Printf("cache: downloaded %s -> %s", videoID, filepath.Base(finalPath))
		return finalPath, nil
	}

	m.cleanupTmp(videoID)
	m.emitProgress(DownloadProgress{VideoID: videoID, Stage: ""})
	return "", fmt.Errorf("yt-dlp finished but output file not found for %s", videoID)
}

func parseYTDLPProgressLine(videoID, line string) (DownloadProgress, bool) {
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "HQPROG|") {
		return DownloadProgress{}, false
	}
	parts := strings.Split(line, "|")
	if len(parts) < 5 {
		return DownloadProgress{}, false
	}
	dl := parseYTDLPInt(parts[1])
	tot := parseYTDLPInt(parts[2])
	est := parseYTDLPInt(parts[3])
	spd := parseYTDLPInt(parts[4])
	if tot <= 0 {
		tot = est
	}
	var pct float64
	if tot > 0 && dl >= 0 {
		pct = float64(dl) * 100.0 / float64(tot)
		if pct < 0 {
			pct = 0
		}
		if pct > 100 {
			pct = 100
		}
	}
	return DownloadProgress{
		VideoID:    videoID,
		Stage:      "downloading",
		Percent:    math.Round(pct*10) / 10,
		Downloaded: dl,
		Total:      tot,
		SpeedBPS:   spd,
	}, true
}

func parseYTDLPInt(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" || s == "NA" || s == "None" || s == "null" {
		return 0
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f >= 0 {
		return int64(math.Round(f))
	}
	return 0
}

func (m *Manager) cleanupTmp(videoID string) {
	matches, _ := filepath.Glob(filepath.Join(m.dir, ".tmp_"+videoID+"*"))
	for _, p := range matches {
		_ = os.Remove(p)
	}
}

func (m *Manager) Stats() (files int, totalBytes int64) {
	entries, err := os.ReadDir(m.dir)
	if err != nil {
		return 0, 0
	}
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if info, err := e.Info(); err == nil {
			files++
			totalBytes += info.Size()
		}
	}
	return files, totalBytes
}

func (m *Manager) Clear() int {
	entries, err := os.ReadDir(m.dir)
	if err != nil {
		return 0
	}
	removed := 0
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if os.Remove(filepath.Join(m.dir, e.Name())) == nil {
			removed++
		}
	}
	return removed
}

func (m *Manager) evictLRU() {
	entries, err := os.ReadDir(m.dir)
	if err != nil {
		return
	}
	type fileItem struct {
		path  string
		size  int64
		mtime time.Time
	}
	var items []fileItem
	var total int64
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		items = append(items, fileItem{
			path:  filepath.Join(m.dir, e.Name()),
			size:  info.Size(),
			mtime: info.ModTime(),
		})
		total += info.Size()
	}
	if total <= m.maxBytes {
		return
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].mtime.Before(items[j].mtime)
	})
	for _, it := range items {
		if total <= m.maxBytes {
			break
		}
		if os.Remove(it.path) == nil {
			total -= it.size
			log.Printf("cache: evicted LRU %s", filepath.Base(it.path))
		}
	}
}
