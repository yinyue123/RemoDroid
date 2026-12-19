package main

import (
	"context"
	"encoding/json"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"hqnode/internal/ytm"
)

var (
	bracketNoiseRe = regexp.MustCompile(`(?i)\s*[\(\[（【][^)\]）】]*(official|mv|m/v|video|audio|lyrics|lyric|hd|4k|theme|credit|ver\.|version|live|remaster|ost|片尾曲|插曲|主題曲|主题曲|完整版|高音質|高音质|電影|电影)[^)\]）】]*[\)\]）】]`)
	trailingEnRe   = regexp.MustCompile(`\s*[-–—|]\s*[A-Za-z0-9\s'(),.&!?]+$`)
	lrcTagRe       = regexp.MustCompile(`\[(\d{1,3}):(\d{2})(?:[.:](\d{1,3}))?\]`)
)

func hasCJK(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r) {
			return true
		}
	}
	return false
}

func cleanLyricsTitle(raw string) string {
	t := strings.TrimSpace(raw)
	if t == "" {
		return ""
	}
	t = bracketNoiseRe.ReplaceAllString(t, "")
	if hasCJK(t) {
		t = trailingEnRe.ReplaceAllString(t, "")
	}
	t = bracketNoiseRe.ReplaceAllString(t, "")
	return strings.TrimSpace(t)
}

func parseLRC(raw string) ([]ytm.LyricLine, string) {
	if strings.TrimSpace(raw) == "" {
		return nil, ""
	}
	var lines []ytm.LyricLine
	for _, row := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		matches := lrcTagRe.FindAllStringSubmatchIndex(row, -1)
		if len(matches) == 0 {
			continue
		}
		text := strings.TrimSpace(lrcTagRe.ReplaceAllString(row, ""))
		for _, m := range matches {
			minStr := row[m[2]:m[3]]
			secStr := row[m[4]:m[5]]
			mins, err1 := strconv.Atoi(minStr)
			secs, err2 := strconv.Atoi(secStr)
			if err1 != nil || err2 != nil {
				continue
			}
			ms := 0
			if m[6] >= 0 && m[7] > m[6] {
				frac := row[m[6]:m[7]]
				if len(frac) == 1 {
					frac += "00"
				} else if len(frac) == 2 {
					frac += "0"
				}
				ms, _ = strconv.Atoi(frac[:3])
			}
			startMs := (mins*60+secs)*1000 + ms
			lines = append(lines, ytm.LyricLine{
				Text:    text,
				StartMs: startMs,
			})
		}
	}
	if len(lines) == 0 {
		return nil, ""
	}
	sort.SliceStable(lines, func(i, j int) bool {
		return lines[i].StartMs < lines[j].StartMs
	})
	// Drop leading/consecutive empty musical-interlude markers while keeping clean lines.
	filtered := make([]ytm.LyricLine, 0, len(lines))
	for _, ln := range lines {
		if ln.Text == "" {
			if len(filtered) == 0 || filtered[len(filtered)-1].Text == "" {
				continue
			}
		}
		filtered = append(filtered, ln)
	}
	for len(filtered) > 0 && filtered[len(filtered)-1].Text == "" {
		filtered = filtered[:len(filtered)-1]
	}
	for i := range filtered {
		if i+1 < len(filtered) {
			filtered[i].EndMs = filtered[i+1].StartMs
		} else {
			filtered[i].EndMs = filtered[i].StartMs + 5000
		}
	}
	var parts []string
	for _, ln := range filtered {
		parts = append(parts, ln.Text)
	}
	return filtered, strings.Join(parts, "\n")
}

type lrclibEntry struct {
	TrackName    string  `json:"trackName"`
	ArtistName   string  `json:"artistName"`
	Duration     float64 `json:"duration"`
	Instrumental bool    `json:"instrumental"`
	PlainLyrics  string  `json:"plainLyrics"`
	SyncedLyrics string  `json:"syncedLyrics"`
}

type lrclibClient struct {
	http *http.Client
}

func newLRCLIBClient(dialContext func(ctx context.Context, network, addr string) (net.Conn, error)) *lrclibClient {
	tr := &http.Transport{
		DialContext:         dialContext,
		ForceAttemptHTTP2:   true,
		MaxIdleConns:        16,
		IdleConnTimeout:     60 * time.Second,
		TLSHandshakeTimeout: 8 * time.Second,
	}
	return &lrclibClient{
		http: &http.Client{
			Transport: tr,
			Timeout:   8 * time.Second,
		},
	}
}

func (c *lrclibClient) search(ctx context.Context, q string) ([]lrclibEntry, error) {
	u := "https://lrclib.net/api/search?q=" + url.QueryEscape(q)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "hqnode/1.0 (https://github.com/yinyue123/RemoDroid)")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil
	}
	var entries []lrclibEntry
	if err := json.NewDecoder(resp.Body).Decode(&entries); err != nil {
		return nil, err
	}
	return entries, nil
}

func pickBestLRCLIB(entries []lrclibEntry, cleanTitle, artist string, durationSec int) *lrclibEntry {
	var synced []lrclibEntry
	for _, e := range entries {
		if e.Instrumental || strings.TrimSpace(e.SyncedLyrics) == "" {
			continue
		}
		synced = append(synced, e)
	}
	if len(synced) == 0 {
		return nil
	}
	titleLow := strings.ToLower(cleanTitle)
	artistLow := strings.ToLower(artist)
	score := func(e lrclibEntry) float64 {
		s := 0.0
		if durationSec > 0 && e.Duration > 0 {
			diff := math.Abs(e.Duration - float64(durationSec))
			if diff <= 3 {
				s += 50
			} else if diff <= 10 {
				s += 30 - diff
			} else if diff <= 25 {
				s += 10 - diff*0.3
			} else {
				s -= diff * 0.5
			}
		}
		tn := strings.ToLower(e.TrackName)
		an := strings.ToLower(e.ArtistName)
		if titleLow != "" && (tn == titleLow || strings.Contains(tn, titleLow)) {
			s += 20
		}
		if artistLow != "" && artistLow != "unknown artist" && (an == artistLow || strings.Contains(an, artistLow) || strings.Contains(artistLow, an)) {
			s += 15
		}
		return s
	}
	sort.SliceStable(synced, func(i, j int) bool {
		return score(synced[i]) > score(synced[j])
	})
	best := synced[0]
	// Reject wildly mismatched durations when duration is known and no title match.
	if durationSec > 0 && best.Duration > 0 && math.Abs(best.Duration-float64(durationSec)) > 45 {
		if titleLow == "" || !strings.Contains(strings.ToLower(best.TrackName), titleLow) {
			return nil
		}
	}
	return &best
}

func (c *lrclibClient) FetchSynced(ctx context.Context, videoID, title, artist string, durationSec int) *ytm.LyricsData {
	ct := cleanLyricsTitle(title)
	if ct == "" {
		return nil
	}
	art := strings.TrimSpace(artist)
	if strings.EqualFold(art, "unknown artist") {
		art = ""
	}
	var queries []string
	if art != "" {
		queries = append(queries, ct+" "+art)
	}
	queries = append(queries, ct)

	for _, q := range queries {
		entries, err := c.search(ctx, q)
		if err != nil || len(entries) == 0 {
			continue
		}
		best := pickBestLRCLIB(entries, ct, art, durationSec)
		if best == nil {
			continue
		}
		lines, plain := parseLRC(best.SyncedLyrics)
		if len(lines) == 0 {
			continue
		}
		return &ytm.LyricsData{
			VideoID:       videoID,
			Lyrics:        plain,
			Lines:         lines,
			HasTimestamps: true,
			Source:        "Synced lyrics · LRCLIB",
		}
	}
	return nil
}
