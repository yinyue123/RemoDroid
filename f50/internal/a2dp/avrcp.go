package a2dp

import (
	"fmt"
	"log"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/introspect"
)

const (
	playerPath   = dbus.ObjectPath("/org/f50bt/player")
	mprisIface   = "org.mpris.MediaPlayer2.Player"
	propsIface   = "org.freedesktop.DBus.Properties"
	mprisRoot    = "org.mpris.MediaPlayer2"
)

var nonAlnumRe = regexp.MustCompile(`[^A-Za-z0-9_]`)

const playerIntrospectXML = `
<node>
  <interface name="org.mpris.MediaPlayer2">
    <property name="CanQuit" type="b" access="read"/>
    <property name="CanRaise" type="b" access="read"/>
    <property name="Identity" type="s" access="read"/>
  </interface>
  <interface name="org.mpris.MediaPlayer2.Player">
    <method name="Play"/>
    <method name="Pause"/>
    <method name="PlayPause"/>
    <method name="Stop"/>
    <method name="Next"/>
    <method name="Previous"/>
    <property name="PlaybackStatus" type="s" access="read"/>
    <property name="LoopStatus" type="s" access="readwrite"/>
    <property name="Rate" type="d" access="readwrite"/>
    <property name="Shuffle" type="b" access="readwrite"/>
    <property name="Metadata" type="a{sv}" access="read"/>
    <property name="Volume" type="d" access="readwrite"/>
    <property name="Position" type="x" access="read"/>
    <property name="MinimumRate" type="d" access="read"/>
    <property name="MaximumRate" type="d" access="read"/>
    <property name="CanGoNext" type="b" access="read"/>
    <property name="CanGoPrevious" type="b" access="read"/>
    <property name="CanPlay" type="b" access="read"/>
    <property name="CanPause" type="b" access="read"/>
    <property name="CanSeek" type="b" access="read"/>
    <property name="CanControl" type="b" access="read"/>
  </interface>
  <interface name="org.freedesktop.DBus.Properties">
    <method name="Get">
      <arg name="interface" type="s" direction="in"/>
      <arg name="property" type="s" direction="in"/>
      <arg name="value" type="v" direction="out"/>
    </method>
    <method name="GetAll">
      <arg name="interface" type="s" direction="in"/>
      <arg name="properties" type="a{sv}" direction="out"/>
    </method>
    <method name="Set">
      <arg name="interface" type="s" direction="in"/>
      <arg name="property" type="s" direction="in"/>
      <arg name="value" type="v" direction="in"/>
    </method>
    <signal name="PropertiesChanged">
      <arg name="interface" type="s"/>
      <arg name="changed_properties" type="a{sv}"/>
      <arg name="invalidated_properties" type="as"/>
    </signal>
  </interface>
  ` + introspect.IntrospectDataString + `
</node>`

// TrackMetadata holds current song info pushed to the car head unit via BlueZ AVRCP.
type TrackMetadata struct {
	TrackID     string
	Title       string
	Artist      string
	Album       string
	DurationSec int
}

// AVRCPPlayer registers an MPRIS2 player with BlueZ org.bluez.Media1.RegisterPlayer
// so the car screen shows song title/artist/album/progress and steering-wheel buttons work.
type AVRCPPlayer struct {
	mu         sync.Mutex
	conn       *dbus.Conn
	registered bool
	status     string // "Playing", "Paused", "Stopped"
	track      TrackMetadata
	posSec     int
	volume     float64
	onControl  func(action string) // "play", "pause", "next", "prev", "stop"
}

func NewAVRCPPlayer(onControl func(action string)) *AVRCPPlayer {
	p := &AVRCPPlayer{
		status:    "Stopped",
		volume:    0.8,
		onControl: onControl,
	}
	go p.registerLoop()
	return p
}

func (p *AVRCPPlayer) registerLoop() {
	for {
		if err := p.tryRegister(); err != nil {
			log.Printf("avrcp: player registration pending: %v", err)
			time.Sleep(3 * time.Second)
			continue
		}
		p.watchBlueZRestart()
		time.Sleep(2 * time.Second)
	}
}

func (p *AVRCPPlayer) tryRegister() error {
	p.mu.Lock()
	conn := p.conn
	p.mu.Unlock()

	if conn == nil {
		var err error
		conn, err = dbus.SystemBus()
		if err != nil {
			return fmt.Errorf("connect system dbus: %w", err)
		}
		if err := conn.Export(p, playerPath, mprisIface); err != nil {
			return fmt.Errorf("export MPRIS2 Player: %w", err)
		}
		if err := conn.Export(p, playerPath, propsIface); err != nil {
			return fmt.Errorf("export Properties: %w", err)
		}
		if err := conn.Export(introspect.Introspectable(playerIntrospectXML), playerPath, "org.freedesktop.DBus.Introspectable"); err != nil {
			return fmt.Errorf("export Introspectable: %w", err)
		}
		p.mu.Lock()
		p.conn = conn
		p.mu.Unlock()
	}

	props := p.buildPlayerProps()
	obj := conn.Object(bluezService, adapterPath)
	call := obj.Call("org.bluez.Media1.RegisterPlayer", 0, playerPath, props)
	if call.Err != nil {
		if !strings.Contains(call.Err.Error(), "AlreadyExists") {
			return fmt.Errorf("RegisterPlayer: %w", call.Err)
		}
	}

	p.mu.Lock()
	p.registered = true
	p.mu.Unlock()
	log.Printf("avrcp: registered BlueZ MediaPlayer at %s", playerPath)
	return nil
}

func (p *AVRCPPlayer) watchBlueZRestart() {
	p.mu.Lock()
	conn := p.conn
	p.mu.Unlock()
	if conn == nil {
		return
	}
	_ = conn.AddMatchSignal(
		dbus.WithMatchInterface("org.freedesktop.DBus"),
		dbus.WithMatchMember("NameOwnerChanged"),
		dbus.WithMatchArg(0, bluezService),
	)
	sigCh := make(chan *dbus.Signal, 8)
	conn.Signal(sigCh)
	defer conn.RemoveSignal(sigCh)

	for sig := range sigCh {
		if sig.Name == "org.freedesktop.DBus.NameOwnerChanged" && len(sig.Body) >= 3 {
			newOwner, _ := sig.Body[2].(string)
			if newOwner == "" {
				log.Printf("avrcp: BlueZ disappeared; will re-register player")
				p.mu.Lock()
				p.registered = false
				p.mu.Unlock()
				return
			}
		}
	}
}

// UpdateState updates track metadata, playback status, and position, and notifies BlueZ AVRCP.
func (p *AVRCPPlayer) UpdateState(playStatus string, track TrackMetadata, posSec int) {
	mprisStatus := "Stopped"
	switch strings.ToLower(playStatus) {
	case "playing":
		mprisStatus = "Playing"
	case "paused":
		mprisStatus = "Paused"
	}

	p.mu.Lock()
	trackChanged := p.track != track
	statusChanged := p.status != mprisStatus
	posChanged := p.posSec != posSec
	p.status = mprisStatus
	p.track = track
	p.posSec = posSec
	conn := p.conn
	reg := p.registered
	meta := p.buildMetadataLocked()
	p.mu.Unlock()

	if conn == nil || !reg {
		return
	}

	changed := map[string]dbus.Variant{}
	if statusChanged {
		changed["PlaybackStatus"] = dbus.MakeVariant(mprisStatus)
	}
	if trackChanged {
		changed["Metadata"] = dbus.MakeVariant(meta)
	}
	if posChanged || trackChanged || statusChanged {
		changed["Position"] = dbus.MakeVariant(int64(posSec) * 1_000_000)
	}
	if len(changed) > 0 {
		_ = conn.Emit(playerPath, propsIface+".PropertiesChanged", mprisIface, changed, []string{})
	}
}

func (p *AVRCPPlayer) buildMetadataLocked() map[string]dbus.Variant {
	tid := nonAlnumRe.ReplaceAllString(p.track.TrackID, "_")
	if tid == "" {
		tid = "none"
	}
	title := p.track.Title
	if title == "" {
		title = "F50-Audio"
	}
	artist := p.track.Artist
	if artist == "" {
		artist = "HQNode"
	}
	meta := map[string]dbus.Variant{
		"mpris:trackid": dbus.MakeVariant(dbus.ObjectPath("/org/f50bt/track/" + tid)),
		"xesam:title":   dbus.MakeVariant(title),
		"xesam:artist":  dbus.MakeVariant([]string{artist}),
	}
	if p.track.Album != "" {
		meta["xesam:album"] = dbus.MakeVariant(p.track.Album)
	}
	if p.track.DurationSec > 0 {
		meta["mpris:length"] = dbus.MakeVariant(int64(p.track.DurationSec) * 1_000_000)
	}
	return meta
}

func (p *AVRCPPlayer) buildPlayerProps() map[string]dbus.Variant {
	p.mu.Lock()
	defer p.mu.Unlock()
	return map[string]dbus.Variant{
		"PlaybackStatus": dbus.MakeVariant(p.status),
		"LoopStatus":     dbus.MakeVariant("None"),
		"Rate":           dbus.MakeVariant(1.0),
		"Shuffle":        dbus.MakeVariant(false),
		"Metadata":       dbus.MakeVariant(p.buildMetadataLocked()),
		"Volume":         dbus.MakeVariant(p.volume),
		"Position":       dbus.MakeVariant(int64(p.posSec) * 1_000_000),
		"MinimumRate":    dbus.MakeVariant(1.0),
		"MaximumRate":    dbus.MakeVariant(1.0),
		"CanGoNext":      dbus.MakeVariant(true),
		"CanGoPrevious":  dbus.MakeVariant(true),
		"CanPlay":        dbus.MakeVariant(true),
		"CanPause":       dbus.MakeVariant(true),
		"CanSeek":        dbus.MakeVariant(true),
		"CanControl":     dbus.MakeVariant(true),
	}
}

// --- org.mpris.MediaPlayer2.Player methods (invoked by BlueZ when car buttons are pressed) ---

func (p *AVRCPPlayer) Play() *dbus.Error {
	log.Printf("avrcp: remote Play pressed")
	if p.onControl != nil {
		go p.onControl("play")
	}
	return nil
}

func (p *AVRCPPlayer) Pause() *dbus.Error {
	log.Printf("avrcp: remote Pause pressed")
	if p.onControl != nil {
		go p.onControl("pause")
	}
	return nil
}

func (p *AVRCPPlayer) PlayPause() *dbus.Error {
	p.mu.Lock()
	st := p.status
	p.mu.Unlock()
	action := "play"
	if st == "Playing" {
		action = "pause"
	}
	log.Printf("avrcp: remote PlayPause pressed -> %s", action)
	if p.onControl != nil {
		go p.onControl(action)
	}
	return nil
}

func (p *AVRCPPlayer) Stop() *dbus.Error {
	log.Printf("avrcp: remote Stop pressed")
	if p.onControl != nil {
		go p.onControl("pause")
	}
	return nil
}

func (p *AVRCPPlayer) Next() *dbus.Error {
	log.Printf("avrcp: remote Next pressed")
	if p.onControl != nil {
		go p.onControl("next")
	}
	return nil
}

func (p *AVRCPPlayer) Previous() *dbus.Error {
	log.Printf("avrcp: remote Previous pressed")
	if p.onControl != nil {
		go p.onControl("prev")
	}
	return nil
}

// --- org.freedesktop.DBus.Properties methods ---

func (p *AVRCPPlayer) Get(iface, prop string) (dbus.Variant, *dbus.Error) {
	if iface == mprisRoot {
		switch prop {
		case "Identity":
			return dbus.MakeVariant("F50-Audio"), nil
		case "CanQuit", "CanRaise":
			return dbus.MakeVariant(false), nil
		}
	}
	props := p.buildPlayerProps()
	if v, ok := props[prop]; ok {
		return v, nil
	}
	return dbus.Variant{}, dbus.MakeFailedError(fmt.Errorf("unknown property %s.%s", iface, prop))
}

func (p *AVRCPPlayer) GetAll(iface string) (map[string]dbus.Variant, *dbus.Error) {
	if iface == mprisRoot {
		return map[string]dbus.Variant{
			"Identity": dbus.MakeVariant("F50-Audio"),
			"CanQuit":  dbus.MakeVariant(false),
			"CanRaise": dbus.MakeVariant(false),
		}, nil
	}
	return p.buildPlayerProps(), nil
}

func (p *AVRCPPlayer) Set(iface, prop string, val dbus.Variant) *dbus.Error {
	if prop == "Volume" {
		if v, ok := val.Value().(float64); ok {
			p.mu.Lock()
			p.volume = v
			p.mu.Unlock()
		}
	}
	return nil
}
