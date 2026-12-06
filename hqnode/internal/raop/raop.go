package raop

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	SampleRate     = 44100
	Channels       = 2
	BytesPerFrame  = 4 // 16-bit stereo
	FramesPerPkt   = 352
	PCMBytesPerPkt = FramesPerPkt * BytesPerFrame // 1408 bytes
	UserAgent      = "AirPlay/381.13"
	ntpEpochOffset = 2208988800 // seconds between 1900-01-01 and 1970-01-01
)

type Config struct {
	TargetAddr string // e.g. "192.168.10.111:7000"
	LatencyMS  int    // e.g. 500
	Volume     int    // 0..100
	LocalIP    string // optional local LAN IP to bind/advertise
}

type Session struct {
	cfg Config

	rtspConn    net.Conn
	rtspReader  *bufio.Reader
	rtspMu      sync.Mutex
	cseq        int
	sessionID   string
	dacpID      string
	activeRem   string
	localIP     string
	remoteIP    string
	audioPort   int
	controlPort int
	timingPort  int

	audioConn   *net.UDPConn
	controlConn *net.UDPConn
	timingConn  *net.UDPConn

	ssrc      uint32
	seq       uint16
	rtpTime   uint32
	latencyFr uint32
	firstSync bool

	ringMu sync.Mutex
	ring   [512][]byte

	cancel context.CancelFunc
	closed bool
	mu     sync.Mutex
}

func Dial(ctx context.Context, cfg Config) (*Session, error) {
	if cfg.TargetAddr == "" {
		return nil, fmt.Errorf("raop: missing target address")
	}
	if !strings.Contains(cfg.TargetAddr, ":") {
		cfg.TargetAddr += ":7000"
	}
	if cfg.LatencyMS <= 0 {
		cfg.LatencyMS = 500
	}
	if cfg.LatencyMS < 250 {
		cfg.LatencyMS = 250
	}

	var dialer net.Dialer
	dialer.Timeout = 8 * time.Second
	if cfg.LocalIP != "" {
		if ip := net.ParseIP(cfg.LocalIP); ip != nil {
			dialer.LocalAddr = &net.TCPAddr{IP: ip}
		}
	}
	conn, err := dialer.DialContext(ctx, "tcp", cfg.TargetAddr)
	if err != nil {
		return nil, fmt.Errorf("raop: connect %s: %w", cfg.TargetAddr, err)
	}

	localIP := cfg.LocalIP
	if localIP == "" {
		if ta, ok := conn.LocalAddr().(*net.TCPAddr); ok {
			localIP = ta.IP.String()
		}
	}
	remoteIP, _, _ := net.SplitHostPort(conn.RemoteAddr().String())

	var rnd [12]byte
	_, _ = rand.Read(rnd[:])
	ssrc := binary.BigEndian.Uint32(rnd[0:4])
	seq := binary.BigEndian.Uint16(rnd[4:6])
	rtpStart := binary.BigEndian.Uint32(rnd[6:10])
	sessID := fmt.Sprintf("%d", binary.BigEndian.Uint32(rnd[8:12]))

	runCtx, cancel := context.WithCancel(context.Background())
	s := &Session{
		cfg:        cfg,
		rtspConn:   conn,
		rtspReader: bufio.NewReader(conn),
		sessionID:  sessID,
		dacpID:     fmt.Sprintf("%016X", binary.BigEndian.Uint64(rnd[0:8])),
		activeRem:  fmt.Sprintf("%d", binary.BigEndian.Uint32(rnd[4:8])),
		localIP:    localIP,
		remoteIP:   remoteIP,
		ssrc:       ssrc,
		seq:        seq,
		rtpTime:    rtpStart,
		latencyFr:  uint32(cfg.LatencyMS) * SampleRate / 1000,
		firstSync:  true,
		cancel:     cancel,
	}

	// Open UDP control & timing sockets BEFORE SETUP so HomePod's early timing requests get immediate replies.
	bindIP := net.ParseIP(localIP)
	s.controlConn, err = net.ListenUDP("udp4", &net.UDPAddr{IP: bindIP, Port: 0})
	if err != nil {
		s.Close()
		return nil, fmt.Errorf("raop: listen control udp: %w", err)
	}
	s.timingConn, err = net.ListenUDP("udp4", &net.UDPAddr{IP: bindIP, Port: 0})
	if err != nil {
		s.Close()
		return nil, fmt.Errorf("raop: listen timing udp: %w", err)
	}
	s.audioConn, err = net.ListenUDP("udp4", &net.UDPAddr{IP: bindIP, Port: 0})
	if err != nil {
		s.Close()
		return nil, fmt.Errorf("raop: listen audio udp: %w", err)
	}

	go s.timingLoop(runCtx)
	go s.controlReadLoop(runCtx)

	if err := s.handshake(); err != nil {
		s.Close()
		return nil, err
	}

	go s.feedbackLoop(runCtx)
	return s, nil
}

func (s *Session) handshake() error {
	// 1. OPTIONS *
	status, _, err := s.rtspRequest("OPTIONS", "*", nil, nil)
	if err != nil {
		return fmt.Errorf("raop OPTIONS: %w", err)
	}
	if status != 200 {
		return fmt.Errorf("raop OPTIONS returned HTTP %d", status)
	}

	// 2. ANNOUNCE with uncompressed AppleLossless SDP (44.1 kHz, 16-bit, stereo, 352 frames/pkt)
	rtspURL := fmt.Sprintf("rtsp://%s/%s", s.localIP, s.sessionID)
	sdp := fmt.Sprintf(
		"v=0\r\n"+
			"o=iTunes %s 0 IN IP4 %s\r\n"+
			"s=HQNode\r\n"+
			"c=IN IP4 %s\r\n"+
			"t=0 0\r\n"+
			"m=audio 0 RTP/AVP 96\r\n"+
			"a=rtpmap:96 AppleLossless\r\n"+
			"a=fmtp:96 %d 0 16 40 10 14 2 255 0 0 %d\r\n",
		s.sessionID, s.localIP, s.remoteIP, FramesPerPkt, SampleRate,
	)
	status, _, err = s.rtspRequest("ANNOUNCE", rtspURL, map[string]string{
		"Content-Type": "application/sdp",
	}, []byte(sdp))
	if err != nil {
		return fmt.Errorf("raop ANNOUNCE: %w", err)
	}
	if status != 200 {
		return fmt.Errorf("raop ANNOUNCE returned %d", status)
	}

	// 3. SETUP (timing responder is already active!)
	ctrlLocalPort := s.controlConn.LocalAddr().(*net.UDPAddr).Port
	timLocalPort := s.timingConn.LocalAddr().(*net.UDPAddr).Port
	transport := fmt.Sprintf("RTP/AVP/UDP;unicast;interleaved=0-1;mode=record;control_port=%d;timing_port=%d",
		ctrlLocalPort, timLocalPort)
	status, hdrs, err := s.rtspRequest("SETUP", rtspURL, map[string]string{
		"Transport": transport,
	}, nil)
	if err != nil {
		return fmt.Errorf("raop SETUP: %w", err)
	}
	if status != 200 {
		return fmt.Errorf("raop SETUP returned %d", status)
	}

	s.audioPort, s.controlPort, s.timingPort = parseTransportPorts(hdrs["transport"])
	if s.audioPort <= 0 {
		return fmt.Errorf("raop SETUP missing server_port in Transport %q", hdrs["transport"])
	}
	log.Printf("raop: connected %s (server_port=%d control_port=%d timing_port=%d latency=%dms)",
		s.cfg.TargetAddr, s.audioPort, s.controlPort, s.timingPort, s.cfg.LatencyMS)

	// 4. RECORD
	status, hdrs, err = s.rtspRequest("RECORD", rtspURL, map[string]string{
		"Range":    "npt=0-",
		"RTP-Info": fmt.Sprintf("seq=%d;rtptime=%d", s.seq, s.rtpTime),
	}, nil)
	if err != nil {
		return fmt.Errorf("raop RECORD: %w", err)
	}
	if status != 200 {
		return fmt.Errorf("raop RECORD returned %d", status)
	}
	if latStr := hdrs["audio-latency"]; latStr != "" {
		if v, err := strconv.Atoi(strings.TrimSpace(latStr)); err == nil && v > 0 {
			log.Printf("raop: speaker reported Audio-Latency=%d frames", v)
		}
	}

	// 5. Initial Volume
	if err := s.SetVolume(s.cfg.Volume); err != nil {
		log.Printf("raop: initial SetVolume warning: %v", err)
	}
	return nil
}

// SetVolume sets speaker volume (0..100 -> -144.0 or -30.0..0.0 dB).
func (s *Session) SetVolume(pct int) error {
	db := VolumePercentToDB(pct)
	body := fmt.Sprintf("volume: %.6f\r\n", db)
	rtspURL := fmt.Sprintf("rtsp://%s/%s", s.localIP, s.sessionID)
	status, _, err := s.rtspRequest("SET_PARAMETER", rtspURL, map[string]string{
		"Content-Type": "text/parameters",
	}, []byte(body))
	if err != nil {
		return err
	}
	if status != 200 {
		return fmt.Errorf("raop SET_PARAMETER volume returned %d", status)
	}
	return nil
}

// Flush tells the speaker to immediately clear its playback buffer.
func (s *Session) Flush() error {
	rtspURL := fmt.Sprintf("rtsp://%s/%s", s.localIP, s.sessionID)
	_, _, err := s.rtspRequest("FLUSH", rtspURL, map[string]string{
		"RTP-Info": fmt.Sprintf("seq=%d;rtptime=%d", s.seq, s.rtpTime),
	}, nil)
	return err
}

func (s *Session) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()

	if s.cancel != nil {
		s.cancel()
	}
	if s.rtspConn != nil {
		rtspURL := fmt.Sprintf("rtsp://%s/%s", s.localIP, s.sessionID)
		_, _, _ = s.rtspRequest("TEARDOWN", rtspURL, nil, nil)
		_ = s.rtspConn.Close()
	}
	if s.audioConn != nil {
		_ = s.audioConn.Close()
	}
	if s.controlConn != nil {
		_ = s.controlConn.Close()
	}
	if s.timingConn != nil {
		_ = s.timingConn.Close()
	}
}

// StreamPCM reads 44.1 kHz, 16-bit big-endian stereo PCM from r and streams it to the AirPlay speaker
// with real-time 44.1 kHz pacing until EOF or ctx cancellation.
func (s *Session) StreamPCM(ctx context.Context, r io.Reader) error {
	audioDst := &net.UDPAddr{IP: net.ParseIP(s.remoteIP), Port: s.audioPort}
	var ctrlDst *net.UDPAddr
	if s.controlPort > 0 {
		ctrlDst = &net.UDPAddr{IP: net.ParseIP(s.remoteIP), Port: s.controlPort}
	}

	pcmBuf := make([]byte, PCMBytesPerPkt)
	startWall := time.Now()
	var framesSent uint64
	lastSync := time.Time{}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		n, err := io.ReadFull(r, pcmBuf)
		if err != nil {
			if err == io.EOF {
				return nil
			}
			if err == io.ErrUnexpectedEOF && n >= BytesPerFrame {
				// Pad partial final packet to full frame boundary
				n = (n / BytesPerFrame) * BytesPerFrame
			} else {
				return err
			}
		}

		frameCount := n / BytesPerFrame
		now := time.Now()
		if ctrlDst != nil && (lastSync.IsZero() || now.Sub(lastSync) >= time.Second) {
			s.sendSync(ctrlDst, s.firstSync, now)
			s.firstSync = false
			lastSync = now
		}

		alacPayload := EncodeUncompressedALAC(pcmBuf[:n], frameCount)
		pkt := buildAudioRTPPacket(s.seq, s.rtpTime, s.ssrc, alacPayload, framesSent == 0)

		s.ringMu.Lock()
		s.ring[s.seq%uint16(len(s.ring))] = pkt
		s.ringMu.Unlock()

		if _, werr := s.audioConn.WriteToUDP(pkt, audioDst); werr != nil {
			return fmt.Errorf("raop: write audio udp: %w", werr)
		}

		s.seq++
		s.rtpTime += uint32(frameCount)
		framesSent += uint64(frameCount)

		// Pace to exact 44.1 kHz playback clock
		targetElapsed := time.Duration(framesSent) * time.Second / SampleRate
		if sleepDur := targetElapsed - time.Since(startWall); sleepDur > 0 {
			timer := time.NewTimer(sleepDur)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}

		if err == io.ErrUnexpectedEOF {
			return nil
		}
	}
}

func (s *Session) sendSync(dst *net.UDPAddr, first bool, now time.Time) {
	var pkt [20]byte
	if first {
		pkt[0] = 0x90
	} else {
		pkt[0] = 0x80
	}
	pkt[1] = 0xD4 // marker + payload type 0x54 (Sync)
	binary.BigEndian.PutUint16(pkt[2:4], 7)
	binary.BigEndian.PutUint32(pkt[4:8], s.rtpTime-s.latencyFr)
	ntpSec, ntpFrac := TimeToNTP(now)
	binary.BigEndian.PutUint32(pkt[8:12], ntpSec)
	binary.BigEndian.PutUint32(pkt[12:16], ntpFrac)
	binary.BigEndian.PutUint32(pkt[16:20], s.rtpTime)
	_, _ = s.controlConn.WriteToUDP(pkt[:], dst)
}

// timingLoop answers HomePod NTP timing requests (0x52 -> 0x53), replying directly to the
// source UDP address (required because HomePod reports timing_port=0 in SETUP).
func (s *Session) timingLoop(ctx context.Context) {
	buf := make([]byte, 128)
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		_ = s.timingConn.SetReadDeadline(time.Now().Add(1 * time.Second))
		n, src, err := s.timingConn.ReadFromUDP(buf)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return
		}
		if n < 32 || (buf[1]&0x7F) != 0x52 {
			continue
		}
		recvSec, recvFrac := TimeToNTP(time.Now())
		var resp [32]byte
		resp[0] = 0x80
		resp[1] = 0xD3 // Timing response (0x53 | 0x80)
		binary.BigEndian.PutUint16(resp[2:4], 7)
		// Bytes 4..7 = 0
		// Reference time (8..15) = client's send time (bytes 24..31 of request)
		copy(resp[8:16], buf[24:32])
		// Receive time (16..23)
		binary.BigEndian.PutUint32(resp[16:20], recvSec)
		binary.BigEndian.PutUint32(resp[20:24], recvFrac)
		// Send time (24..31)
		sendSec, sendFrac := TimeToNTP(time.Now())
		binary.BigEndian.PutUint32(resp[24:28], sendSec)
		binary.BigEndian.PutUint32(resp[28:32], sendFrac)
		_, _ = s.timingConn.WriteToUDP(resp[:], src)
	}
}

// controlReadLoop handles RTP retransmit requests (0x55 -> 0x56) from the HomePod.
func (s *Session) controlReadLoop(ctx context.Context) {
	buf := make([]byte, 128)
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		_ = s.controlConn.SetReadDeadline(time.Now().Add(1 * time.Second))
		n, src, err := s.controlConn.ReadFromUDP(buf)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return
		}
		if n < 8 || (buf[1]&0x7F) != 0x55 {
			continue
		}
		firstSeq := binary.BigEndian.Uint16(buf[4:6])
		count := binary.BigEndian.Uint16(buf[6:8])
		for i := uint16(0); i < count; i++ {
			seq := firstSeq + i
			s.ringMu.Lock()
			orig := s.ring[seq%uint16(len(s.ring))]
			s.ringMu.Unlock()
			if len(orig) < 12 || binary.BigEndian.Uint16(orig[2:4]) != seq {
				continue
			}
			// Wrap original RTP packet in a 4-byte 0x56 retransmit header
			re := make([]byte, 4+len(orig))
			re[0] = 0x80
			re[1] = 0xD6
			binary.BigEndian.PutUint16(re[2:4], seq)
			copy(re[4:], orig)
			_, _ = s.controlConn.WriteToUDP(re, src)
		}
	}
}

// feedbackLoop sends mandatory POST /feedback every 2 seconds so HomePod doesn't drop the session after ~15s.
func (s *Session) feedbackLoop(ctx context.Context) {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			status, _, err := s.rtspRequest("POST", "/feedback", nil, nil)
			if err != nil {
				log.Printf("raop: feedback keepalive failed: %v", err)
				return
			}
			if status != 200 {
				log.Printf("raop: feedback keepalive returned %d", status)
			}
		}
	}
}

func (s *Session) rtspRequest(method, uri string, extraHeaders map[string]string, body []byte) (int, map[string]string, error) {
	s.rtspMu.Lock()
	defer s.rtspMu.Unlock()

	s.cseq++
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("%s %s RTSP/1.0\r\n", method, uri))
	sb.WriteString(fmt.Sprintf("CSeq: %d\r\n", s.cseq))
	sb.WriteString(fmt.Sprintf("User-Agent: %s\r\n", UserAgent))
	sb.WriteString(fmt.Sprintf("DACP-ID: %s\r\n", s.dacpID))
	sb.WriteString(fmt.Sprintf("Active-Remote: %s\r\n", s.activeRem))
	if s.sessionID != "" && method != "OPTIONS" {
		sb.WriteString("Session: 1\r\n")
	}
	for k, v := range extraHeaders {
		sb.WriteString(fmt.Sprintf("%s: %s\r\n", k, v))
	}
	if len(body) > 0 {
		sb.WriteString(fmt.Sprintf("Content-Length: %d\r\n", len(body)))
	}
	sb.WriteString("\r\n")

	_ = s.rtspConn.SetDeadline(time.Now().Add(8 * time.Second))
	if _, err := s.rtspConn.Write([]byte(sb.String())); err != nil {
		return 0, nil, err
	}
	if len(body) > 0 {
		if _, err := s.rtspConn.Write(body); err != nil {
			return 0, nil, err
		}
	}

	statusLine, err := s.rtspReader.ReadString('\n')
	if err != nil {
		return 0, nil, err
	}
	fields := strings.Fields(statusLine)
	if len(fields) < 2 {
		return 0, nil, fmt.Errorf("malformed RTSP status: %q", statusLine)
	}
	statusCode, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0, nil, fmt.Errorf("invalid RTSP status code %q", fields[1])
	}

	hdrs := map[string]string{}
	contentLen := 0
	for {
		line, err := s.rtspReader.ReadString('\n')
		if err != nil {
			return statusCode, hdrs, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		if idx := strings.IndexByte(line, ':'); idx > 0 {
			k := strings.ToLower(strings.TrimSpace(line[:idx]))
			v := strings.TrimSpace(line[idx+1:])
			hdrs[k] = v
			if k == "content-length" {
				contentLen, _ = strconv.Atoi(v)
			}
		}
	}
	if contentLen > 0 {
		_, _ = io.CopyN(io.Discard, s.rtspReader, int64(contentLen))
	}
	_ = s.rtspConn.SetDeadline(time.Time{})
	return statusCode, hdrs, nil
}

func buildAudioRTPPacket(seq uint16, rtpTime, ssrc uint32, payload []byte, marker bool) []byte {
	pkt := make([]byte, 12+len(payload))
	pkt[0] = 0x80
	if marker {
		pkt[1] = 0xE0 // marker + PT 96 (0x60)
	} else {
		pkt[1] = 0x60
	}
	binary.BigEndian.PutUint16(pkt[2:4], seq)
	binary.BigEndian.PutUint32(pkt[4:8], rtpTime)
	binary.BigEndian.PutUint32(pkt[8:12], ssrc)
	copy(pkt[12:], payload)
	return pkt
}

// EncodeUncompressedALAC wraps 16-bit big-endian stereo PCM in a valid uncompressed ALAC escape frame.
// Format: 3b channels-1 (001=stereo), 16b unused (0), 1b hasSize, 2b unused (00), 1b isUncompressed (1),
// [optional 32b frameCount if hasSize==1], followed by raw big-endian 16-bit PCM samples.
func EncodeUncompressedALAC(pcmBE []byte, frameCount int) []byte {
	hasSize := frameCount != FramesPerPkt
	headerBits := 23
	if hasSize {
		headerBits += 32
	}
	totalBits := headerBits + len(pcmBE)*8
	out := make([]byte, (totalBits+7)/8)

	bitPos := 0
	writeBits := func(val uint32, n int) {
		for i := n - 1; i >= 0; i-- {
			if (val>>uint(i))&1 != 0 {
				out[bitPos/8] |= 1 << uint(7-(bitPos%8))
			}
			bitPos++
		}
	}

	writeBits(1, 3)  // channels - 1 = 1 (stereo)
	writeBits(0, 16) // unused
	if hasSize {
		writeBits(1, 1) // hasSize = 1
	} else {
		writeBits(0, 1) // hasSize = 0 (352 frames)
	}
	writeBits(0, 2) // unused
	writeBits(1, 1) // isUncompressed = 1
	if hasSize {
		writeBits(uint32(frameCount), 32)
	}

	// Shift each PCM byte into out starting at bitPos (which is 7 mod 8 -> 1 bit left in current byte)
	byteIdx := bitPos / 8
	bitOffset := uint(bitPos % 8) // 7
	shiftRight := bitOffset
	shiftLeft := 8 - bitOffset
	for _, b := range pcmBE {
		out[byteIdx] |= b >> shiftRight
		byteIdx++
		out[byteIdx] |= b << shiftLeft
	}
	return out
}

func parseTransportPorts(transport string) (serverPort, controlPort, timingPort int) {
	for _, part := range strings.Split(transport, ";") {
		kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(kv) != 2 {
			continue
		}
		v, err := strconv.Atoi(strings.TrimSpace(kv[1]))
		if err != nil {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(kv[0])) {
		case "server_port":
			serverPort = v
		case "control_port":
			controlPort = v
		case "timing_port":
			timingPort = v
		}
	}
	return
}

func TimeToNTP(t time.Time) (sec uint32, frac uint32) {
	sec = uint32(t.Unix() + ntpEpochOffset)
	frac = uint32((uint64(t.Nanosecond()) << 32) / 1_000_000_000)
	return sec, frac
}

func VolumePercentToDB(pct int) float64 {
	if pct <= 0 {
		return -144.0
	}
	if pct >= 100 {
		return 0.0
	}
	// Map 1..100 linearly in dB from -30.0 to 0.0
	return -30.0 + (float64(pct)/100.0)*30.0
}

// GenerateSineTonePCM creates durationSec seconds of 44.1 kHz 16-bit big-endian stereo sine wave PCM.
func GenerateSineTonePCM(freqHz float64, durationSec int) []byte {
	totalFrames := SampleRate * durationSec
	out := make([]byte, totalFrames*BytesPerFrame)
	for i := 0; i < totalFrames; i++ {
		val := int16(math.Sin(2*math.Pi*freqHz*float64(i)/SampleRate) * 6000)
		u := uint16(val)
		off := i * 4
		out[off] = byte(u >> 8)
		out[off+1] = byte(u)
		out[off+2] = byte(u >> 8)
		out[off+3] = byte(u)
	}
	return out
}
