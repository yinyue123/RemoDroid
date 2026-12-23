package gemini

import (
	"encoding/binary"
	"testing"
)

func TestResamplers(t *testing.T) {
	// 8k -> 16k: 4 samples (8 bytes) -> 8 samples (16 bytes)
	in8 := make([]byte, 8)
	samples := []int16{1000, 2000, 3000, 4000}
	for i, s := range samples {
		binary.LittleEndian.PutUint16(in8[i*2:i*2+2], uint16(s))
	}
	out16, last := upsample8kTo16k(in8, 0)
	if len(out16) != 16 {
		t.Fatalf("expected 16 bytes, got %d", len(out16))
	}
	if last != 4000 {
		t.Fatalf("expected last=4000, got %d", last)
	}
	// First interpolated sample should be (0+1000)/2 = 500
	if got := int16(binary.LittleEndian.Uint16(out16[0:2])); got != 500 {
		t.Fatalf("expected first sample 500, got %d", got)
	}

	// 24k -> 8k: 6 samples (12 bytes) -> 2 samples (4 bytes)
	in24 := make([]byte, 12)
	s24 := []int16{300, 600, 900, -300, -600, -900}
	for i, s := range s24 {
		binary.LittleEndian.PutUint16(in24[i*2:i*2+2], uint16(s))
	}
	out8 := downsample24kTo8k(in24)
	if len(out8) != 4 {
		t.Fatalf("expected 4 bytes, got %d", len(out8))
	}
	if got := int16(binary.LittleEndian.Uint16(out8[0:2])); got != 600 {
		t.Fatalf("expected 600, got %d", got)
	}
	if got := int16(binary.LittleEndian.Uint16(out8[2:4])); got != -600 {
		t.Fatalf("expected -600, got %d", got)
	}
}
