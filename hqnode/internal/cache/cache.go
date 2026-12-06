package cache

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"hqnode/internal/ytm"
)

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

	mu       sync.Mutex
	inFlight map[string]*inflight
}

func (m *Manager) SetEnvWrapper(fn func([]string) []string) {
	m.mu.Lock()
	m.envWrapper = fn
	m.mu.Unlock()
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
	}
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
		"-f", "bestaudio[ext=webm]/bestaudio[ext=m4a]/bestaudio/best",
		"-o", outTmpl,
		url,
	}
	if useCookies && m.cookiesPath != "" {
		args = append([]string{"--cookies", m.cookiesPath}, args...)
	}

	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, m.ytdlpBin, args...)
	m.mu.Lock()
	envFn := m.envWrapper
	m.mu.Unlock()
	if envFn != nil {
		cmd.Env = envFn(os.Environ())
	}
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		m.cleanupTmp(videoID)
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
			return "", err
		}
		log.Printf("cache: downloaded %s -> %s", videoID, filepath.Base(finalPath))
		return finalPath, nil
	}

	m.cleanupTmp(videoID)
	return "", fmt.Errorf("yt-dlp finished but output file not found for %s", videoID)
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
