package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const maxProxiedImageBytes = 8 << 20 // 8 MiB

var allowedImageSuffixes = []string{
	"googleusercontent.com",
	"ytimg.com",
	"ggpht.com",
	"gstatic.com",
	"youtube.com",
}

func allowedImageHost(rawHost string) bool {
	host := strings.TrimSpace(rawHost)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == "" {
		return false
	}
	for _, sfx := range allowedImageSuffixes {
		if host == sfx || strings.HasSuffix(host, "."+sfx) {
			return true
		}
	}
	return false
}

func validateImageURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, fmt.Errorf("invalid url")
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return nil, fmt.Errorf("unsupported scheme")
	}
	if !allowedImageHost(u.Host) {
		return nil, fmt.Errorf("host not allowed")
	}
	return u, nil
}

type imgFlight struct {
	done chan struct{}
	data []byte
	ct   string
	err  error
}

type imageProxy struct {
	cacheDir string
	client   *http.Client

	mu       sync.Mutex
	inFlight map[string]*imgFlight
}

func newImageProxy(cacheDir string, dialContext func(ctx context.Context, network, addr string) (net.Conn, error)) *imageProxy {
	_ = os.MkdirAll(cacheDir, 0755)
	tr := &http.Transport{
		DialContext:           dialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   12 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	client := &http.Client{
		Transport: tr,
		Timeout:   15 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			if !allowedImageHost(req.URL.Host) {
				return errors.New("redirect host not allowed")
			}
			return nil
		},
	}
	return &imageProxy{
		cacheDir: cacheDir,
		client:   client,
		inFlight: map[string]*imgFlight{},
	}
}

func (p *imageProxy) cachePath(rawURL string) string {
	sum := sha256.Sum256([]byte(rawURL))
	return filepath.Join(p.cacheDir, hex.EncodeToString(sum[:16]))
}

func (p *imageProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rawURL := strings.TrimSpace(r.URL.Query().Get("u"))
	if rawURL == "" {
		rawURL = strings.TrimSpace(r.URL.Query().Get("url"))
	}
	u, err := validateImageURL(rawURL)
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	normURL := u.String()
	cp := p.cachePath(normURL)

	if data, err := os.ReadFile(cp); err == nil && len(data) > 0 {
		writeImageResponse(w, data, http.DetectContentType(data))
		return
	}

	data, ct, err := p.fetchDeduplicated(r.Context(), normURL, cp)
	if err != nil {
		http.Error(w, "fetch image failed", http.StatusBadGateway)
		return
	}
	writeImageResponse(w, data, ct)
}

func (p *imageProxy) fetchDeduplicated(ctx context.Context, targetURL, cp string) ([]byte, string, error) {
	p.mu.Lock()
	if f, ok := p.inFlight[targetURL]; ok {
		p.mu.Unlock()
		select {
		case <-f.done:
			return f.data, f.ct, f.err
		case <-ctx.Done():
			return nil, "", ctx.Err()
		}
	}
	f := &imgFlight{done: make(chan struct{})}
	p.inFlight[targetURL] = f
	p.mu.Unlock()

	go func() {
		fetchCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		data, ct, err := p.fetchAndCache(fetchCtx, targetURL, cp)
		f.data, f.ct, f.err = data, ct, err
		close(f.done)

		p.mu.Lock()
		delete(p.inFlight, targetURL)
		p.mu.Unlock()
	}()

	select {
	case <-f.done:
		return f.data, f.ct, f.err
	case <-ctx.Done():
		return nil, "", ctx.Err()
	}
}

func (p *imageProxy) fetchAndCache(ctx context.Context, targetURL, cp string) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "image/avif,image/webp,image/apng,image/*,*/*;q=0.8")

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("upstream status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxProxiedImageBytes+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) == 0 || len(data) > maxProxiedImageBytes {
		return nil, "", fmt.Errorf("invalid image size %d", len(data))
	}

	ct := strings.TrimSpace(resp.Header.Get("Content-Type"))
	if idx := strings.IndexByte(ct, ';'); idx > 0 {
		ct = strings.TrimSpace(ct[:idx])
	}
	if !strings.HasPrefix(strings.ToLower(ct), "image/") {
		detected := http.DetectContentType(data)
		if !strings.HasPrefix(strings.ToLower(detected), "image/") {
			return nil, "", fmt.Errorf("non-image content-type %q", ct)
		}
		ct = detected
	}

	tmp := cp + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err == nil {
		_ = os.Rename(tmp, cp)
	}
	return data, ct, nil
}

func writeImageResponse(w http.ResponseWriter, data []byte, contentType string) {
	if contentType == "" {
		contentType = http.DetectContentType(data)
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "public, max-age=604800, immutable")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}
