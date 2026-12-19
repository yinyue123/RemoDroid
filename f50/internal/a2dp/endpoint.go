package a2dp

import (
	"fmt"
	"log"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/introspect"
)

const (
	bluezService       = "org.bluez"
	adapterPath        = dbus.ObjectPath("/org/bluez/hci0")
	endpointPath       = dbus.ObjectPath("/org/f50bt/a2dp/source")
	a2dpSourceUUID     = "0000110a-0000-1000-8000-00805f9b34fb"
	sbcCodecID     byte = 0x00
)

const endpointIntrospectXML = `
<node>
  <interface name="org.bluez.MediaEndpoint1">
    <method name="SetConfiguration">
      <arg name="transport" type="o" direction="in"/>
      <arg name="properties" type="a{sv}" direction="in"/>
    </method>
    <method name="SelectConfiguration">
      <arg name="capabilities" type="ay" direction="in"/>
      <arg name="configuration" type="ay" direction="out"/>
    </method>
    <method name="ClearConfiguration">
      <arg name="transport" type="o" direction="in"/>
    </method>
    <method name="Release"/>
  </interface>
  ` + introspect.IntrospectDataString + `
</node>`

// Status describes the current BlueZ A2DP Audio Source state.
type Status struct {
	Registered  bool   `json:"registered"`
	Connected   bool   `json:"connected"`
	Transport   string `json:"transport"`
	DeviceMAC   string `json:"device_mac"`
	SampleRate  int    `json:"sample_rate"`
	MaxBitpool  int    `json:"max_bitpool"`
	Volume      int    `json:"volume"`
	Streaming   bool   `json:"streaming"`
}

// Endpoint implements org.bluez.MediaEndpoint1 for A2DP SBC Audio Source.
type Endpoint struct {
	mu            sync.Mutex
	conn          *dbus.Conn
	registered    bool
	transportPath dbus.ObjectPath
	deviceMAC     string
	sampleRate    int
	maxBitpool    int
	volume        int
	streamer      *Streamer
	onConnected   func(mac string)
}

// SetOnConnected registers a callback invoked asynchronously whenever an A2DP sink connects.
func (ep *Endpoint) SetOnConnected(fn func(mac string)) {
	ep.mu.Lock()
	ep.onConnected = fn
	ep.mu.Unlock()
}

// NewEndpoint connects to the system D-Bus and registers the BlueZ A2DP Source endpoint.
func NewEndpoint() *Endpoint {
	ep := &Endpoint{
		sampleRate: 44100,
		maxBitpool: 53,
		volume:     80,
	}
	ep.streamer = NewStreamer(ep)
	go ep.registerLoop()
	return ep
}

func (ep *Endpoint) registerLoop() {
	for {
		if err := ep.tryRegister(); err != nil {
			log.Printf("a2dp: endpoint registration pending: %v", err)
			time.Sleep(3 * time.Second)
			continue
		}
		// Keep watching D-Bus; re-register if BlueZ restarts.
		ep.watchBlueZRestart()
		time.Sleep(2 * time.Second)
	}
}

func (ep *Endpoint) tryRegister() error {
	ep.mu.Lock()
	conn := ep.conn
	ep.mu.Unlock()

	if conn == nil {
		var err error
		conn, err = dbus.SystemBus()
		if err != nil {
			return fmt.Errorf("connect system dbus: %w", err)
		}
		if err := conn.Export(ep, endpointPath, "org.bluez.MediaEndpoint1"); err != nil {
			return fmt.Errorf("export MediaEndpoint1: %w", err)
		}
		if err := conn.Export(introspect.Introspectable(endpointIntrospectXML), endpointPath, "org.freedesktop.DBus.Introspectable"); err != nil {
			return fmt.Errorf("export Introspectable: %w", err)
		}
		ep.mu.Lock()
		ep.conn = conn
		ep.mu.Unlock()
	}

	// SBC capabilities matching what FFmpeg's sbcenc produces at 180-420 kbps:
	// 48/44.1 kHz, Stereo, 16 blocks, 8 subbands, Loudness allocation, bitpool 2..53.
	// Advertising exact capabilities ensures both Source- and Sink-initiated AVDTP
	// negotiation match the encoded SBC stream.
	caps := []byte{0x32, 0x15, 0x02, 0x35}
	props := map[string]dbus.Variant{
		"UUID":         dbus.MakeVariant(a2dpSourceUUID),
		"Codec":        dbus.MakeVariant(sbcCodecID),
		"Capabilities": dbus.MakeVariant(caps),
	}

	obj := conn.Object(bluezService, adapterPath)
	call := obj.Call("org.bluez.Media1.RegisterEndpoint", 0, endpointPath, props)
	if call.Err != nil {
		// If already registered, treat as success.
		if !strings.Contains(call.Err.Error(), "AlreadyExists") {
			return fmt.Errorf("RegisterEndpoint: %w", call.Err)
		}
	}

	ep.mu.Lock()
	ep.registered = true
	ep.mu.Unlock()
	log.Printf("a2dp: registered BlueZ A2DP Source (SBC) endpoint at %s", endpointPath)
	return nil
}

func (ep *Endpoint) watchBlueZRestart() {
	ep.mu.Lock()
	conn := ep.conn
	ep.mu.Unlock()
	if conn == nil {
		return
	}
	_ = conn.AddMatchSignal(
		dbus.WithMatchInterface("org.freedesktop.DBus"),
		dbus.WithMatchMember("NameOwnerChanged"),
		dbus.WithMatchArg(0, bluezService),
	)
	ch := make(chan *dbus.Signal, 8)
	conn.Signal(ch)
	defer conn.RemoveSignal(ch)

	for sig := range ch {
		if sig.Name == "org.freedesktop.DBus.NameOwnerChanged" && len(sig.Body) >= 3 {
			newOwner, _ := sig.Body[2].(string)
			if newOwner != "" {
				log.Printf("a2dp: BlueZ restarted, re-registering A2DP endpoint")
				ep.mu.Lock()
				ep.registered = false
				ep.transportPath = ""
				ep.deviceMAC = ""
				ep.mu.Unlock()
				return
			}
		}
	}
}

// SelectConfiguration is called by BlueZ to negotiate SBC parameters with the sink (e.g. Tesla).
func (ep *Endpoint) SelectConfiguration(caps []byte) ([]byte, *dbus.Error) {
	if len(caps) < 4 {
		return nil, dbus.NewError("org.bluez.Error.InvalidArguments", []any{"capabilities too short"})
	}

	// Byte 0: frequency (upper 4 bits) + channel mode (lower 4 bits).
	// Prefer 48 kHz (native YouTube Opus rate, avoids 48k->44.1k resampling) and
	// Stereo (matches FFmpeg sbcenc's SBC_MODE_STEREO at 180-420 kbps).
	var b0 byte
	switch {
	case caps[0]&0x10 != 0: // 48 kHz
		b0 |= 0x10
	case caps[0]&0x20 != 0: // 44.1 kHz
		b0 |= 0x20
	case caps[0]&0x40 != 0: // 32 kHz
		b0 |= 0x40
	case caps[0]&0x80 != 0: // 16 kHz
		b0 |= 0x80
	default:
		b0 |= 0x20
	}

	switch {
	case caps[0]&0x02 != 0: // Stereo
		b0 |= 0x02
	case caps[0]&0x01 != 0: // Joint Stereo
		b0 |= 0x01
	case caps[0]&0x04 != 0: // Dual Channel
		b0 |= 0x04
	default: // Mono
		b0 |= 0x08
	}

	// Byte 1: block length (upper 4) + subbands (bits 2-3) + allocation (bits 0-1)
	var b1 byte
	switch {
	case caps[1]&0x10 != 0: // 16 blocks
		b1 |= 0x10
	case caps[1]&0x20 != 0: // 12 blocks
		b1 |= 0x20
	case caps[1]&0x40 != 0: // 8 blocks
		b1 |= 0x40
	default:
		b1 |= 0x80
	}

	if caps[1]&0x04 != 0 { // 8 subbands
		b1 |= 0x04
	} else {
		b1 |= 0x08
	}

	if caps[1]&0x01 != 0 { // Loudness
		b1 |= 0x01
	} else {
		b1 |= 0x02
	}

	minBP := caps[2]
	if minBP < 2 {
		minBP = 2
	}
	maxBP := caps[3]
	if maxBP > 53 {
		maxBP = 53
	}
	if maxBP < minBP {
		maxBP = minBP
	}

	selected := []byte{b0, b1, minBP, maxBP}
	log.Printf("a2dp: SelectConfiguration caps=%x -> selected=%x", caps, selected)
	return selected, nil
}

// SetConfiguration is called by BlueZ when an A2DP sink connects and establishes a transport.
func (ep *Endpoint) SetConfiguration(transport dbus.ObjectPath, properties map[string]dbus.Variant) *dbus.Error {
	sampleRate := 44100
	maxBitpool := 53
	var cfgHex string
	if v, ok := properties["Configuration"]; ok {
		if cfg, ok := v.Value().([]byte); ok && len(cfg) >= 4 {
			cfgHex = fmt.Sprintf("%x", cfg)
			switch {
			case cfg[0]&0x10 != 0:
				sampleRate = 48000
			case cfg[0]&0x20 != 0:
				sampleRate = 44100
			case cfg[0]&0x40 != 0:
				sampleRate = 32000
			case cfg[0]&0x80 != 0:
				sampleRate = 16000
			}
			if cfg[3] >= 2 {
				maxBitpool = int(cfg[3])
			}
		}
	}

	devMAC := extractMACFromPath(string(transport))
	if v, ok := properties["Device"]; ok {
		if devPath, ok := v.Value().(dbus.ObjectPath); ok {
			if m := extractMACFromPath(string(devPath)); m != "" {
				devMAC = m
			}
		}
	}

	ep.mu.Lock()
	ep.transportPath = transport
	ep.deviceMAC = devMAC
	ep.sampleRate = sampleRate
	ep.maxBitpool = maxBitpool
	onConn := ep.onConnected
	ep.mu.Unlock()

	log.Printf("a2dp: SetConfiguration transport=%s device=%s cfg=%s rate=%d maxBitpool=%d", transport, devMAC, cfgHex, sampleRate, maxBitpool)
	go optimizeBTRadio(true)
	if onConn != nil {
		go onConn(devMAC)
	}
	return nil
}

// ClearConfiguration is called by BlueZ when the A2DP transport is closed.
func (ep *Endpoint) ClearConfiguration(transport dbus.ObjectPath) *dbus.Error {
	log.Printf("a2dp: ClearConfiguration transport=%s", transport)
	ep.streamer.Stop()

	ep.mu.Lock()
	if ep.transportPath == transport {
		ep.transportPath = ""
		ep.deviceMAC = ""
	}
	ep.mu.Unlock()
	go optimizeBTRadio(false)
	return nil
}

// Release is called by BlueZ when the endpoint is unregistered.
func (ep *Endpoint) Release() *dbus.Error {
	log.Printf("a2dp: Release called")
	ep.streamer.Stop()
	ep.mu.Lock()
	ep.registered = false
	ep.transportPath = ""
	ep.deviceMAC = ""
	ep.mu.Unlock()
	return nil
}

// Status returns the current A2DP status for the HTTP/LuCI API.
func (ep *Endpoint) Status() Status {
	ep.mu.Lock()
	defer ep.mu.Unlock()
	return Status{
		Registered: ep.registered,
		Connected:  ep.transportPath != "",
		Transport:  string(ep.transportPath),
		DeviceMAC:  ep.deviceMAC,
		SampleRate: ep.sampleRate,
		MaxBitpool: ep.maxBitpool,
		Volume:     ep.volume,
		Streaming:  ep.streamer.IsStreaming(),
	}
}

// SetVolume updates the playback volume (0..100) and pushes AVRCP volume if supported.
func (ep *Endpoint) SetVolume(vol int) {
	if vol < 0 {
		vol = 0
	}
	if vol > 100 {
		vol = 100
	}
	ep.mu.Lock()
	ep.volume = vol
	conn := ep.conn
	tPath := ep.transportPath
	ep.mu.Unlock()

	// Also attempt to set BlueZ MediaTransport1.Volume (0..127) if supported by the sink.
	if conn != nil && tPath != "" {
		btVol := uint16(vol * 127 / 100)
		obj := conn.Object(bluezService, tPath)
		_ = obj.SetProperty("org.bluez.MediaTransport1.Volume", dbus.MakeVariant(btVol))
	}
}

// PlayTestChime streams a short 3-tone chime to the connected A2DP sink.
func (ep *Endpoint) PlayTestChime() error {
	return ep.streamer.PlayTestChime()
}

// PlayTone plays a short notification tone ("hotspot", "cellular", "error") if A2DP is connected.
func (ep *Endpoint) PlayTone(kind string) {
	if err := ep.streamer.PlayTone(kind); err != nil {
		log.Printf("a2dp: PlayTone(%s) skipped: %v", kind, err)
	}
}

// PlayHTTPStream streams an authenticated HTTP/HTTPS audio stream over A2DP.
func (ep *Endpoint) PlayHTTPStream(streamURL, bearerToken string) (bool, error) {
	return ep.streamer.PlayHTTPStream(streamURL, bearerToken)
}

// ElapsedSec returns elapsed seconds of the current stream.
func (ep *Endpoint) ElapsedSec() int {
	return ep.streamer.ElapsedSec()
}

// PlaybackSeq returns a monotonic counter incremented whenever a new track emits its first A2DP packet.
func (ep *Endpoint) PlaybackSeq() uint64 {
	return ep.streamer.PlaybackSeq()
}

// WaitNextPlaybackStart waits until a new track actually starts outputting audio to Bluetooth.
func (ep *Endpoint) WaitNextPlaybackStart(prevSeq uint64, timeout time.Duration) bool {
	return ep.streamer.WaitNextPlaybackStart(prevSeq, timeout)
}

// Stop stops any active audio stream.
func (ep *Endpoint) Stop() {
	ep.streamer.Stop()
}

func (ep *Endpoint) transportInfo() (*dbus.Conn, dbus.ObjectPath, int, int, int, error) {
	ep.mu.Lock()
	defer ep.mu.Unlock()
	if ep.conn == nil || ep.transportPath == "" {
		return nil, "", 0, 0, 0, fmt.Errorf("no A2DP audio device connected")
	}
	return ep.conn, ep.transportPath, ep.sampleRate, ep.maxBitpool, ep.volume, nil
}

func (ep *Endpoint) deviceMACAddr() string {
	ep.mu.Lock()
	defer ep.mu.Unlock()
	return ep.deviceMAC
}

// optimizeBTRadio reduces 2.4 GHz radio overhead while A2DP is connected:
// disables continuous Inquiry Scan (ISCAN) and ACL SNIFF low-power intervals.
func optimizeBTRadio(connected bool) {
	if connected {
		_ = exec.Command("hciconfig", "hci0", "pscan").Run()
		_ = exec.Command("hciconfig", "hci0", "lp", "rswitch").Run()
	} else {
		_ = exec.Command("hciconfig", "hci0", "piscan").Run()
	}
}

func extractMACFromPath(p string) string {
	idx := strings.Index(p, "dev_")
	if idx < 0 || len(p) < idx+4+17 {
		return ""
	}
	return strings.ReplaceAll(strings.ToUpper(p[idx+4:idx+4+17]), "_", ":")
}
