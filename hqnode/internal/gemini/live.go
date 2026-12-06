package gemini

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	DefaultModel             = "models/gemini-2.5-flash-native-audio-latest"
	DefaultVoice             = "Aoede"
	DefaultSystemInstruction = "You are a helpful, friendly in-car voice assistant connected via Bluetooth hands-free phone. Keep answers concise, natural, and conversational for someone who is driving. Reply in the same language the user speaks (Chinese or English)."
)

type Config struct {
	APIKey            string `json:"api_key"`
	Model             string `json:"model"`
	Voice             string `json:"voice"`
	SystemInstruction string `json:"system_instruction"`
}

type PublicStatus struct {
	HasAPIKey         bool   `json:"has_api_key"`
	Model             string `json:"model"`
	Voice             string `json:"voice"`
	SystemInstruction string `json:"system_instruction"`
}

type Manager struct {
	mu          sync.RWMutex
	configPath  string
	cfg         Config
	dialContext func(ctx context.Context, network, addr string) (net.Conn, error)
}

func (m *Manager) SetDialContext(fn func(ctx context.Context, network, addr string) (net.Conn, error)) {
	m.mu.Lock()
	m.dialContext = fn
	m.mu.Unlock()
}

func NewManager(configDir string) *Manager {
	m := &Manager{
		configPath: filepath.Join(configDir, "gemini.json"),
		cfg: Config{
			APIKey:            strings.TrimSpace(os.Getenv("GEMINI_API_KEY")),
			Model:             DefaultModel,
			Voice:             DefaultVoice,
			SystemInstruction: DefaultSystemInstruction,
		},
	}
	m.load()
	return m
}

func (m *Manager) load() {
	b, err := os.ReadFile(m.configPath)
	if err != nil {
		return
	}
	var c Config
	if json.Unmarshal(b, &c) != nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if strings.TrimSpace(c.APIKey) != "" {
		m.cfg.APIKey = strings.TrimSpace(c.APIKey)
	}
	if strings.TrimSpace(c.Model) != "" {
		m.cfg.Model = strings.TrimSpace(c.Model)
	}
	if strings.TrimSpace(c.Voice) != "" {
		m.cfg.Voice = strings.TrimSpace(c.Voice)
	}
	if strings.TrimSpace(c.SystemInstruction) != "" {
		m.cfg.SystemInstruction = strings.TrimSpace(c.SystemInstruction)
	}
}

func (m *Manager) Config() Config {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cfg
}

func (m *Manager) Status() PublicStatus {
	c := m.Config()
	return PublicStatus{
		HasAPIKey:         c.APIKey != "",
		Model:             c.Model,
		Voice:             c.Voice,
		SystemInstruction: c.SystemInstruction,
	}
}

func (m *Manager) Save(req Config) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if strings.TrimSpace(req.APIKey) != "" {
		m.cfg.APIKey = strings.TrimSpace(req.APIKey)
	}
	if strings.TrimSpace(req.Model) != "" {
		m.cfg.Model = strings.TrimSpace(req.Model)
	} else if m.cfg.Model == "" {
		m.cfg.Model = DefaultModel
	}
	if strings.TrimSpace(req.Voice) != "" {
		m.cfg.Voice = strings.TrimSpace(req.Voice)
	} else if m.cfg.Voice == "" {
		m.cfg.Voice = DefaultVoice
	}
	if strings.TrimSpace(req.SystemInstruction) != "" {
		m.cfg.SystemInstruction = strings.TrimSpace(req.SystemInstruction)
	} else if m.cfg.SystemInstruction == "" {
		m.cfg.SystemInstruction = DefaultSystemInstruction
	}

	_ = os.MkdirAll(filepath.Dir(m.configPath), 0755)
	b, err := json.MarshalIndent(m.cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(m.configPath, b, 0600)
}

func (m *Manager) ClearKey() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cfg.APIKey = ""
	b, err := json.MarshalIndent(m.cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(m.configPath, b, 0600)
}

// ServeBridge bridges a client WebSocket to the Gemini Multimodal Live WebSocket API.
// If hd is false (F50 Bluetooth SCO): client sends/receives 8kHz 16-bit LE mono PCM.
// If hd is true (Web browser): client sends 16kHz and receives 24kHz 16-bit LE mono PCM.
func (m *Manager) ServeBridge(devWS *websocket.Conn, hd bool) {
	cfg := m.Config()
	if cfg.APIKey == "" {
		_ = devWS.WriteJSON(map[string]any{"type": "error", "message": "Gemini API key not configured in HQNode Settings"})
		return
	}

	model := cfg.Model
	if !strings.HasPrefix(model, "models/") {
		model = "models/" + model
	}

	endpoint := "wss://generativelanguage.googleapis.com/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent?key=" + url.QueryEscape(cfg.APIKey)
	m.mu.RLock()
	dialFn := m.dialContext
	m.mu.RUnlock()
	dialer := websocket.Dialer{
		HandshakeTimeout: 12 * time.Second,
		Proxy:            http.ProxyFromEnvironment,
		NetDialContext:   dialFn,
	}
	gemWS, resp, err := dialer.Dial(endpoint, nil)
	if err != nil {
		status := ""
		if resp != nil {
			status = fmt.Sprintf(" (HTTP %d)", resp.StatusCode)
		}
		log.Printf("gemini: connect failed%s: %v", status, err)
		_ = devWS.WriteJSON(map[string]any{"type": "error", "message": "Gemini connect failed: " + err.Error()})
		return
	}
	defer gemWS.Close()

	setupMsg := map[string]any{
		"setup": map[string]any{
			"model": model,
			"generationConfig": map[string]any{
				"responseModalities": []string{"AUDIO"},
				"speechConfig": map[string]any{
					"voiceConfig": map[string]any{
						"prebuiltVoiceConfig": map[string]any{
							"voiceName": cfg.Voice,
						},
					},
				},
			},
			"systemInstruction": map[string]any{
				"parts": []map[string]string{
					{"text": cfg.SystemInstruction},
				},
			},
		},
	}
	if err := gemWS.WriteJSON(setupMsg); err != nil {
		log.Printf("gemini: send setup failed: %v", err)
		_ = devWS.WriteJSON(map[string]any{"type": "error", "message": "Gemini setup failed: " + err.Error()})
		return
	}

	// Wait for setupComplete from Gemini
	_ = gemWS.SetReadDeadline(time.Now().Add(12 * time.Second))
	_, rawSetup, err := gemWS.ReadMessage()
	_ = gemWS.SetReadDeadline(time.Time{})
	if err != nil {
		log.Printf("gemini: setup response failed: %v", err)
		_ = devWS.WriteJSON(map[string]any{"type": "error", "message": "Gemini setup timeout/closed: " + err.Error()})
		return
	}
	log.Printf("gemini: Live session established (model=%s voice=%s setupResp=%dB)", model, cfg.Voice, len(rawSetup))

	var devWriteMu sync.Mutex
	writeDevJSON := func(v any) error {
		devWriteMu.Lock()
		defer devWriteMu.Unlock()
		_ = devWS.SetWriteDeadline(time.Now().Add(5 * time.Second))
		return devWS.WriteJSON(v)
	}
	writeDevBinary := func(b []byte) error {
		devWriteMu.Lock()
		defer devWriteMu.Unlock()
		_ = devWS.SetWriteDeadline(time.Now().Add(5 * time.Second))
		return devWS.WriteMessage(websocket.BinaryMessage, b)
	}

	_ = writeDevJSON(map[string]any{"type": "ready"})

	// Prompt Gemini to say a very short greeting once connected so the driver hears audio immediately.
	_ = gemWS.WriteJSON(map[string]any{
		"clientContent": map[string]any{
			"turns": []map[string]any{
				{
					"role":  "user",
					"parts": []map[string]string{{"text": "通话已接通，用中文简短打个招呼（3-5个字，比如：你好，我在呢）。"}},
				},
			},
			"turnComplete": true,
		},
	})

	done := make(chan struct{})
	var once sync.Once
	closeDone := func() {
		once.Do(func() {
			close(done)
			_ = gemWS.Close()
			_ = devWS.Close()
		})
	}

	// Gemini -> Device (24kHz PCM -> 8kHz PCM binary WS frames)
	go func() {
		defer closeDone()
		outChunks := 0
		for {
			_, raw, err := gemWS.ReadMessage()
			if err != nil {
				log.Printf("gemini: upstream closed (outChunks=%d): %v", outChunks, err)
				return
			}
			var msg struct {
				ServerContent *struct {
					Interrupted  bool `json:"interrupted"`
					TurnComplete bool `json:"turnComplete"`
					ModelTurn    *struct {
						Parts []struct {
							InlineData *struct {
								MimeType string `json:"mimeType"`
								Data     string `json:"data"`
							} `json:"inlineData"`
						} `json:"parts"`
					} `json:"modelTurn"`
				} `json:"serverContent"`
			}
			if json.Unmarshal(raw, &msg) != nil || msg.ServerContent == nil {
				continue
			}
			if msg.ServerContent.Interrupted {
				log.Printf("gemini: interrupted by user")
				_ = writeDevJSON(map[string]any{"type": "interrupted"})
				continue
			}
			if msg.ServerContent.TurnComplete {
				log.Printf("gemini: turnComplete (total outChunks=%d)", outChunks)
			}
			if msg.ServerContent.ModelTurn == nil {
				continue
			}
			for _, p := range msg.ServerContent.ModelTurn.Parts {
				if p.InlineData == nil || p.InlineData.Data == "" {
					continue
				}
				if !strings.HasPrefix(strings.ToLower(p.InlineData.MimeType), "audio/pcm") {
					continue
				}
				pcm24, err := base64.StdEncoding.DecodeString(p.InlineData.Data)
				if err != nil || len(pcm24) < 6 {
					continue
				}
				outPCM := pcm24
				if !hd {
					outPCM = downsample24kTo8k(pcm24)
				}
				if len(outPCM) > 0 {
					outChunks++
					if err := writeDevBinary(outPCM); err != nil {
						return
					}
				}
			}
		}
	}()

	// Device -> Gemini (8kHz PCM binary WS frames -> 16kHz PCM realtimeInput)
	var prevSample int16
	inFrames := 0
	for {
		mt, data, err := devWS.ReadMessage()
		if err != nil {
			break
		}
		if mt != websocket.BinaryMessage || len(data) < 2 {
			continue
		}
		inFrames++
		pcm16 := data
		if !hd {
			var last int16
			pcm16, last = upsample8kTo16k(data, prevSample)
			prevSample = last
		}
		b64 := base64.StdEncoding.EncodeToString(pcm16)
		inMsg := map[string]any{
			"realtimeInput": map[string]any{
				"audio": map[string]string{
					"mimeType": "audio/pcm;rate=16000",
					"data":     b64,
				},
			},
		}
		_ = gemWS.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if err := gemWS.WriteJSON(inMsg); err != nil {
			log.Printf("gemini: write audio failed (inFrames=%d): %v", inFrames, err)
			break
		}
	}
	log.Printf("gemini: device stream ended (inFrames=%d)", inFrames)
	closeDone()
	<-done
	log.Printf("gemini: Live session ended")
}

// upsample8kTo16k converts 8kHz 16-bit LE mono PCM to 16kHz via linear interpolation.
func upsample8kTo16k(in []byte, prev int16) ([]byte, int16) {
	n := len(in) / 2
	if n == 0 {
		return nil, prev
	}
	out := make([]byte, n*4)
	last := prev
	for i := 0; i < n; i++ {
		cur := int16(binary.LittleEndian.Uint16(in[i*2 : i*2+2]))
		mid := int16((int32(last) + int32(cur)) / 2)
		binary.LittleEndian.PutUint16(out[i*4:i*4+2], uint16(mid))
		binary.LittleEndian.PutUint16(out[i*4+2:i*4+4], uint16(cur))
		last = cur
	}
	return out, last
}

// downsample24kTo8k converts 24kHz 16-bit LE mono PCM to 8kHz via 3-sample averaging.
func downsample24kTo8k(in []byte) []byte {
	n := len(in) / 6 // 3 int16 samples = 6 bytes per output sample
	if n == 0 {
		return nil
	}
	out := make([]byte, n*2)
	for i := 0; i < n; i++ {
		s0 := int32(int16(binary.LittleEndian.Uint16(in[i*6 : i*6+2])))
		s1 := int32(int16(binary.LittleEndian.Uint16(in[i*6+2 : i*6+4])))
		s2 := int32(int16(binary.LittleEndian.Uint16(in[i*6+4 : i*6+6])))
		avg := int16((s0 + s1 + s2) / 3)
		binary.LittleEndian.PutUint16(out[i*2:i*2+2], uint16(avg))
	}
	return out
}
