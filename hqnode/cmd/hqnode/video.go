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
	videoCacheMaxTTL          = 2 * time.Hour
	videoInlineRemuxMax       = 4 * 1024 * 1024  // <= 4 MB: fast inline 480p remux (~1-2s)
	videoPrefetchRemuxMax     = 40 * 1024 * 1024 // <= 40 MB: background 480p faststart prefetch
	defaultVideoDiskCacheMB   = 15360            // 15 GB default video LRU cache
)

type videoFormatSpec struct {
	URL         string
	ContentType string
	Headers     map[string]string
	Filesize    int64
	Height      int
	FormatID    string
	VideoOnly   bool
}

type videoResolvedSet struct {
	Best480     *videoFormatSpec // 480p video-only H.264 MP4 (e.g. itag 135) for faststart remux
	Progressive *videoFormatSpec // progressive non-DASH MP4 (e.g. itag 18) for instant Range streaming
	ExpiresAt   time.Time
	IfaceKey    string
}

type videoResolveFlight struct {
	done chan struct{}
	res  *videoResolvedSet
	err  error
}

type videoCacheFlight struct {
	done chan struct{}
	path string
	err  error
}

type videoStreamProxy struct {
	cacheDir      string
	maxCacheBytes int64
	cookiesPath   string
	ytdlpBin      string
	ffmpegBin     string
	envWrapper    func([]string) []string
	activeIface   func() string
	client        *http.Client
	resolveFn     func(ctx context.Context, videoID, ifaceKey string) (*videoResolvedSet, error)

	mu            sync.Mutex
	cache         map[string]*videoResolvedSet
	inFlight      map[string]*videoResolveFlight
	cacheInFlight map[string]*videoCacheFlight
}

func newVideoStreamProxy(
	cacheDir string,
	maxCacheMB int,
	cookiesPath string,
	envWrapper func([]string) []string,
	activeIface func() string,
	dialContext func(ctx context.Context, network, addr string) (net.Conn, error),
) *videoStreamProxy {
	if maxCacheMB <= 0 {
		maxCacheMB = defaultVideoDiskCacheMB
	}
	if cacheDir != "" {
		_ = os.MkdirAll(cacheDir, 0755)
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
		cacheDir:      cacheDir,
		maxCacheBytes: int64(maxCacheMB) * 1024 * 1024,
		cookiesPath:   cookiesPath,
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
		cache:         map[string]*videoResolvedSet{},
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

func (p *videoStreamProxy) invalidate(videoID string) {
	p.mu.Lock()
	delete(p.cache, videoID)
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
	if total <= p.maxCacheBytes {
		return
	}
	sort.Slice(items, func(i, j int) bool { return items[i].mod.Before(items[j].mod) })
	for _, it := range items {
		if total <= p.maxCacheBytes*4/5 {
			break
		}
		if os.Remove(it.path) == nil {
			total -= it.size
		}
	}
}

func (p *videoStreamProxy) Stats() (files int, totalBytes int64) {
	if p.cacheDir == "" {
		return 0, 0
	}
	entries, err := os.ReadDir(p.cacheDir)
	if err != nil {
		return 0, 0
	}
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".tmp_") || !strings.HasSuffix(e.Name(), ".mp4") {
			continue
		}
		if info, err := e.Info(); err == nil {
			files++
			totalBytes += info.Size()
		}
	}
	return files, totalBytes
}

func (p *videoStreamProxy) downloadRangeChunk(ctx context.Context, ent *videoFormatSpec, start, end int64) ([]byte, error) {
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

func (p *videoStreamProxy) ensureRemuxedFile(ctx context.Context, videoID string, ent *videoFormatSpec) (string, error) {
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

func (p *videoStreamProxy) downloadAndRemux(ctx context.Context, videoID string, ent *videoFormatSpec) (string, error) {
	if err := os.MkdirAll(p.cacheDir, 0755); err != nil {
		return "", err
	}
	rawPath := filepath.Join(p.cacheDir, fmt.Sprintf(".tmp_raw_%s_%d.mp4", videoID, time.Now().UnixNano()))
	outTmp := filepath.Join(p.cacheDir, fmt.Sprintf(".tmp_fs_%s_%d.mp4", videoID, time.Now().UnixNano()))
	finalPath := filepath.Join(p.cacheDir, videoID+".mp4")
	defer os.Remove(rawPath)
	defer os.Remove(outTmp)

	totalSize := ent.Filesize
	if totalSize <= 0 || totalSize > videoPrefetchRemuxMax {
		return "", fmt.Errorf("video size %d outside remux bounds", totalSize)
	}

	rf, err := os.Create(rawPath)
	if err != nil {
		return "", err
	}

	// Parallel 2MB Range chunks bypass YouTube's single-GET throttle on mp4_dash.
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
	log.Printf("video: cached faststart %dp mp4 for %s (%.2f MB, format=%s)",
		ent.Height, videoID, float64(totalSize)/(1024*1024), ent.FormatID)
	return finalPath, nil
}

func (p *videoStreamProxy) getOrResolve(ctx context.Context, videoID string) (*videoResolvedSet, error) {
	ifaceKey := p.currentIfaceKey()
	now := time.Now()

	p.mu.Lock()
	if res, ok := p.cache[videoID]; ok && res.IfaceKey == ifaceKey && now.Before(res.ExpiresAt) {
		p.mu.Unlock()
		return res, nil
	}
	if fl, ok := p.inFlight[videoID]; ok {
		p.mu.Unlock()
		select {
		case <-fl.done:
			return fl.res, fl.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	fl := &videoResolveFlight{done: make(chan struct{})}
	p.inFlight[videoID] = fl
	p.mu.Unlock()

	go func() {
		rctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
		defer cancel()
		res, err := p.resolveFn(rctx, videoID, ifaceKey)
		fl.res = res
		fl.err = err
		p.mu.Lock()
		if err == nil && res != nil {
			p.cache[videoID] = res
		}
		delete(p.inFlight, videoID)
		p.mu.Unlock()
		close(fl.done)
	}()

	select {
	case <-fl.done:
		return fl.res, fl.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (p *videoStreamProxy) resolveViaYTDLP(ctx context.Context, videoID, ifaceKey string) (*videoResolvedSet, error) {
	res, err := p.resolveViaYTDLPAttempt(ctx, videoID, ifaceKey, false)
	if err == nil {
		return res, nil
	}
	if p.cookiesPath != "" {
		if info, statErr := os.Stat(p.cookiesPath); statErr == nil && info.Size() > 0 {
			log.Printf("video: anonymous resolve %s failed (%v); retrying with cookies", videoID, err)
			if res2, err2 := p.resolveViaYTDLPAttempt(ctx, videoID, ifaceKey, true); err2 == nil {
				return res2, nil
			}
		}
	}
	return nil, err
}

func (p *videoStreamProxy) resolveViaYTDLPAttempt(ctx context.Context, videoID, ifaceKey string, useCookies bool) (*videoResolvedSet, error) {
	args := []string{
		"--js-runtimes", "node",
		"-j",
		"--no-playlist",
		"--no-warnings",
		"--extractor-args", "youtube:skip=hls,translated_subs",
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

	type ytdlpFmt struct {
		URL            string            `json:"url"`
		Ext            string            `json:"ext"`
		FormatID       string            `json:"format_id"`
		Protocol       string            `json:"protocol"`
		Vcodec         string            `json:"vcodec"`
		Acodec         string            `json:"acodec"`
		Height         int               `json:"height"`
		Filesize       int64             `json:"filesize"`
		FilesizeApprox int64             `json:"filesize_approx"`
		HTTPHeaders    map[string]string `json:"http_headers"`
	}
	var meta struct {
		Formats []ytdlpFmt `json:"formats"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &meta); err != nil {
		return nil, fmt.Errorf("parse yt-dlp video json: %w", err)
	}

	var best480 *videoFormatSpec
	var prog *videoFormatSpec
	for _, f := range meta.Formats {
		if strings.TrimSpace(f.URL) == "" || strings.ToLower(f.Ext) != "mp4" {
			continue
		}
		if f.Protocol != "" && f.Protocol != "https" && f.Protocol != "http" {
			continue
		}
		if !strings.HasPrefix(strings.ToLower(f.Vcodec), "avc1") {
			continue
		}
		if f.Height <= 0 || f.Height > 480 {
			continue
		}
		sz := f.Filesize
		if sz <= 0 {
			sz = f.FilesizeApprox
		}
		videoOnly := strings.EqualFold(strings.TrimSpace(f.Acodec), "none") || f.Acodec == ""
		spec := &videoFormatSpec{
			URL:         f.URL,
			ContentType: "video/mp4",
			Headers:     f.HTTPHeaders,
			Filesize:    sz,
			Height:      f.Height,
			FormatID:    f.FormatID,
			VideoOnly:   videoOnly,
		}
		if videoOnly {
			if best480 == nil || spec.Height > best480.Height || (spec.Height == best480.Height && spec.Filesize > 0 && (best480.Filesize == 0 || spec.Filesize < best480.Filesize)) {
				best480 = spec
			}
		} else {
			if prog == nil || spec.Height > prog.Height {
				prog = spec
			}
		}
	}

	if best480 == nil && prog == nil {
		return nil, fmt.Errorf("no playable <=480p H.264 mp4 format available")
	}

	refURL := ""
	if prog != nil {
		refURL = prog.URL
	} else {
		refURL = best480.URL
	}
	exp := time.Now().Add(videoCacheMaxTTL)
	if parsed, err := url.Parse(refURL); err == nil {
		if expStr := parsed.Query().Get("expire"); expStr != "" {
			if sec, err := strconv.ParseInt(expStr, 10, 64); err == nil && sec > 0 {
				t := time.Unix(sec, 0).Add(-10 * time.Minute)
				if t.Before(exp) && t.After(time.Now().Add(time.Minute)) {
					exp = t
				}
			}
		}
	}

	log.Printf("video: resolved %s (480p=%v, prog=%v, iface=%q)",
		videoID,
		formatSummary(best480),
		formatSummary(prog),
		ifaceKey,
	)
	return &videoResolvedSet{
		Best480:     best480,
		Progressive: prog,
		ExpiresAt:   exp,
		IfaceKey:    ifaceKey,
	}, nil
}

func formatSummary(s *videoFormatSpec) string {
	if s == nil {
		return "none"
	}
	return fmt.Sprintf("%s/%dp/%.2fMB", s.FormatID, s.Height, float64(s.Filesize)/(1024*1024))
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

// ServePrefetch warms the next track's 480p faststart MP4 cache in the background (only called when Video is ON).
func (p *videoStreamProxy) ServePrefetch(w http.ResponseWriter, r *http.Request) {
	vid := strings.TrimPrefix(r.URL.Path, "/api/video/prefetch/")
	vid = strings.TrimSpace(strings.Split(vid, "/")[0])
	if !ytm.ValidVideoID(vid) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid video id"})
		return
	}
	if p.findCachedFile(vid) != "" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cached": true})
		return
	}
	go func(id string) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		res, err := p.getOrResolve(ctx, id)
		if err != nil || res == nil || res.Best480 == nil {
			return
		}
		if p.cacheDir != "" && res.Best480.Filesize > 0 && res.Best480.Filesize <= videoPrefetchRemuxMax {
			if _, err := p.ensureRemuxedFile(ctx, id, res.Best480); err != nil {
				log.Printf("video: prefetch 480p %s failed: %v", id, err)
			}
		}
	}(vid)
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "prefetching": true})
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

	// Fast path: 480p faststart MP4 already cached on disk (0ms external wait!).
	if fp := p.findCachedFile(vid); fp != "" {
		serveLocalMP4(w, r, fp)
		return
	}

	for attempt := 0; attempt < 2; attempt++ {
		res, err := p.getOrResolve(r.Context(), vid)
		if err != nil {
			if r.Context().Err() != nil {
				return
			}
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}

		// Small MV (<= 4 MB) or no progressive fallback: inline fast 480p remux (~1-2s).
		if res.Best480 != nil && p.cacheDir != "" && res.Best480.Filesize > 0 &&
			(res.Best480.Filesize <= videoInlineRemuxMax || (res.Progressive == nil && res.Best480.Filesize <= videoPrefetchRemuxMax)) {
			fp, remuxErr := p.ensureRemuxedFile(r.Context(), vid, res.Best480)
			if remuxErr == nil {
				serveLocalMP4(w, r, fp)
				return
			}
			if r.Context().Err() != nil {
				return
			}
			log.Printf("video: inline 480p remux %s failed (%v); falling back to progressive stream", vid, remuxErr)
		}

		// Instant start for larger cold-miss MVs (> 4 MB): Range-proxy progressive MP4 immediately (~0.5s first byte)
		// without waiting 10-20s for a full-file download!
		ent := res.Progressive
		if ent == nil {
			ent = res.Best480
		}
		if ent == nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "no playable video stream"})
			return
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
				p.invalidate(vid)
				continue
			}
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}

		if (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusGone) && attempt == 0 {
			_ = resp.Body.Close()
			p.invalidate(vid)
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
