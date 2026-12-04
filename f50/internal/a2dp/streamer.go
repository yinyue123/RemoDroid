package a2dp

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os/exec"
	"strconv"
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
)

// Streamer acquires the BlueZ MediaTransport1 socket and streams ffmpeg SBC frames wrapped in RTP.
type Streamer struct {
	ep         *Endpoint
	playMu     sync.Mutex
	mu         sync.Mutex
	cancel     context.CancelFunc
	done       chan struct{}
	streaming  bool
	elapsedSec atomic.Int64
	playSeq    atomic.Uint64
	startCh    chan struct{}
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
	_, _, sampleRate, _, volume, err := s.ep.transportInfo()
	if err != nil {
		return err
	}
	volGain := float64(volume) / 100.0 * 0.45
	args := []string{
		"-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "sine=frequency=523:duration=0.55",
		"-f", "lavfi", "-i", "sine=frequency=659:duration=0.55",
		"-f", "lavfi", "-i", "sine=frequency=784:duration=0.75",
		"-filter_complex", fmt.Sprintf("[0:a][1:a][2:a]concat=n=3:v=0:a=1,volume=%.3f", volGain),
		"-f", "sbc", "-c:a", "sbc",
		"-ar", strconv.Itoa(sampleRate),
		"-ac", "2",
		"-b:a", "328k",
		"pipe:1",
	}
	return s.streamFFmpeg(args)
}

// PlayTone plays a short notification tone ("hotspot", "cellular", or "error") over A2DP.
func (s *Streamer) PlayTone(kind string) error {
	_, _, sampleRate, _, volume, err := s.ep.transportInfo()
	if err != nil {
		return err
	}
	volGain := float64(volume) / 100.0 * 0.45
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
		"-b:a", "328k",
		"pipe:1",
	}
	return s.streamFFmpeg(args)
}

// PlayInput streams any ffmpeg-supported input (file or HTTP audio stream URL) over A2DP.
func (s *Streamer) PlayInput(input string) error {
	_, _, sampleRate, _, volume, err := s.ep.transportInfo()
	if err != nil {
		return err
	}
	volGain := float64(volume) / 100.0
	args := []string{
		"-hide_banner", "-loglevel", "error",
		"-reconnect", "1", "-reconnect_streamed", "1", "-reconnect_delay_max", "5",
		"-i", input,
		"-vn",
		"-af", fmt.Sprintf("volume=%.3f", volGain),
		"-f", "sbc", "-c:a", "sbc",
		"-ar", strconv.Itoa(sampleRate),
		"-ac", "2",
		"-b:a", "328k",
		"pipe:1",
	}
	return s.streamFFmpeg(args)
}

// PlayHTTPStream fetches an HTTP/HTTPS audio stream using Go's net/http (so HTTPS & Bearer auth
// work regardless of whether OpenWrt ffmpeg has TLS compiled in) and pipes it into ffmpeg -> SBC -> A2DP.
// Returns (completedNaturally, err).
func (s *Streamer) PlayHTTPStream(streamURL, bearerToken string) (bool, error) {
	_, _, sampleRate, _, volume, err := s.ep.transportInfo()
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

	volGain := float64(volume) / 100.0
	args := []string{
		"-hide_banner", "-loglevel", "error",
		"-i", "pipe:0",
		"-vn",
		"-af", fmt.Sprintf("volume=%.3f", volGain),
		"-f", "sbc", "-c:a", "sbc",
		"-ar", strconv.Itoa(sampleRate),
		"-ac", "2",
		"-b:a", "328k",
		"pipe:1",
	}
	return s.streamFFmpegWithContext(ctx, args, resp.Body)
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

	_, err := s.streamFFmpegWithContext(ctx, ffmpegArgs, nil)
	return err
}

func (s *Streamer) streamFFmpegWithContext(ctx context.Context, ffmpegArgs []string, stdin io.Reader) (bool, error) {
	conn, tPath, sampleRate, _, _, err := s.ep.transportInfo()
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

	defer func() {
		_ = syscall.Close(rawFD)
		_ = obj.Call("org.bluez.MediaTransport1.Release", 0).Err
	}()

	cmd := exec.CommandContext(ctx, "ffmpeg", ffmpegArgs...)
	if stdin != nil {
		cmd.Stdin = stdin
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return false, fmt.Errorf("ffmpeg stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return false, fmt.Errorf("start ffmpeg: %w", err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	mtu := int(writeMTU)
	if mtu < 128 {
		mtu = 672
	}
	maxPayload := mtu - rtpHeaderSize - sbcPayloadHdr

	reader := bufio.NewReaderSize(stdout, 32*1024)
	var (
		seq          uint16 = 1
		rtpTimestamp uint32
		totalSamples int64
		startTime    = time.Now()
		pktFrames    = make([]byte, 0, maxPayload)
		frameCount   int
		pktSamples   uint32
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

		// Sample-accurate monotonic pacing to prevent buffer underrun or overrun.
		targetTime := startTime.Add(time.Duration(totalSamples) * time.Second / time.Duration(sampleRate))
		if wait := time.Until(targetTime); wait > time.Millisecond {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
		}

		if _, err := syscall.Write(rawFD, raw); err != nil {
			return fmt.Errorf("write A2DP socket: %w", err)
		}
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
		return nil
	}

	for {
		select {
		case <-ctx.Done():
			return false, nil
		default:
		}

		frame, samples, err := readSBCFrame(reader)
		if err != nil {
			if err == io.EOF {
				break
			}
			if ctx.Err() != nil {
				return false, nil
			}
			return false, err
		}

		if frameCount > 0 && (len(pktFrames)+len(frame) > maxPayload || frameCount >= maxSBCFramesPkt) {
			if err := flushPacket(); err != nil {
				if ctx.Err() != nil {
					return false, nil
				}
				return false, err
			}
		}
		pktFrames = append(pktFrames, frame...)
		frameCount++
		pktSamples += uint32(samples)
	}

	if err := flushPacket(); err != nil {
		log.Printf("a2dp: final flush error: %v", err)
	}
	return ctx.Err() == nil && totalSamples > 0, nil
}

// readSBCFrame reads one complete SBC frame starting at syncword 0x9C and returns (frameBytes, samplesPerFrame).
func readSBCFrame(r *bufio.Reader) ([]byte, int, error) {
	for {
		b, err := r.ReadByte()
		if err != nil {
			return nil, 0, err
		}
		if b != sbcSyncword {
			continue
		}
		hdr := make([]byte, 4)
		hdr[0] = b
		if _, err := io.ReadFull(r, hdr[1:4]); err != nil {
			return nil, 0, err
		}

		blocks := 4 * (int((hdr[1]>>4)&0x03) + 1)
		mode := int((hdr[1] >> 2) & 0x03)
		subbands := 4 * (int(hdr[1]&0x01) + 1)
		bitpool := int(hdr[2])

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

		frame := make([]byte, frameLen)
		copy(frame[:4], hdr)
		if _, err := io.ReadFull(r, frame[4:]); err != nil {
			return nil, 0, err
		}
		return frame, blocks * subbands, nil
	}
}
