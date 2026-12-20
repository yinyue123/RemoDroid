package a2dp

import (
	"fmt"
	"log"
	"math"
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
	aacEndpointPath    = dbus.ObjectPath("/org/f50bt/a2dp/source_aac")
	a2dpSourceUUID     = "0000110a-0000-1000-8000-00805f9b34fb"
	sbcCodecID     byte = 0x00
	aacCodecID     byte = 0x02

	// MaxRemoteVolume is the strict safety ceiling (0..100%) for any programmatic
	// or Web UI volume write to the car. Higher volumes must be set manually on the car.
	MaxRemoteVolume        = 60
	maxAVRCPVolume  uint16 = 76 // floor(60 * 127 / 100) = 76 (~59.8%)
	fallbackSoftVol        = 30 // safe default only for non-AVRCP sinks without hardware volume
)

// NormalizeQualityMode validates and normalizes user-selectable audio quality mode.
// Default is "auto" (adapts bitrate to live Bluetooth link quality).
func NormalizeQualityMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "high", "balanced", "stable":
		return strings.ToLower(strings.TrimSpace(mode))
	default:
		return "auto"
	}
}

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
	Registered      bool   `json:"registered"`
	Connected       bool   `json:"connected"`
	Transport       string `json:"transport"`
	DeviceMAC       string `json:"device_mac"`
	Codec           string `json:"codec"` // "aac" or "sbc"
	SampleRate      int    `json:"sample_rate"`
	MaxBitpool      int    `json:"max_bitpool"`
	MaxBitrate      int    `json:"max_bitrate"`
	Bitrate         int    `json:"bitrate"`       // active streaming bitrate in bps
	QualityMode     string `json:"quality_mode"`  // "auto", "high", "balanced", "stable"
	QualityTier     int    `json:"quality_tier"`  // 0=high, 1=balanced, 2=stable
	LinkQuality     int    `json:"link_quality"`  // Bluetooth HCI LQ (0..255, -1 if unavailable)
	Volume          int    `json:"volume"`
	VolumeKnown     bool   `json:"volume_known"`
	AVRCPVolume     bool   `json:"avrcp_volume"`
	MaxRemoteVolume int    `json:"max_remote_volume"`
	Streaming       bool   `json:"streaming"`
}

// Endpoint implements org.bluez.MediaEndpoint1 for A2DP Audio Source (AAC preferred, SBC fallback).
type Endpoint struct {
	mu              sync.Mutex
	conn            *dbus.Conn
	registered      bool
	transportPath   dbus.ObjectPath
	deviceMAC       string
	codec           string // "aac" or "sbc"
	sampleRate      int
	maxBitpool      int
	maxBitrate      int
	qualityMode     string // "auto", "high", "balanced", "stable"
	volume          int
	volumeKnown     bool
	avrcpVolume     bool
	streamer        *Streamer
	onConnected     func(mac string)
	onVolumeChanged func(vol int)
}

type aacEndpoint struct {
	ep *Endpoint
}

func (a *aacEndpoint) SelectConfiguration(caps []byte) ([]byte, *dbus.Error) {
	return a.ep.selectAACConfiguration(caps)
}

func (a *aacEndpoint) SetConfiguration(transport dbus.ObjectPath, properties map[string]dbus.Variant) *dbus.Error {
	return a.ep.setAACConfiguration(transport, properties)
}

func (a *aacEndpoint) ClearConfiguration(transport dbus.ObjectPath) *dbus.Error {
	return a.ep.ClearConfiguration(transport)
}

func (a *aacEndpoint) Release() *dbus.Error {
	return a.ep.Release()
}

// SetOnConnected registers a callback invoked asynchronously whenever an A2DP sink connects.
func (ep *Endpoint) SetOnConnected(fn func(mac string)) {
	ep.mu.Lock()
	ep.onConnected = fn
	ep.mu.Unlock()
}

// SetOnVolumeChanged registers a callback invoked asynchronously whenever the
// connected car/sink reports a new AVRCP volume level.
func (ep *Endpoint) SetOnVolumeChanged(fn func(vol int)) {
	ep.mu.Lock()
	ep.onVolumeChanged = fn
	ep.mu.Unlock()
}

// NewEndpoint connects to the system D-Bus and registers BlueZ A2DP Source endpoints (AAC + SBC).
func NewEndpoint() *Endpoint {
	ep := &Endpoint{
		codec:       "sbc",
		sampleRate:  48000,
		maxBitpool:  53,
		maxBitrate:  256000,
		qualityMode: "auto",
		volume:      0,
	}
	ep.streamer = NewStreamer(ep)
	go ep.registerLoop()
	return ep
}

// SetQualityMode sets the audio quality policy ("auto", "high", "balanced", "stable").
func (ep *Endpoint) SetQualityMode(mode string) string {
	norm := NormalizeQualityMode(mode)
	ep.mu.Lock()
	ep.qualityMode = norm
	ep.mu.Unlock()
	log.Printf("a2dp: quality mode set to %s", norm)
	return norm
}

// QualityMode returns the current audio quality policy.
func (ep *Endpoint) QualityMode() string {
	ep.mu.Lock()
	defer ep.mu.Unlock()
	if ep.qualityMode == "" {
		return "auto"
	}
	return ep.qualityMode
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
		if err := conn.Export(&aacEndpoint{ep: ep}, aacEndpointPath, "org.bluez.MediaEndpoint1"); err != nil {
			return fmt.Errorf("export AAC MediaEndpoint1: %w", err)
		}
		if err := conn.Export(introspect.Introspectable(endpointIntrospectXML), aacEndpointPath, "org.freedesktop.DBus.Introspectable"); err != nil {
			return fmt.Errorf("export AAC Introspectable: %w", err)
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

	obj := conn.Object(bluezService, adapterPath)

	// Register AAC Source endpoint FIRST so sinks supporting MPEG-2,4 AAC (e.g. Tesla Model Y sep2)
	// automatically negotiate 48 kHz AAC (libfdk_aac up to 256 kbps), while SBC-only sinks fall back to SBC.
	// Octet 0: 0xC0 (MPEG-2 AAC LC + MPEG-4 AAC LC)
	// Octet 1: 0x01 (44.1 kHz)
	// Octet 2: 0x84 (48 kHz + Stereo 2ch)
	// Octet 3-5: 0x83 0xE8 0x00 (VBR=1 + max bitrate 256000 bps = 0x03E800)
	aacCaps := []byte{0xC0, 0x01, 0x84, 0x83, 0xE8, 0x00}
	aacProps := map[string]dbus.Variant{
		"UUID":         dbus.MakeVariant(a2dpSourceUUID),
		"Codec":        dbus.MakeVariant(aacCodecID),
		"Capabilities": dbus.MakeVariant(aacCaps),
	}
	if call := obj.Call("org.bluez.Media1.RegisterEndpoint", 0, aacEndpointPath, aacProps); call.Err != nil {
		if !strings.Contains(call.Err.Error(), "AlreadyExists") {
			log.Printf("a2dp: RegisterEndpoint AAC warning: %v", call.Err)
		}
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
	log.Printf("a2dp: registered BlueZ A2DP Source endpoints: AAC (%s) + SBC (%s)", aacEndpointPath, endpointPath)
	go ep.syncExistingTransportVolume()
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
	_ = conn.AddMatchSignal(
		dbus.WithMatchInterface("org.freedesktop.DBus.Properties"),
		dbus.WithMatchMember("PropertiesChanged"),
		dbus.WithMatchArg(0, "org.bluez.MediaTransport1"),
	)
	ch := make(chan *dbus.Signal, 32)
	conn.Signal(ch)
	defer conn.RemoveSignal(ch)

	for sig := range ch {
		switch sig.Name {
		case "org.freedesktop.DBus.NameOwnerChanged":
			if len(sig.Body) >= 3 {
				newOwner, _ := sig.Body[2].(string)
				if newOwner != "" {
					log.Printf("a2dp: BlueZ restarted, re-registering A2DP endpoint")
					ep.mu.Lock()
					ep.registered = false
					ep.transportPath = ""
					ep.deviceMAC = ""
					ep.volumeKnown = false
					ep.avrcpVolume = false
					ep.mu.Unlock()
					return
				}
			}
		case "org.freedesktop.DBus.Properties.PropertiesChanged":
			if len(sig.Body) < 2 {
				continue
			}
			iface, _ := sig.Body[0].(string)
			if iface != "org.bluez.MediaTransport1" {
				continue
			}
			changed, ok := sig.Body[1].(map[string]dbus.Variant)
			if !ok {
				continue
			}
			v, hasVol := changed["Volume"]
			if !hasVol {
				continue
			}
			btVol, ok := parseDBusUint16(v.Value())
			if !ok {
				continue
			}
			ep.mu.Lock()
			activePath := ep.transportPath
			ep.mu.Unlock()
			if activePath != "" && sig.Path != activePath {
				continue
			}
			ep.applyCarAVRCPVolume(btVol, "signal")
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
	ep.codec = "sbc"
	ep.sampleRate = sampleRate
	ep.maxBitpool = maxBitpool
	ep.volumeKnown = false
	ep.avrcpVolume = false
	onConn := ep.onConnected
	ep.mu.Unlock()

	if v, ok := properties["Volume"]; ok {
		if btVol, ok := parseDBusUint16(v.Value()); ok {
			ep.applyCarAVRCPVolume(btVol, "SetConfiguration")
		}
	}

	log.Printf("a2dp: SetConfiguration (SBC) transport=%s device=%s cfg=%s rate=%d maxBitpool=%d", transport, devMAC, cfgHex, sampleRate, maxBitpool)
	go ep.syncVolumeFromTransport(transport)
	go optimizeBTRadio(true)
	if onConn != nil {
		go onConn(devMAC)
	}
	return nil
}

// selectAACConfiguration negotiates A2DP MPEG-2,4 AAC parameters with an AAC-capable sink (e.g. Tesla sep2).
func (ep *Endpoint) selectAACConfiguration(caps []byte) ([]byte, *dbus.Error) {
	if len(caps) < 6 {
		return nil, dbus.NewError("org.bluez.Error.InvalidArguments", []any{"AAC capabilities too short"})
	}
	var b0 byte
	switch {
	case caps[0]&0x80 != 0: // MPEG-2 AAC LC (standard A2DP AAC)
		b0 = 0x80
	case caps[0]&0x40 != 0: // MPEG-4 AAC LC
		b0 = 0x40
	default:
		return nil, dbus.NewError("org.bluez.Error.InvalidArguments", []any{"unsupported AAC object type"})
	}

	var b1, b2 byte
	switch {
	case caps[2]&0x80 != 0: // 48 kHz preferred (native YouTube Opus rate)
		b2 |= 0x80
	case caps[1]&0x01 != 0: // 44.1 kHz
		b1 |= 0x01
	default:
		return nil, dbus.NewError("org.bluez.Error.InvalidArguments", []any{"unsupported AAC sample rate"})
	}

	if caps[2]&0x04 != 0 { // Stereo (2 channels)
		b2 |= 0x04
	} else if caps[2]&0x08 != 0 { // Mono fallback
		b2 |= 0x08
	} else {
		return nil, dbus.NewError("org.bluez.Error.InvalidArguments", []any{"unsupported AAC channel mode"})
	}

	sinkBitrate := (int(caps[3]&0x7F) << 16) | (int(caps[4]) << 8) | int(caps[5])
	bitrate := 256000
	if sinkBitrate > 0 && sinkBitrate < bitrate {
		bitrate = sinkBitrate
	}
	b3 := byte((bitrate >> 16) & 0x7F)
	if caps[3]&0x80 != 0 { // VBR supported
		b3 |= 0x80
	}
	b4 := byte((bitrate >> 8) & 0xFF)
	b5 := byte(bitrate & 0xFF)

	selected := []byte{b0, b1, b2, b3, b4, b5}
	log.Printf("a2dp: SelectConfiguration (AAC) caps=%x -> selected=%x (bitrate=%d)", caps, selected, bitrate)
	return selected, nil
}

// setAACConfiguration is called by BlueZ when an A2DP AAC transport is established.
func (ep *Endpoint) setAACConfiguration(transport dbus.ObjectPath, properties map[string]dbus.Variant) *dbus.Error {
	sampleRate := 48000
	maxBitrate := 256000
	var cfgHex string
	if v, ok := properties["Configuration"]; ok {
		if cfg, ok := v.Value().([]byte); ok && len(cfg) >= 6 {
			cfgHex = fmt.Sprintf("%x", cfg)
			if cfg[2]&0x80 != 0 {
				sampleRate = 48000
			} else if cfg[1]&0x01 != 0 {
				sampleRate = 44100
			}
			if br := (int(cfg[3]&0x7F) << 16) | (int(cfg[4]) << 8) | int(cfg[5]); br > 0 {
				maxBitrate = br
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
	ep.codec = "aac"
	ep.sampleRate = sampleRate
	ep.maxBitrate = maxBitrate
	ep.volumeKnown = false
	ep.avrcpVolume = false
	onConn := ep.onConnected
	ep.mu.Unlock()

	if v, ok := properties["Volume"]; ok {
		if btVol, ok := parseDBusUint16(v.Value()); ok {
			ep.applyCarAVRCPVolume(btVol, "SetConfiguration")
		}
	}

	log.Printf("a2dp: SetConfiguration (AAC) transport=%s device=%s cfg=%s rate=%d maxBitrate=%d", transport, devMAC, cfgHex, sampleRate, maxBitrate)
	go ep.syncVolumeFromTransport(transport)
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
		ep.volumeKnown = false
		ep.avrcpVolume = false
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
	ep.volumeKnown = false
	ep.avrcpVolume = false
	ep.mu.Unlock()
	return nil
}

// Status returns the current A2DP status for the HTTP/LuCI API.
func (ep *Endpoint) Status() Status {
	ep.mu.Lock()
	reg := ep.registered
	tPath := ep.transportPath
	mac := ep.deviceMAC
	codec := ep.codec
	sr := ep.sampleRate
	maxBP := ep.maxBitpool
	maxBR := ep.maxBitrate
	qMode := ep.qualityMode
	vol := ep.volume
	volKnown := ep.volumeKnown
	avrcpVol := ep.avrcpVolume
	ep.mu.Unlock()

	if codec == "" {
		codec = "sbc"
	}
	if qMode == "" {
		qMode = "auto"
	}
	curBR, curTier, curLQ := ep.streamer.ActiveAudioSpec()
	return Status{
		Registered:      reg,
		Connected:       tPath != "",
		Transport:       string(tPath),
		DeviceMAC:       mac,
		Codec:           codec,
		SampleRate:      sr,
		MaxBitpool:      maxBP,
		MaxBitrate:      maxBR,
		Bitrate:         curBR,
		QualityMode:     qMode,
		QualityTier:     curTier,
		LinkQuality:     curLQ,
		Volume:          vol,
		VolumeKnown:     volKnown,
		AVRCPVolume:     avrcpVol,
		MaxRemoteVolume: MaxRemoteVolume,
		Streaming:       ep.streamer.IsStreaming(),
	}
}

// SetVolume updates the playback volume via AVRCP (strictly capped at MaxRemoteVolume=60%).
// Volumes above MaxRemoteVolume can only be adjusted manually on the car itself.
func (ep *Endpoint) SetVolume(vol int) {
	if vol < 0 {
		vol = 0
	}
	if vol > MaxRemoteVolume {
		log.Printf("a2dp: SetVolume(%d) clamped to safety cap %d%%", vol, MaxRemoteVolume)
		vol = MaxRemoteVolume
	}
	btVol := percentToBTVol(vol)
	if btVol > maxAVRCPVolume {
		btVol = maxAVRCPVolume
	}

	ep.mu.Lock()
	conn := ep.conn
	tPath := ep.transportPath
	hasAVRCP := ep.avrcpVolume
	ep.mu.Unlock()

	if conn != nil && tPath != "" {
		obj := conn.Object(bluezService, tPath)
		if err := obj.SetProperty("org.bluez.MediaTransport1.Volume", dbus.MakeVariant(btVol)); err != nil {
			log.Printf("a2dp: set AVRCP volume %d%% (bt=%d/127) on %s failed: %v", vol, btVol, tPath, err)
			if !hasAVRCP {
				ep.mu.Lock()
				ep.volume = vol
				ep.volumeKnown = true
				ep.mu.Unlock()
			}
			return
		}
		syncedPct := btVolToPercent(btVol)
		ep.mu.Lock()
		ep.volume = syncedPct
		ep.volumeKnown = true
		ep.avrcpVolume = true
		ep.mu.Unlock()
		log.Printf("a2dp: set AVRCP volume -> %d%% (bt=%d/127) on %s ok", syncedPct, btVol, tPath)
		return
	}

	// No active transport: never push anything to car; only keep safe fallback for non-AVRCP use.
	log.Printf("a2dp: SetVolume(%d) ignored for AVRCP (no active transport)", vol)
}

func (ep *Endpoint) applyCarAVRCPVolume(btVol uint16, source string) {
	pct := btVolToPercent(btVol)
	ep.mu.Lock()
	prev := ep.volume
	wasKnown := ep.volumeKnown
	ep.volume = pct
	ep.volumeKnown = true
	ep.avrcpVolume = true
	cb := ep.onVolumeChanged
	ep.mu.Unlock()

	if !wasKnown || prev != pct {
		log.Printf("a2dp: synced car AVRCP volume (%s) -> %d%% (bt=%d/127)", source, pct, btVol)
		if cb != nil {
			go cb(pct)
		}
	}
}

func (ep *Endpoint) readTransportVolume(tPath dbus.ObjectPath) (uint16, bool) {
	ep.mu.Lock()
	conn := ep.conn
	ep.mu.Unlock()
	if conn == nil || tPath == "" {
		return 0, false
	}
	v, err := conn.Object(bluezService, tPath).GetProperty("org.bluez.MediaTransport1.Volume")
	if err != nil {
		return 0, false
	}
	return parseDBusUint16(v.Value())
}

// syncVolumeFromTransport pulls the car's current AVRCP volume after connect without writing anything back.
func (ep *Endpoint) syncVolumeFromTransport(transport dbus.ObjectPath) {
	delays := []time.Duration{0, 600 * time.Millisecond, 1500 * time.Millisecond, 3500 * time.Millisecond}
	for _, d := range delays {
		if d > 0 {
			time.Sleep(d)
		}
		ep.mu.Lock()
		cur := ep.transportPath
		ep.mu.Unlock()
		if cur != transport {
			return
		}
		if btVol, ok := ep.readTransportVolume(transport); ok {
			ep.applyCarAVRCPVolume(btVol, "pull")
			// Do one more check after initial connect if this was the immediate 0ms read,
			// since AVRCP sometimes finishes syncing the car's actual volume shortly after A2DP.
			if d > 0 {
				return
			}
		}
	}
}

// syncExistingTransportVolume checks BlueZ on startup for any already-connected A2DP Source transport
// and pulls the car's volume into F50/Web UI (read-only; never writes volume to the car).
func (ep *Endpoint) syncExistingTransportVolume() {
	ep.mu.Lock()
	conn := ep.conn
	ep.mu.Unlock()
	if conn == nil {
		return
	}
	var objs map[dbus.ObjectPath]map[string]map[string]dbus.Variant
	if err := conn.Object(bluezService, "/").Call("org.freedesktop.DBus.ObjectManager.GetManagedObjects", 0).Store(&objs); err != nil {
		return
	}
	for path, ifaces := range objs {
		mt, ok := ifaces["org.bluez.MediaTransport1"]
		if !ok {
			continue
		}
		if uv, ok := mt["UUID"]; ok {
			if u, _ := uv.Value().(string); !strings.EqualFold(u, a2dpSourceUUID) {
				continue
			}
		}
		if vv, ok := mt["Volume"]; ok {
			if btVol, ok := parseDBusUint16(vv.Value()); ok {
				ep.mu.Lock()
				if ep.transportPath == "" || ep.transportPath == path {
					ep.mu.Unlock()
					ep.applyCarAVRCPVolume(btVol, "startup")
					return
				}
				ep.mu.Unlock()
			}
		}
	}
}

func btVolToPercent(bt uint16) int {
	if bt > 127 {
		bt = 127
	}
	return int(math.Round(float64(bt) * 100.0 / 127.0))
}

func percentToBTVol(pct int) uint16 {
	if pct < 0 {
		pct = 0
	}
	if pct > MaxRemoteVolume {
		pct = MaxRemoteVolume
	}
	bt := uint16(math.Round(float64(pct) * 127.0 / 100.0))
	if bt > maxAVRCPVolume {
		bt = maxAVRCPVolume
	}
	return bt
}

func parseDBusUint16(v any) (uint16, bool) {
	switch n := v.(type) {
	case uint16:
		return n, true
	case uint32:
		if n <= 0xffff {
			return uint16(n), true
		}
	case int32:
		if n >= 0 && n <= 0xffff {
			return uint16(n), true
		}
	case uint8:
		return uint16(n), true
	}
	return 0, false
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

// LoadState returns the current HTTP stream's download/buffering progress and speed.
func (ep *Endpoint) LoadState() StreamLoad {
	return ep.streamer.LoadState()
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

func (ep *Endpoint) transportInfo() (*dbus.Conn, dbus.ObjectPath, string, int, int, int, int, error) {
	ep.mu.Lock()
	defer ep.mu.Unlock()
	if ep.conn == nil || ep.transportPath == "" {
		return nil, "", "", 0, 0, 0, 0, fmt.Errorf("no A2DP audio device connected")
	}
	codec := ep.codec
	if codec == "" {
		codec = "sbc"
	}
	return ep.conn, ep.transportPath, codec, ep.sampleRate, ep.maxBitpool, ep.maxBitrate, ep.volume, nil
}

// streamVolumeGain returns the PCM gain for ffmpeg:
//   - When AVRCP hardware volume is active (e.g. Tesla), keep clean unity*musicHeadroom
//     so audio is never double-attenuated while the car amp controls volume.
//   - For legacy sinks without AVRCP volume, scale PCM using the safe software volume (<= MaxRemoteVolume).
func (ep *Endpoint) streamVolumeGain(baseScale float64) float64 {
	ep.mu.Lock()
	avrcp := ep.avrcpVolume
	vol := ep.volume
	known := ep.volumeKnown
	ep.mu.Unlock()

	if avrcp {
		return baseScale
	}
	if !known {
		vol = fallbackSoftVol
	}
	if vol < 0 {
		vol = 0
	}
	if vol > MaxRemoteVolume {
		vol = MaxRemoteVolume
	}
	return float64(vol) / 100.0 * baseScale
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
