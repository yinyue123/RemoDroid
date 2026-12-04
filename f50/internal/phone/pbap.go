package phone

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf16"

	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/introspect"
)

const (
	pbapProfilePath   = dbus.ObjectPath("/org/f50bt/profile/pbap_pse")
	pbapPSEUUID       = "0000112f-0000-1000-8000-00805f9b34fb"
	pbapRFCOMMChannel = uint16(19)
)

// PBAP OBEX Target UUID: 796135f0-f0c5-11d8-0966-0800200c9a66
var pbapTargetUUID = []byte{
	0x79, 0x61, 0x35, 0xf0, 0xf0, 0xc5, 0x11, 0xd8,
	0x09, 0x66, 0x08, 0x00, 0x20, 0x0c, 0x9a, 0x66,
}

const pbapSDPRecord = `<?xml version="1.0" encoding="UTF-8" ?>
<record>
  <attribute id="0x0001">
    <sequence>
      <uuid value="0x112f"/>
    </sequence>
  </attribute>
  <attribute id="0x0004">
    <sequence>
      <sequence>
        <uuid value="0x0100"/>
      </sequence>
      <sequence>
        <uuid value="0x0003"/>
        <uint8 value="0x13"/>
      </sequence>
      <sequence>
        <uuid value="0x0008"/>
      </sequence>
    </sequence>
  </attribute>
  <attribute id="0x0005">
    <sequence>
      <uuid value="0x1002"/>
    </sequence>
  </attribute>
  <attribute id="0x0009">
    <sequence>
      <sequence>
        <uuid value="0x1130"/>
        <uint16 value="0x0102"/>
      </sequence>
    </sequence>
  </attribute>
  <attribute id="0x0100">
    <text value="Phonebook Access Server"/>
  </attribute>
  <attribute id="0x0314">
    <uint8 value="0x01"/>
  </attribute>
  <attribute id="0x0317">
    <uint32 value="0x00000003"/>
  </attribute>
</record>`

// PBAPServer implements BlueZ org.bluez.Profile1 for PBAP PSE (UUID 0000112F).
// It serves dynamic Contacts (pb.vcf: network switches + YT Music playlists/albums/artists)
// and dynamic Outgoing Calls (och.vcf: tracks of the currently opened album/playlist/artist).
type PBAPServer struct {
	mu         sync.Mutex
	conn       *dbus.Conn
	registered bool
	synced     bool
	contacts   []Contact
	calls      []Contact
	callsTime  time.Time
}

func NewPBAPServer() *PBAPServer {
	c := make([]Contact, len(DefaultContacts))
	copy(c, DefaultContacts)
	s := &PBAPServer{
		contacts:  c,
		calls:     []Contact{},
		callsTime: time.Now(),
	}
	go s.registerLoop()
	return s
}

// SetContacts replaces the dynamic contacts after DefaultContacts (1001/1002).
func (s *PBAPServer) SetContacts(extra []Contact) {
	all := make([]Contact, 0, len(DefaultContacts)+len(extra))
	all = append(all, DefaultContacts...)
	for i, c := range extra {
		c.Handle = fmt.Sprintf("%d.vcf", len(DefaultContacts)+i+1)
		all = append(all, c)
	}
	s.mu.Lock()
	s.contacts = all
	s.mu.Unlock()
	log.Printf("pbap: updated Contacts (pb.vcf) -> %d entries", len(all))
}

// SetRecentCalls replaces the Outgoing Calls list (och.vcf) with the opened album/playlist tracks.
func (s *PBAPServer) SetRecentCalls(items []Contact) {
	list := make([]Contact, len(items))
	for i, c := range items {
		c.Handle = fmt.Sprintf("%d.vcf", i+1)
		list[i] = c
	}
	s.mu.Lock()
	s.calls = list
	s.callsTime = time.Now()
	s.mu.Unlock()
	log.Printf("pbap: updated Calls (och.vcf) -> %d tracks", len(list))
}

func (s *PBAPServer) getContacts() []Contact {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Contact, len(s.contacts))
	copy(out, s.contacts)
	return out
}

func (s *PBAPServer) getCalls() ([]Contact, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Contact, len(s.calls))
	copy(out, s.calls)
	return out, s.callsTime
}

func (s *PBAPServer) Status() (registered, synced bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.registered, s.synced
}

func (s *PBAPServer) registerLoop() {
	for {
		if err := s.tryRegister(); err != nil {
			log.Printf("pbap: profile registration pending: %v", err)
			time.Sleep(3 * time.Second)
			continue
		}
		watchBlueZRestart(s.conn, func() {
			s.mu.Lock()
			s.registered = false
			s.mu.Unlock()
		})
		time.Sleep(2 * time.Second)
	}
}

func (s *PBAPServer) tryRegister() error {
	s.mu.Lock()
	conn := s.conn
	s.mu.Unlock()

	if conn == nil {
		var err error
		conn, err = dbus.SystemBus()
		if err != nil {
			return fmt.Errorf("connect system dbus: %w", err)
		}
		if err := conn.Export(s, pbapProfilePath, "org.bluez.Profile1"); err != nil {
			return fmt.Errorf("export PBAP Profile1: %w", err)
		}
		if err := conn.Export(introspect.Introspectable(profileIntrospectXML), pbapProfilePath, "org.freedesktop.DBus.Introspectable"); err != nil {
			return fmt.Errorf("export PBAP Introspectable: %w", err)
		}
		s.mu.Lock()
		s.conn = conn
		s.mu.Unlock()
	}

	opts := map[string]dbus.Variant{
		"Name":          dbus.MakeVariant("Phonebook Access Server"),
		"Role":          dbus.MakeVariant("server"),
		"Channel":       dbus.MakeVariant(pbapRFCOMMChannel),
		"Version":       dbus.MakeVariant(uint16(0x0102)),
		"ServiceRecord": dbus.MakeVariant(pbapSDPRecord),
	}
	obj := conn.Object(bluezService, profileMgrPath)
	call := obj.Call("org.bluez.ProfileManager1.RegisterProfile", 0, pbapProfilePath, pbapPSEUUID, opts)
	if call.Err != nil {
		if !strings.Contains(call.Err.Error(), "AlreadyExists") {
			return fmt.Errorf("RegisterProfile PBAP PSE: %w", call.Err)
		}
	}

	s.mu.Lock()
	s.registered = true
	s.mu.Unlock()
	log.Printf("pbap: registered PBAP PSE profile at %s (RFCOMM ch %d)", pbapProfilePath, pbapRFCOMMChannel)
	return nil
}

func (s *PBAPServer) Release() *dbus.Error {
	log.Printf("pbap: profile released by BlueZ")
	s.mu.Lock()
	s.registered = false
	s.mu.Unlock()
	return nil
}

func (s *PBAPServer) NewConnection(device dbus.ObjectPath, fd dbus.UnixFD, fdProps map[string]dbus.Variant) *dbus.Error {
	mac := parseMACFromPath(string(device))
	dupFD, err := syscall.Dup(int(fd))
	_ = syscall.Close(int(fd))
	if err != nil {
		log.Printf("pbap: dup fd error for %s: %v", mac, err)
		return dbus.MakeFailedError(err)
	}
	f := os.NewFile(uintptr(dupFD), "pbap-rfcomm-"+mac)
	log.Printf("pbap: new OBEX connection from %s", mac)
	go s.serveOBEX(mac, f)
	return nil
}

func (s *PBAPServer) RequestDisconnection(device dbus.ObjectPath) *dbus.Error {
	log.Printf("pbap: disconnect requested for %s", parseMACFromPath(string(device)))
	return nil
}

type obexSession struct {
	mac        string
	maxPktLen  int
	curPath    []string
	pendingReq []byte // accumulated GET headers across non-final 0x03 packets
	respBuf    []byte // remaining body bytes to send for current GET
	respActive bool
}

func (s *PBAPServer) serveOBEX(mac string, f *os.File) {
	defer func() {
		_ = f.Close()
		log.Printf("pbap: OBEX connection closed for %s", mac)
	}()

	sess := &obexSession{
		mac:       mac,
		maxPktLen: 1024,
	}

	hdr := make([]byte, 3)
	for {
		if _, err := io.ReadFull(f, hdr); err != nil {
			return
		}
		opcode := hdr[0]
		pktLen := int(binary.BigEndian.Uint16(hdr[1:3]))
		if pktLen < 3 || pktLen > 65535 {
			return
		}
		payload := make([]byte, pktLen-3)
		if len(payload) > 0 {
			if _, err := io.ReadFull(f, payload); err != nil {
				return
			}
		}

		switch opcode {
		case 0x80: // CONNECT
			if len(payload) >= 4 {
				peerMax := int(binary.BigEndian.Uint16(payload[2:4]))
				if peerMax >= 255 && peerMax < 4096 {
					sess.maxPktLen = peerMax
				} else if peerMax >= 4096 {
					sess.maxPktLen = 4096
				}
			}
			resp := buildOBEXConnectResponse(uint16(sess.maxPktLen))
			if _, err := f.Write(resp); err != nil {
				return
			}
			log.Printf("pbap [%s]: OBEX CONNECT accepted (maxPkt=%d)", mac, sess.maxPktLen)

		case 0x81: // DISCONNECT
			_, _ = f.Write([]byte{0xA0, 0x00, 0x03})
			return

		case 0x85: // SETPATH
			if len(payload) >= 2 {
				flags := payload[0]
				headers := parseOBEXHeaders(payload[2:])
				if flags&0x01 != 0 {
					if len(sess.curPath) > 0 {
						sess.curPath = sess.curPath[:len(sess.curPath)-1]
					}
				} else if headers.name == "" {
					sess.curPath = nil
				} else {
					sess.curPath = append(sess.curPath, headers.name)
				}
			}
			if _, err := f.Write([]byte{0xA0, 0x00, 0x03}); err != nil {
				return
			}

		case 0x03: // GET (non-final)
			sess.pendingReq = append(sess.pendingReq, payload...)
			if _, err := f.Write([]byte{0x90, 0x00, 0x03}); err != nil {
				return
			}

		case 0x83: // GET (final)
			if !sess.respActive {
				allHeaders := append(sess.pendingReq, payload...)
				sess.pendingReq = nil
				hdrs := parseOBEXHeaders(allHeaders)
				respPkt, remaining := s.handlePBAPGet(sess, hdrs)
				if remaining != nil {
					sess.respBuf = remaining
					sess.respActive = true
				}
				if _, err := f.Write(respPkt); err != nil {
					return
				}
			} else {
				respPkt, done := buildBodyChunk(sess.respBuf, sess.maxPktLen)
				if done {
					sess.respBuf = nil
					sess.respActive = false
				} else {
					// advance slice by chunk size sent
					sent := len(respPkt) - 6 // 3B OBEX hdr + 3B Body hdr
					sess.respBuf = sess.respBuf[sent:]
				}
				if _, err := f.Write(respPkt); err != nil {
					return
				}
			}

		case 0xFF: // ABORT
			sess.pendingReq = nil
			sess.respBuf = nil
			sess.respActive = false
			if _, err := f.Write([]byte{0xA0, 0x00, 0x03}); err != nil {
				return
			}

		default:
			// Unsupported opcode -> Not Implemented (0xD1)
			if _, err := f.Write([]byte{0xD1, 0x00, 0x03}); err != nil {
				return
			}
		}
	}
}

type obexHeaders struct {
	name      string
	mediaType string
	appParams map[byte][]byte
}

func parseOBEXHeaders(data []byte) obexHeaders {
	h := obexHeaders{appParams: map[byte][]byte{}}
	i := 0
	for i < len(data) {
		id := data[i]
		encoding := id & 0xC0
		switch encoding {
		case 0x00, 0x40: // Unicode or byte sequence: 1B id + 2B total len
			if i+3 > len(data) {
				return h
			}
			l := int(binary.BigEndian.Uint16(data[i+1 : i+3]))
			if l < 3 || i+l > len(data) {
				return h
			}
			val := data[i+3 : i+l]
			switch id {
			case 0x01: // Name (UTF-16BE null-terminated)
				h.name = decodeUTF16BE(val)
			case 0x42: // Type (ASCII null-terminated)
				h.mediaType = strings.TrimRight(string(val), "\x00")
			case 0x4C: // Application Parameters (TLV)
				j := 0
				for j+2 <= len(val) {
					tag := val[j]
					tlen := int(val[j+1])
					if j+2+tlen > len(val) {
						break
					}
					h.appParams[tag] = val[j+2 : j+2+tlen]
					j += 2 + tlen
				}
			}
			i += l
		case 0x80: // 1-byte quantity
			i += 2
		case 0xC0: // 4-byte quantity
			i += 5
		}
	}
	return h
}

func decodeUTF16BE(b []byte) string {
	n := len(b) / 2
	u16 := make([]uint16, 0, n)
	for i := 0; i+1 < len(b); i += 2 {
		v := binary.BigEndian.Uint16(b[i : i+2])
		if v == 0 {
			break
		}
		u16 = append(u16, v)
	}
	return string(utf16.Decode(u16))
}

func buildOBEXConnectResponse(maxPkt uint16) []byte {
	var body bytes.Buffer
	// Version 1.0, Flags 0x00, MaxPktLen
	body.WriteByte(0x10)
	body.WriteByte(0x00)
	_ = binary.Write(&body, binary.BigEndian, maxPkt)
	// Connection ID header (0xCB) = 1
	body.WriteByte(0xCB)
	_ = binary.Write(&body, binary.BigEndian, uint32(1))
	// Who header (0x4A) = PBAP Target UUID
	body.WriteByte(0x4A)
	_ = binary.Write(&body, binary.BigEndian, uint16(3+len(pbapTargetUUID)))
	body.Write(pbapTargetUUID)

	pkt := make([]byte, 3+body.Len())
	pkt[0] = 0xA0 // OK, Success
	binary.BigEndian.PutUint16(pkt[1:3], uint16(len(pkt)))
	copy(pkt[3:], body.Bytes())
	return pkt
}

func (s *PBAPServer) handlePBAPGet(sess *obexSession, hdrs obexHeaders) (respPkt []byte, remaining []byte) {
	fullPath := strings.ToLower(strings.Trim(strings.Join(append(append([]string{}, sess.curPath...), hdrs.name), "/"), "/"))
	maxListCount := 65535
	if v, ok := hdrs.appParams[0x04]; ok && len(v) == 2 {
		maxListCount = int(binary.BigEndian.Uint16(v))
	}
	vcard30 := false
	if v, ok := hdrs.appParams[0x07]; ok && len(v) >= 1 && v[0] == 0x01 {
		vcard30 = true
	}

	isMainPB := strings.Contains(fullPath, "pb") && !strings.Contains(fullPath, "ich") &&
		!strings.Contains(fullPath, "och") && !strings.Contains(fullPath, "mch") && !strings.Contains(fullPath, "cch")
	isCalls := strings.Contains(fullPath, "och") || strings.Contains(fullPath, "cch")

	contacts := s.getContacts()
	calls, callsTime := s.getCalls()

	log.Printf("pbap [%s]: GET type=%q path=%q maxList=%d v30=%v (contacts=%d calls=%d)",
		sess.mac, hdrs.mediaType, fullPath, maxListCount, vcard30, len(contacts), len(calls))

	// MaxListCount == 0 -> client is querying PhonebookSize only
	if maxListCount == 0 {
		size := uint16(0)
		if isMainPB {
			size = uint16(len(contacts))
		} else if isCalls {
			size = uint16(len(calls))
		}
		var app bytes.Buffer
		// Tag 0x08: PhonebookSize (2 bytes)
		app.Write([]byte{0x08, 0x02, byte(size >> 8), byte(size)})
		return buildOBEXSuccessWithAppParams(app.Bytes()), nil
	}

	var data []byte
	switch hdrs.mediaType {
	case "x-bt/phonebook":
		if isMainPB {
			data = buildAllVCards(contacts, vcard30)
			s.mu.Lock()
			s.synced = true
			s.mu.Unlock()
		} else if isCalls {
			data = buildCallHistoryVCards(calls, callsTime, vcard30)
		}
	case "x-bt/vcard-listing":
		if isMainPB {
			data = buildVCardListing(contacts)
		} else if isCalls {
			data = buildVCardListing(calls)
		} else {
			data = []byte(`<?xml version="1.0"?><!DOCTYPE vcard-listing SYSTEM "vcard-listing.dtd"><vCard-listing version="1.0"></vCard-listing>`)
		}
	case "x-bt/vcard":
		if isCalls {
			data = buildSingleVCard(calls, hdrs.name, vcard30)
		} else {
			data = buildSingleVCard(contacts, hdrs.name, vcard30)
		}
	default:
		if isMainPB {
			data = buildAllVCards(contacts, vcard30)
		} else if isCalls {
			data = buildCallHistoryVCards(calls, callsTime, vcard30)
		}
	}

	pkt, done := buildBodyChunk(data, sess.maxPktLen)
	if done {
		return pkt, nil
	}
	sent := len(pkt) - 6
	return pkt, data[sent:]
}

func buildOBEXSuccessWithAppParams(appTLV []byte) []byte {
	hdrLen := uint16(3 + len(appTLV))
	total := uint16(3 + hdrLen)
	pkt := make([]byte, total)
	pkt[0] = 0xA0
	binary.BigEndian.PutUint16(pkt[1:3], total)
	pkt[3] = 0x4C // Application Parameters
	binary.BigEndian.PutUint16(pkt[4:6], hdrLen)
	copy(pkt[6:], appTLV)
	return pkt
}

func buildBodyChunk(data []byte, maxPktLen int) (pkt []byte, done bool) {
	maxPayload := maxPktLen - 6 // 3B OBEX header + 3B Body/EndOfBody header
	if maxPayload < 64 {
		maxPayload = 64
	}
	if len(data) <= maxPayload {
		// Final packet: 0xA0 + End-of-Body (0x49)
		total := uint16(6 + len(data))
		pkt = make([]byte, total)
		pkt[0] = 0xA0
		binary.BigEndian.PutUint16(pkt[1:3], total)
		pkt[3] = 0x49
		binary.BigEndian.PutUint16(pkt[4:6], uint16(3+len(data)))
		copy(pkt[6:], data)
		return pkt, true
	}
	// Intermediate packet: 0x90 (Continue) + Body (0x48)
	chunk := data[:maxPayload]
	total := uint16(6 + len(chunk))
	pkt = make([]byte, total)
	pkt[0] = 0x90
	binary.BigEndian.PutUint16(pkt[1:3], total)
	pkt[3] = 0x48
	binary.BigEndian.PutUint16(pkt[4:6], uint16(3+len(chunk)))
	copy(pkt[6:], chunk)
	return pkt, false
}

func formatVCard(c Contact, v30 bool) string {
	if v30 {
		return fmt.Sprintf(
			"BEGIN:VCARD\r\nVERSION:3.0\r\nFN:%s\r\nN:%s;;;;\r\nTEL;TYPE=CELL:%s\r\nEND:VCARD\r\n",
			c.Name, c.Name, c.Number,
		)
	}
	return fmt.Sprintf(
		"BEGIN:VCARD\r\nVERSION:2.1\r\nFN;CHARSET=UTF-8:%s\r\nN;CHARSET=UTF-8:%s;;;;\r\nTEL;CELL:%s\r\nEND:VCARD\r\n",
		c.Name, c.Name, c.Number,
	)
}

func buildAllVCards(list []Contact, v30 bool) []byte {
	var b strings.Builder
	for _, c := range list {
		b.WriteString(formatVCard(c, v30))
	}
	return []byte(b.String())
}

func buildCallHistoryVCards(list []Contact, baseTime time.Time, v30 bool) []byte {
	var b strings.Builder
	for i, c := range list {
		ts := baseTime.Add(-time.Duration(i) * time.Minute).Format("20060102T150405")
		if v30 {
			b.WriteString(fmt.Sprintf(
				"BEGIN:VCARD\r\nVERSION:3.0\r\nFN:%s\r\nN:%s;;;;\r\nTEL;TYPE=CELL:%s\r\nX-IRMC-CALL-DATETIME;DIALED:%s\r\nEND:VCARD\r\n",
				c.Name, c.Name, c.Number, ts,
			))
		} else {
			b.WriteString(fmt.Sprintf(
				"BEGIN:VCARD\r\nVERSION:2.1\r\nFN;CHARSET=UTF-8:%s\r\nN;CHARSET=UTF-8:%s;;;;\r\nTEL;CELL:%s\r\nX-IRMC-CALL-DATETIME;DIALED:%s\r\nEND:VCARD\r\n",
				c.Name, c.Name, c.Number, ts,
			))
		}
	}
	return []byte(b.String())
}

func buildSingleVCard(list []Contact, handle string, v30 bool) []byte {
	base := strings.ToLower(handle)
	if idx := strings.LastIndexByte(base, '/'); idx >= 0 {
		base = base[idx+1:]
	}
	if base == "0.vcf" {
		return []byte(formatVCard(Contact{Handle: "0.vcf", Name: "F50", Number: "1001"}, v30))
	}
	for _, c := range list {
		if strings.ToLower(c.Handle) == base {
			return []byte(formatVCard(c, v30))
		}
	}
	return nil
}

func buildVCardListing(list []Contact) []byte {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0"?><!DOCTYPE vcard-listing SYSTEM "vcard-listing.dtd"><vCard-listing version="1.0">`)
	for _, c := range list {
		escName := strings.NewReplacer(`&`, `&amp;`, `"`, `&quot;`, `<`, `&lt;`, `>`, `&gt;`).Replace(c.Name)
		b.WriteString(fmt.Sprintf(`<card handle="%s" name="%s"/>`, c.Handle, escName))
	}
	b.WriteString(`</vCard-listing>`)
	return []byte(b.String())
}
