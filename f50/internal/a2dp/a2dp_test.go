package a2dp

import (
	"bufio"
	"bytes"
	"testing"
)

// ffmpegSBCBitpool mirrors FFmpeg libavcodec/sbcenc.c sbc_encode_init() for stereo 8-subband 16-block output.
func ffmpegSBCBitpool(sampleRate, bitRate int) (mode string, bitpool int) {
	joint := bitRate < 180000 || bitRate > 420000
	mode = "stereo"
	jointBits := 0
	if joint {
		mode = "joint_stereo"
		jointBits = 8
	}
	d := 16
	bitpool = (((bitRate * 8 * 16) / sampleRate) - 4*8*2 - jointBits - 32 + d/2) / d
	return mode, bitpool
}

func TestSBCBitrateForConfigNeverExceedsMaxBitpool(t *testing.T) {
	// Verify the old hardcoded 328000 bps bug at 44.1 kHz indeed produced bitpool 54 > 53.
	if mode, oldBP := ffmpegSBCBitpool(44100, 328000); mode != "stereo" || oldBP != 54 {
		t.Fatalf("expected legacy 328k@44.1k to yield stereo bitpool 54, got %s/%d", mode, oldBP)
	}

	rates := []int{44100, 48000, 32000, 16000}
	for _, sr := range rates {
		for maxBP := 2; maxBP <= 64; maxBP++ {
			wantBP, bps := sbcBitrateForConfig(sr, maxBP)
			if wantBP > maxBP {
				t.Fatalf("sr=%d maxBP=%d: wantBP=%d exceeds maxBP", sr, maxBP, wantBP)
			}
			mode, gotBP := ffmpegSBCBitpool(sr, bps)
			if gotBP > maxBP {
				t.Fatalf("sr=%d maxBP=%d bps=%d: ffmpeg bitpool=%d exceeds maxBP (mode=%s)", sr, maxBP, bps, gotBP, mode)
			}
			if sr == 44100 && maxBP == 53 && (mode != "stereo" || gotBP != 51) {
				t.Fatalf("44.1k/53: expected stereo bitpool=51, got %s/%d (bps=%d)", mode, gotBP, bps)
			}
			if sr == 48000 && maxBP == 53 && (mode != "stereo" || gotBP != 48) {
				t.Fatalf("48k/53: expected stereo bitpool=48, got %s/%d (bps=%d)", mode, gotBP, bps)
			}
		}
	}

	// Verify all RF quality tiers stay in SBC_MODE_STEREO and respect 2-DH3 MTU caps under degraded RF.
	for _, sr := range []int{44100, 48000} {
		for tier := 0; tier <= 2; tier++ {
			wantBP, bps, mtuCap := sbcProfileForTier(sr, 53, tier)
			mode, gotBP := ffmpegSBCBitpool(sr, bps)
			if mode != "stereo" || gotBP != wantBP || gotBP > 53 {
				t.Fatalf("sr=%d tier=%d: want stereo bp=%d, got %s bp=%d (bps=%d)", sr, tier, wantBP, mode, gotBP, bps)
			}
			if tier >= 1 && mtuCap > 360 {
				t.Fatalf("sr=%d tier=%d: expected 2-DH3 mtuCap <= 360, got %d", sr, tier, mtuCap)
			}
		}
	}
}

func TestSelectConfigurationPrefers48kStereo(t *testing.T) {
	ep := &Endpoint{}

	// Full sink capabilities (44.1+48kHz, all modes, all blocks/subbands/alloc, bitpool 2..53).
	sel, derr := ep.SelectConfiguration([]byte{0xFF, 0xFF, 0x02, 0x35})
	if derr != nil {
		t.Fatalf("SelectConfiguration error: %v", derr)
	}
	want := []byte{0x12, 0x15, 0x02, 0x35} // 48kHz + Stereo, 16 blocks + 8 subbands + Loudness, 2..53
	if !bytes.Equal(sel, want) {
		t.Fatalf("SelectConfiguration = %x, want %x", sel, want)
	}

	// Sink supporting only 44.1kHz + Joint Stereo + maxBitpool 35.
	sel2, derr := ep.SelectConfiguration([]byte{0x21, 0x15, 0x02, 35})
	if derr != nil {
		t.Fatalf("SelectConfiguration fallback error: %v", derr)
	}
	want2 := []byte{0x21, 0x15, 0x02, 35}
	if !bytes.Equal(sel2, want2) {
		t.Fatalf("SelectConfiguration fallback = %x, want %x", sel2, want2)
	}
}

func TestReadSBCFrameAndFalseSyncRecovery(t *testing.T) {
	// Build a valid 48 kHz, 16 blocks, Stereo, Loudness, 8 subbands, bitpool 51 frame (114 bytes).
	// hdr[1]: sr=3(48k)<<6 | blocks=3(16)<<4 | mode=2(Stereo)<<2 | alloc=0(Loudness)<<1 | subbands=1(8) = 0xF9
	valid := make([]byte, 114)
	valid[0] = sbcSyncword
	valid[1] = (3 << 6) | (3 << 4) | (2 << 2) | 1
	valid[2] = 51
	valid[3] = 0xAB
	valid[len(valid)-1] = 0xEF

	// Prefix with a false 0x9C byte whose hdr[1:4] immediately contains the real syncword 0x9C!
	stream := append([]byte{0x9C, 0x00}, valid...)
	r := bufio.NewReader(bytes.NewReader(stream))
	f, err := readSBCFrame(r, 48000)
	if err != nil {
		t.Fatalf("readSBCFrame failed: %v", err)
	}
	if len(f.data) != 114 || f.sampleRate != 48000 || f.blocks != 16 || f.subbands != 8 || f.mode != 2 || f.bitpool != 51 || f.samples != 128 {
		t.Fatalf("unexpected parsed frame: %+v len=%d", f, len(f.data))
	}
	if f.data[len(f.data)-1] != 0xEF {
		t.Fatalf("tail byte mismatch: got 0x%02x want 0xEF", f.data[len(f.data)-1])
	}
}

func TestAVRCPVolumeCapAndConversion(t *testing.T) {
	if MaxRemoteVolume != 60 {
		t.Fatalf("MaxRemoteVolume = %d, want 60", MaxRemoteVolume)
	}
	// Remote writes must NEVER exceed 60% (76/127)
	for _, req := range []int{60, 61, 80, 100, 150} {
		bt := percentToBTVol(req)
		if bt > maxAVRCPVolume || bt > 76 {
			t.Fatalf("percentToBTVol(%d) = %d, exceeds safety cap %d", req, bt, maxAVRCPVolume)
		}
		if pct := btVolToPercent(bt); pct > MaxRemoteVolume {
			t.Fatalf("btVolToPercent(percentToBTVol(%d)) = %d, exceeds %d", req, pct, MaxRemoteVolume)
		}
	}
	if bt := percentToBTVol(-10); bt != 0 {
		t.Fatalf("percentToBTVol(-10) = %d, want 0", bt)
	}
	// Reading car's actual volume supports full 0..100% range (including manual >50% on steering wheel)
	if got := btVolToPercent(0); got != 0 {
		t.Fatalf("btVolToPercent(0) = %d, want 0", got)
	}
	if got := btVolToPercent(34); got != 27 {
		t.Fatalf("btVolToPercent(34) = %d, want 27", got)
	}
	if got := btVolToPercent(89); got != 70 {
		t.Fatalf("btVolToPercent(89) = %d, want 70", got)
	}
	if got := btVolToPercent(127); got != 100 {
		t.Fatalf("btVolToPercent(127) = %d, want 100", got)
	}
}

func TestStreamVolumeGainAndCarSync(t *testing.T) {
	ep := &Endpoint{}
	ep.streamer = NewStreamer(ep)

	// Unsynced fallback must stay safe (<= 50% * musicHeadroom)
	if g := ep.streamVolumeGain(musicHeadroom); g <= 0 || g > 0.5*musicHeadroom+1e-9 {
		t.Fatalf("unsynced fallback gain = %v, want <= %v", g, 0.5*musicHeadroom)
	}

	// Simulate car reporting manual 70% over AVRCP
	var notified int
	ep.SetOnVolumeChanged(func(vol int) { notified = vol })
	ep.applyCarAVRCPVolume(89, "test")
	st := ep.Status()
	if !st.VolumeKnown || !st.AVRCPVolume || st.Volume != 70 {
		t.Fatalf("unexpected status after car AVRCP sync: %+v", st)
	}
	// When AVRCP hardware volume is active, ffmpeg uses clean fixed musicHeadroom (no double attenuation)
	if g := ep.streamVolumeGain(musicHeadroom); g != musicHeadroom {
		t.Fatalf("AVRCP active gain = %v, want %v", g, musicHeadroom)
	}
	_ = notified
}

func TestStreamerLoadStateAndBufferedReader(t *testing.T) {
	ep := &Endpoint{}
	s := NewStreamer(ep)
	s.resetLoad(true)
	s.setLoadTotal(1000)

	// Before first packet -> buffering
	st := s.LoadState()
	if !st.Active || !st.Buffering || st.Percent != 0 {
		t.Fatalf("unexpected initial load state: %+v", st)
	}

	// Read 500 bytes -> 50% loaded
	s.recordLoadRead(500)
	st = s.LoadState()
	if st.Percent != 50 || st.Loaded != 500 || st.Total != 1000 {
		t.Fatalf("unexpected mid-load state: %+v", st)
	}

	// Mark EOF -> 100% loaded, 0 speed
	s.markLoadEOF()
	st = s.LoadState()
	if st.Percent != 100 || st.SpeedBPS != 0 {
		t.Fatalf("unexpected EOF load state: %+v", st)
	}
}

func TestSelectAACConfigurationAndLOASFrame(t *testing.T) {
	ep := &Endpoint{}
	// Simulate Tesla Model Y sep2 caps: MPEG-2/4 AAC LC/LTP/Scalable (0xF0), 44.1k (0x01), 48k+1ch+2ch (0x8C), VBR+256000 (0x83, 0xE8, 0x00)
	teslaCaps := []byte{0xF0, 0x01, 0x8C, 0x83, 0xE8, 0x00}
	sel, derr := ep.selectAACConfiguration(teslaCaps)
	if derr != nil {
		t.Fatalf("selectAACConfiguration error: %v", derr)
	}
	want := []byte{0x80, 0x00, 0x84, 0x83, 0xE8, 0x00} // MPEG-2 AAC LC, 48 kHz, Stereo, VBR=1, 256000 bps
	if !bytes.Equal(sel, want) {
		t.Fatalf("selectAACConfiguration = %x, want %x", sel, want)
	}

	// Verify LOAS frame parsing with stray leading bytes
	payload := []byte{0x20, 0x00, 0x11, 0x90, 0xDE, 0xAD}
	loas := append([]byte{0x00, 0xFF, 0x56, 0xE0, byte(len(payload))}, payload...)
	elem, err := readLOASFrame(bufio.NewReader(bytes.NewReader(loas)))
	if err != nil {
		t.Fatalf("readLOASFrame failed: %v", err)
	}
	if !bytes.Equal(elem, payload) {
		t.Fatalf("readLOASFrame = %x, want %x", elem, payload)
	}

	// Verify AAC bitrate profiles stay unfragmented on Tesla's 668B MTU and <= negotiated max
	if got := aacProfileForTier(48000, 256000, 668, 0); got != 160000 {
		t.Fatalf("aac 48k tier 0 = %d, want 160000", got)
	}
	if got := aacProfileForTier(48000, 256000, 668, 1); got != 144000 {
		t.Fatalf("aac 48k tier 1 = %d, want 144000", got)
	}
	if got := aacProfileForTier(48000, 256000, 668, 2); got != 128000 {
		t.Fatalf("aac 48k tier 2 = %d, want 128000", got)
	}
	if got := aacProfileForTier(44100, 256000, 668, 0); got != 144000 {
		t.Fatalf("aac 44.1k tier 0 = %d, want 144000", got)
	}
	if got := aacProfileForTier(48000, 128000, 668, 0); got != 128000 {
		t.Fatalf("aac capped tier 0 = %d, want 128000", got)
	}
}
