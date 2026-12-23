package phone

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"
)

func parseOBEXResponse(t *testing.T, pkt []byte) (code byte, appParams map[byte][]byte, body []byte) {
	t.Helper()
	if len(pkt) < 3 {
		t.Fatalf("packet too short: %d", len(pkt))
	}
	code = pkt[0]
	pktLen := int(binary.BigEndian.Uint16(pkt[1:3]))
	if pktLen != len(pkt) {
		t.Fatalf("packet length mismatch: header=%d actual=%d", pktLen, len(pkt))
	}
	appParams = map[byte][]byte{}
	i := 3
	for i < len(pkt) {
		id := pkt[i]
		l := int(binary.BigEndian.Uint16(pkt[i+1 : i+3]))
		val := pkt[i+3 : i+l]
		switch id {
		case 0x4C:
			j := 0
			for j+2 <= len(val) {
				tag := val[j]
				tlen := int(val[j+1])
				appParams[tag] = val[j+2 : j+2+tlen]
				j += 2 + tlen
			}
		case 0x48, 0x49:
			body = append(body, val...)
		}
		i += l
	}
	return code, appParams, body
}

func TestResolvePBAPPathAndSetPath(t *testing.T) {
	sess := &obexSession{maxPktLen: 1024}

	// Simulate Tesla browsing telecom/och then pulling absolute telecom/pb.vcf
	applySetPath(sess, 0x02, "telecom")
	applySetPath(sess, 0x02, "och")
	if got := resolvePBAPPath(sess.curPath, "telecom/pb.vcf"); got != "telecom/pb.vcf" {
		t.Fatalf("expected absolute telecom/pb.vcf, got %q", got)
	}

	// Simulate SETPATH with backup flag (0x01) + new dir name "pb" in a single packet
	applySetPath(sess, 0x03, "pb")
	if got := resolvePBAPPath(sess.curPath, ""); got != "telecom/pb" {
		t.Fatalf("expected telecom/pb after backup+name, got %q", got)
	}

	// Simulate reset to root
	applySetPath(sess, 0x02, "")
	if len(sess.curPath) != 0 {
		t.Fatalf("expected empty curPath, got %v", sess.curPath)
	}
}

func TestHandlePBAPGetAfterSetPathOCH(t *testing.T) {
	srv := &PBAPServer{
		contacts: []Contact{
			{Handle: "1.vcf", Name: "00 Cellular Network", Number: "1001"},
			{Handle: "2.vcf", Name: "00 Phone Hotspot", Number: "1002"},
			{Handle: "3.vcf", Name: "[Playlist] Chill; Mix\n2026", Number: "2001"},
		},
		calls: []Contact{}, // empty calls!
	}
	sess := &obexSession{
		mac:       "AA:BB:CC:DD:EE:FF",
		maxPktLen: 4096,
		curPath:   []string{"telecom", "och"},
	}

	// PullPhoneBook with MaxListCount=0 for telecom/pb.vcf while curPath is telecom/och
	sizePkt, rem := srv.handlePBAPGet(sess, obexHeaders{
		name:      "telecom/pb.vcf",
		mediaType: "x-bt/phonebook",
		appParams: map[byte][]byte{
			0x04: {0x00, 0x00},
		},
	})
	if rem != nil {
		t.Fatalf("expected no remaining bytes for size query")
	}
	code, sizeApp, _ := parseOBEXResponse(t, sizePkt)
	if code != 0xA0 {
		t.Fatalf("expected 0xA0 OK, got 0x%02x", code)
	}
	gotSize := binary.BigEndian.Uint16(sizeApp[0x08])
	if gotSize != 3 {
		t.Fatalf("expected PhonebookSize=3, got %d", gotSize)
	}
	if len(sizeApp[0x0A]) != 16 || len(sizeApp[0x0B]) != 16 || len(sizeApp[0x0D]) != 16 {
		t.Fatalf("expected 16-byte PBAP 1.2 version counters & database ID")
	}

	// PullPhoneBook actual contacts for telecom/pb.vcf while curPath is telecom/och
	pkt, rem := srv.handlePBAPGet(sess, obexHeaders{
		name:      "telecom/pb.vcf",
		mediaType: "x-bt/phonebook",
		appParams: map[byte][]byte{
			0x04: {0xFF, 0xFF},
			0x07: {0x01}, // vCard 3.0
		},
	})
	if rem != nil {
		t.Fatalf("expected single packet for 3 contacts")
	}
	_, getApp, bodyBytes := parseOBEXResponse(t, pkt)
	if !bytes.Equal(getApp[0x0A], sizeApp[0x0A]) || !bytes.Equal(getApp[0x0D], sizeApp[0x0D]) {
		t.Fatalf("version counters in GET response did not match size query")
	}
	body := string(bodyBytes)
	if !strings.Contains(body, "FN:00 Cellular Network") || !strings.Contains(body, "FN:[Playlist] Chill, Mix 2026") {
		t.Fatalf("unexpected vCard body:\n%s", body)
	}
	if strings.Contains(body, "Mix\n2026") {
		t.Fatalf("newline was not sanitized in vCard:\n%s", body)
	}

	// Pagination: ListStartOffset=1, MaxListCount=1
	pagePkt, _ := srv.handlePBAPGet(sess, obexHeaders{
		name:      "telecom/pb.vcf",
		mediaType: "x-bt/phonebook",
		appParams: map[byte][]byte{
			0x04: {0x00, 0x01},
			0x05: {0x00, 0x01},
			0x07: {0x01},
		},
	})
	_, _, pageBodyBytes := parseOBEXResponse(t, pagePkt)
	pageBody := string(pageBodyBytes)
	if strings.Contains(pageBody, "1001") || !strings.Contains(pageBody, "1002") || strings.Contains(pageBody, "2001") {
		t.Fatalf("pagination failed, got:\n%s", pageBody)
	}

	// Changing a contact's number with same count MUST change PrimaryFolderVersion and DatabaseIdentifier
	srv.contacts[2].Number = "2999999"
	sizePkt2, _ := srv.handlePBAPGet(sess, obexHeaders{
		name:      "telecom/pb.vcf",
		mediaType: "x-bt/phonebook",
		appParams: map[byte][]byte{
			0x04: {0x00, 0x00},
		},
	})
	_, sizeApp2, _ := parseOBEXResponse(t, sizePkt2)
	if bytes.Equal(sizeApp2[0x0A], sizeApp[0x0A]) {
		t.Fatalf("PrimaryFolderVersion did not change after contact update")
	}
	if bytes.Equal(sizeApp2[0x0D], sizeApp[0x0D]) {
		t.Fatalf("DatabaseIdentifier did not change after contact update")
	}

	// Multi-chunk streaming with small maxPktLen must reassemble exact full body
	smallSess := &obexSession{mac: "AA:BB:CC:DD:EE:FF", maxPktLen: 255}
	firstPkt, remaining := srv.handlePBAPGet(smallSess, obexHeaders{
		name:      "telecom/pb.vcf",
		mediaType: "x-bt/phonebook",
		appParams: map[byte][]byte{
			0x04: {0xFF, 0xFF},
			0x07: {0x01},
		},
	})
	if remaining == nil {
		t.Fatalf("expected multi-chunk response for maxPktLen=255")
	}
	c0, _, chunk0 := parseOBEXResponse(t, firstPkt)
	if c0 != 0x90 {
		t.Fatalf("expected 0x90 Continue on first chunk, got 0x%02x", c0)
	}
	var assembled bytes.Buffer
	assembled.Write(chunk0)
	for len(remaining) > 0 {
		nextPkt, done := buildBodyChunk(remaining, smallSess.maxPktLen)
		_, _, chunk := parseOBEXResponse(t, nextPkt)
		assembled.Write(chunk)
		if done {
			remaining = nil
		} else {
			remaining = remaining[len(chunk):]
		}
	}
	expectedFull := buildAllVCards(srv.contacts, true)
	if !bytes.Equal(assembled.Bytes(), expectedFull) {
		t.Fatalf("reassembled multi-chunk body mismatch:\ngot:\n%s\nwant:\n%s", assembled.String(), string(expectedFull))
	}
}

func TestDefaultContactsOrderWithResumeAtF(t *testing.T) {
	want := []Contact{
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
	if len(DefaultContacts) != len(want) {
		t.Fatalf("DefaultContacts len = %d, want %d", len(DefaultContacts), len(want))
	}
	for i := range want {
		if DefaultContacts[i] != want[i] {
			t.Fatalf("DefaultContacts[%d] = %+v, want %+v", i, DefaultContacts[i], want[i])
		}
	}
	if got := sanitizeNumber(">6"); got != "1016" {
		t.Fatalf("sanitizeNumber(>6) = %q, want 1016", got)
	}
	if got := sanitizeNumber(">7"); got != "1003" {
		t.Fatalf("sanitizeNumber(>7) = %q, want 1003", got)
	}
	if got := sanitizeNumber(">10"); got != "1004" {
		t.Fatalf("sanitizeNumber(>10) = %q, want 1004", got)
	}
}
