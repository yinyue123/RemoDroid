package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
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

const (
	// 480p video-only H.264 MP4 (~300-350 kbps, ~8-12 MB per 4-min MV): remuxed with -c copy +faststart
	// into standard ftypisom MP4 for native iOS Safari / Tesla / Chrome Range playback.
	videoFormat480Selector = "bestvideo[ext=mp4][vcodec^=avc1][height<=480]/best[ext=mp4][vcodec^=avc1][protocol=https][height<=480]/18/best[ext=mp4][protocol=https]"
	// Direct progressive fallback for long (>25 MB) videos so they start instantly without full download.
	videoFormatProgressiveFallback = "best[ext=mp4][vcodec^=avc1][protocol=https][height<=480]/18/best[ext=mp4][protocol=https]/best[ext=mp4]"
	videoCacheMaxTTL               = 2 * time.Hour
	videoRemuxMaxBytes             = 25 * 1024 * 1024
	videoDiskCacheMaxBytes         = 512 * 1024 * 1024
)

type videoStreamEntry struct {
	URL         string
	ContentType string
	Headers     map[string]string
	ExpiresAt   time.Time
	IfaceKey    string
	Filesize    int64
	Height      int
	FormatID    string
	VideoOnly   bool
}

type videoResolveFlight struct {
	done  chan struct{}
	entry *videoStreamEntry
	err   error
}

type videoCacheFlight struct {
	done chan struct{}
	path string
	err  error
}

type videoStreamProxy struct {
	cacheDir    string
	cookiesPath string
	ytdlpBin    string
	ffmpegBin   string
	envWrapper  func([]string) []string
	activeIface func() string
	client      *http.Client
	resolveFn   func(ctx context.Context, videoID, selector, ifaceKey string) (*videoStreamEntry, error)

	mu            sync.Mutex
	cache         map[string]*videoStreamEntry
	inFlight      map[string]*videoResolveFlight
	cacheInFlight map[string]*videoCacheFlight
}

func newVideoStreamProxy(
	cacheDir string,
	cookiesPath string,
	envWrapper func([]string) []string,
	activeIface func() string,
	dialContext func(ctx context.Context, network, addr string) (net.Conn, error),
) *videoStreamProxy {
	if cacheDir != "" {
		_ = os.MkdirAll(cacheDir, 0755)
		// Clean up any leftover temp files from previous runs.
		if entries, err := os.ReadDir(cacheDir); err == nil {
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), ".tmp_") {
					_ = os.Remove(filepath.Join(cacheDir, e.Name()))
				}
			}
		}
	}
	tr := &http.Transport{
		DialContext:           dialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 20 * time.Second,
	}
	vp := &videoStreamProxy{
		cacheDir:    cacheDir,
		cookiesPath: cookiesPath,
		ytdlpBin:    "yt-dlp",
		ffmpegBin:   "ffmpeg",
		envWrapper:  envWrapper,
		activeIface: activeIface,
		client: &http.Client{
			Transport: tr,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 10 {
					return fmt.Errorf("too many redirects")
				}
				if len(via) > 0 {
					for _, h := range []string{"Range", "If-Range", "User-Agent"} {
						if v := via[0].Header.Get(h); v != "" && req.Header.Get(h) == "" {
							req.Header.Set(h, v)
						}
					}
				}
				return nil
			},
		},
		cache:         map[string]*videoStreamEntry{},
		inFlight:      map[string]*videoResolveFlight{},
		cacheInFlight: map[string]*videoCacheFlight{},
	}
	vp.resolveFn = vp.resolveViaYTDLP
	return vp
}

func (p *videoStreamProxy) currentIfaceKey() string {
	if p.activeIface != nil {
		return p.activeIface()
	}
	return ""
}

func (p *videoStreamProxy) invalidate(cacheKey string) {
	p.mu.Lock()
	delete(p.cache, cacheKey)
	p.mu.Unlock()
}

func (p *videoStreamProxy) findCachedFile(videoID string) string {
	if p.cacheDir == "" {
		return ""
	}
	fp := filepath.Join(p.cacheDir, videoID+".mp4")
	if info, err := os.Stat(fp); err == nil && info.Size() > 4096 {
		now := time.Now()
		_ = os.Chtimes(fp, now, now)
		return fp
	}
	return ""
}

func (p *videoStreamProxy) evictVideoCacheLRU() {
	if p.cacheDir == "" {
		return
	}
	entries, err := os.ReadDir(p.cacheDir)
	if err != nil {
		return
	}
	type item struct {
		path string
		size int64
		mod  time.Time
	}
	var items []item
	var total int64
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".tmp_") || !strings.HasSuffix(e.Name(), ".mp4") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		total += info.Size()
		items = append(items, item{
			path: filepath.Join(p.cacheDir, e.Name()),
			size: info.Size(),
			mod:  info.ModTime(),
		})
	}
	if total <= videoDiskCacheMaxBytes {
		return
	}
	sort.Slice(items, func(i, j int) bool { return items[i].mod.Before(items[j].mod) })
	for _, it := range items {
		if total <= videoDiskCacheMaxBytes*4/5 {
			break
		}
		if os.Remove(it.path) == nil {
			total -= it.size
		}
	}
}

func (p *videoStreamProxy) ensureRemuxedFile(ctx context.Context, videoID string, ent *videoStreamEntry) (string, error) {
	if fp := p.findCachedFile(videoID); fp != "" {
		return fp, nil
	}
	p.mu.Lock()
	if fl, ok := p.cacheInFlight[videoID]; ok {
		p.mu.Unlock()
		select {
		case <-fl.done:
			return fl.path, fl.err
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	fl := &videoCacheFlight{done: make(chan struct{})}
	p.cacheInFlight[videoID] = fl
	p.mu.Unlock()

	go func() {
		dlCtx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		fp, err := p.downloadAndRemux(dlCtx, videoID, ent)
		fl.path = fp
		fl.err = err
		p.mu.Lock()
		delete(p.cacheInFlight, videoID)
		p.mu.Unlock()
		close(fl.done)
		if err == nil {
			go p.evictVideoCacheLRU()
		}
	}()

	select {
	case <-fl.done:
		return fl.path, fl.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (p *videoStreamProxy) downloadRangeChunk(ctx context.Context, ent *videoStreamEntry, start, end int64) ([]byte, error) {
	var lastErr error
	for try := 0; try < 2; try++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ent.URL, nil)
		if err != nil {
			return nil, err
		}
		for k, v := range ent.Headers {
			if strings.EqualFold(k, "Host") || strings.EqualFold(k, "Accept-Encoding") {
				continue
			}
			req.Header.Set(k, v)
		}
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
		resp, err := p.client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, (end-start+1)+1024))
		_ = resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("upstream chunk HTTP %d", resp.StatusCode)
			continue
		}
		return data, nil
	}
	return nil, lastErr
}

func (p *videoStreamProxy) downloadAndRemux(ctx context.Context, videoID string, ent *videoStreamEntry) (string, error) {
	if err := os.MkdirAll(p.cacheDir, 0755); err != nil {
		return "", err
	}
	rawPath := filepath.Join(p.cacheDir, fmt.Sprintf(".tmp_raw_%s_%d.mp4", videoID, time.Now().UnixNano()))
	outTmp := filepath.Join(p.cacheDir, fmt.Sprintf(".tmp_fs_%s_%d.mp4", videoID, time.Now().UnixNano()))
	finalPath := filepath.Join(p.cacheDir, videoID+".mp4")
	defer os.Remove(rawPath)
	defer os.Remove(outTmp)

	rf, err := os.Create(rawPath)
	if err != nil {
		return "", err
	}

	totalSize := ent.Filesize
	if totalSize > videoRemuxMaxBytes {
		_ = rf.Close()
		return "", fmt.Errorf("video exceeds remux limit (%d bytes)", totalSize)
	}

	// Download in parallel 2MB Range chunks (avoids YouTube's single-GET throttle on mp4_dash).
	const chunkSize int64 = 2 * 1024 * 1024
	const workers = 4
	type chunkJob struct {
		start int64
		end   int64
	}
	var jobs []chunkJob
	for off := int64(0); off < totalSize; off += chunkSize {
		end := off + chunkSize - 1
		if end >= totalSize {
			end = totalSize - 1
		}
		jobs = append(jobs, chunkJob{start: off, end: end})
	}

	dlCtx, dlCancel := context.WithCancel(ctx)
	defer dlCancel()
	jobCh := make(chan chunkJob, len(jobs))
	for _, j := range jobs {
		jobCh <- j
	}
	close(jobCh)

	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)
	nWorkers := workers
	if len(jobs) < nWorkers {
		nWorkers = len(jobs)
	}
	for i := 0; i < nWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobCh {
				if dlCtx.Err() != nil {
					return
				}
				data, err := p.downloadRangeChunk(dlCtx, ent, j.start, j.end)
				if err != nil {
					errMu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					errMu.Unlock()
					dlCancel()
					return
				}
				if _, err := rf.WriteAt(data, j.start); err != nil {
					errMu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					errMu.Unlock()
					dlCancel()
					return
				}
			}
		}()
	}
	wg.Wait()
	closeErr := rf.Close()
	if firstErr != nil {
		return "", firstErr
	}
	if closeErr != nil {
		return "", closeErr
	}

	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, p.ffmpegBin,
		"-hide_banner", "-loglevel", "error", "-y",
		"-i", rawPath,
		"-c", "copy", "-an",
		"-movflags", "+faststart",
		outTmp,
	)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("ffmpeg remux failed: %s", msg)
	}

	if err := os.Rename(outTmp, finalPath); err != nil {
		return "", err
	}
	log.Printf("video: cached faststart 480p mp4 for %s (%.2f MB, format=%s %dp)",
		videoID, float64(totalSize)/(1024*1024), ent.FormatID, ent.Height)
	return finalPath, nil
}

func (p *videoStreamProxy) getOrResolve(ctx context.Context, videoID, selector string) (*videoStreamEntry, error) {
	ifaceKey := p.currentIfaceKey()
	cacheKey := videoID + "|" + selector
	now := time.Now()

	p.mu.Lock()
	if ent, ok := p.cache[cacheKey]; ok && ent.IfaceKey == ifaceKey && now.Before(ent.ExpiresAt) {
		p.mu.Unlock()
		return ent, nil
	}
	if fl, ok := p.inFlight[cacheKey]; ok {
		p.mu.Unlock()
		select {
		case <-fl.done:
			return fl.entry, fl.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	fl := &videoResolveFlight{done: make(chan struct{})}
	p.inFlight[cacheKey] = fl
	p.mu.Unlock()

	go func() {
		rctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
		defer cancel()
		ent, err := p.resolveFn(rctx, videoID, selector, ifaceKey)
		fl.entry = ent
		fl.err = err
		p.mu.Lock()
		if err == nil && ent != nil {
			p.cache[cacheKey] = ent
		}
		delete(p.inFlight, cacheKey)
		p.mu.Unlock()
		close(fl.done)
	}()

	select {
	case <-fl.done:
		return fl.entry, fl.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (p *videoStreamProxy) resolveViaYTDLP(ctx context.Context, videoID, selector, ifaceKey string) (*videoStreamEntry, error) {
	// Try without cookies first (avoids YouTube web-cookie PO-token format restrictions);
	// fall back to cookies if needed (e.g. age-restricted or private videos).
	ent, err := p.resolveViaYTDLPAttempt(ctx, videoID, selector, ifaceKey, false)
	if err == nil {
		return ent, nil
	}
	if p.cookiesPath != "" {
		if info, statErr := os.Stat(p.cookiesPath); statErr == nil && info.Size() > 0 {
			log.Printf("video: anonymous resolve %s failed (%v); retrying with cookies", videoID, err)
			if ent2, err2 := p.resolveViaYTDLPAttempt(ctx, videoID, selector, ifaceKey, true); err2 == nil {
				return ent2, nil
			}
		}
	}
	return nil, err
}

func (p *videoStreamProxy) resolveViaYTDLPAttempt(ctx context.Context, videoID, selector, ifaceKey string, useCookies bool) (*videoStreamEntry, error) {
	args := []string{
		"--js-runtimes", "node",
		"--remote-components", "ejs:github",
		"-j",
		"--no-playlist",
		"--no-warnings",
		"-f", selector,
	}
	if useCookies && p.cookiesPath != "" {
		args = append([]string{"--cookies", p.cookiesPath}, args...)
	}
	args = append(args, "https://www.youtube.com/watch?v="+videoID)

	cmd := exec.CommandContext(ctx, p.ytdlpBin, args...)
	if p.envWrapper != nil {
		cmd.Env = p.envWrapper(os.Environ())
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("yt-dlp video resolve failed: %s", msg)
	}

	var meta struct {
		URL            string            `json:"url"`
		Ext            string            `json:"ext"`
		FormatID       string            `json:"format_id"`
		Height         int               `json:"height"`
		Acodec         string            `json:"acodec"`
		Filesize       int64             `json:"filesize"`
		FilesizeApprox int64             `json:"filesize_approx"`
		HTTPHeaders    map[string]string `json:"http_headers"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &meta); err != nil {
		return nil, fmt.Errorf("parse yt-dlp video json: %w", err)
	}
	if strings.TrimSpace(meta.URL) == "" {
		return nil, fmt.Errorf("no direct video stream url returned")
	}

	ct := "video/mp4"
	switch strings.ToLower(meta.Ext) {
	case "webm":
		ct = "video/webm"
	case "mp4", "m4v":
		ct = "video/mp4"
	}

	fsize := meta.Filesize
	if fsize <= 0 {
		fsize = meta.FilesizeApprox
	}

	exp := time.Now().Add(videoCacheMaxTTL)
	if parsed, err := url.Parse(meta.URL); err == nil {
		if expStr := parsed.Query().Get("expire"); expStr != "" {
			if sec, err := strconv.ParseInt(expStr, 10, 64); err == nil && sec > 0 {
				t := time.Unix(sec, 0).Add(-10 * time.Minute)
				if t.Before(exp) && t.After(time.Now().Add(time.Minute)) {
					exp = t
				}
			}
		}
	}

	videoOnly := strings.EqualFold(strings.TrimSpace(meta.Acodec), "none")
	log.Printf("video: resolved stream for %s (format=%s %dp ext=%s video_only=%v size=%.2fMB iface=%q)",
		videoID, meta.FormatID, meta.Height, meta.Ext, videoOnly, float64(fsize)/(1024*1024), ifaceKey)
	return &videoStreamEntry{
		URL:         meta.URL,
		ContentType: ct,
		Headers:     meta.HTTPHeaders,
		ExpiresAt:   exp,
		IfaceKey:    ifaceKey,
		Filesize:    fsize,
		Height:      meta.Height,
		FormatID:    meta.FormatID,
		VideoOnly:   videoOnly,
	}, nil
}

func serveLocalMP4(w http.ResponseWriter, r *http.Request, fp string) {
	f, err := os.Open(fp)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "open cached video failed"})
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "stat cached video failed"})
		return
	}
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	http.ServeContent(w, r, filepath.Base(fp), info.ModTime(), f)
}

func (p *videoStreamProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	vid := strings.TrimPrefix(r.URL.Path, "/api/video/")
	vid = strings.TrimSpace(strings.Split(vid, "/")[0])
	if !ytm.ValidVideoID(vid) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid video id"})
		return
	}

	// Fast path: already remuxed to local faststart 480p MP4 cache.
	if fp := p.findCachedFile(vid); fp != "" {
		serveLocalMP4(w, r, fp)
		return
	}

	selector := videoFormat480Selector
	for attempt := 0; attempt < 2; attempt++ {
		cacheKey := vid + "|" + selector
		ent, err := p.getOrResolve(r.Context(), vid, selector)
		if err != nil {
			if r.Context().Err() != nil {
				return
			}
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}

		// Video-only DASH MP4 (e.g. 480p itag 135) is ftypdash which iOS Safari rejects natively.
		// For normal MVs (<=25 MB), download & zero-CPU remux (-c copy +faststart) into standard MP4 cache.
		// For very long videos (>25 MB), fall back to direct Range-proxied progressive MP4 (itag 18).
		if ent.VideoOnly {
			if p.cacheDir != "" && ent.Filesize > 0 && ent.Filesize <= videoRemuxMaxBytes {
				fp, remuxErr := p.ensureRemuxedFile(r.Context(), vid, ent)
				if remuxErr == nil {
					serveLocalMP4(w, r, fp)
					return
				}
				if r.Context().Err() != nil {
					return
				}
				log.Printf("video: 480p remux %s failed (%v); falling back to progressive stream", vid, remuxErr)
			}
			if selector != videoFormatProgressiveFallback {
				selector = videoFormatProgressiveFallback
				continue
			}
		}

		req, err := http.NewRequestWithContext(r.Context(), r.Method, ent.URL, nil)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		for k, v := range ent.Headers {
			if strings.EqualFold(k, "Host") || strings.EqualFold(k, "Accept-Encoding") {
				continue
			}
			req.Header.Set(k, v)
		}
		if rng := r.Header.Get("Range"); rng != "" {
			req.Header.Set("Range", rng)
		}
		if ir := r.Header.Get("If-Range"); ir != "" {
			req.Header.Set("If-Range", ir)
		}

		resp, err := p.client.Do(req)
		if err != nil {
			if r.Context().Err() != nil {
				return
			}
			if attempt == 0 {
				p.invalidate(cacheKey)
				continue
			}
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}

		// Expired or IP-mismatched signed YouTube URL -> refresh once and retry.
		if (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusGone) && attempt == 0 {
			_ = resp.Body.Close()
			p.invalidate(cacheKey)
			continue
		}

		defer resp.Body.Close()
		ct := resp.Header.Get("Content-Type")
		if ct == "" {
			ct = ent.ContentType
		}
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Cache-Control", "private, no-store")
		for _, hdr := range []string{"Content-Length", "Content-Range", "ETag", "Last-Modified"} {
			if v := resp.Header.Get(hdr); v != "" {
				w.Header().Set(hdr, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		if r.Method != http.MethodHead {
			_, _ = io.Copy(w, resp.Body)
		}
		return
	}
}
