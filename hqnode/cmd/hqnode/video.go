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
	"strconv"
	"strings"
	"sync"
	"time"

	"hqnode/internal/ytm"
)

const (
	// Prefer standard progressive MP4 (ftypmp42 with moov atom, e.g. itag 22/18) so iOS Safari,
	// Tesla Chromium, and desktop browsers can play and Range-seek natively without MSE.
	videoFormatSelector = "best[ext=mp4][vcodec^=avc1][protocol=https][height<=720]/18/best[ext=mp4][protocol=https]/best[ext=mp4]"
	videoCacheMaxTTL    = 2 * time.Hour
)

type videoStreamEntry struct {
	URL         string
	ContentType string
	Headers     map[string]string
	ExpiresAt   time.Time
	IfaceKey    string
}

type videoResolveFlight struct {
	done  chan struct{}
	entry *videoStreamEntry
	err   error
}

type videoStreamProxy struct {
	cookiesPath string
	ytdlpBin    string
	envWrapper  func([]string) []string
	activeIface func() string
	client      *http.Client
	resolveFn   func(ctx context.Context, videoID, ifaceKey string) (*videoStreamEntry, error)

	mu       sync.Mutex
	cache    map[string]*videoStreamEntry
	inFlight map[string]*videoResolveFlight
}

func newVideoStreamProxy(
	cookiesPath string,
	envWrapper func([]string) []string,
	activeIface func() string,
	dialContext func(ctx context.Context, network, addr string) (net.Conn, error),
) *videoStreamProxy {
	tr := &http.Transport{
		DialContext:           dialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 20 * time.Second,
	}
	vp := &videoStreamProxy{
		cookiesPath: cookiesPath,
		ytdlpBin:    "yt-dlp",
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
		cache:    map[string]*videoStreamEntry{},
		inFlight: map[string]*videoResolveFlight{},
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

func (p *videoStreamProxy) getOrResolve(ctx context.Context, videoID string) (*videoStreamEntry, error) {
	ifaceKey := p.currentIfaceKey()
	now := time.Now()

	p.mu.Lock()
	if ent, ok := p.cache[videoID]; ok && ent.IfaceKey == ifaceKey && now.Before(ent.ExpiresAt) {
		p.mu.Unlock()
		return ent, nil
	}
	if fl, ok := p.inFlight[videoID]; ok {
		p.mu.Unlock()
		select {
		case <-fl.done:
			return fl.entry, fl.err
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
		ent, err := p.resolveFn(rctx, videoID, ifaceKey)
		fl.entry = ent
		fl.err = err
		p.mu.Lock()
		if err == nil && ent != nil {
			p.cache[videoID] = ent
		}
		delete(p.inFlight, videoID)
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

func (p *videoStreamProxy) resolveViaYTDLP(ctx context.Context, videoID, ifaceKey string) (*videoStreamEntry, error) {
	// Try without cookies first (avoids YouTube web-cookie PO-token format restrictions);
	// fall back to cookies if needed (e.g. age-restricted or private videos).
	ent, err := p.resolveViaYTDLPAttempt(ctx, videoID, ifaceKey, false)
	if err == nil {
		return ent, nil
	}
	if p.cookiesPath != "" {
		if info, statErr := os.Stat(p.cookiesPath); statErr == nil && info.Size() > 0 {
			log.Printf("video: anonymous resolve %s failed (%v); retrying with cookies", videoID, err)
			if ent2, err2 := p.resolveViaYTDLPAttempt(ctx, videoID, ifaceKey, true); err2 == nil {
				return ent2, nil
			}
		}
	}
	return nil, err
}

func (p *videoStreamProxy) resolveViaYTDLPAttempt(ctx context.Context, videoID, ifaceKey string, useCookies bool) (*videoStreamEntry, error) {
	args := []string{
		"--js-runtimes", "node",
		"--remote-components", "ejs:github",
		"-j",
		"--no-playlist",
		"--no-warnings",
		"-f", videoFormatSelector,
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
		URL         string            `json:"url"`
		Ext         string            `json:"ext"`
		HTTPHeaders map[string]string `json:"http_headers"`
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

	log.Printf("video: resolved stream for %s (ext=%s iface=%q)", videoID, meta.Ext, ifaceKey)
	return &videoStreamEntry{
		URL:         meta.URL,
		ContentType: ct,
		Headers:     meta.HTTPHeaders,
		ExpiresAt:   exp,
		IfaceKey:    ifaceKey,
	}, nil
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

	for attempt := 0; attempt < 2; attempt++ {
		ent, err := p.getOrResolve(r.Context(), vid)
		if err != nil {
			if r.Context().Err() != nil {
				return
			}
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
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

		// Expired or IP-mismatched signed YouTube URL -> refresh once and retry.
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
