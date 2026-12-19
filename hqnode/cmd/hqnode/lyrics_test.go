package main

import "testing"

func TestCleanLyricsTitle(t *testing.T) {
	cases := map[string]string{
		"單身情歌 - Dan Shen Qing Ge":                                          "單身情歌",
		"體面 (《前任3：再見前任》電影插曲)":                                              "體面",
		"不將就 (電影《何以笙簫默》片尾曲) - Can't Bear It (Ending Credit Theme)":          "不將就",
		"All I Want for Christmas Is You (Official Video)":                 "All I Want for Christmas Is You",
		"Complicated":                                                      "Complicated",
	}
	for in, want := range cases {
		if got := cleanLyricsTitle(in); got != want {
			t.Fatalf("cleanLyricsTitle(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseLRC(t *testing.T) {
	raw := "[ti:Test]\n[00:06.55] Line 1\n[00:12.95] Line 2\n[00:17.35] Line 3\n"
	lines, plain := parseLRC(raw)
	if len(lines) != 3 {
		t.Fatalf("expected 3 lines, got %d", len(lines))
	}
	if lines[0].StartMs != 6550 || lines[0].EndMs != 12950 || lines[0].Text != "Line 1" {
		t.Fatalf("unexpected line 0: %+v", lines[0])
	}
	if lines[1].StartMs != 12950 || lines[1].EndMs != 17350 {
		t.Fatalf("unexpected line 1: %+v", lines[1])
	}
	if plain != "Line 1\nLine 2\nLine 3" {
		t.Fatalf("unexpected plain text: %q", plain)
	}
}
