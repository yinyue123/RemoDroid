package phone

import (
	"bufio"
	"context"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/introspect"
)

const (
	bluezService     = "org.bluez"
	profileMgrPath   = dbus.ObjectPath("/org/bluez")
	hfpProfilePath   = dbus.ObjectPath("/org/f50bt/profile/hfp_ag")
	hfpAGUUID        = "0000111f-0000-1000-8000-00805f9b34fb"
	hfpRFCOMMChannel = uint16(13)
)

const profileIntrospectXML = `
<node>
  <interface name="org.bluez.Profile1">
    <method name="Release"/>
    <method name="NewConnection">
      <arg name="device" type="o" direction="in"/>
      <arg name="fd" type="h" direction="in"/>
      <arg name="fd_properties" type="a{sv}" direction="in"/>
    </method>
    <method name="RequestDisconnection">
      <arg name="device" type="o" direction="in"/>
    </method>
  </interface>
  ` + introspect.IntrospectDataString + `
</node>`

// Contact defines a virtual phonebook entry that triggers an action when dialed.
type Contact struct {
	Handle string `json:"handle"`
	Name   string `json:"name"`
	Number string `json:"number"`
}

// DefaultContacts are exposed to the car head unit via PBAP.
var DefaultContacts = []Contact{
	{Handle: "1.vcf", Name: "A Home", Number: "1011"},
	{Handle: "2.vcf", Name: "B Explore", Number: "1012"},
	{Handle: "3.vcf", Name: "C Library", Number: "1013"},
	{Handle: "4.vcf", Name: "D YT Home", Number: "1015"},
	{Handle: "5.vcf", Name: "E YT List", Number: "1014"},
	{Handle: "6.vcf", Name: "F Resume", Number: "1016"},
	{Handle: "7.vcf", Name: "G Gemini", Number: "1003"},
	{Handle: "8.vcf", Name: "H Cellular", Number: "1001"},
	{Handle: "9.vcf", Name: "I Hotspot", Number: "1002"},
	{Handle: "10.vcf", Name: "J Reconnect", Number: "1004"},
}

// HFPStatus summarizes the virtual phone (HFP AG) state.
type HFPStatus struct {
	Registered  bool   `json:"registered"`
	Connected   bool   `json:"connected"`
	DeviceMAC   string `json:"device_mac"`
	LastDialed  string `json:"last_dialed"`
	PBAPReady   bool   `json:"pbap_ready"`
	PBAPSynced  bool   `json:"pbap_synced"`
}

// HFPServer implements BlueZ org.bluez.Profile1 for HFP Audio Gateway (UUID 0000111F).
// It spoofs a mobile phone so the car head unit can dial virtual numbers (1001/1002).
type HFPServer struct {
	mu           sync.Mutex
	conn         *dbus.Conn
	registered   bool
	connected    bool
	deviceMAC    string
	activeFile   *os.File
	lastDialed   string
	callActive   bool
	callState    int // 2=dialing, 0=active
	callNumber   string
	voiceCancel  context.CancelFunc
	onDial       func(mac, number string)
	onVoiceCall  func(ctx context.Context, mac, number string, onConnected func()) error
	onConnect    func(mac string)
	onDisconnect func(mac string)
}

// SetVoiceCallHandler registers a handler for live bidirectional SCO voice calls (e.g. dial 1003 -> Gemini Live).
func (s *HFPServer) SetVoiceCallHandler(fn func(ctx context.Context, mac, number string, onConnected func()) error) {
	s.mu.Lock()
	s.onVoiceCall = fn
	s.mu.Unlock()
}

func (s *HFPServer) cancelVoiceCall() {
	s.mu.Lock()
	cancel := s.voiceCancel
	s.voiceCancel = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func NewHFPServer(onDial func(mac, number string), onConnect, onDisconnect func(mac string)) *HFPServer {
	s := &HFPServer{
		onDial:       onDial,
		onConnect:    onConnect,
		onDisconnect: onDisconnect,
	}
	go s.registerLoop()
	return s
}

func (s *HFPServer) Status() (registered, connected bool, deviceMAC, lastDialed string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.registered, s.connected, s.deviceMAC, s.lastDialed
}

func (s *HFPServer) registerLoop() {
	for {
		if err := s.tryRegister(); err != nil {
			log.Printf("hfp: profile registration pending: %v", err)
			time.Sleep(1 * time.Second)
			continue
		}
		watchBlueZRestart(s.conn, func() {
			s.mu.Lock()
			s.registered = false
			s.connected = false
			s.deviceMAC = ""
			s.mu.Unlock()
		})
		time.Sleep(1 * time.Second)
	}
}

func (s *HFPServer) tryRegister() error {
	s.mu.Lock()
	conn := s.conn
	s.mu.Unlock()

	if conn == nil {
		var err error
		conn, err = dbus.SystemBus()
		if err != nil {
			return fmt.Errorf("connect system dbus: %w", err)
		}
		if err := conn.Export(s, hfpProfilePath, "org.bluez.Profile1"); err != nil {
			return fmt.Errorf("export HFP Profile1: %w", err)
		}
		if err := conn.Export(introspect.Introspectable(profileIntrospectXML), hfpProfilePath, "org.freedesktop.DBus.Introspectable"); err != nil {
			return fmt.Errorf("export HFP Introspectable: %w", err)
		}
		s.mu.Lock()
		s.conn = conn
		s.mu.Unlock()
	}

	opts := map[string]dbus.Variant{
		"Name":                  dbus.MakeVariant("Hands-Free Voice Gateway"),
		"Role":                  dbus.MakeVariant("server"),
		"Channel":               dbus.MakeVariant(hfpRFCOMMChannel),
		"Version":               dbus.MakeVariant(uint16(0x0107)),
		"Features":              dbus.MakeVariant(uint16(0x0024)),
		"RequireAuthentication": dbus.MakeVariant(false),
		"RequireAuthorization":  dbus.MakeVariant(false),
	}
	obj := conn.Object(bluezService, profileMgrPath)
	call := obj.Call("org.bluez.ProfileManager1.RegisterProfile", 0, hfpProfilePath, hfpAGUUID, opts)
	if call.Err != nil {
		if !strings.Contains(call.Err.Error(), "AlreadyExists") {
			return fmt.Errorf("RegisterProfile HFP AG: %w", call.Err)
		}
	}

	s.mu.Lock()
	s.registered = true
	s.mu.Unlock()
	log.Printf("hfp: registered HFP AG profile at %s (RFCOMM ch %d)", hfpProfilePath, hfpRFCOMMChannel)
	return nil
}

// Release implements org.bluez.Profile1.Release.
func (s *HFPServer) Release() *dbus.Error {
	log.Printf("hfp: profile released by BlueZ")
	s.mu.Lock()
	s.registered = false
	if s.activeFile != nil {
		_ = s.activeFile.Close()
		s.activeFile = nil
	}
	s.connected = false
	s.deviceMAC = ""
	s.mu.Unlock()
	return nil
}

// NewConnection implements org.bluez.Profile1.NewConnection.
func (s *HFPServer) NewConnection(device dbus.ObjectPath, fd dbus.UnixFD, fdProps map[string]dbus.Variant) *dbus.Error {
	mac := parseMACFromPath(string(device))
	dupFD, err := syscall.Dup(int(fd))
	_ = syscall.Close(int(fd))
	if err != nil {
		log.Printf("hfp: dup fd error for %s: %v", mac, err)
		return dbus.MakeFailedError(err)
	}

	f := os.NewFile(uintptr(dupFD), "hfp-rfcomm-"+mac)
	log.Printf("hfp: new connection from %s", mac)

	s.mu.Lock()
	if s.activeFile != nil {
		_ = s.activeFile.Close()
	}
	s.activeFile = f
	s.connected = true
	s.deviceMAC = mac
	s.mu.Unlock()

	if s.onConnect != nil {
		go s.onConnect(mac)
	}
	go s.serveRFCOMM(mac, f)
	return nil
}

// RequestDisconnection implements org.bluez.Profile1.RequestDisconnection.
func (s *HFPServer) RequestDisconnection(device dbus.ObjectPath) *dbus.Error {
	mac := parseMACFromPath(string(device))
	log.Printf("hfp: disconnect requested for %s", mac)
	s.mu.Lock()
	if s.activeFile != nil && s.deviceMAC == mac {
		_ = s.activeFile.Close()
		s.activeFile = nil
	}
	s.mu.Unlock()
	return nil
}

func (s *HFPServer) serveRFCOMM(mac string, f *os.File) {
	defer func() {
		s.cancelVoiceCall()
		_ = f.Close()
		wasActive := false
		s.mu.Lock()
		if s.activeFile == f {
			s.activeFile = nil
			s.connected = false
			s.deviceMAC = ""
			wasActive = true
		}
		s.mu.Unlock()
		log.Printf("hfp: connection closed for %s (wasActive=%v)", mac, wasActive)
		if wasActive && s.onDisconnect != nil {
			go s.onDisconnect(mac)
		}
	}()

	var writeMu sync.Mutex
	send := func(lines ...string) {
		writeMu.Lock()
		defer writeMu.Unlock()
		for _, l := range lines {
			_, _ = f.Write([]byte("\r\n" + l + "\r\n"))
		}
	}

	reader := bufio.NewReader(f)
	var lineBuf strings.Builder

	for {
		b, err := reader.ReadByte()
		if err != nil {
			return
		}
		if b == '\r' || b == '\n' {
			cmd := strings.TrimSpace(lineBuf.String())
			lineBuf.Reset()
			if cmd == "" {
				continue
			}
			s.handleATCommand(mac, cmd, send)
			continue
		}
		if lineBuf.Len() < 512 {
			lineBuf.WriteByte(b)
		}
	}
}

func (s *HFPServer) handleATCommand(mac, cmd string, send func(...string)) {
	upper := strings.ToUpper(cmd)
	log.Printf("hfp [%s] <- %s", mac, cmd)

	switch {
	case strings.HasPrefix(upper, "AT+BRSF="):
		// Bit 2 (4): Voice recognition? No. Bit 5 (32): Enhanced call status, Bit 2+5 = 36, or 0x0020 (32) + 0x0008 (8) = 40.
		// Advertise Reject Call (0x0010) + Enhanced Call Status (0x0020) = 48.
		send("+BRSF: 48", "OK")

	case strings.HasPrefix(upper, "AT+CIND=?"):
		send(`+CIND: ("service",(0-1)),("call",(0-1)),("callsetup",(0-3)),("callheld",(0-2)),("signal",(0-5)),("roam",(0-1)),("battchg",(0-5))`, "OK")

	case strings.HasPrefix(upper, "AT+CIND?"):
		// service=1, call=0, callsetup=0, callheld=0, signal=5, roam=0, battchg=5
		send("+CIND: 1,0,0,0,5,0,5", "OK")

	case strings.HasPrefix(upper, "AT+CHLD=?"):
		send("+CHLD: (0,1,2)", "OK")

	case strings.HasPrefix(upper, "AT+COPS?"):
		send(`+COPS: 0,0,"F50"`, "OK")

	case strings.HasPrefix(upper, "AT+CNUM"):
		send(`+CNUM: ,"1001",129,,4`, "OK")

	case strings.HasPrefix(upper, "AT+CLCC"):
		s.mu.Lock()
		active := s.callActive
		st := s.callState
		num := s.callNumber
		s.mu.Unlock()
		if active && num != "" {
			send(fmt.Sprintf(`+CLCC: 1,0,%d,0,0,"%s",129`, st, num), "OK")
		} else {
			send("OK")
		}

	case strings.HasPrefix(upper, "ATD"):
		// Dial command: ATD1002; or ATD>1;
		raw := strings.TrimPrefix(upper, "ATD")
		raw = strings.TrimSuffix(raw, ";")
		raw = strings.TrimSpace(raw)
		num := sanitizeNumber(raw)
		log.Printf("hfp [%s]: DIAL intercepted -> %q (raw=%q)", mac, num, raw)

		s.cancelVoiceCall()
		s.mu.Lock()
		s.lastDialed = num
		s.callActive = true
		s.callState = 2 // dialing
		s.callNumber = num
		voiceHandler := s.onVoiceCall
		s.mu.Unlock()

		// Live bidirectional SCO voice call (e.g. 1003 = Gemini Live)
		if num == "1003" && voiceHandler != nil {
			ctx, cancel := context.WithCancel(context.Background())
			s.mu.Lock()
			s.voiceCancel = cancel
			s.mu.Unlock()

			send("OK")
			send("+CIEV: 3,2")
			go func() {
				defer func() {
					cancel()
					s.mu.Lock()
					s.voiceCancel = nil
					s.callActive = false
					s.callNumber = ""
					s.mu.Unlock()
					send("+CIEV: 3,0", "+CIEV: 2,0")
				}()
				onConnected := func() {
					s.mu.Lock()
					s.callState = 0 // active
					s.mu.Unlock()
					send("+CIEV: 2,1", "+CIEV: 3,0", "+VGS: 15", "+VGM: 15")
				}
				if err := voiceHandler(ctx, mac, num, onConnected); err != nil {
					log.Printf("hfp [%s]: voice call (%s) ended with error: %v", mac, num, err)
				}
			}()
			return
		}

		// Signal outgoing call; wait for onDial (up to 18s so Calls/och.vcf is updated before hangup),
		// report real +CLCC active call, then end call so Tesla automatically re-fetches och.vcf!
		send("OK")
		send("+CIEV: 3,2")
		go func() {
			done := make(chan struct{})
			if s.onDial != nil && num != "" {
				go func() {
					s.onDial(mac, num)
					close(done)
				}()
			} else {
				close(done)
			}
			select {
			case <-done:
			case <-time.After(18 * time.Second):
			}
			s.mu.Lock()
			s.callState = 0 // active
			s.mu.Unlock()
			send("+CIEV: 2,1")
			send("+CIEV: 3,0")
			time.Sleep(350 * time.Millisecond)
			s.mu.Lock()
			s.callActive = false
			s.callNumber = ""
			s.mu.Unlock()
			send("+CIEV: 2,0")
		}()

	case strings.HasPrefix(upper, "AT+BLDN"):
		s.mu.Lock()
		last := s.lastDialed
		s.mu.Unlock()
		if last == "" {
			send("ERROR")
			return
		}
		send("OK")
		send("+CIEV: 3,2")
		go func() {
			time.Sleep(400 * time.Millisecond)
			send("+CIEV: 3,0")
		}()
		if s.onDial != nil {
			go s.onDial(mac, last)
		}

	case strings.HasPrefix(upper, "AT+CHUP"):
		s.cancelVoiceCall()
		s.mu.Lock()
		s.callActive = false
		s.callNumber = ""
		s.mu.Unlock()
		send("+CIEV: 3,0", "+CIEV: 2,0", "OK")

	case strings.HasPrefix(upper, "AT+BCS="):
		send("OK")

	case strings.HasPrefix(upper, "AT"):
		// Accept all standard/vendor AT commands (CMER, CLIP, CCWA, CMEE, BIA, VGS, VGM, BAC, XAPL, etc.)
		send("OK")

	default:
		send("OK")
	}
}

func sanitizeNumber(s string) string {
	// Handle memory dial like ">1" -> map index 1 to DefaultContacts[0].Number
	if strings.HasPrefix(s, ">") {
		idx := strings.TrimPrefix(s, ">")
		for i, c := range DefaultContacts {
			if fmt.Sprintf("%d", i+1) == idx {
				return c.Number
			}
		}
	}
	var out strings.Builder
	for _, r := range s {
		if (r >= '0' && r <= '9') || r == '*' || r == '#' || r == '+' {
			out.WriteRune(r)
		}
	}
	return out.String()
}

func parseMACFromPath(p string) string {
	idx := strings.Index(p, "dev_")
	if idx < 0 {
		return ""
	}
	rest := p[idx+4:]
	if slash := strings.IndexByte(rest, '/'); slash >= 0 {
		rest = rest[:slash]
	}
	return strings.ToUpper(strings.ReplaceAll(rest, "_", ":"))
}

func watchBlueZRestart(conn *dbus.Conn, onLost func()) {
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
				log.Printf("phone: BlueZ disappeared; will re-register profiles")
				if onLost != nil {
					onLost()
				}
				return
			}
		}
	}
}
