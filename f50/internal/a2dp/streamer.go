package a2dp

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log"
	"math"
	"os/exec"
	"strconv"
	"sync"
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
	ep        *Endpoint
	mu        sync.Mutex
	cancel    context.CancelFunc
	streaming bool
}

func NewStreamer(ep *Endpoint) *Streamer {
	return &Streamer{ep: ep}
}

func (s *Streamer) IsStreaming() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.streaming
}

func (s *Streamer) Stop() {
	s.mu.Lock()
	cancel := s.cancel
	s.cancel = nil
	s.streaming = false
	s.mu.Unlock()
	if cancel != nil {
		cancel()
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

func (s *Streamer) streamFFmpeg(ffmpegArgs []string) error {
	s.Stop()

	conn, tPath, sampleRate, _, _, err := s.ep.transportInfo()
	if err != nil {
		return err
	}

	// Acquire the BlueZ MediaTransport1 L2CAP socket FD.
	obj := conn.Object(bluezService, tPath)
	var fd dbus.UnixFD
	var readMTU, writeMTU uint16
	if err := obj.Call("org.bluez.MediaTransport1.Acquire", 0).Store(&fd, &readMTU, &writeMTU); err != nil {
		return fmt.Errorf("acquire A2DP transport: %w", err)
	}
	rawFD := int(fd)

	defer func() {
		_ = syscall.Close(rawFD)
		_ = obj.Call("org.bluez.MediaTransport1.Release", 0).Err
		s.mu.Lock()
		s.streaming = false
		s.cancel = nil
		s.mu.Unlock()
	}()

	ctx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	s.cancel = cancel
	s.streaming = true
	s.mu.Unlock()
	defer cancel()

	cmd := exec.CommandContext(ctx, "ffmpeg", ffmpegArgs...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("ffmpeg stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start ffmpeg: %w", err)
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

		seq++
		rtpTimestamp += pktSamples
		totalSamples += int64(pktSamples)
		pktFrames = pktFrames[:0]
		frameCount = 0
		pktSamples = 0
		return nil
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		default:
		}

		frame, samples, err := readSBCFrame(reader)
		if err != nil {
			if err == io.EOF {
				break
			}
			return err
		}

		if frameCount > 0 && (len(pktFrames)+len(frame) > maxPayload || frameCount >= maxSBCFramesPkt) {
			if err := flushPacket(); err != nil {
				return err
			}
		}
		pktFrames = append(pktFrames, frame...)
		frameCount++
		pktSamples += uint32(samples)
	}

	if err := flushPacket(); err != nil {
		log.Printf("a2dp: final flush error: %v", err)
	}
	return nil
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
