package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
	"music/internal/raop"
)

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

func envInt(key string, def int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

const (
	defaultPrimaryFailThreshold = 5
	defaultPrimaryRetryInterval = 10 * time.Second
	defaultPrimaryProbeInterval = 2 * time.Minute
	defaultBackupRetryInterval  = 10 * time.Second
)

type AirPlayClient struct {
	serverURL       string
	backupServerURL string
	token           string
	deviceID        string
	deviceName      string
	airplayIP       string
	localIP         string
	latencyMS       int
	ffmpegBin       string

	// Failover tuning (overridable in tests)
	primaryFailThreshold int
	primaryRetryInterval time.Duration
	primaryProbeInterval time.Duration
	backupRetryInterval  time.Duration

	mu          sync.Mutex
	ws          *websocket.Conn
	wmu         sync.Mutex
	usingBackup bool
	failbackNow bool
	status      string // idle, playing, paused
	trackID     string
	title       string
	artist      string
	album       string
	duration    int
	streamPath  string
	basePos     int
	startedAt   time.Time
	volume      int
	playGen     uint64
	playCancel  context.CancelFunc
	activeSess  *raop.Session
}

func (c *AirPlayClient) activeServerURL() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.usingBackup && c.backupServerURL != "" {
		return c.backupServerURL
	}
	return c.serverURL
}

func main() {
	serverURL := flag.String("server", envOr("MUSIC_URL", "HQNODE_URL", "https://music.11100.top"), "Primary Music server URL")
	backupServerURL := flag.String("backup-server", envOr("MUSIC_BACKUP_URL", "HQNODE_BACKUP_URL", ""), "Optional backup Music server URL (e.g. https://music2.11100.top)")
	token := flag.String("token", envOr("MUSIC_TOKEN", "HQNODE_TOKEN", ""), "Music auth token")
	deviceID := flag.String("id", envOr("AIRPLAY_ID", "", "homepod"), "Device ID registered on Music")
	deviceName := flag.String("name", envOr("AIRPLAY_NAME", "", "Main Bedroom"), "Display name in Music target selector")
	airplayAddr := flag.String("airplay", envOr("AIRPLAY_ADDR", "", "192.168.10.111:7000"), "HomePod / AirPlay speaker ip:port")
	iface := flag.String("iface", envOr("AIRPLAY_IFACE", "", ""), "Optional local LAN interface name (e.g. eth0, lan0)")
	latencyMS := flag.Int("latency", envInt("AIRPLAY_LATENCY_MS", 500), "AirPlay buffer latency in ms (min 250)")
	volume := flag.Int("volume", envInt("AIRPLAY_VOLUME", 60), "Initial volume (0..100)")
	ffmpegBin := flag.String("ffmpeg", envOr("FFMPEG_BIN", "", "ffmpeg"), "Path to ffmpeg binary")
	testTone := flag.Bool("test-tone", false, "Play a 4s 440Hz test tone directly to the AirPlay speaker and exit")
	flag.Parse()

	localIP := ""
	if *iface != "" {
		var err error
		localIP, err = resolveIfaceIPv4(*iface)
		if err != nil {
			log.Fatalf("music-airplay: resolve interface %q failed: %v", *iface, err)
		}
		log.Printf("music-airplay: bound to interface %s (%s)", *iface, localIP)
	}

	if *testTone {
		log.Printf("music-airplay: playing 4s test tone to %s (vol=%d%%)...", *airplayAddr, *volume)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		sess, err := raop.Dial(ctx, raop.Config{
			TargetAddr: *airplayAddr,
			LatencyMS:  *latencyMS,
			Volume:     *volume,
			LocalIP:    localIP,
		})
		if err != nil {
			log.Fatalf("test-tone dial failed: %v", err)
		}
		defer sess.Close()
		pcm := raop.GenerateSineTonePCM(440, 4)
		if err := sess.StreamPCM(ctx, bytes.NewReader(pcm)); err != nil {
			log.Fatalf("test-tone stream failed: %v", err)
		}
		time.Sleep(time.Duration(*latencyMS+200) * time.Millisecond)
		log.Printf("music-airplay: test tone complete")
		return
	}

	primary := strings.TrimRight(strings.TrimSpace(*serverURL), "/")
	backup := strings.TrimRight(strings.TrimSpace(*backupServerURL), "/")
	if backup == primary {
		backup = ""
	}
	cli := &AirPlayClient{
		serverURL:            primary,
		backupServerURL:      backup,
		token:                strings.TrimSpace(*token),
		deviceID:             strings.TrimSpace(*deviceID),
		deviceName:           strings.TrimSpace(*deviceName),
		airplayIP:            strings.TrimSpace(*airplayAddr),
		localIP:              localIP,
		latencyMS:            *latencyMS,
		ffmpegBin:            *ffmpegBin,
		primaryFailThreshold: defaultPrimaryFailThreshold,
		primaryRetryInterval: defaultPrimaryRetryInterval,
		primaryProbeInterval: defaultPrimaryProbeInterval,
		backupRetryInterval:  defaultBackupRetryInterval,
		status:               "idle",
		volume:               *volume,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	log.Printf("music-airplay starting (id=%s name=%q airplay=%s server=%s backup=%s latency=%dms)",
		cli.deviceID, cli.deviceName, cli.airplayIP, cli.serverURL, cli.backupServerURL, cli.latencyMS)
	cli.runLoop(ctx)
	cli.stopPlayback("idle")
	log.Printf("music-airplay exited")
}

func resolveIfaceIPv4(name string) (string, error) {
	ifi, err := net.InterfaceByName(name)
	if err != nil {
		return "", err
	}
	addrs, err := ifi.Addrs()
	if err != nil {
		return "", err
	}
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip4 := ip.To4(); ip4 != nil && !ip4.IsLoopback() {
			return ip4.String(), nil
		}
	}
	return "", fmt.Errorf("no IPv4 address on interface %s", name)
}

func (c *AirPlayClient) buildWSURL(baseURL string) (string, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("unsupported scheme %q", u.Scheme)
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/ws/device"
	q := u.Query()
	q.Set("id", c.deviceID)
	q.Set("name", c.deviceName)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (c *AirPlayClient) resolveStreamURL(streamPath string, startSec int) string {
	base := streamPath
	if !strings.HasPrefix(streamPath, "http://") && !strings.HasPrefix(streamPath, "https://") {
		base = strings.TrimRight(c.activeServerURL(), "/") + "/" + strings.TrimLeft(streamPath, "/")
	}
	if startSec > 0 {
		sep := "?"
		if strings.Contains(base, "?") {
			sep = "&"
		}
		base += fmt.Sprintf("%sstart=%d", sep, startSec)
	}
	return base
}

func (c *AirPlayClient) sendJSON(v any) error {
	c.mu.Lock()
	ws := c.ws
	c.mu.Unlock()
	if ws == nil {
		return fmt.Errorf("not connected")
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_ = ws.SetWriteDeadline(time.Now().Add(8 * time.Second))
	return ws.WriteJSON(v)
}

func (c *AirPlayClient) pushState() {
	c.mu.Lock()
	status := c.status
	trackID := c.trackID
	vol := c.volume
	pos := c.basePos
	if status == "playing" && !c.startedAt.IsZero() {
		pos += int(time.Since(c.startedAt).Seconds())
	}
	c.mu.Unlock()

	_ = c.sendJSON(map[string]any{
		"type":         "state",
		"status":       status,
		"track_id":     trackID,
		"position":     pos,
		"volume":       vol,
		"bt_connected": true,
		"a2dp_ready":   true,
		"net_mode":     "airplay",
	})
}

func probeServerHealth(ctx context.Context, serverURL, token string) error {
	endpoint := strings.TrimRight(strings.TrimSpace(serverURL), "/") + "/healthz"
	reqCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

func (c *AirPlayClient) runLoop(ctx context.Context) {
	if c.primaryFailThreshold <= 0 {
		c.primaryFailThreshold = defaultPrimaryFailThreshold
	}
	if c.primaryRetryInterval <= 0 {
		c.primaryRetryInterval = defaultPrimaryRetryInterval
	}
	if c.primaryProbeInterval <= 0 {
		c.primaryProbeInterval = defaultPrimaryProbeInterval
	}
	if c.backupRetryInterval <= 0 {
		c.backupRetryInterval = defaultBackupRetryInterval
	}

	backoff := 2 * time.Second
	primaryFails := 0
	lastPrimaryProbe := time.Now()
	for {
		if ctx.Err() != nil {
			return
		}

		c.mu.Lock()
		onBackup := c.usingBackup && c.backupServerURL != ""
		c.failbackNow = false
		c.mu.Unlock()
		activeURL := c.serverURL
		if onBackup {
			activeURL = c.backupServerURL
		}

		wsURL, err := c.buildWSURL(activeURL)
		if err != nil {
			log.Printf("music-airplay: invalid server URL %q: %v", activeURL, err)
			return
		}
		hdrs := http.Header{}
		if c.token != "" {
			hdrs.Set("Authorization", "Bearer "+c.token)
		}
		dialer := websocket.Dialer{HandshakeTimeout: 12 * time.Second}
		ws, _, err := dialer.DialContext(ctx, wsURL, hdrs)
		if err != nil {
			if !onBackup && c.backupServerURL != "" {
				primaryFails++
				log.Printf("music-airplay: connect to primary %s failed (%d/%d): %v",
					c.serverURL, primaryFails, c.primaryFailThreshold, err)
				if primaryFails >= c.primaryFailThreshold {
					c.mu.Lock()
					c.usingBackup = true
					c.mu.Unlock()
					primaryFails = 0
					lastPrimaryProbe = time.Now()
					log.Printf("music-airplay: primary %s failed %d consecutive times; failing over to backup %s",
						c.serverURL, c.primaryFailThreshold, c.backupServerURL)
					continue
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(c.primaryRetryInterval):
				}
				continue
			}

			if onBackup {
				log.Printf("music-airplay: connect to backup %s failed: %v", activeURL, err)
				if time.Since(lastPrimaryProbe) >= c.primaryProbeInterval {
					lastPrimaryProbe = time.Now()
					if pErr := probeServerHealth(ctx, c.serverURL, c.token); pErr == nil {
						log.Printf("music-airplay: primary %s recovered; switching back from backup", c.serverURL)
						c.mu.Lock()
						c.usingBackup = false
						c.mu.Unlock()
						primaryFails = 0
						continue
					}
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(c.backupRetryInterval):
				}
				continue
			}

			log.Printf("music-airplay: connect to %s failed: %v", activeURL, err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
				if backoff < 20*time.Second {
					backoff += 3 * time.Second
				}
			}
			continue
		}

		backoff = 2 * time.Second
		if !onBackup {
			primaryFails = 0
		} else {
			lastPrimaryProbe = time.Now()
		}
		c.mu.Lock()
		c.ws = ws
		c.mu.Unlock()
		role := "primary"
		if onBackup {
			role = "backup"
		}
		log.Printf("music-airplay: connected to %s (%s) as %q (%s)", activeURL, role, c.deviceName, c.deviceID)

		var stopProbe chan struct{}
		if onBackup {
			stopProbe = make(chan struct{})
			go c.probePrimaryLoop(ctx, stopProbe, ws)
		}

		c.serveConn(ctx, ws)

		if stopProbe != nil {
			close(stopProbe)
		}

		c.mu.Lock()
		if c.ws == ws {
			c.ws = nil
		}
		failbackNow := c.failbackNow
		c.failbackNow = false
		c.mu.Unlock()
		_ = ws.Close()
		if failbackNow {
			log.Printf("music-airplay: switching immediately back to primary %s", c.serverURL)
			primaryFails = 0
			continue
		}
		log.Printf("music-airplay: disconnected from %s (%s); reconnecting in %s", activeURL, role, backoff)

		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
	}
}

func (c *AirPlayClient) probePrimaryLoop(ctx context.Context, stopProbe <-chan struct{}, ws *websocket.Conn) {
	ticker := time.NewTicker(c.primaryProbeInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-stopProbe:
			return
		case <-ticker.C:
			if err := probeServerHealth(ctx, c.serverURL, c.token); err == nil {
				log.Printf("music-airplay: primary %s recovered during %s probe; failing back immediately",
					c.serverURL, c.primaryProbeInterval)
				c.mu.Lock()
				c.usingBackup = false
				c.failbackNow = true
				c.mu.Unlock()
				_ = ws.Close()
				return
			} else {
				log.Printf("music-airplay: primary %s still down during %s probe: %v",
					c.serverURL, c.primaryProbeInterval, err)
			}
		}
	}
}

func (c *AirPlayClient) serveConn(ctx context.Context, ws *websocket.Conn) {
	stopTick := make(chan struct{})
	defer close(stopTick)

	go func() {
		<-ctx.Done()
		_ = ws.Close()
	}()

	c.pushState()

	go func() {
		pingTick := time.NewTicker(15 * time.Second)
		stateTick := time.NewTicker(2 * time.Second)
		defer pingTick.Stop()
		defer stateTick.Stop()
		for {
			select {
			case <-stopTick:
				return
			case <-pingTick.C:
				_ = c.sendJSON(map[string]any{"type": "ping"})
			case <-stateTick.C:
				c.pushState()
			}
		}
	}()

	for {
		_, raw, err := ws.ReadMessage()
		if err != nil {
			return
		}
		c.handleCommand(raw)
	}
}

func (c *AirPlayClient) handleCommand(raw []byte) {
	var cmd struct {
		Type      string `json:"type"`
		TrackID   string `json:"track_id"`
		Title     string `json:"title"`
		Artist    string `json:"artist"`
		Album     string `json:"album"`
		Duration  int    `json:"duration"`
		Position  int    `json:"position"`
		Volume    int    `json:"volume"`
		StreamURL string `json:"stream_url"`
	}
	if json.Unmarshal(raw, &cmd) != nil {
		return
	}

	switch cmd.Type {
	case "pong":
		return

	case "play":
		c.startPlayback(cmd.TrackID, cmd.Title, cmd.Artist, cmd.Album, cmd.Duration, cmd.StreamURL, cmd.Position)

	case "seek":
		c.mu.Lock()
		tid, title, artist, album, dur, sp := c.trackID, c.title, c.artist, c.album, c.duration, c.streamPath
		if cmd.TrackID != "" {
			tid = cmd.TrackID
		}
		if cmd.StreamURL != "" {
			sp = cmd.StreamURL
		}
		c.mu.Unlock()
		if tid != "" && sp != "" {
			c.startPlayback(tid, title, artist, album, dur, sp, cmd.Position)
		}

	case "pause":
		c.stopPlayback("paused")

	case "resume":
		c.mu.Lock()
		tid, title, artist, album, dur, sp, pos := c.trackID, c.title, c.artist, c.album, c.duration, c.streamPath, c.basePos
		c.mu.Unlock()
		if tid != "" && sp != "" {
			c.startPlayback(tid, title, artist, album, dur, sp, pos)
		}

	case "stop":
		c.stopPlayback("idle")

	case "set_volume":
		v := cmd.Volume
		if v < 0 {
			v = 0
		}
		if v > 100 {
			v = 100
		}
		c.mu.Lock()
		c.volume = v
		sess := c.activeSess
		c.mu.Unlock()
		if sess != nil {
			go func() {
				if err := sess.SetVolume(v); err != nil {
					log.Printf("music-airplay: set volume %d failed: %v", v, err)
				}
			}()
		}
		c.pushState()
	}
}

func (c *AirPlayClient) stopPlayback(nextStatus string) {
	c.mu.Lock()
	c.playGen++
	if c.status == "playing" && !c.startedAt.IsZero() {
		c.basePos += int(time.Since(c.startedAt).Seconds())
	}
	if nextStatus == "idle" {
		c.basePos = 0
	}
	c.status = nextStatus
	c.startedAt = time.Time{}
	cancel := c.playCancel
	c.playCancel = nil
	sess := c.activeSess
	c.activeSess = nil
	c.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if sess != nil {
		_ = sess.Flush()
		sess.Close()
	}
	c.pushState()
}

func (c *AirPlayClient) startPlayback(trackID, title, artist, album string, duration int, streamPath string, startSec int) {
	if startSec < 0 {
		startSec = 0
	}
	playCtx, cancel := context.WithCancel(context.Background())

	c.mu.Lock()
	oldCancel := c.playCancel
	oldSess := c.activeSess
	c.playGen++
	myGen := c.playGen
	c.playCancel = cancel
	c.activeSess = nil
	c.trackID = trackID
	c.title = title
	c.artist = artist
	c.album = album
	c.duration = duration
	c.streamPath = streamPath
	c.basePos = startSec
	c.startedAt = time.Now()
	c.status = "playing"
	vol := c.volume
	c.mu.Unlock()

	if oldCancel != nil {
		oldCancel()
	}
	if oldSess != nil {
		_ = oldSess.Flush()
		oldSess.Close()
	}

	fullURL := c.resolveStreamURL(streamPath, startSec)
	log.Printf("music-airplay: playing %q (%s) from %ds -> %s", title, trackID, startSec, c.airplayIP)
	c.pushState()

	go func() {
		defer cancel()
		completed, err := c.streamToAirPlay(playCtx, myGen, fullURL, vol)

		c.mu.Lock()
		stillMine := c.playGen == myGen
		if stillMine {
			if err != nil {
				c.status = "paused"
			} else if completed {
				c.status = "idle"
				c.basePos = 0
			}
			c.startedAt = time.Time{}
			c.playCancel = nil
			c.activeSess = nil
		}
		c.mu.Unlock()

		if !stillMine {
			return
		}
		if err != nil {
			log.Printf("music-airplay: playback error for %s: %v", trackID, err)
			_ = c.sendJSON(map[string]any{
				"type":     "error",
				"track_id": trackID,
				"message":  err.Error(),
			})
			c.pushState()
			return
		}
		if completed {
			log.Printf("music-airplay: track ended %s; notifying server", trackID)
			_ = c.sendJSON(map[string]any{
				"type":     "track_ended",
				"track_id": trackID,
			})
			c.pushState()
		}
	}()
}

func (c *AirPlayClient) streamToAirPlay(ctx context.Context, myGen uint64, streamURL string, vol int) (bool, error) {
	sess, err := raop.Dial(ctx, raop.Config{
		TargetAddr: c.airplayIP,
		LatencyMS:  c.latencyMS,
		Volume:     vol,
		LocalIP:    c.localIP,
	})
	if err != nil {
		return false, err
	}
	defer sess.Close()

	c.mu.Lock()
	if c.playGen != myGen {
		c.mu.Unlock()
		return false, context.Canceled
	}
	c.activeSess = sess
	c.startedAt = time.Now()
	c.mu.Unlock()

	args := []string{"-hide_banner", "-loglevel", "error"}
	if c.token != "" {
		args = append(args, "-headers", "Authorization: Bearer "+c.token+"\r\n")
	}
	args = append(args,
		"-reconnect", "1",
		"-reconnect_streamed", "1",
		"-reconnect_delay_max", "5",
		"-i", streamURL,
		"-vn",
		"-f", "s16be",
		"-ar", strconv.Itoa(raop.SampleRate),
		"-ac", strconv.Itoa(raop.Channels),
		"pipe:1",
	)

	cmd := exec.CommandContext(ctx, c.ffmpegBin, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return false, fmt.Errorf("ffmpeg stdout pipe: %w", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return false, fmt.Errorf("start ffmpeg: %w", err)
	}

	streamErr := sess.StreamPCM(ctx, stdout)
	_, _ = io.Copy(io.Discard, stdout)
	waitErr := cmd.Wait()

	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if streamErr != nil {
		return false, streamErr
	}
	if waitErr != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = waitErr.Error()
		}
		return false, fmt.Errorf("ffmpeg: %s", msg)
	}
	// Let HomePod finish draining its buffered audio before closing the RTSP session
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-time.After(time.Duration(c.latencyMS+250) * time.Millisecond):
	}
	return true, nil
}
