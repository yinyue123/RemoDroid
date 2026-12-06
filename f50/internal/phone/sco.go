package phone

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
)

const (
	afBluetooth = 31
	btprotoSCO  = 2
)

type sockaddrSCO struct {
	Family uint16
	BDAddr [6]byte
}

func parseSCOBDAddr(mac string) ([6]byte, error) {
	var b [6]byte
	parts := strings.Split(strings.TrimSpace(mac), ":")
	if len(parts) != 6 {
		return b, fmt.Errorf("invalid MAC %q", mac)
	}
	for i := 0; i < 6; i++ {
		v, err := strconv.ParseUint(parts[5-i], 16, 8)
		if err != nil {
			return b, fmt.Errorf("invalid MAC %q: %w", mac, err)
		}
		b[i] = byte(v)
	}
	return b, nil
}

// pcmRing is a thread-safe bounded FIFO buffer for 8kHz 16-bit LE PCM audio.
type pcmRing struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func newPCMRing(maxBytes int) *pcmRing {
	return &pcmRing{max: maxBytes}
}

func (r *pcmRing) Push(data []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf = append(r.buf, data...)
	if len(r.buf) > r.max {
		// Keep the most recent audio to avoid unbounded latency
		r.buf = r.buf[len(r.buf)-r.max:]
	}
}

func (r *pcmRing) Pop(out []byte) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.buf) == 0 {
		for i := range out {
			out[i] = 0
		}
		return 0
	}
	n := copy(out, r.buf)
	if n < len(out) {
		for i := n; i < len(out); i++ {
			out[i] = 0
		}
	}
	r.buf = r.buf[n:]
	return n
}

func (r *pcmRing) Clear() {
	r.mu.Lock()
	r.buf = nil
	r.mu.Unlock()
}

// RunGeminiSCOCall connects to HQNode's /ws/gemini endpoint, signals onReady when Gemini Live
// is established, opens a Bluetooth SCO socket to mac, and bridges bidirectional 8kHz PCM
// until ctx is canceled (hangup) or either side closes.
func RunGeminiSCOCall(ctx context.Context, mac, wsURL, token string, onReady func()) error {
	headers := http.Header{}
	if token != "" {
		headers.Set("Authorization", "Bearer "+token)
	}
	dialer := websocket.Dialer{
		HandshakeTimeout: 12 * time.Second,
	}
	ws, _, err := dialer.DialContext(ctx, wsURL, headers)
	if err != nil {
		return fmt.Errorf("dial HQNode Gemini WS: %w", err)
	}
	defer ws.Close()

	// Wait for {"type":"ready"} or {"type":"error"} from HQNode
	_ = ws.SetReadDeadline(time.Now().Add(15 * time.Second))
	mt, raw, err := ws.ReadMessage()
	_ = ws.SetReadDeadline(time.Time{})
	if err != nil {
		return fmt.Errorf("wait Gemini ready: %w", err)
	}
	if mt == websocket.TextMessage {
		var ctrl struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		}
		if json.Unmarshal(raw, &ctrl) == nil && ctrl.Type == "error" {
			return fmt.Errorf("Gemini error: %s", ctrl.Message)
		}
	}

	if onReady != nil {
		onReady()
	}

	// Open SCO audio link (retry up to 6 times if Tesla is mid-negotiation / EBUSY)
	var (
		fd  int
		serr error
	)
	for attempt := 0; attempt < 6; attempt++ {
		delay := 50 * time.Millisecond
		if attempt > 0 {
			delay = 300 * time.Millisecond
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(delay):
		}
		fd, serr = openSCOSocket(mac)
		if serr == nil {
			break
		}
		log.Printf("sco [%s]: connect attempt %d failed: %v", mac, attempt+1, serr)
	}
	if serr != nil {
		return serr
	}
	log.Printf("sco [%s]: connected to Gemini Live voice call", mac)

	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var closeOnce sync.Once
	closeSCO := func() {
		closeOnce.Do(func() {
			_ = syscall.Close(fd)
		})
	}
	defer closeSCO()

	go func() {
		<-callCtx.Done()
		_ = ws.Close()
		closeSCO()
	}()

	downlink := newPCMRing(8000 * 2 * 4) // up to 4s of 8kHz 16-bit PCM

	// Downlink reader: HQNode WS -> pcmRing
	go func() {
		defer cancel()
		for {
			mt, data, err := ws.ReadMessage()
			if err != nil {
				return
			}
			switch mt {
			case websocket.BinaryMessage:
				if len(data) > 0 {
					downlink.Push(data)
				}
			case websocket.TextMessage:
				var ctrl struct {
					Type    string `json:"type"`
					Message string `json:"message"`
				}
				if json.Unmarshal(data, &ctrl) == nil {
					switch ctrl.Type {
					case "interrupted":
						downlink.Clear()
					case "error":
						log.Printf("sco [%s]: Gemini error: %s", mac, ctrl.Message)
						return
					}
				}
			}
		}
	}()

	// SCO RX/TX loop clocked by the Bluetooth eSCO link (120 bytes / 7.5ms per packet)
	rxBuf := make([]byte, 512)
	txBuf := make([]byte, 512)
	var upBatch []byte
	const upBatchSize = 960 // 60ms @ 8kHz 16-bit LE
	var (
		statPkts    int
		statTxAudio int
		statRxPeak  int
		lastLog     = time.Now()
	)

	for {
		if callCtx.Err() != nil {
			return nil
		}
		n, err := syscall.Read(fd, rxBuf)
		if err != nil {
			if err == syscall.EAGAIN || err == syscall.EWOULDBLOCK || err == syscall.EINTR {
				continue
			}
			if callCtx.Err() != nil {
				return nil
			}
			log.Printf("sco [%s]: read ended: %v", mac, err)
			return nil
		}
		if n <= 0 {
			continue
		}

		statPkts++
		for i := 0; i+1 < n; i += 2 {
			v := int(int16(uint16(rxBuf[i]) | uint16(rxBuf[i+1])<<8))
			if v < 0 {
				v = -v
			}
			if v > statRxPeak {
				statRxPeak = v
			}
		}

		// Write matching-size downlink audio packet back to SCO (exact eSCO clock pacing)
		out := txBuf[:n]
		if downlink.Pop(out) > 0 {
			statTxAudio++
		}
		if _, werr := syscall.Write(fd, out); werr != nil && callCtx.Err() == nil {
			log.Printf("sco [%s]: write ended: %v", mac, werr)
			return nil
		}

		if time.Since(lastLog) >= 3*time.Second {
			log.Printf("sco [%s]: 3s stats rxPkts=%d micPeak=%d txAudioPkts=%d", mac, statPkts, statRxPeak, statTxAudio)
			statPkts, statTxAudio, statRxPeak = 0, 0, 0
			lastLog = time.Now()
		}

		// Batch uplink mic audio to ~60ms frames before sending over WebSocket
		upBatch = append(upBatch, rxBuf[:n]...)
		if len(upBatch) >= upBatchSize {
			_ = ws.SetWriteDeadline(time.Now().Add(4 * time.Second))
			if werr := ws.WriteMessage(websocket.BinaryMessage, upBatch); werr != nil {
				return nil
			}
			upBatch = upBatch[:0]
		}
	}
}
