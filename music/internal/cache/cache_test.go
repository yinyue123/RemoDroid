package cache

import "testing"

func TestParseYTDLPProgressLine(t *testing.T) {
	p, ok := parseYTDLPProgressLine("abc12345678", "HQPROG|2097152|4194304|NA|1572864.5")
	if !ok {
		t.Fatalf("expected progress line to parse")
	}
	if p.Stage != "downloading" || p.Percent != 50.0 || p.Downloaded != 2097152 || p.Total != 4194304 || p.SpeedBPS != 1572865 {
		t.Fatalf("unexpected parsed progress: %+v", p)
	}

	// Fallback to total_bytes_estimate when total_bytes is NA
	p2, ok := parseYTDLPProgressLine("abc12345678", "HQPROG|500000|NA|2000000|NA")
	if !ok {
		t.Fatalf("expected estimate progress line to parse")
	}
	if p2.Percent != 25.0 || p2.Total != 2000000 || p2.SpeedBPS != 0 {
		t.Fatalf("unexpected estimate progress: %+v", p2)
	}

	// Non-progress lines ignored
	if _, ok := parseYTDLPProgressLine("abc12345678", "[download] Destination: foo.webm"); ok {
		t.Fatalf("non-HQPROG line should be ignored")
	}
}
