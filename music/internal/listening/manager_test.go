package listening

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func makeFakeMP3Frames(numFrames int) []byte {
	out := make([]byte, numFrames*rawFrameBytes)
	for i := 0; i < numFrames; i++ {
		off := i * rawFrameBytes
		out[off] = 0xff
		out[off+1] = 0xf3
		out[off+2] = 0x44
		out[off+3] = 0xc4
		out[off+4] = byte(i + 1)
	}
	return out
}

func TestListeningCatalogStreamAndLyrics(t *testing.T) {
	voicesJS, err := os.ReadFile("/root/Document/musicyin/resume/listening/voices.js")
	if err != nil {
		t.Skipf("resume voices.js not present on test machine: %v", err)
	}
	scriptJS, err := os.ReadFile("/root/Document/musicyin/resume/listening/script.js")
	if err != nil {
		t.Skipf("resume script.js not present on test machine: %v", err)
	}

	ch1JS := `addListening(1, "Online shop", ` + "`\n" +
		"# Hello\n" +
		"Q Good morning, Anna.\n" +
		"A Good morning, David. I work on stock.\n" +
		"! stock | Goods in a shop. | 库存\n" +
		"~ 1\n" +
		"# Closing\n" +
		"Q Thank you.\n" +
		"`" + `);`

	var (
		mu         sync.Mutex
		putBundles = map[string][]byte{}
		ttsCalls   int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/interview-auth" && r.Method == http.MethodPost {
			var body struct {
				Password string `json:"password"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Password != "yinyue" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			http.SetCookie(w, &http.Cookie{Name: "interview_auth", Value: "test_token_123", Path: "/"})
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}

		c, err := r.Cookie("interview_auth")
		if err != nil || c.Value != "test_token_123" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		switch r.URL.Path {
		case "/listening":
			_, _ = w.Write([]byte(`<!doctype html><html><body>
				<script src="listening/voices.js?v=1"></script>
				<script src="listening/script.js?v=1"></script>
				<script src="listening/01-online-shop.js?v=1"></script>
				<script src="listening/app.js?v=1"></script>
			</body></html>`))
		case "/listening/voices.js":
			_, _ = w.Write(voicesJS)
		case "/listening/script.js":
			_, _ = w.Write(scriptJS)
		case "/listening/01-online-shop.js":
			_, _ = w.Write([]byte(ch1JS))
		case "/api/listening-file":
			name := r.URL.Query().Get("name")
			mu.Lock()
			defer mu.Unlock()
			if r.Method == http.MethodGet && name == "" {
				var keys []string
				for k := range putBundles {
					keys = append(keys, k)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"files": keys})
				return
			}
			if r.Method == http.MethodGet {
				b, ok := putBundles[name]
				if !ok {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				w.Header().Set("Content-Type", "application/octet-stream")
				_, _ = w.Write(b)
				return
			}
			if r.Method == http.MethodPut {
				b, _ := io.ReadAll(r.Body)
				putBundles[name] = b
				_, _ = w.Write([]byte(`{"ok":true}`))
				return
			}
		case "/api/tts":
			mu.Lock()
			ttsCalls++
			mu.Unlock()
			// Return 20 frames (480 ms = 1920 bytes) per clip from R2 (no rate-limit wait)
			w.Header().Set("Content-Type", "audio/mpeg")
			w.Header().Set("X-Sound-From", "r2")
			_, _ = w.Write(makeFakeMP3Frames(20))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	tmpDir := t.TempDir()
	mgr := NewManager(Config{
		SiteURL:  srv.URL,
		Password: "yinyue",
		AudioDir: tmpDir + "/audio",
		WorkDir:  tmpDir + "/work",
	})
	defer mgr.Close()

	ctx := context.Background()
	cat, err := mgr.Catalog(ctx, false)
	if err != nil {
		t.Fatalf("Catalog() error: %v", err)
	}
	if len(cat.Groups) != 1 || cat.Groups[0].Title != "Technical" {
		t.Fatalf("unexpected groups: %+v", cat.Groups)
	}
	if len(cat.Tracks) != 1 || cat.Tracks[0].ID != "cv_listen_001" || cat.Tracks[0].Title != "01. Online shop" {
		t.Fatalf("unexpected tracks: %+v", cat.Tracks)
	}

	// Plain transcript before audio synthesis
	plainLyrics, err := mgr.Lyrics(ctx, "cv_listen_001", false)
	if err != nil {
		t.Fatalf("Lyrics(plain) error: %v", err)
	}
	if plainLyrics.HasTimestamps || !strings.Contains(plainLyrics.Lyrics, "David: Good morning, Anna.") || !strings.Contains(plainLyrics.Lyrics, "💡 stock") {
		t.Fatalf("unexpected plain lyrics: %+v", plainLyrics)
	}

	// Stream chapter 1 (progressive synthesis -> disk cache -> background R2 PUT)
	req1 := httptest.NewRequest(http.MethodGet, "/api/stream/cv_listen_001", nil)
	rec1 := httptest.NewRecorder()
	mgr.ServeStream(rec1, req1, "cv_listen_001", 0)
	if rec1.Code != http.StatusOK && rec1.Code != http.StatusPartialContent {
		t.Fatalf("expected 200/206 on first stream, got %d: %s", rec1.Code, rec1.Body.String())
	}
	mp3Body1 := rec1.Body.Bytes()
	if len(mp3Body1) < 8*rawFrameBytes || len(mp3Body1)%rawFrameBytes != 0 {
		t.Fatalf("expected frame-aligned MP3 stream, got %d bytes", len(mp3Body1))
	}

	// Synced lyrics must now be persisted with timestamps!
	syncedLyrics, err := mgr.Lyrics(ctx, "cv_listen_001", false)
	if err != nil {
		t.Fatalf("Lyrics(synced) error: %v", err)
	}
	if !syncedLyrics.HasTimestamps || len(syncedLyrics.Lines) < 6 {
		t.Fatalf("expected synced lyrics lines, got: %+v", syncedLyrics)
	}

	// Second stream with ?start=1 must slice cleanly on an exact 96-byte MP3 frame boundary without hitting TTS again!
	mu.Lock()
	callsAfterFirst := ttsCalls
	mu.Unlock()

	req2 := httptest.NewRequest(http.MethodGet, "/api/stream/cv_listen_001?start=1", nil)
	rec2 := httptest.NewRecorder()
	mgr.ServeStream(rec2, req2, "cv_listen_001", 1)
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 on seek stream, got %d", rec2.Code)
	}
	seekBytes := rec2.Body.Bytes()
	expectedOff := (1 * rawBytesPerSec / rawFrameBytes) * rawFrameBytes
	if !bytes.Equal(seekBytes, mp3Body1[expectedOff:]) {
		t.Fatalf("seek stream mismatch: got %d bytes, want %d bytes", len(seekBytes), len(mp3Body1)-expectedOff)
	}

	mu.Lock()
	if ttsCalls != callsAfterFirst {
		t.Fatalf("expected 0 extra TTS calls on cached stream, got %d -> %d", callsAfterFirst, ttsCalls)
	}
	mu.Unlock()
}

func TestListeningAutoPreloadNextChapterToR2Serialized(t *testing.T) {
	voicesJS, err := os.ReadFile("/root/Document/musicyin/resume/listening/voices.js")
	if err != nil {
		t.Skipf("resume voices.js not present on test machine: %v", err)
	}
	scriptJS, err := os.ReadFile("/root/Document/musicyin/resume/listening/script.js")
	if err != nil {
		t.Skipf("resume script.js not present on test machine: %v", err)
	}

	ch1JS := `addListening(1, "Online shop", ` + "`\n" +
		"# Hello\n" +
		"Q Good morning, Anna.\n" +
		"A Good morning, David. I work on stock.\n" +
		"! stock | Goods in a shop. | 库存\n" +
		"`" + `);`
	ch2JS := `addListening(2, "Chat app", ` + "`\n" +
		"# Hello\n" +
		"Q Welcome, Ben.\n" +
		"A Thank you, Claire. We keep messages in order.\n" +
		"! order | Which comes first and which comes next. | 顺序\n" +
		"`" + `);`

	var (
		mu         sync.Mutex
		putBundles = map[string][]byte{}
		ttsLinks   []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/interview-auth" && r.Method == http.MethodPost {
			http.SetCookie(w, &http.Cookie{Name: "interview_auth", Value: "test_token_123", Path: "/"})
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		switch r.URL.Path {
		case "/listening":
			_, _ = w.Write([]byte(`<!doctype html><html><body>
				<script src="listening/voices.js?v=1"></script>
				<script src="listening/script.js?v=1"></script>
				<script src="listening/01-online-shop.js?v=1"></script>
				<script src="listening/02-chat-app.js?v=1"></script>
				<script src="listening/app.js?v=1"></script>
			</body></html>`))
		case "/listening/voices.js":
			_, _ = w.Write(voicesJS)
		case "/listening/script.js":
			_, _ = w.Write(scriptJS)
		case "/listening/01-online-shop.js":
			_, _ = w.Write([]byte(ch1JS))
		case "/listening/02-chat-app.js":
			_, _ = w.Write([]byte(ch2JS))
		case "/api/listening-file":
			name := r.URL.Query().Get("name")
			mu.Lock()
			defer mu.Unlock()
			if r.Method == http.MethodGet && name == "" {
				var keys []string
				for k := range putBundles {
					keys = append(keys, k)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"files": keys})
				return
			}
			if r.Method == http.MethodGet {
				b, ok := putBundles[name]
				if !ok {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				w.Header().Set("Content-Type", "application/octet-stream")
				_, _ = w.Write(b)
				return
			}
			if r.Method == http.MethodPut {
				b, _ := io.ReadAll(r.Body)
				putBundles[name] = b
				_, _ = w.Write([]byte(`{"ok":true}`))
				return
			}
		case "/api/tts":
			var body struct {
				Link string `json:"link"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			time.Sleep(15 * time.Millisecond)
			mu.Lock()
			ttsLinks = append(ttsLinks, body.Link)
			mu.Unlock()
			w.Header().Set("Content-Type", "audio/mpeg")
			w.Header().Set("X-Sound-From", "r2")
			_, _ = w.Write(makeFakeMP3Frames(16))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	tmpDir := t.TempDir()
	mgr := NewManager(Config{
		SiteURL:  srv.URL,
		Password: "yinyue",
		AudioDir: tmpDir + "/audio",
		WorkDir:  tmpDir + "/work",
	})
	defer mgr.Close()

	// Simulate Hub.PlayIndex(0) -> NotifyPlaying("cv_listen_001", "cv_listen_002") right before F50 streams chapter 1.
	mgr.NotifyPlaying("cv_listen_001", "cv_listen_002")
	time.Sleep(25 * time.Millisecond)

	// Chapter 2 must NOT start calling /api/tts before Chapter 1 finishes streaming!
	mu.Lock()
	earlyCalls := len(ttsLinks)
	mu.Unlock()
	if earlyCalls != 0 {
		t.Fatalf("expected 0 premature prefetch TTS calls before chapter 1 stream, got %d", earlyCalls)
	}

	req1 := httptest.NewRequest(http.MethodGet, "/api/stream/cv_listen_001", nil)
	rec1 := httptest.NewRecorder()
	mgr.ServeStream(rec1, req1, "cv_listen_001", 0)
	if rec1.Code != http.StatusOK {
		t.Fatalf("expected 200 streaming chapter 1, got %d", rec1.Code)
	}

	// Wait for Chapter 2 background preload + R2 bundle upload to complete automatically.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		hasCh2R2 := false
		for k := range putBundles {
			if strings.HasPrefix(k, "listening-02/") {
				hasCh2R2 = true
				break
			}
		}
		mu.Unlock()
		if hasCh2R2 && mgr.DurationForCached("cv_listen_002") > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	if mgr.DurationForCached("cv_listen_002") <= 0 {
		t.Fatalf("expected chapter 2 to be preloaded on local disk after chapter 1 played")
	}

	mu.Lock()
	var seenCh2 bool
	for idx, link := range ttsLinks {
		if link == "listening-02" {
			seenCh2 = true
		} else if link == "listening-01" && seenCh2 {
			mu.Unlock()
			t.Fatalf("chapter 2 TTS call interleaved before chapter 1 finished at index %d: %v", idx, ttsLinks)
		}
	}
	hasCh1R2, hasCh2R2 := false, false
	for k := range putBundles {
		if strings.HasPrefix(k, "listening-01/") {
			hasCh1R2 = true
		}
		if strings.HasPrefix(k, "listening-02/") {
			hasCh2R2 = true
		}
	}
	callsBeforePlayCh2 := len(ttsLinks)
	mu.Unlock()

	if !hasCh1R2 || !hasCh2R2 {
		t.Fatalf("expected both chapter 1 and preloaded chapter 2 bundles in R2 (ch1=%v ch2=%v)", hasCh1R2, hasCh2R2)
	}

	// Playing chapter 2 next must serve instantaneously from cache with 0 extra TTS requests!
	req2 := httptest.NewRequest(http.MethodGet, "/api/stream/cv_listen_002", nil)
	rec2 := httptest.NewRecorder()
	mgr.ServeStream(rec2, req2, "cv_listen_002", 0)
	if rec2.Code != http.StatusOK || rec2.Body.Len() < 8*rawFrameBytes {
		t.Fatalf("expected cached 200 stream for chapter 2, got %d (%d bytes)", rec2.Code, rec2.Body.Len())
	}
	mu.Lock()
	if len(ttsLinks) != callsBeforePlayCh2 {
		t.Fatalf("expected 0 extra TTS calls when playing preloaded chapter 2, got %d -> %d", callsBeforePlayCh2, len(ttsLinks))
	}
	mu.Unlock()
}
