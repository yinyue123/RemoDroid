package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"music/internal/cache"
	"music/internal/gemini"
	"music/internal/hub"
	"music/internal/listening"
	"music/internal/netcfg"
	"music/internal/ytm"
	"music/web"
)

var wsUpgrader = websocket.Upgrader{
	ReadBufferSize:  4096,
	WriteBufferSize: 4096,
	CheckOrigin:     func(r *http.Request) bool { return true },
}

func envOr(key, legacyKey, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	if legacyKey != "" {
		if v := strings.TrimSpace(os.Getenv(legacyKey)); v != "" {
			return v
		}
	}
	return def
}

func envInt(key, legacyKey string, def int) int {
	for _, k := range []string{key, legacyKey} {
		if k == "" {
			continue
		}
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				return n
			}
		}
	}
	return def
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func main() {
	addr := flag.String("addr", envOr("MUSIC_ADDR", "HQNODE_ADDR", ":8090"), "HTTP listen address")
	dataDir := flag.String("data", envOr("MUSIC_DATA_DIR", "HQNODE_DATA_DIR", "/data"), "Data directory (cache & config)")
	helperPath := flag.String("helper", envOr("MUSIC_HELPER", "HQNODE_HELPER", "/app/scripts/ytm_helper.py"), "Path to ytm_helper.py")
	cacheMB := flag.Int("cache-mb", envInt("MUSIC_CACHE_MB", "HQNODE_CACHE_MB", 10240), "Max audio cache size in MB")
	videoCacheMB := flag.Int("video-cache-mb", envInt("MUSIC_VIDEO_CACHE_MB", "HQNODE_VIDEO_CACHE_MB", 15360), "Max video cache size in MB")
	token := flag.String("token", envOr("MUSIC_TOKEN", "HQNODE_TOKEN", ""), "Optional shared access token")
	dnsServers := flag.String("dns", envOr("MUSIC_DNS", "HQNODE_DNS", netcfg.DefaultDNS), "Comma-separated custom DNS servers (bypassing system DNS)")
	outboundIface := flag.String("iface", envOr("MUSIC_IFACE", "HQNODE_IFACE", ""), "Optional outbound network interface name (e.g. tun-nl-music)")
	dnsIface := flag.String("dns-iface", envOr("MUSIC_DNS_IFACE", "HQNODE_DNS_IFACE", ""), "Optional DNS resolution interface name (defaults to -iface)")
	backupOutboundIface := flag.String("backup-iface", envOr("MUSIC_BACKUP_IFACE", "HQNODE_BACKUP_IFACE", ""), "Optional backup outbound interface name (e.g. tun-jp2-rp)")
	backupDNSIface := flag.String("backup-dns-iface", envOr("MUSIC_BACKUP_DNS_IFACE", "HQNODE_BACKUP_DNS_IFACE", ""), "Optional backup DNS interface name (defaults to -backup-iface)")
	listeningSiteURL := flag.String("listening-url", envOr("MUSIC_LISTENING_URL", "HQNODE_LISTENING_URL", listening.DefaultSiteURL), "Base URL for Resume Listening chapters")
	listeningPassword := flag.String("listening-password", envOr("MUSIC_LISTENING_PASSWORD", "HQNODE_LISTENING_PASSWORD", listening.DefaultPassword), "Access password for Resume Listening site")
	flag.Parse()

	configDir := filepath.Join(*dataDir, "config")
	cacheDir := filepath.Join(*dataDir, "cache")
	_ = os.MkdirAll(configDir, 0755)
	_ = os.MkdirAll(cacheDir, 0755)

	netMgr, err := netcfg.New(netcfg.Config{
		DNS:                 *dnsServers,
		OutboundIface:       *outboundIface,
		DNSIface:            *dnsIface,
		BackupOutboundIface: *backupOutboundIface,
		BackupDNSIface:      *backupDNSIface,
	})
	if err != nil {
		log.Fatalf("music: init netcfg failed: %v", err)
	}
	defer netMgr.Close()

	ytmClient := ytm.NewClient(configDir, *helperPath)
	ytmClient.EnvWrapper = netMgr.ProxyEnv
	metaCache := ytm.NewMetaCache(filepath.Join(cacheDir, "meta"))
	cacheMgr := cache.NewManager(cacheDir, *cacheMB, ytmClient.CookiesPath)
	cacheMgr.SetEnvWrapper(netMgr.ProxyEnv)
	playHub := hub.NewHub(cacheMgr, filepath.Join(configDir, "player_state.json"))
	listeningMgr := listening.NewManager(listening.Config{
		SiteURL:     *listeningSiteURL,
		Password:    *listeningPassword,
		AudioDir:    filepath.Join(cacheDir, "listening_audio"),
		WorkDir:     filepath.Join(cacheDir, "listening_meta"),
		DialContext: netMgr.DialContext,
	})
	defer listeningMgr.Close()
	listeningMgr.SetOnProgress(playHub.OnExternalProgress)
	listeningMgr.SetOnDuration(playHub.SetTrackDuration)
	playHub.SetExternalAudio(
		listening.IsTrackID,
		listeningMgr.Prefetch,
		listeningMgr.DurationForCached,
		listeningMgr.GetProgress,
	)
	playHub.SetExternalNotifyPlaying(listeningMgr.NotifyPlaying)
	geminiMgr := gemini.NewManager(configDir)
	geminiMgr.SetDialContext(netMgr.DialContext)
	imgProxy := newImageProxy(filepath.Join(cacheDir, "img"), netMgr.DialContext)
	videoProxy := newVideoStreamProxy(
		filepath.Join(cacheDir, "video"),
		*videoCacheMB,
		ytmClient.CookiesPath,
		netMgr.ProxyEnv,
		func() string { return netMgr.Status().ActiveOutbound },
		netMgr.DialContext,
	)
	lrcClient := newLRCLIBClient(netMgr.DialContext)

	serveCached := func(w http.ResponseWriter, r *http.Request, key string, errStatus int, fetch func() (any, error)) {
		if r.URL.Query().Get("cache") == "1" {
			if raw, ok := metaCache.Get(key); ok {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.Header().Set("X-Music-Cache", "hit")
				w.WriteHeader(200)
				_, _ = w.Write(raw)
				return
			}
			w.Header().Set("X-Music-Cache", "miss")
			w.WriteHeader(204)
			return
		}
		val, err := fetch()
		if err != nil {
			writeJSON(w, errStatus, map[string]string{"error": err.Error()})
			return
		}
		if raw, err := metaCache.Set(key, val); err == nil {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("X-Music-Cache", "fresh")
			w.WriteHeader(200)
			_, _ = w.Write(raw)
			return
		}
		writeJSON(w, 200, val)
	}

	authCheck := func(r *http.Request) bool {
		if *token == "" {
			return true
		}
		if q := r.URL.Query().Get("token"); q == *token {
			return true
		}
		if hdr := r.Header.Get("Authorization"); strings.HasPrefix(hdr, "Bearer ") {
			if strings.TrimSpace(strings.TrimPrefix(hdr, "Bearer ")) == *token {
				return true
			}
		}
		if c, err := r.Cookie("music_token"); err == nil && c.Value == *token {
			return true
		}
		if c, err := r.Cookie("hqnode_token"); err == nil && c.Value == *token {
			return true
		}
		return false
	}

	requireAuth := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !authCheck(r) {
				writeJSON(w, 401, map[string]string{"error": "unauthorized"})
				return
			}
			h(w, r)
		}
	}

	mux := http.NewServeMux()

	// Auth login helper for Web UI (sets HttpOnly cookie so <audio> requests work seamlessly)
	mux.HandleFunc("/api/auth/login", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Token string `json:"token"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if *token != "" && req.Token != *token {
			writeJSON(w, 401, map[string]string{"error": "invalid token"})
			return
		}
		http.SetCookie(w, &http.Cookie{
			Name:     "music_token",
			Value:    req.Token,
			Path:     "/",
			HttpOnly: true,
			SameSite: http.SameSiteLaxMode,
			MaxAge:   86400 * 30,
		})
		writeJSON(w, 200, map[string]any{"ok": true})
	})

	// Health check (unauthenticated)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{
			"ok":  true,
			"net": netMgr.Status(),
		})
	})

	// WebSocket for Web UI state sync
	mux.HandleFunc("/ws/web", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		ws, err := wsUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		wc := playHub.AddWebClient(ws)
		defer playHub.RemoveWebClient(wc)
		for {
			if _, _, err := ws.ReadMessage(); err != nil {
				return
			}
		}
	}))

	// WebSocket for F50 (or other remote player devices)
	mux.HandleFunc("/ws/device", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		ws, err := wsUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		id := r.URL.Query().Get("id")
		name := r.URL.Query().Get("name")
		playHub.RegisterDevice(id, name, ws)
	}))

	// WebSocket for F50 HFP SCO / Web UI <-> Gemini Live bidirectional voice call
	mux.HandleFunc("/ws/gemini", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		ws, err := wsUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		hd := r.URL.Query().Get("hd") == "1"
		geminiMgr.ServeBridge(ws, hd)
	}))

	// State & Settings
	mux.HandleFunc("/api/state", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, playHub.Snapshot())
	}))

	mux.HandleFunc("/api/settings/status", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		files, bytes := cacheMgr.Stats()
		vFiles, vBytes := videoProxy.Stats()
		writeJSON(w, 200, map[string]any{
			"has_cookies":         ytmClient.HasCookies(),
			"ytdlp_version":       ytmClient.YTDLPVersion(),
			"cache_files":         files,
			"cache_bytes":         bytes,
			"cache_max_mb":        *cacheMB,
			"video_cache_files":   vFiles,
			"video_cache_bytes":   vBytes,
			"video_cache_max_mb":  *videoCacheMB,
			"auth_enabled":        *token != "",
			"gemini":              geminiMgr.Status(),
		})
	}))

	mux.HandleFunc("/api/settings/gemini", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			if err := geminiMgr.ClearKey(); err != nil {
				writeJSON(w, 500, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, 200, map[string]any{"ok": true, "gemini": geminiMgr.Status()})
			return
		}
		var req gemini.Config
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid json"})
			return
		}
		if err := geminiMgr.Save(req); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "gemini": geminiMgr.Status()})
	}))

	mux.HandleFunc("/api/settings/cookies", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			ytmClient.ClearCookies()
			writeJSON(w, 200, map[string]any{"ok": true})
			return
		}
		var req struct {
			Cookies string `json:"cookies"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid json"})
			return
		}
		cnt, err := ytmClient.SetupCookies(req.Cookies)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "liked_sample_count": cnt})
	}))

	mux.HandleFunc("/api/cache/clear", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		removed := cacheMgr.Clear()
		writeJSON(w, 200, map[string]any{"ok": true, "removed": removed})
	}))

	// YouTube Music discovery & library APIs
	mux.HandleFunc("/api/search", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		q := strings.TrimSpace(r.URL.Query().Get("q"))
		if q == "" {
			writeJSON(w, 400, map[string]string{"error": "missing query"})
			return
		}
		flt := r.URL.Query().Get("filter")
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		tracks, err := ytmClient.Search(q, flt, limit)
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"tracks": tracks})
	}))

	mux.HandleFunc("/api/library/all", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		serveCached(w, r, "lib_all", 500, func() (any, error) {
			var (
				pls     []ytm.Playlist
				albums  []ytm.Album
				artists []ytm.Artist
				wg      sync.WaitGroup
			)
			wg.Add(3)
			go func() { defer wg.Done(); pls, _ = ytmClient.LibraryPlaylists(40) }()
			go func() { defer wg.Done(); albums, _ = ytmClient.LibraryAlbums(40) }()
			go func() { defer wg.Done(); artists, _ = ytmClient.LibraryArtists(40) }()
			wg.Wait()

			items := []ytm.ShelfItem{
				{
					Kind:     "playlist",
					ID:       "LM",
					Title:    "Liked Music",
					Subtitle: "Auto playlist",
				},
			}
			// Interleave playlists, albums, and artists nicely (Liked first, then playlists/albums/artists)
			for _, p := range pls {
				if p.ID == "LM" {
					continue
				}
				sub := "Playlist"
				if p.Count != "" {
					sub = "Playlist · " + p.Count + " tracks"
				}
				items = append(items, ytm.ShelfItem{
					Kind:      "playlist",
					ID:        p.ID,
					Title:     p.Title,
					Subtitle:  sub,
					Thumbnail: p.Thumbnail,
				})
			}
			for _, a := range albums {
				sub := "Album"
				if a.Artist != "" {
					sub = "Album · " + a.Artist
				}
				items = append(items, ytm.ShelfItem{
					Kind:      "album",
					ID:        a.ID,
					Title:     a.Title,
					Subtitle:  sub,
					Artist:    a.Artist,
					Thumbnail: a.Thumbnail,
				})
			}
			for _, ar := range artists {
				sub := "Artist"
				if ar.Subscribers != "" {
					sub = "Artist · " + ar.Subscribers
				}
				items = append(items, ytm.ShelfItem{
					Kind:      "artist",
					ID:        ar.ID,
					Title:     ar.Name,
					Subtitle:  sub,
					Thumbnail: ar.Thumbnail,
				})
			}
			return map[string]any{"items": items}, nil
		})
	}))

	mux.HandleFunc("/api/library/liked", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		serveCached(w, r, "liked", 400, func() (any, error) {
			tracks, err := ytmClient.LikedSongs(limit)
			if err != nil {
				return nil, err
			}
			return map[string]any{"title": "Liked Music", "tracks": tracks}, nil
		})
	}))

	mux.HandleFunc("/api/library/playlists", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		serveCached(w, r, "playlists", 400, func() (any, error) {
			pls, err := ytmClient.LibraryPlaylists(limit)
			if err != nil {
				return nil, err
			}
			return map[string]any{"playlists": pls}, nil
		})
	}))

	mux.HandleFunc("/api/playlist", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		pid := strings.TrimSpace(r.URL.Query().Get("id"))
		if pid == "" {
			writeJSON(w, 400, map[string]string{"error": "missing playlist id or url"})
			return
		}
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		serveCached(w, r, "playlist:"+pid, 500, func() (any, error) {
			title, tracks, err := ytmClient.PlaylistTracks(pid, limit)
			if err != nil {
				return nil, err
			}
			return map[string]any{"id": pid, "title": title, "tracks": tracks}, nil
		})
	}))

	mux.HandleFunc("/api/radio", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		vid := strings.TrimSpace(r.URL.Query().Get("video_id"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if n, ok := listening.ParseTrackID(vid); ok {
			_, allTracks, err := listeningMgr.TracksForGroup(r.Context(), "")
			if err != nil {
				writeJSON(w, 500, map[string]string{"error": err.Error()})
				return
			}
			if limit <= 0 || limit > 30 {
				limit = 15
			}
			var next []ytm.Track
			for _, tr := range allTracks {
				if tn, ok := listening.ParseTrackID(tr.ID); ok && tn > n {
					next = append(next, tr)
					if len(next) >= limit {
						break
					}
				}
			}
			writeJSON(w, 200, map[string]any{"tracks": next})
			return
		}
		tracks, err := ytmClient.Radio(vid, limit)
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"tracks": tracks})
	}))

	// Resume Listening (https://cv.11100.top/listening) catalog & cover artwork APIs
	mux.HandleFunc("/api/listening/catalog", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cache") == "1" {
			if cat, ok := listeningMgr.CachedCatalog(); ok {
				w.Header().Set("X-Music-Cache", "hit")
				writeJSON(w, 200, cat)
				return
			}
			w.Header().Set("X-Music-Cache", "miss")
			w.WriteHeader(204)
			return
		}
		refresh := r.URL.Query().Get("refresh") == "1"
		cat, err := listeningMgr.Catalog(r.Context(), refresh)
		if err != nil {
			writeJSON(w, 502, map[string]string{"error": err.Error()})
			return
		}
		w.Header().Set("X-Music-Cache", "fresh")
		writeJSON(w, 200, cat)
	}))

	mux.HandleFunc(listening.CoverURLPath, requireAuth(listeningMgr.ServeCover))

	mux.HandleFunc("/api/lyrics", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		vid := strings.TrimSpace(r.URL.Query().Get("video_id"))
		if !ytm.ValidVideoID(vid) {
			writeJSON(w, 400, map[string]string{"error": "invalid video id"})
			return
		}
		refresh := r.URL.Query().Get("refresh") == "1"
		if listening.IsTrackID(vid) {
			data, err := listeningMgr.Lyrics(r.Context(), vid, refresh)
			if err != nil {
				writeJSON(w, 500, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, 200, data)
			return
		}
		title := strings.TrimSpace(r.URL.Query().Get("title"))
		artist := strings.TrimSpace(r.URL.Query().Get("artist"))
		durSec, _ := strconv.Atoi(r.URL.Query().Get("duration"))
		cacheKey := "lyrics_v2:" + vid
		if !refresh {
			if raw, ok := metaCache.Get(cacheKey); ok {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.Header().Set("X-Music-Cache", "hit")
				w.WriteHeader(200)
				_, _ = w.Write(raw)
				return
			}
		}

		// Prefer LRCLIB synced LRC timestamps first (fast ~300ms, enables smooth auto-scroll).
		var data *ytm.LyricsData
		if title != "" {
			data = lrcClient.FetchSynced(r.Context(), vid, title, artist, durSec)
		}
		// Fall back to YouTube Music lyrics (timed or plain) when LRCLIB has no synced match.
		if data == nil {
			var err error
			data, err = ytmClient.Lyrics(vid, title, artist)
			if err != nil {
				writeJSON(w, 500, map[string]string{"error": err.Error()})
				return
			}
		}
		if data != nil && (data.Lyrics != "" || len(data.Lines) > 0) {
			if raw, err := metaCache.Set(cacheKey, data); err == nil {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.Header().Set("X-Music-Cache", "fresh")
				w.WriteHeader(200)
				_, _ = w.Write(raw)
				return
			}
		}
		writeJSON(w, 200, data)
	}))

	mux.HandleFunc("/api/library/albums", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		serveCached(w, r, "albums", 400, func() (any, error) {
			albums, err := ytmClient.LibraryAlbums(limit)
			if err != nil {
				return nil, err
			}
			return map[string]any{"albums": albums}, nil
		})
	}))

	mux.HandleFunc("/api/album", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		if id == "" {
			writeJSON(w, 400, map[string]string{"error": "missing album id"})
			return
		}
		serveCached(w, r, "album:"+id, 500, func() (any, error) {
			title, tracks, err := ytmClient.AlbumTracks(id)
			if err != nil {
				return nil, err
			}
			return map[string]any{"id": id, "title": title, "tracks": tracks}, nil
		})
	}))

	mux.HandleFunc("/api/library/artists", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		serveCached(w, r, "artists", 400, func() (any, error) {
			artists, err := ytmClient.LibraryArtists(limit)
			if err != nil {
				return nil, err
			}
			return map[string]any{"artists": artists}, nil
		})
	}))

	mux.HandleFunc("/api/artist", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		if id == "" {
			writeJSON(w, 400, map[string]string{"error": "missing artist id"})
			return
		}
		serveCached(w, r, "artist:"+id, 500, func() (any, error) {
			return ytmClient.ArtistDetail(id)
		})
	}))

	mux.HandleFunc("/api/library/songs", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		serveCached(w, r, "songs", 400, func() (any, error) {
			tracks, err := ytmClient.LibrarySongs(limit)
			if err != nil {
				return nil, err
			}
			return map[string]any{"tracks": tracks}, nil
		})
	}))

	mux.HandleFunc("/api/home", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		serveCached(w, r, "home", 500, func() (any, error) {
			sections, err := ytmClient.Home(limit)
			if err != nil {
				return nil, err
			}
			return map[string]any{"sections": sections}, nil
		})
	}))

	mux.HandleFunc("/api/explore", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		serveCached(w, r, "explore", 500, func() (any, error) {
			return ytmClient.Explore()
		})
	}))

	mux.HandleFunc("/api/mood", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		params := strings.TrimSpace(r.URL.Query().Get("params"))
		if params == "" {
			writeJSON(w, 400, map[string]string{"error": "missing mood params"})
			return
		}
		serveCached(w, r, "mood:"+params, 500, func() (any, error) {
			pls, err := ytmClient.MoodPlaylists(params)
			if err != nil {
				return nil, err
			}
			return map[string]any{"playlists": pls}, nil
		})
	}))

	mux.HandleFunc("/api/youtube/home", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		serveCached(w, r, "yt_home", 400, func() (any, error) {
			tracks, err := ytmClient.YouTubeHome(limit)
			if err != nil {
				return nil, err
			}
			return map[string]any{"tracks": tracks}, nil
		})
	}))

	mux.HandleFunc("/api/youtube/playlists", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		serveCached(w, r, "yt_playlists", 400, func() (any, error) {
			pls, err := ytmClient.YouTubePlaylists(limit)
			if err != nil {
				return nil, err
			}
			return map[string]any{"playlists": pls}, nil
		})
	}))

	mux.HandleFunc("/api/youtube/playlist", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		pid := strings.TrimSpace(r.URL.Query().Get("id"))
		if pid == "" {
			writeJSON(w, 400, map[string]string{"error": "missing playlist id or url"})
			return
		}
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		serveCached(w, r, "yt_playlist:"+pid, 500, func() (any, error) {
			title, tracks, err := ytmClient.YouTubePlaylistTracks(pid, limit)
			if err != nil {
				return nil, err
			}
			return map[string]any{"id": pid, "title": title, "tracks": tracks}, nil
		})
	}))

	// Aggregated catalog for F50 Bluetooth PBAP Contacts (mode=library|home|explore|youtube|resume)
	mux.HandleFunc("/api/device/catalog", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		mode := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("mode")))
		if mode == "resume" {
			groups, err := listeningMgr.GroupsForContacts(r.Context())
			if err != nil {
				log.Printf("music: /api/device/catalog?mode=resume failed: %v", err)
				writeJSON(w, 502, map[string]string{"error": "resume listening catalog unavailable"})
				return
			}
			writeJSON(w, 200, map[string]any{
				"playlists":     []ytm.Playlist{},
				"albums":        []ytm.Album{},
				"artists":       []ytm.Artist{},
				"resume_groups": groups,
				"playlist_kind": "resume_group",
			})
			return
		}
		if mode == "youtube" {
			var pls []ytm.Playlist
			if raw, ok := metaCache.Get("yt_playlists"); ok {
				var cached struct {
					Playlists []ytm.Playlist `json:"playlists"`
				}
				if json.Unmarshal(raw, &cached) == nil && len(cached.Playlists) > 0 {
					pls = cached.Playlists
					go func() {
						if fresh, e := ytmClient.YouTubePlaylists(50); e == nil && len(fresh) > 0 {
							_, _ = metaCache.Set("yt_playlists", map[string]any{"playlists": fresh})
						}
					}()
				}
			}
			if len(pls) == 0 {
				var err error
				pls, err = ytmClient.YouTubePlaylists(50)
				if err != nil {
					log.Printf("music: /api/device/catalog?mode=youtube failed: %v", err)
					writeJSON(w, 502, map[string]string{"error": "youtube playlists unavailable"})
					return
				}
				if len(pls) > 0 {
					_, _ = metaCache.Set("yt_playlists", map[string]any{"playlists": pls})
				}
			}
			writeJSON(w, 200, map[string]any{
				"playlists":     pls,
				"albums":        []ytm.Album{},
				"artists":       []ytm.Artist{},
				"playlist_kind": "yt_playlist",
			})
			return
		}
		if mode == "home" || mode == "explore" {
			var sections []ytm.ShelfSection
			if mode == "home" {
				if raw, ok := metaCache.Get("home"); ok {
					var cached struct {
						Sections []ytm.ShelfSection `json:"sections"`
					}
					if json.Unmarshal(raw, &cached) == nil && len(cached.Sections) > 0 {
						sections = cached.Sections
					}
				}
				if len(sections) == 0 {
					if s, err := ytmClient.Home(6); err == nil {
						sections = s
						_, _ = metaCache.Set("home", map[string]any{"sections": s})
					}
				}
			} else {
				if raw, ok := metaCache.Get("explore"); ok {
					var cached ytm.ExploreData
					if json.Unmarshal(raw, &cached) == nil && len(cached.Sections) > 0 {
						sections = cached.Sections
					}
				}
				if len(sections) == 0 {
					if ex, err := ytmClient.Explore(); err == nil && ex != nil {
						sections = ex.Sections
						_, _ = metaCache.Set("explore", ex)
					}
				}
			}
			var pls []ytm.Playlist
			var albums []ytm.Album
			var artists []ytm.Artist
			seen := map[string]bool{}
			for _, sec := range sections {
				for _, it := range sec.Items {
					key := it.Kind + ":" + it.ID
					if it.ID == "" || seen[key] {
						continue
					}
					seen[key] = true
					switch it.Kind {
					case "playlist":
						pls = append(pls, ytm.Playlist{ID: it.ID, Title: it.Title})
					case "album":
						albums = append(albums, ytm.Album{ID: it.ID, Title: it.Title, Artist: it.Artist})
					case "artist":
						artists = append(artists, ytm.Artist{ID: it.ID, Name: it.Title})
					}
				}
			}
			writeJSON(w, 200, map[string]any{
				"playlists": pls,
				"albums":    albums,
				"artists":   artists,
			})
			return
		}

		var (
			pls          []ytm.Playlist
			albums       []ytm.Album
			artists      []ytm.Artist
			ytPls        []ytm.Playlist
			resumeGroups []ytm.Playlist
			errP         error
			errA         error
			errAr        error
			wg           sync.WaitGroup
		)
		wg.Add(5)
		go func() { defer wg.Done(); pls, errP = ytmClient.LibraryPlaylists(40) }()
		go func() { defer wg.Done(); albums, errA = ytmClient.LibraryAlbums(40) }()
		go func() { defer wg.Done(); artists, errAr = ytmClient.LibraryArtists(40) }()
		go func() {
			defer wg.Done()
			resumeGroups, _ = listeningMgr.GroupsForContacts(r.Context())
		}()
		go func() {
			defer wg.Done()
			if raw, ok := metaCache.Get("yt_playlists"); ok {
				var cached struct {
					Playlists []ytm.Playlist `json:"playlists"`
				}
				if json.Unmarshal(raw, &cached) == nil && len(cached.Playlists) > 0 {
					ytPls = cached.Playlists
					go func() {
						if fresh, e := ytmClient.YouTubePlaylists(50); e == nil && len(fresh) > 0 {
							_, _ = metaCache.Set("yt_playlists", map[string]any{"playlists": fresh})
						}
					}()
					return
				}
			}
			if fresh, e := ytmClient.YouTubePlaylists(50); e == nil && len(fresh) > 0 {
				ytPls = fresh
				_, _ = metaCache.Set("yt_playlists", map[string]any{"playlists": fresh})
			}
		}()
		wg.Wait()
		if errP != nil && errA != nil && errAr != nil && len(ytPls) == 0 && len(resumeGroups) == 0 {
			log.Printf("music: /api/device/catalog failed: playlists=%v albums=%v artists=%v", errP, errA, errAr)
			writeJSON(w, 502, map[string]string{"error": "youtube music catalog unavailable"})
			return
		}
		writeJSON(w, 200, map[string]any{
			"playlists":     pls,
			"albums":        albums,
			"artists":       artists,
			"yt_playlists":  ytPls,
			"resume_groups": resumeGroups,
		})
	}))

	extractShelfTracks := func(sections []ytm.ShelfSection, maxTracks int) []ytm.Track {
		var out []ytm.Track
		seen := map[string]bool{}
		for _, sec := range sections {
			for _, it := range sec.Items {
				if it.Kind != "track" || it.ID == "" || seen[it.ID] {
					continue
				}
				seen[it.ID] = true
				out = append(out, ytm.Track{
					ID:        it.ID,
					Title:     it.Title,
					Artist:    it.Artist,
					Album:     it.Album,
					Duration:  it.Duration,
					Thumbnail: it.Thumbnail,
				})
				if len(out) >= maxTracks {
					return out
				}
			}
		}
		return out
	}

	// Open a playlist/album/artist/home/explore/library from F50 dial, load it into the queue, play track 0, and return tracks for Calls (och.vcf)
	mux.HandleFunc("/api/device/open", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Kind string `json:"kind"` // playlist, album, artist, home, explore, library
			ID   string `json:"id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid json"})
			return
		}
		var (
			title    string
			tracks   []ytm.Track
			startIdx int
			startPos int
			err      error
		)
		switch req.Kind {
		case "resume":
			title, tracks, err = listeningMgr.TracksForGroup(r.Context(), "")
			if err == nil && len(tracks) > 0 {
				savedID, savedPos := playHub.ResumeProgress()
				if savedID != "" {
					for i, tr := range tracks {
						if tr.ID == savedID {
							startIdx = i
							startPos = savedPos
							if tr.Duration > 0 && startPos >= tr.Duration-8 {
								startIdx = (i + 1) % len(tracks)
								startPos = 0
							}
							break
						}
					}
				}
			}
		case "resume_group":
			title, tracks, err = listeningMgr.TracksForGroup(r.Context(), req.ID)
		case "playlist":
			title, tracks, err = ytmClient.PlaylistTracks(req.ID, 60)
		case "yt_playlist":
			title, tracks, err = ytmClient.YouTubePlaylistTracks(req.ID, 60)
		case "yt_home":
			title = "YouTube Home"
			if raw, ok := metaCache.Get("yt_home"); ok {
				var cached struct {
					Tracks []ytm.Track `json:"tracks"`
				}
				if json.Unmarshal(raw, &cached) == nil && len(cached.Tracks) > 0 {
					tracks = cached.Tracks
					go func() {
						if fresh, e := ytmClient.YouTubeHome(40); e == nil && len(fresh) > 0 {
							_, _ = metaCache.Set("yt_home", map[string]any{"tracks": fresh})
						}
					}()
				}
			}
			if len(tracks) == 0 {
				tracks, err = ytmClient.YouTubeHome(40)
				if err == nil && len(tracks) > 0 {
					_, _ = metaCache.Set("yt_home", map[string]any{"tracks": tracks})
				}
			}
		case "youtube":
			title = "YouTube"
			// Open YouTube Liked videos (LL) first, falling back to the first available YouTube playlist.
			title, tracks, err = ytmClient.YouTubePlaylistTracks("LL", 60)
			if err != nil || len(tracks) == 0 {
				if pls, pe := ytmClient.YouTubePlaylists(10); pe == nil {
					for _, p := range pls {
						if p.ID == "" || p.ID == "LL" {
							continue
						}
						if t, tr, te := ytmClient.YouTubePlaylistTracks(p.ID, 60); te == nil && len(tr) > 0 {
							title, tracks, err = t, tr, nil
							break
						}
					}
				}
			}
		case "album":
			title, tracks, err = ytmClient.AlbumTracks(req.ID)
		case "artist":
			var detail *ytm.ArtistDetail
			detail, err = ytmClient.ArtistDetail(req.ID)
			if err == nil && detail != nil {
				title = detail.Name
				tracks = detail.Tracks
			}
		case "home":
			title = "Home"
			var sections []ytm.ShelfSection
			if raw, ok := metaCache.Get("home"); ok {
				var cached struct {
					Sections []ytm.ShelfSection `json:"sections"`
				}
				if json.Unmarshal(raw, &cached) == nil && len(cached.Sections) > 0 {
					sections = cached.Sections
					go func() {
						if s, e := ytmClient.Home(6); e == nil && len(s) > 0 {
							_, _ = metaCache.Set("home", map[string]any{"sections": s})
						}
					}()
				}
			}
			if len(sections) == 0 {
				sections, err = ytmClient.Home(6)
				if err == nil && len(sections) > 0 {
					_, _ = metaCache.Set("home", map[string]any{"sections": sections})
				}
			}
			if err == nil {
				tracks = extractShelfTracks(sections, 60)
			}
		case "explore":
			title = "Explore"
			var sections []ytm.ShelfSection
			if raw, ok := metaCache.Get("explore"); ok {
				var cached ytm.ExploreData
				if json.Unmarshal(raw, &cached) == nil && len(cached.Sections) > 0 {
					sections = cached.Sections
					go func() {
						if ex, e := ytmClient.Explore(); e == nil && ex != nil && len(ex.Sections) > 0 {
							_, _ = metaCache.Set("explore", ex)
						}
					}()
				}
			}
			if len(sections) == 0 {
				var ex *ytm.ExploreData
				ex, err = ytmClient.Explore()
				if err == nil && ex != nil {
					sections = ex.Sections
					_, _ = metaCache.Set("explore", ex)
				}
			}
			if err == nil {
				tracks = extractShelfTracks(sections, 60)
			}
		case "library":
			title = "Library"
			if raw, ok := metaCache.Get("liked"); ok {
				var cached struct {
					Tracks []ytm.Track `json:"tracks"`
				}
				if json.Unmarshal(raw, &cached) == nil && len(cached.Tracks) > 0 {
					tracks = cached.Tracks
					if len(tracks) > 60 {
						tracks = tracks[:60]
					}
					go func() {
						if t, e := ytmClient.LikedSongs(150); e == nil && len(t) > 0 {
							_, _ = metaCache.Set("liked", map[string]any{"title": "Liked Music", "tracks": t})
						}
					}()
				}
			}
			if len(tracks) == 0 {
				tracks, err = ytmClient.LikedSongs(60)
				if err == nil && len(tracks) > 0 {
					_, _ = metaCache.Set("liked", map[string]any{"title": "Liked Music", "tracks": tracks})
				}
			}
		default:
			writeJSON(w, 400, map[string]string{"error": "invalid kind"})
			return
		}
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		if len(tracks) > 0 {
			playHub.SetQueueAt(tracks, startIdx, startPos)
		}
		writeJSON(w, 200, map[string]any{
			"title":  title,
			"tracks": tracks,
		})
	}))

	// Queue & playback control APIs
	mux.HandleFunc("/api/player/target", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Target string `json:"target"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid json"})
			return
		}
		if !playHub.SetTarget(req.Target) {
			writeJSON(w, 404, map[string]string{"error": "target device not connected"})
			return
		}
		writeJSON(w, 200, playHub.Snapshot())
	}))

	mux.HandleFunc("/api/queue/set", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Tracks []ytm.Track `json:"tracks"`
			Index  int         `json:"index"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid json"})
			return
		}
		playHub.SetQueue(req.Tracks, req.Index)
		writeJSON(w, 200, playHub.Snapshot())
	}))

	mux.HandleFunc("/api/queue/append", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Tracks []ytm.Track `json:"tracks"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid json"})
			return
		}
		playHub.AppendQueue(req.Tracks)
		writeJSON(w, 200, playHub.Snapshot())
	}))

	mux.HandleFunc("/api/queue/clear", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		playHub.ClearQueue()
		writeJSON(w, 200, playHub.Snapshot())
	}))

	mux.HandleFunc("/api/player/play", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Index    int `json:"index"`
			Position int `json:"position"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid json"})
			return
		}
		playHub.PlayIndex(req.Index, req.Position)
		writeJSON(w, 200, playHub.Snapshot())
	}))

	mux.HandleFunc("/api/player/command", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Action string `json:"action"` // next, prev, pause, resume, stop, seek, volume
			Value  int    `json:"value"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid json"})
			return
		}
		switch req.Action {
		case "next":
			playHub.Next()
		case "prev":
			playHub.Prev()
		default:
			playHub.Command(req.Action, req.Value)
		}
		writeJSON(w, 200, playHub.Snapshot())
	}))

	mux.HandleFunc("/api/player/quality", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Mode string `json:"mode"` // auto, high, balanced, stable
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid json"})
			return
		}
		playHub.SetQualityMode(req.Mode)
		writeJSON(w, 200, playHub.Snapshot())
	}))

	// Proxied image endpoint for YouTube/Google thumbnails (routes via outbound interface + disk cache)
	mux.HandleFunc("/api/img", requireAuth(imgProxy.ServeHTTP))

	// On-demand Range-proxied video stream endpoint + next-track 480p prefetch (zero bandwidth unless browser enables video)
	mux.HandleFunc("/api/video/prefetch/", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		vid := strings.TrimPrefix(r.URL.Path, "/api/video/prefetch/")
		vid = strings.TrimSpace(strings.Split(vid, "/")[0])
		if listening.IsTrackID(vid) {
			writeJSON(w, 200, map[string]any{"ok": true, "audio_only": true})
			return
		}
		videoProxy.ServePrefetch(w, r)
	}))
	mux.HandleFunc("/api/video/", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		vid := strings.TrimPrefix(r.URL.Path, "/api/video/")
		vid = strings.TrimSpace(strings.Split(vid, "/")[0])
		if listening.IsTrackID(vid) {
			writeJSON(w, 404, map[string]string{"error": "audio-only listening chapter"})
			return
		}
		videoProxy.ServeHTTP(w, r)
	}))

	// Audio stream endpoint (supports HTTP Range for browsers and ?start=<sec> for F50 seeking)
	mux.HandleFunc("/api/stream/", requireAuth(func(w http.ResponseWriter, r *http.Request) {
		vid := strings.TrimPrefix(r.URL.Path, "/api/stream/")
		vid = strings.TrimSpace(strings.Split(vid, "/")[0])
		if !ytm.ValidVideoID(vid) {
			writeJSON(w, 400, map[string]string{"error": "invalid video id"})
			return
		}
		startSec, _ := strconv.Atoi(r.URL.Query().Get("start"))
		if listening.IsTrackID(vid) {
			listeningMgr.ServeStream(w, r, vid, startSec)
			return
		}
		filePath, err := cacheMgr.Ensure(r.Context(), vid)
		if err != nil {
			writeJSON(w, 502, map[string]string{"error": err.Error()})
			return
		}
		go func(id, fp string) {
			if d := cacheMgr.ProbeDurationForID(id, fp); d > 0 {
				playHub.UpdateTrackDuration(id, d)
			}
		}(vid, filePath)

		if startSec > 0 {
			w.Header().Set("Content-Type", "audio/ogg")
			cmd := exec.CommandContext(r.Context(), "ffmpeg",
				"-hide_banner", "-loglevel", "error",
				"-ss", strconv.Itoa(startSec),
				"-i", filePath,
				"-vn", "-c:a", "libopus", "-b:a", "160k", "-f", "ogg", "pipe:1",
			)
			cmd.Stdout = w
			if err := cmd.Run(); err != nil {
				log.Printf("stream: ffmpeg seek %s@%ds ended: %v", vid, startSec, err)
			}
			return
		}

		f, err := os.Open(filePath)
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": "open cached audio failed"})
			return
		}
		defer f.Close()

		info, err := f.Stat()
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": "stat cached audio failed"})
			return
		}
		w.Header().Set("Content-Type", cache.ContentTypeForPath(filePath))
		w.Header().Set("Cache-Control", "public, max-age=86400")
		http.ServeContent(w, r, filepath.Base(filePath), info.ModTime(), f)
	}))

	// Embedded Web UI & PWA assets
	_ = mime.AddExtensionType(".webmanifest", "application/manifest+json")
	webRoot, err := fs.Sub(web.FS, ".")
	if err != nil {
		log.Fatal(err)
	}
	fileServer := http.FileServer(http.FS(webRoot))
	mux.Handle("/", fileServer)

	srv := &http.Server{
		Addr:              *addr,
		Handler:           mux,
		ReadHeaderTimeout: 15 * time.Second,
	}

	log.Printf("music listening on :%s (data=%s, audio_cache=%dMB, video_cache=%dMB, auth=%v)", strings.TrimPrefix(*addr, ":"), *dataDir, *cacheMB, *videoCacheMB, *token != "")
	if err := srv.ListenAndServe(); err != nil {
		log.Fatal(err)
	}
	fmt.Println("music exited")
}
