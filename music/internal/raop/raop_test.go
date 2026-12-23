package raop

import (
	"testing"
	"time"
)

func TestEncodeUncompressedALAC(t *testing.T) {
	pcm := make([]byte, PCMBytesPerPkt)
	pcm[0] = 0x12
	pcm[1] = 0x34
	pcm[len(pcm)-1] = 0xAB

	out := EncodeUncompressedALAC(pcm, FramesPerPkt)
	// 23 header bits + 1408*8 = 11287 bits -> ceil(11287/8) = 1411 bytes
	if len(out) != 1411 {
		t.Fatalf("expected 1411 bytes, got %d", len(out))
	}
	// First 3 bits = 001 (stereo) -> top nibble 0x20
	if out[0] != 0x20 {
		t.Fatalf("expected out[0]=0x20, got 0x%02x", out[0])
	}
	// Bit 22 (isUncompressed=1) is bit 1 of byte 2 (0x02), plus top bit of pcm[0] (0x12 -> top bit 0)
	if out[2]&0x02 == 0 {
		t.Fatalf("expected isUncompressed bit set in out[2]=0x%02x", out[2])
	}
	// Partial frame packet (e.g. 100 frames) includes 32-bit size header -> +4 bytes
	partial := EncodeUncompressedALAC(pcm[:400], 100)
	expectedPartial := (23 + 32 + 400*8 + 7) / 8
	if len(partial) != expectedPartial {
		t.Fatalf("expected partial len %d, got %d", expectedPartial, len(partial))
	}
}

func TestParseTransportPorts(t *testing.T) {
	tr := "RTP/AVP/UDP;unicast;mode=record;control_port=52841;timing_port=0;server_port=59412"
	sp, cp, tp := parseTransportPorts(tr)
	if sp != 59412 || cp != 52841 || tp != 0 {
		t.Fatalf("unexpected ports: server=%d control=%d timing=%d", sp, cp, tp)
	}
}

func TestVolumePercentToDB(t *testing.T) {
	if VolumePercentToDB(0) != -144.0 {
		t.Fatalf("0%% should be -144.0 dB")
	}
	if VolumePercentToDB(100) != 0.0 {
		t.Fatalf("100%% should be 0.0 dB")
	}
	if db := VolumePercentToDB(50); db < -15.1 || db > -14.9 {
		t.Fatalf("50%% should be -15.0 dB, got %f", db)
	}
}

func TestTimeToNTP(t *testing.T) {
	ts := time.Unix(1700000000, 500_000_000)
	sec, frac := TimeToNTP(ts)
	if sec != 1700000000+ntpEpochOffset {
		t.Fatalf("unexpected NTP sec: %d", sec)
	}
	if frac != 0x80000000 {
		t.Fatalf("expected 0.5s frac=0x80000000, got 0x%08x", frac)
	}
}
