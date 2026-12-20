package a2dp

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/pion/rtp"
)

const (
	sbcSyncword     byte = 0x9C
	rtpHeaderSize        = 12
	sbcPayloadHdr        = 1
	maxSBCFramesPkt      = 15
	maxL2CAPMTU          = 672                    // fits in a single BT 2-DH5 packet for 2.4GHz Wi-Fi coexistence
	musicHeadroom        = 0.82                   // ~ -1.7 dB headroom to prevent float->s16 & SBC subband clipping
	jitterHeadstart      = 320 * time.Millisecond // pre-fill sink jitter buffer smoothly (~15 AAC frames) to absorb armrest RF fades
	stallReanchor        = 600 * time.Millisecond // allow smooth catch-up refill after RF fades; re-anchor only on long stalls
	minPacketGap         = 4 * time.Millisecond   // never slam consecutive L2CAP packets back-to-back
)

type sbcFrame struct {
	data       []byte
	samples    int
	sampleRate int
	blocks     int
	mode       int
	subbands   int
	bitpool    int
}

type limitedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	rem := b.max - b.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			_, _ = b.buf.Write(p[:rem])
		} else {
			_, _ = b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(b.buf.String())
}

// ErrBTBackpressure is returned when Bluetooth L2CAP writes are persistently falling
// behind real-time due to RF interference/congestion, signalling the caller to
// seamlessly resume from the current position at a lower SBC bitpool tier.
var ErrBTBackpressure = errors.New("bluetooth link congested; stepping down bitrate")

// sbcProfileForTier computes a target SBC bitpool (strictly <= negotiated maxBitpool),
// corresponding FFmpeg -b:a bitrate (bps), and L2CAP MTU cap for the given RF quality tier.
// All tiers keep bitrate >= 180 kbps so FFmpeg's libavcodec/sbcenc.c stays in
// SBC_MODE_STEREO / 16 blocks / 8 subbands / Loudness matching A2DP negotiation:
//
//	tier 0 (LQ >= 180): High Quality (48k bp=48 ~324k / 44.1k bp=51 ~314k), 2-DH5 MTU 672
//	tier 1 (LQ >= 100): Moderate RF  (48k bp=34 ~240k / 44.1k bp=36 ~231k), 2-DH3 MTU 360
//	tier 2 (LQ <  100): Weak RF      (48k bp=24 ~180k / 44.1k bp=27 ~182k), 2-DH3 MTU 340
func sbcProfileForTier(sampleRate, maxBitpool, tier int) (bitpool int, bitrate int, mtuCap int) {
	if sampleRate <= 0 {
		sampleRate = 44100
	}
	var capBP int
	switch {
	case tier >= 2:
		mtuCap = 340 // fits 2-DH3 (3-slot EDR packet, max 367B) for high survival under 2.4GHz interference
		if sampleRate >= 48000 {
			capBP = 24 // 180,000 bps (Stereo, frameLen=60B)
		} else {
			capBP = 27 // 181,912 bps (Stereo, frameLen=66B)
		}
	case tier == 1:
		mtuCap = 360 // fits 2-DH3 (3-slot EDR packet)
		if sampleRate >= 48000 {
			capBP = 34 // 240,000 bps (Stereo, frameLen=80B)
		} else {
			capBP = 36 // 231,525 bps (Stereo, frameLen=84B)
		}
	default:
		mtuCap = maxL2CAPMTU
		if sampleRate >= 48000 {
			capBP = 48 // 324,000 bps (Stereo, frameLen=108B)
		} else {
			capBP = 51 // 314,212 bps (Stereo, frameLen=114B)
		}
	}
	bp := maxBitpool
	if bp <= 0 || bp > capBP {
		bp = capBP
	}
	if bp < 2 {
		bp = 2
	}
	frameBits := 96 + 16*bp
	bitrate = (frameBits * sampleRate) / 128
	return bp, bitrate, mtuCap
}

// sbcBitrateForConfig computes the default (tier 0) SBC bitpool and FFmpeg bitrate.
func sbcBitrateForConfig(sampleRate, maxBitpool int) (bitpool int, bitrate int) {
	bp, bps, _ := sbcProfileForTier(sampleRate, maxBitpool, 0)
	return bp, bps
}

// readBTLinkQuality queries the BlueZ/HCI Link Quality (0..255) for mac, or returns -1 if unavailable.
func readBTLinkQuality(mac string) int {
	if mac == "" {
		return -1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, "hcitool", "lq", mac).Output()
	if err != nil {
		return -1
	}
	for _, field := range strings.Fields(string(out)) {
		if n, err := strconv.Atoi(field); err == nil && n >= 0 && n <= 255 {
			return n
		}
	}
	return -1
}

// StreamLoad reports live HTTP stream download progress, speed, and stall state.
type StreamLoad struct {
	Active    bool  `json:"active"`
	Buffering bool  `json:"buffering"`
	Stalled   bool  `json:"stalled"`
	Percent   int   `json:"percent"`   // 0..100, or -1 if Content-Length unknown
	Loaded    int64 `json:"loaded"`    // bytes read from server so far
	Total     int64 `json:"total"`     // Content-Length, or -1 if unknown
	SpeedBPS  int64 `json:"speed_bps"` // recent download speed in bytes/sec
}

// Streamer acquires the BlueZ MediaTransport1 socket and streams ffmpeg SBC frames wrapped in RTP.
type Streamer struct {
	ep             *Endpoint
	playMu         sync.Mutex
	mu             sync.Mutex
	cancel         context.CancelFunc
	done           chan struct{}
	streaming      bool
	elapsedSec     atomic.Int64
	playSeq        atomic.Uint64
	startCh        chan struct{}
	btTier         int
	lastCongestion time.Time
	activeBitrate  int
	activeTier     int
	activeLQ       int

	loadMu          sync.Mutex
	loadActive      bool
	loadFirstPkt    bool
	loadEOF         bool
	loadStartedAt   time.Time
	loadLastReadAt  time.Time
	loadLastWriteAt time.Time
	loadLoaded      int64
	loadTotal       int64
	loadWinBytes    int64
	loadWinStart    time.Time
	loadSpeedBPS    int64
}

func (s *Streamer) setActiveAudioSpec(bitrate, tier, lq int) {
	s.mu.Lock()
	s.activeBitrate = bitrate
	s.activeTier = tier
	s.activeLQ = lq
	s.mu.Unlock()
}

// ActiveAudioSpec returns the current streaming bitrate (bps), quality tier (0..2), and BT link quality (-1 if unknown).
func (s *Streamer) ActiveAudioSpec() (bitrate int, tier int, lq int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activeBitrate, s.activeTier, s.activeLQ
}

// aacProfileForTier returns target libfdk_aac bitrate (bps) for the given quality tier,
// capped at both the sink's negotiated maxBitrate and the single-packet unfragmented L2CAP
// MTU ceiling (~1.5x bit-reservoir peak factor). Tesla's A2DP AAC sink (writeMTU=668,
// maxPayload=656) distorts if AAC frames are fragmented across multiple RTP packets;
// 160 kbps @ 48 kHz keeps every frame <= ~630 B (zero fragmentation).
func aacProfileForTier(sampleRate, maxBitrate, writeMTU, tier int) int {
	if sampleRate <= 0 {
		sampleRate = 48000
	}
	if maxBitrate <= 0 {
		maxBitrate = 256000
	}
	if writeMTU < 256 {
		writeMTU = 668 // standard Bluetooth 2-DH5 L2CAP MTU
	}
	var target int
	switch tier {
	case 0:
		target = 160000 // High: zero-fragmentation transparent libfdk_aac on 668B MTU
	case 1:
		target = 128000 // Balanced: ~342B avg fits in compact 3-slot 2-DH3 baseband packets
	default:
		target = 96000 // Stable: ~256B avg ultra-resilient under weak RSSI / heavy interference
	}
	// Enforce single-packet ceiling accounting for ~1.5x libfdk_aac bit-reservoir peaks.
	maxUnfrag := int(float64(writeMTU-rtpHeaderSize) * 8.0 * float64(sampleRate) / 1024.0 / 1.50)
	// Round down to nearest 8 kbps step.
	maxUnfrag = (maxUnfrag / 8000) * 8000
	if maxUnfrag < 96000 {
		maxUnfrag = 96000
	}
	if target > maxUnfrag {
		target = maxUnfrag
	}
	if target > maxBitrate {
		target = maxBitrate
	}
	return target
}

func buildEncodeArgs(codec string, sampleRate, bitrate int) []string {
	if codec == "aac" {
		return []string{
			"-c:a", "libfdk_aac",
			"-profile:a", "aac_low",
			"-ar", strconv.Itoa(sampleRate),
			"-ac", "2",
			"-b:a", strconv.Itoa(bitrate),
			"-f", "latm",
			"-smc-interval", "1",
			"pipe:1",
		}
	}
	return []string{
		"-f", "sbc", "-c:a", "sbc",
		"-ar", strconv.Itoa(sampleRate),
		"-ac", "2",
		"-b:a", strconv.Itoa(bitrate),
		"pipe:1",
	}
}

func (s *Streamer) selectQualityTier(mac string) (tier int, lq int, adaptive bool) {
	lq = readBTLinkQuality(mac)
	mode := s.ep.QualityMode()
	switch mode {
	case "high":
		return 0, lq, false
	case "balanced":
		return 1, lq, false
	case "stable":
		return 2, lq, false
	}

	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()

	if lq >= 0 {
		switch {
		case lq < 100:
			s.btTier = 2
			s.lastCongestion = now
		case lq < 180:
			if s.btTier < 1 {
				s.btTier = 1
			} else if s.btTier > 1 && now.Sub(s.lastCongestion) > 45*time.Second {
				s.btTier = 1
			}
			s.lastCongestion = now
		default:
			if s.btTier > 0 && now.Sub(s.lastCongestion) > 60*time.Second {
				s.btTier--
				s.lastCongestion = now
			}
		}
	} else if s.btTier > 0 && now.Sub(s.lastCongestion) > 90*time.Second {
		s.btTier--
		s.lastCongestion = now
	}
	return s.btTier, lq, true
}

func (s *Streamer) stepDownQualityTier(currentTier int, mac string) (nextTier int, lq int) {
	lq = readBTLinkQuality(mac)
	nextTier = currentTier + 1
	if lq >= 0 && lq < 100 && nextTier < 2 {
		nextTier = 2
	}
	if nextTier > 2 {
		nextTier = 2
	}
	s.mu.Lock()
	if nextTier > s.btTier {
		s.btTier = nextTier
	}
	s.lastCongestion = time.Now()
	s.mu.Unlock()
	return nextTier, lq
}

func NewStreamer(ep *Endpoint) *Streamer {
	return &Streamer{
		ep:      ep,
		startCh: make(chan struct{}),
	}
}

func (s *Streamer) PlaybackSeq() uint64 {
	return s.playSeq.Load()
}

func (s *Streamer) notifyPlaybackStarted() {
	s.playSeq.Add(1)
	s.mu.Lock()
	close(s.startCh)
	s.startCh = make(chan struct{})
	s.mu.Unlock()
}

// WaitNextPlaybackStart blocks until a new audio stream emits its first A2DP packet (playSeq > prevSeq),
// or until timeout elapses.
func (s *Streamer) WaitNextPlaybackStart(prevSeq uint64, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if s.playSeq.Load() > prevSeq {
			return true
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			return false
		}
		s.mu.Lock()
		ch := s.startCh
		s.mu.Unlock()
		if s.playSeq.Load() > prevSeq {
			return true
		}
		select {
		case <-ch:
		case <-time.After(rem):
			return s.playSeq.Load() > prevSeq
		}
	}
}

func (s *Streamer) IsStreaming() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.streaming
}

func (s *Streamer) resetLoad(active bool) {
	now := time.Now()
	s.loadMu.Lock()
	s.loadActive = active
	s.loadFirstPkt = false
	s.loadEOF = false
	s.loadStartedAt = now
	s.loadLastReadAt = time.Time{}
	s.loadLastWriteAt = time.Time{}
	s.loadLoaded = 0
	s.loadTotal = -1
	s.loadWinBytes = 0
	s.loadWinStart = now
	s.loadSpeedBPS = 0
	s.loadMu.Unlock()
}

func (s *Streamer) setLoadTotal(total int64) {
	s.loadMu.Lock()
	s.loadTotal = total
	s.loadMu.Unlock()
}

func (s *Streamer) recordLoadRead(n int64) {
	if n <= 0 {
		return
	}
	now := time.Now()
	s.loadMu.Lock()
	s.loadLoaded += n
	s.loadLastReadAt = now
	s.loadWinBytes += n
	dt := now.Sub(s.loadWinStart).Seconds()
	if dt >= 0.35 {
		s.loadSpeedBPS = int64(float64(s.loadWinBytes) / dt)
		s.loadWinBytes = 0
		s.loadWinStart = now
	} else if s.loadSpeedBPS == 0 && dt >= 0.05 {
		s.loadSpeedBPS = int64(float64(s.loadWinBytes) / dt)
	}
	s.loadMu.Unlock()
}

func (s *Streamer) markLoadEOF() {
	s.loadMu.Lock()
	s.loadEOF = true
	s.loadSpeedBPS = 0
	if s.loadTotal <= 0 && s.loadLoaded > 0 {
		s.loadTotal = s.loadLoaded
	}
	s.loadMu.Unlock()
}

func (s *Streamer) markPacketWritten(t time.Time, first bool) {
	s.loadMu.Lock()
	if first {
		s.loadFirstPkt = true
	}
	s.loadLastWriteAt = t
	s.loadMu.Unlock()
}

// LoadState returns a snapshot of the current HTTP stream's download/buffering progress.
func (s *Streamer) LoadState() StreamLoad {
	now := time.Now()
	s.loadMu.Lock()
	defer s.loadMu.Unlock()

	if !s.loadActive {
		return StreamLoad{Percent: -1, Total: -1}
	}
	pct := -1
	if s.loadTotal > 0 {
		pct = int(s.loadLoaded * 100 / s.loadTotal)
		if pct < 0 {
			pct = 0
		}
		if pct > 100 {
			pct = 100
		}
	}
	if s.loadEOF {
		pct = 100
	}
	speed := s.loadSpeedBPS
	if s.loadEOF || (!s.loadLastReadAt.IsZero() && now.Sub(s.loadLastReadAt) > 2*time.Second) {
		speed = 0
	}
	buffering := false
	stalled := false
	if !s.loadFirstPkt {
		buffering = true
		if now.Sub(s.loadStartedAt) > 1500*time.Millisecond {
			stalled = true
		}
	} else if !s.loadLastWriteAt.IsZero() && now.Sub(s.loadLastWriteAt) > 1200*time.Millisecond {
		buffering = true
		stalled = true
	}
	return StreamLoad{
		Active:    true,
		Buffering: buffering,
		Stalled:   stalled,
		Percent:   pct,
		Loaded:    s.loadLoaded,
		Total:     s.loadTotal,
		SpeedBPS:  speed,
	}
}

// newBufferedStreamReader prefetches up to ~6 MB (192 x 32 KB chunks, ~5 min of Opus) ahead of ffmpeg
// while recording live bytes loaded and download speed for the Web UI progress bar.
func (s *Streamer) newBufferedStreamReader(ctx context.Context, src io.Reader) io.Reader {
	pr, pw := io.Pipe()
	chunks := make(chan []byte, 192)

	go func() {
		defer close(chunks)
		for {
			buf := make([]byte, 32*1024)
			n, err := src.Read(buf)
			if n > 0 {
				s.recordLoadRead(int64(n))
				select {
				case chunks <- buf[:n]:
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					s.markLoadEOF()
				}
				return
			}
		}
	}()

	go func() {
		defer pw.Close()
		for {
			select {
			case <-ctx.Done():
				return
			case chunk, ok := <-chunks:
				if !ok {
					return
				}
				if _, err := pw.Write(chunk); err != nil {
					return
				}
			}
		}
	}()

	return pr
}

func (s *Streamer) ElapsedSec() int {
	return int(s.elapsedSec.Load())
}

func (s *Streamer) Stop() {
	s.mu.Lock()
	cancel := s.cancel
	done := s.done
	s.cancel = nil
	s.streaming = false
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
	}
}

// PlayTestChime generates a 2-second 3-note chime via ffmpeg and streams it over A2DP.
func (s *Streamer) PlayTestChime() error {
	_, _, codec, sampleRate, maxBitpool, maxBitrate, _, err := s.ep.transportInfo()
	if err != nil {
		return err
	}
	volGain := s.ep.streamVolumeGain(0.35)
	var bitrate int
	if codec == "aac" {
		bitrate = aacProfileForTier(sampleRate, maxBitrate, 668, 1)
	} else {
		_, bitrate = sbcBitrateForConfig(sampleRate, maxBitpool)
	}
	args := []string{
		"-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "sine=frequency=523:duration=0.55",
		"-f", "lavfi", "-i", "sine=frequency=659:duration=0.55",
		"-f", "lavfi", "-i", "sine=frequency=784:duration=0.75",
		"-filter_complex", fmt.Sprintf("[0:a][1:a][2:a]concat=n=3:v=0:a=1,volume=%.3f", volGain),
	}
	args = append(args, buildEncodeArgs(codec, sampleRate, bitrate)...)
	return s.streamFFmpeg(args, bitrate)
}

// PlayTone plays a short notification tone ("hotspot", "cellular", or "error") over A2DP.
func (s *Streamer) PlayTone(kind string) error {
	_, _, codec, sampleRate, maxBitpool, maxBitrate, _, err := s.ep.transportInfo()
	if err != nil {
		return err
	}
	volGain := s.ep.streamVolumeGain(0.35)
	var bitrate int
	if codec == "aac" {
		bitrate = aacProfileForTier(sampleRate, maxBitrate, 668, 1)
	} else {
		_, bitrate = sbcBitrateForConfig(sampleRate, maxBitpool)
	}
	var f1, f2 int
	switch kind {
	case "hotspot":
		f1, f2 = 587, 880 // rising two-tone
	case "cellular":
		f1, f2 = 880, 523 // falling two-tone
	default:
		f1, f2 = 330, 262 // low error two-tone
	}
	args := []string{
		"-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=%d:duration=0.22", f1),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=%d:duration=0.35", f2),
		"-filter_complex", fmt.Sprintf("[0:a][1:a]concat=n=2:v=0:a=1,volume=%.3f", volGain),
	}
	args = append(args, buildEncodeArgs(codec, sampleRate, bitrate)...)
	return s.streamFFmpeg(args, bitrate)
}

// PlayInput streams any ffmpeg-supported input (file or HTTP audio stream URL) over A2DP.
func (s *Streamer) PlayInput(input string) error {
	_, _, codec, sampleRate, maxBitpool, maxBitrate, _, err := s.ep.transportInfo()
	if err != nil {
		return err
	}
	volGain := s.ep.streamVolumeGain(musicHeadroom)
	var bitrate int
	if codec == "aac" {
		bitrate = aacProfileForTier(sampleRate, maxBitrate, 668, 0)
	} else {
		_, bitrate = sbcBitrateForConfig(sampleRate, maxBitpool)
	}
	args := []string{
		"-hide_banner", "-loglevel", "error",
		"-reconnect", "1", "-reconnect_streamed", "1", "-reconnect_delay_max", "5",
		"-i", input,
		"-vn",
		"-af", fmt.Sprintf("volume=%.3f", volGain),
	}
	args = append(args, buildEncodeArgs(codec, sampleRate, bitrate)...)
	return s.streamFFmpeg(args, bitrate)
}

// PlayHTTPStream fetches an HTTP/HTTPS audio stream using Go's net/http (so HTTPS & Bearer auth
// work regardless of whether OpenWrt ffmpeg has TLS compiled in) and pipes it into ffmpeg -> AAC/SBC -> A2DP.
// Returns (completedNaturally, err).
func (s *Streamer) PlayHTTPStream(streamURL, bearerToken string) (bool, error) {
	_, _, codec, sampleRate, maxBitpool, maxBitrate, _, err := s.ep.transportInfo()
	if err != nil {
		return false, err
	}
	s.Stop()

	s.playMu.Lock()
	defer s.playMu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	s.mu.Lock()
	s.cancel = cancel
	s.done = done
	s.streaming = true
	s.mu.Unlock()
	s.elapsedSec.Store(0)
	s.resetLoad(true)
	defer func() {
		cancel()
		s.resetLoad(false)
		s.clearStreaming(done)
	}()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, streamURL, nil)
	if err != nil {
		return false, err
	}
	if bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+bearerToken)
	}

	httpClient := &http.Client{Timeout: 0}
	resp, err := httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return false, nil
		}
		return false, fmt.Errorf("fetch stream: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return false, fmt.Errorf("stream HTTP %d", resp.StatusCode)
	}
	s.setLoadTotal(resp.ContentLength)
	bufferedBody := s.newBufferedStreamReader(ctx, resp.Body)

	volGain := s.ep.streamVolumeGain(musicHeadroom)
	tier, lq, adaptive := s.selectQualityTier(s.ep.deviceMACAddr())
	var bitrate, mtuCap int
	if codec == "aac" {
		bitrate = aacProfileForTier(sampleRate, maxBitrate, 668, tier)
		mtuCap = maxL2CAPMTU
	} else {
		_, bitrate, mtuCap = sbcProfileForTier(sampleRate, maxBitpool, tier)
	}
	s.setActiveAudioSpec(bitrate, tier, lq)
	args := []string{
		"-hide_banner", "-loglevel", "error",
		"-i", "pipe:0",
		"-vn",
		"-af", fmt.Sprintf("volume=%.3f", volGain),
	}
	args = append(args, buildEncodeArgs(codec, sampleRate, bitrate)...)
	return s.streamFFmpegWithContext(ctx, args, bufferedBody, bitrate, tier, lq, mtuCap, adaptive)
}

func (s *Streamer) clearStreaming(done chan struct{}) {
	s.mu.Lock()
	if s.done == done {
		s.streaming = false
		s.cancel = nil
		s.done = nil
	}
	s.mu.Unlock()
	close(done)
}

func (s *Streamer) streamFFmpeg(ffmpegArgs []string, bitrate int) error {
	s.Stop()

	s.playMu.Lock()
	defer s.playMu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	s.mu.Lock()
	s.cancel = cancel
	s.done = done
	s.streaming = true
	s.mu.Unlock()
	s.elapsedSec.Store(0)
	defer func() {
		cancel()
		s.clearStreaming(done)
	}()

	_, err := s.streamFFmpegWithContext(ctx, ffmpegArgs, nil, bitrate, 0, -1, maxL2CAPMTU, false)
	return err
}

func (s *Streamer) streamFFmpegWithContext(ctx context.Context, ffmpegArgs []string, stdin io.Reader, bitrate, tier, initLQ, mtuCap int, adaptive bool) (bool, error) {
	conn, tPath, codec, sampleRate, maxBitpool, _, _, err := s.ep.transportInfo()
	if err != nil {
		return false, err
	}

	// Acquire the BlueZ MediaTransport1 L2CAP socket FD (retry once if previous Release is still settling).
	obj := conn.Object(bluezService, tPath)
	var fd dbus.UnixFD
	var readMTU, writeMTU uint16
	if err := obj.Call("org.bluez.MediaTransport1.Acquire", 0).Store(&fd, &readMTU, &writeMTU); err != nil {
		_ = obj.Call("org.bluez.MediaTransport1.Release", 0).Err
		time.Sleep(150 * time.Millisecond)
		if err2 := obj.Call("org.bluez.MediaTransport1.Acquire", 0).Store(&fd, &readMTU, &writeMTU); err2 != nil {
			return false, fmt.Errorf("acquire A2DP transport: %w", err2)
		}
	}
	rawFD := int(fd)
	sndTimeout := syscall.Timeval{Sec: 4, Usec: 0}
	_ = syscall.SetsockoptTimeval(rawFD, syscall.SOL_SOCKET, syscall.SO_SNDTIMEO, &sndTimeout)
	_ = syscall.SetsockoptInt(rawFD, syscall.SOL_SOCKET, syscall.SO_SNDBUF, 65536)

	defer func() {
		_ = syscall.Close(rawFD)
		_ = obj.Call("org.bluez.MediaTransport1.Release", 0).Err
	}()

	streamCtx, streamCancel := context.WithCancel(ctx)
	defer streamCancel()

	stderrBuf := &limitedBuffer{max: 2048}
	cmd := exec.CommandContext(streamCtx, "ffmpeg", ffmpegArgs...)
	if stdin != nil {
		cmd.Stdin = stdin
	}
	cmd.Stderr = stderrBuf
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return false, fmt.Errorf("ffmpeg stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return false, fmt.Errorf("start ffmpeg: %w", err)
	}

	if codec == "aac" {
		return s.streamAACLoop(streamCtx, streamCancel, cmd, stdout, stderrBuf, rawFD, writeMTU, sampleRate, bitrate, tier, initLQ, adaptive)
	}

	frameCh := make(chan sbcFrame, 512)
	readErrCh := make(chan error, 1)
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		defer close(frameCh)
		reader := bufio.NewReaderSize(stdout, 64*1024)
		for {
			f, rerr := readSBCFrame(reader, sampleRate)
			if rerr != nil {
				if rerr != io.EOF {
					readErrCh <- rerr
				}
				return
			}
			select {
			case frameCh <- f:
			case <-streamCtx.Done():
				return
			}
		}
	}()

	defer func() {
		streamCancel()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		<-readerDone
		_ = cmd.Wait()
	}()

	if mtuCap < 128 || mtuCap > maxL2CAPMTU {
		mtuCap = maxL2CAPMTU
	}
	mtu := int(writeMTU)
	if mtu < 128 || mtu > mtuCap {
		mtu = mtuCap
	}
	maxPayload := mtu - rtpHeaderSize - sbcPayloadHdr

	// Prebuffer a small batch of SBC frames before anchoring the A2DP send clock so
	// ffmpeg startup/probing latency never causes an initial L2CAP packet burst.
	prebufTarget := 12
	if stdin != nil {
		prebufTarget = 48 // ~130 ms of SBC audio pre-encoded before anchoring clock
	}
	prebuf := make([]sbcFrame, 0, prebufTarget)
	eof := false
	for len(prebuf) < prebufTarget {
		select {
		case <-streamCtx.Done():
			return false, nil
		case f, ok := <-frameCh:
			if !ok {
				eof = true
			} else {
				prebuf = append(prebuf, f)
			}
		}
		if eof {
			break
		}
	}

	timer := time.NewTimer(time.Hour)
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	defer timer.Stop()

	sleepCtx := func(d time.Duration) error {
		if d <= 0 {
			return nil
		}
		timer.Reset(d)
		select {
		case <-streamCtx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return streamCtx.Err()
		case <-timer.C:
			return nil
		}
	}

	var (
		seq              uint16 = 1
		rtpTimestamp     uint32
		totalSamples     int64
		startTime        time.Time
		lastWriteTime    time.Time
		pacingStarted    bool
		loggedHeader     bool
		winStart         time.Time
		winStartSamples  int64
		winWriteBlocked  time.Duration
		consecSlowWins   int
		pktFrames        = make([]byte, 0, maxPayload)
		frameCount       int
		pktSamples       uint32
	)

	flushPacket := func() error {
		if frameCount == 0 {
			return nil
		}
		payload := make([]byte, 1+len(pktFrames))
		payload[0] = byte(frameCount)
		copy(payload[1:], pktFrames)

		pkt := &rtp.Packet{
			Header: rtp.Header{
				Version:        2,
				PayloadType:    96,
				SequenceNumber: seq,
				Timestamp:      rtpTimestamp,
				SSRC:           0x46353042, // "F50B"
			},
			Payload: payload,
		}
		raw, err := pkt.Marshal()
		if err != nil {
			return err
		}

		// Sample-accurate monotonic pacing with a 150ms sink jitter-buffer headstart
		// (paced gently via minPacketGap) so brief BT RF retransmissions don't cause underruns.
		now := time.Now()
		if !pacingStarted {
			startTime = now.Add(-jitterHeadstart)
			winStart = now
			pacingStarted = true
		} else {
			elapsedAudio := time.Duration(totalSamples) * time.Second / time.Duration(sampleRate)
			targetTime := startTime.Add(elapsedAudio)
			wait := targetTime.Sub(now)
			if wait < -stallReanchor {
				startTime = now.Add(-elapsedAudio)
				wait = 0
			}
			if minWait := minPacketGap - now.Sub(lastWriteTime); minWait > wait {
				wait = minWait
			}
			if wait > 500*time.Microsecond {
				if err := sleepCtx(wait); err != nil {
					return err
				}
			}
		}

		writeStart := time.Now()
		if err := writeL2CAPPacket(streamCtx, rawFD, raw); err != nil {
			return fmt.Errorf("write A2DP socket: %w", err)
		}
		writeEnd := time.Now()
		lastWriteTime = writeEnd
		winWriteBlocked += writeEnd.Sub(writeStart)
		s.markPacketWritten(writeEnd, seq == 1)
		if seq == 1 {
			s.notifyPlaybackStarted()
		}

		seq++
		rtpTimestamp += pktSamples
		totalSamples += int64(pktSamples)
		s.elapsedSec.Store(totalSamples / int64(sampleRate))
		pktFrames = pktFrames[:0]
		frameCount = 0
		pktSamples = 0

		// Monitor Bluetooth L2CAP write backpressure in 1s windows: if BT writes block
		// so heavily that audio slips below 0.85x real-time for 3 consecutive seconds,
		// step down to a lower SBC bitpool + 2-DH3 MTU tier to stop stuttering.
		if adaptive && tier < 2 {
			if wallDelta := writeEnd.Sub(winStart); wallDelta >= time.Second {
				audioDelta := time.Duration(totalSamples-winStartSamples) * time.Second / time.Duration(sampleRate)
				if audioDelta < wallDelta*85/100 && winWriteBlocked > wallDelta*45/100 {
					consecSlowWins++
					if consecSlowWins >= 3 {
						nextTier, curLQ := s.stepDownQualityTier(tier, s.ep.deviceMACAddr())
						log.Printf("a2dp: BT backpressure (audio=%.2fs in %.2fs, writeBlocked=%.2fs, lq=%d); stepping down tier %d -> %d",
							audioDelta.Seconds(), wallDelta.Seconds(), winWriteBlocked.Seconds(), curLQ, tier, nextTier)
						return ErrBTBackpressure
					}
				} else {
					consecSlowWins = 0
				}
				winStart = writeEnd
				winStartSamples = totalSamples
				winWriteBlocked = 0
			}
		}
		return nil
	}

	prebufIdx := 0
	nextFrame := func() (sbcFrame, bool) {
		if prebufIdx < len(prebuf) {
			f := prebuf[prebufIdx]
			prebufIdx++
			return f, true
		}
		if eof {
			return sbcFrame{}, false
		}
		select {
		case <-streamCtx.Done():
			return sbcFrame{}, false
		case f, ok := <-frameCh:
			if !ok {
				eof = true
				return sbcFrame{}, false
			}
			return f, true
		}
	}

	for {
		f, ok := nextFrame()
		if !ok {
			break
		}
		if !loggedHeader {
			loggedHeader = true
			log.Printf("a2dp: stream started tier=%d lq=%d mtu=%d(writeMTU=%d) rate=%d mode=%s blocks=%d subbands=%d bitpool=%d(max=%d) frameLen=%d",
				tier, initLQ, mtu, writeMTU, f.sampleRate, sbcModeName(f.mode), f.blocks, f.subbands, f.bitpool, maxBitpool, len(f.data))
		}

		if frameCount > 0 && (len(pktFrames)+len(f.data) > maxPayload || frameCount >= maxSBCFramesPkt) {
			if err := flushPacket(); err != nil {
				if ctx.Err() != nil {
					return false, nil
				}
				return false, err
			}
		}
		pktFrames = append(pktFrames, f.data...)
		frameCount++
		pktSamples += uint32(f.samples)
	}

	if ctx.Err() != nil {
		return false, nil
	}

	select {
	case rerr := <-readErrCh:
		if msg := stderrBuf.String(); msg != "" {
			log.Printf("a2dp: ffmpeg stderr: %s", msg)
		}
		return false, rerr
	default:
	}

	if err := flushPacket(); err != nil {
		log.Printf("a2dp: final flush error: %v", err)
	}
	if totalSamples == 0 {
		if msg := stderrBuf.String(); msg != "" {
			log.Printf("a2dp: ffmpeg produced no audio: %s", msg)
			return false, fmt.Errorf("ffmpeg produced no audio: %s", msg)
		}
	}
	return ctx.Err() == nil && totalSamples > 0, nil
}

func writeL2CAPPacket(ctx context.Context, fd int, data []byte) error {
	deadline := time.Now().Add(250 * time.Millisecond)
	for {
		_, err := syscall.Write(fd, data)
		if err == nil {
			return nil
		}
		if errors.Is(err, syscall.EINTR) {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			continue
		}
		if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EWOULDBLOCK) {
			if time.Now().After(deadline) {
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(2 * time.Millisecond):
			}
			continue
		}
		return err
	}
}

func sbcModeName(mode int) string {
	switch mode {
	case 0:
		return "mono"
	case 1:
		return "dual"
	case 2:
		return "stereo"
	case 3:
		return "joint_stereo"
	default:
		return "unknown"
	}
}

func sbcSampleRateFromBits(bits byte) int {
	switch bits & 0x03 {
	case 0:
		return 16000
	case 1:
		return 32000
	case 2:
		return 44100
	case 3:
		return 48000
	default:
		return 0
	}
}

// readSBCFrame reads one complete SBC frame starting at syncword 0x9C and returns its metadata and bytes.
func readSBCFrame(r *bufio.Reader, expectedSampleRate int) (sbcFrame, error) {
	for {
		b, err := r.ReadByte()
		if err != nil {
			return sbcFrame{}, err
		}
		if b != sbcSyncword {
			continue
		}
		rest, err := r.Peek(3)
		if err != nil {
			return sbcFrame{}, err
		}
		hdr := [4]byte{b, rest[0], rest[1], rest[2]}

		sr := sbcSampleRateFromBits(hdr[1] >> 6)
		blocks := 4 * (int((hdr[1]>>4)&0x03) + 1)
		mode := int((hdr[1] >> 2) & 0x03)
		subbands := 4 * (int(hdr[1]&0x01) + 1)
		bitpool := int(hdr[2])

		if bitpool < 2 || bitpool > 250 {
			continue
		}
		if expectedSampleRate > 0 && sr != expectedSampleRate {
			continue
		}

		channels := 2
		if mode == 0 {
			channels = 1
		}

		var frameLen int
		switch mode {
		case 0, 1: // Mono, Dual Channel
			frameLen = 4 + (4*subbands*channels)/8 + int(math.Ceil(float64(blocks*channels*bitpool)/8.0))
		case 2: // Stereo
			frameLen = 4 + (4*subbands*channels)/8 + int(math.Ceil(float64(blocks*bitpool)/8.0))
		case 3: // Joint Stereo
			frameLen = 4 + (4*subbands*channels)/8 + int(math.Ceil(float64(subbands+blocks*bitpool)/8.0))
		}
		if frameLen < 4 || frameLen > 512 {
			continue
		}

		if _, err := r.Discard(3); err != nil {
			return sbcFrame{}, err
		}
		frame := make([]byte, frameLen)
		copy(frame[:4], hdr[:])
		if _, err := io.ReadFull(r, frame[4:]); err != nil {
			return sbcFrame{}, err
		}
		return sbcFrame{
			data:       frame,
			samples:    blocks * subbands,
			sampleRate: sr,
			blocks:     blocks,
			mode:       mode,
			subbands:   subbands,
			bitpool:    bitpool,
		}, nil
	}
}

// readLOASFrame reads one LOAS AudioSyncStream frame from ffmpeg (-f latm -smc-interval 1)
// and strips its 3-byte sync/length header to yield the raw RFC 3016 AudioMuxElement for A2DP AAC RTP.
func readLOASFrame(r *bufio.Reader) ([]byte, error) {
	for {
		b0, err := r.ReadByte()
		if err != nil {
			return nil, err
		}
		if b0 != 0x56 {
			continue
		}
		peek, err := r.Peek(2)
		if err != nil {
			return nil, err
		}
		if (peek[0] & 0xE0) != 0xE0 {
			continue
		}
		muxLen := (int(peek[0]&0x1F) << 8) | int(peek[1])
		if muxLen <= 0 || muxLen > 8192 {
			continue
		}
		if _, err := r.Discard(2); err != nil {
			return nil, err
		}
		elem := make([]byte, muxLen)
		if _, err := io.ReadFull(r, elem); err != nil {
			return nil, err
		}
		return elem, nil
	}
}

// streamAACLoop reads LOAS AudioMuxElements from ffmpeg and streams RFC 3016 RTP packets over L2CAP.
func (s *Streamer) streamAACLoop(
	streamCtx context.Context,
	streamCancel context.CancelFunc,
	cmd *exec.Cmd,
	stdout io.ReadCloser,
	stderrBuf *limitedBuffer,
	rawFD int,
	writeMTU uint16,
	sampleRate, bitrate, tier, initLQ int,
	adaptive bool,
) (bool, error) {
	const aacFrameSamples = 1024

	frameCh := make(chan []byte, 256)
	readErrCh := make(chan error, 1)
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		defer close(frameCh)
		reader := bufio.NewReaderSize(stdout, 64*1024)
		for {
			elem, rerr := readLOASFrame(reader)
			if rerr != nil {
				if rerr != io.EOF {
					readErrCh <- rerr
				}
				return
			}
			select {
			case frameCh <- elem:
			case <-streamCtx.Done():
				return
			}
		}
	}()

	defer func() {
		streamCancel()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		<-readerDone
		_ = cmd.Wait()
	}()

	mtu := int(writeMTU)
	if mtu < 128 {
		mtu = maxL2CAPMTU
	}
	maxPayload := mtu - rtpHeaderSize

	// Prebuffer 16 AAC frames (~340 ms @ 48 kHz) before anchoring pacing clock so the
	// entire 320 ms sink jitter headstart is already encoded and ready to feed smoothly.
	prebuf := make([][]byte, 0, 16)
	eof := false
	for len(prebuf) < 16 {
		select {
		case <-streamCtx.Done():
			return false, nil
		case elem, ok := <-frameCh:
			if !ok {
				eof = true
			} else {
				prebuf = append(prebuf, elem)
			}
		}
		if eof {
			break
		}
	}

	timer := time.NewTimer(time.Hour)
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	defer timer.Stop()

	sleepCtx := func(d time.Duration) error {
		if d <= 0 {
			return nil
		}
		timer.Reset(d)
		select {
		case <-streamCtx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return streamCtx.Err()
		case <-timer.C:
			return nil
		}
	}

	var (
		seq             uint16 = 1
		rtpTimestamp    uint32
		totalSamples    int64
		startTime       time.Time
		lastWriteTime   time.Time
		pacingStarted   bool
		loggedHeader    bool
		winStart        time.Time
		winStartSamples int64
		winWriteBlocked time.Duration
		consecSlowWins  int
	)

	prebufIdx := 0
	nextFrame := func() ([]byte, bool) {
		if prebufIdx < len(prebuf) {
			f := prebuf[prebufIdx]
			prebufIdx++
			return f, true
		}
		if eof {
			return nil, false
		}
		select {
		case <-streamCtx.Done():
			return nil, false
		case f, ok := <-frameCh:
			if !ok {
				eof = true
				return nil, false
			}
			return f, true
		}
	}

	for {
		elem, ok := nextFrame()
		if !ok {
			break
		}
		if !loggedHeader {
			loggedHeader = true
			log.Printf("a2dp: stream started codec=aac mode=%s tier=%d lq=%d bitrate=%d rate=%d writeMTU=%d firstFrame=%d",
				s.ep.QualityMode(), tier, initLQ, bitrate, sampleRate, writeMTU, len(elem))
		}

		// Pace per AAC-LC frame (1024 samples = 21.33 ms @ 48 kHz), with a 150ms
		// jitter-buffer headstart so brief BT RF retransmissions are absorbed silently.
		now := time.Now()
		if !pacingStarted {
			startTime = now.Add(-jitterHeadstart)
			winStart = now
			pacingStarted = true
		} else {
			elapsedAudio := time.Duration(totalSamples) * time.Second / time.Duration(sampleRate)
			targetTime := startTime.Add(elapsedAudio)
			wait := targetTime.Sub(now)
			if wait < -stallReanchor {
				startTime = now.Add(-elapsedAudio)
				wait = 0
			}
			if minWait := minPacketGap - now.Sub(lastWriteTime); minWait > wait {
				wait = minWait
			}
			if wait > 500*time.Microsecond {
				if err := sleepCtx(wait); err != nil {
					if streamCtx.Err() != nil {
						return false, nil
					}
					return false, err
				}
			}
		}

		// RFC 3016: send AudioMuxElement in 1 packet (M=1), or fragment cleanly across writeMTU (M=0..1).
		for off := 0; off < len(elem); off += maxPayload {
			end := off + maxPayload
			if end > len(elem) {
				end = len(elem)
			}
			isLast := end == len(elem)
			if off > 0 {
				if minWait := minPacketGap - time.Since(lastWriteTime); minWait > 500*time.Microsecond {
					if err := sleepCtx(minWait); err != nil {
						if streamCtx.Err() != nil {
							return false, nil
						}
						return false, err
					}
				}
			}
			pkt := &rtp.Packet{
				Header: rtp.Header{
					Version:        2,
					Marker:         isLast,
					PayloadType:    96,
					SequenceNumber: seq,
					Timestamp:      rtpTimestamp,
					SSRC:           0xF50A2D02,
				},
				Payload: elem[off:end],
			}
			raw, err := pkt.Marshal()
			if err != nil {
				return false, err
			}
			writeStart := time.Now()
			if err := writeL2CAPPacket(streamCtx, rawFD, raw); err != nil {
				if streamCtx.Err() != nil {
					return false, nil
				}
				return false, fmt.Errorf("write A2DP AAC socket: %w", err)
			}
			writeEnd := time.Now()
			lastWriteTime = writeEnd
			winWriteBlocked += writeEnd.Sub(writeStart)
			s.markPacketWritten(writeEnd, seq == 1)
			if seq == 1 {
				s.notifyPlaybackStarted()
			}
			seq++
		}

		rtpTimestamp += aacFrameSamples
		totalSamples += aacFrameSamples
		s.elapsedSec.Store(totalSamples / int64(sampleRate))

		if adaptive && tier < 2 {
			if wallDelta := lastWriteTime.Sub(winStart); wallDelta >= time.Second {
				audioDelta := time.Duration(totalSamples-winStartSamples) * time.Second / time.Duration(sampleRate)
				if audioDelta < wallDelta*85/100 && winWriteBlocked > wallDelta*45/100 {
					consecSlowWins++
					if consecSlowWins >= 3 {
						nextTier, curLQ := s.stepDownQualityTier(tier, s.ep.deviceMACAddr())
						log.Printf("a2dp: BT AAC backpressure (audio=%.2fs in %.2fs, writeBlocked=%.2fs, lq=%d); stepping down tier %d -> %d",
							audioDelta.Seconds(), wallDelta.Seconds(), winWriteBlocked.Seconds(), curLQ, tier, nextTier)
						return false, ErrBTBackpressure
					}
				} else {
					consecSlowWins = 0
				}
				winStart = lastWriteTime
				winStartSamples = totalSamples
				winWriteBlocked = 0
			}
		}
	}

	if streamCtx.Err() != nil {
		return false, nil
	}
	select {
	case rerr := <-readErrCh:
		if rerr != nil {
			return false, rerr
		}
	default:
	}
	if totalSamples == 0 {
		if msg := stderrBuf.String(); msg != "" {
			return false, fmt.Errorf("ffmpeg produced no AAC audio: %s", msg)
		}
		return false, fmt.Errorf("ffmpeg produced no AAC audio")
	}
	return true, nil
}
