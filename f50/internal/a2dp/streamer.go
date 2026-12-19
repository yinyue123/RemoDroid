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
	stallReanchor        = 60 * time.Millisecond  // re-anchor clock after network/CPU stalls instead of burst-flooding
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
}

func (s *Streamer) selectQualityTier(mac string) (tier int, lq int) {
	lq = readBTLinkQuality(mac)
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
	return s.btTier, lq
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
	_, _, sampleRate, maxBitpool, volume, err := s.ep.transportInfo()
	if err != nil {
		return err
	}
	volGain := float64(volume) / 100.0 * 0.45
	_, bitrate := sbcBitrateForConfig(sampleRate, maxBitpool)
	args := []string{
		"-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "sine=frequency=523:duration=0.55",
		"-f", "lavfi", "-i", "sine=frequency=659:duration=0.55",
		"-f", "lavfi", "-i", "sine=frequency=784:duration=0.75",
		"-filter_complex", fmt.Sprintf("[0:a][1:a][2:a]concat=n=3:v=0:a=1,volume=%.3f", volGain),
		"-f", "sbc", "-c:a", "sbc",
		"-ar", strconv.Itoa(sampleRate),
		"-ac", "2",
		"-b:a", strconv.Itoa(bitrate),
		"pipe:1",
	}
	return s.streamFFmpeg(args)
}

// PlayTone plays a short notification tone ("hotspot", "cellular", or "error") over A2DP.
func (s *Streamer) PlayTone(kind string) error {
	_, _, sampleRate, maxBitpool, volume, err := s.ep.transportInfo()
	if err != nil {
		return err
	}
	volGain := float64(volume) / 100.0 * 0.45
	_, bitrate := sbcBitrateForConfig(sampleRate, maxBitpool)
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
		"-f", "sbc", "-c:a", "sbc",
		"-ar", strconv.Itoa(sampleRate),
		"-ac", "2",
		"-b:a", strconv.Itoa(bitrate),
		"pipe:1",
	}
	return s.streamFFmpeg(args)
}

// PlayInput streams any ffmpeg-supported input (file or HTTP audio stream URL) over A2DP.
func (s *Streamer) PlayInput(input string) error {
	_, _, sampleRate, maxBitpool, volume, err := s.ep.transportInfo()
	if err != nil {
		return err
	}
	volGain := float64(volume) / 100.0 * musicHeadroom
	_, bitrate := sbcBitrateForConfig(sampleRate, maxBitpool)
	args := []string{
		"-hide_banner", "-loglevel", "error",
		"-reconnect", "1", "-reconnect_streamed", "1", "-reconnect_delay_max", "5",
		"-i", input,
		"-vn",
		"-af", fmt.Sprintf("volume=%.3f", volGain),
		"-f", "sbc", "-c:a", "sbc",
		"-ar", strconv.Itoa(sampleRate),
		"-ac", "2",
		"-b:a", strconv.Itoa(bitrate),
		"pipe:1",
	}
	return s.streamFFmpeg(args)
}

// PlayHTTPStream fetches an HTTP/HTTPS audio stream using Go's net/http (so HTTPS & Bearer auth
// work regardless of whether OpenWrt ffmpeg has TLS compiled in) and pipes it into ffmpeg -> SBC -> A2DP.
// Returns (completedNaturally, err).
func (s *Streamer) PlayHTTPStream(streamURL, bearerToken string) (bool, error) {
	_, _, sampleRate, maxBitpool, volume, err := s.ep.transportInfo()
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
	defer func() {
		cancel()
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

	volGain := float64(volume) / 100.0 * musicHeadroom
	tier, lq := s.selectQualityTier(s.ep.deviceMACAddr())
	_, bitrate, mtuCap := sbcProfileForTier(sampleRate, maxBitpool, tier)
	args := []string{
		"-hide_banner", "-loglevel", "error",
		"-i", "pipe:0",
		"-vn",
		"-af", fmt.Sprintf("volume=%.3f", volGain),
		"-f", "sbc", "-c:a", "sbc",
		"-ar", strconv.Itoa(sampleRate),
		"-ac", "2",
		"-b:a", strconv.Itoa(bitrate),
		"pipe:1",
	}
	return s.streamFFmpegWithContext(ctx, args, resp.Body, tier, lq, mtuCap, true)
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

func (s *Streamer) streamFFmpeg(ffmpegArgs []string) error {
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

	_, err := s.streamFFmpegWithContext(ctx, ffmpegArgs, nil, 0, -1, maxL2CAPMTU, false)
	return err
}

func (s *Streamer) streamFFmpegWithContext(ctx context.Context, ffmpegArgs []string, stdin io.Reader, tier, initLQ, mtuCap int, adaptive bool) (bool, error) {
	conn, tPath, sampleRate, maxBitpool, _, err := s.ep.transportInfo()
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
	sndTimeout := syscall.Timeval{Sec: 2, Usec: 0}
	_ = syscall.SetsockoptTimeval(rawFD, syscall.SOL_SOCKET, syscall.SO_SNDTIMEO, &sndTimeout)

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

	frameCh := make(chan sbcFrame, 256)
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
	prebufTarget := 8
	if stdin != nil {
		prebufTarget = 24 // ~64-70 ms of SBC audio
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

		// Sample-accurate monotonic pacing anchored at first real audio packet,
		// with stall re-anchoring and minimum inter-packet spacing to prevent L2CAP bursts.
		now := time.Now()
		if !pacingStarted {
			startTime = now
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
