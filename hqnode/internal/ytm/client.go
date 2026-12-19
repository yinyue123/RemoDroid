package ytm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var videoIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{6,20}$`)

type Track struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Artist    string `json:"artist"`
	Album     string `json:"album,omitempty"`
	Duration  int    `json:"duration"`
	Thumbnail string `json:"thumbnail,omitempty"`
}

type Playlist struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Count     string `json:"count,omitempty"`
	Thumbnail string `json:"thumbnail,omitempty"`
}

type Album struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Artist    string `json:"artist,omitempty"`
	Year      string `json:"year,omitempty"`
	Thumbnail string `json:"thumbnail,omitempty"`
}

type Artist struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Subscribers string `json:"subscribers,omitempty"`
	Thumbnail   string `json:"thumbnail,omitempty"`
}

type ArtistDetail struct {
	ID     string  `json:"id"`
	Name   string  `json:"name"`
	Tracks []Track `json:"tracks"`
	Albums []Album `json:"albums"`
}

type ShelfItem struct {
	Kind      string `json:"kind"` // track, album, artist, playlist
	ID        string `json:"id"`
	Title     string `json:"title"`
	Subtitle  string `json:"subtitle,omitempty"`
	Artist    string `json:"artist,omitempty"`
	Album     string `json:"album,omitempty"`
	Duration  int    `json:"duration,omitempty"`
	Thumbnail string `json:"thumbnail,omitempty"`
}

type ShelfSection struct {
	Title string      `json:"title"`
	Items []ShelfItem `json:"items"`
}

type MoodItem struct {
	Title  string `json:"title"`
	Params string `json:"params"`
}

type ExploreData struct {
	Sections []ShelfSection `json:"sections"`
	Moods    []MoodItem     `json:"moods"`
}

type LyricLine struct {
	Text    string `json:"text"`
	StartMs int    `json:"start_ms"`
	EndMs   int    `json:"end_ms"`
}

type LyricsData struct {
	VideoID       string      `json:"video_id"`
	Lyrics        string      `json:"lyrics"`
	Lines         []LyricLine `json:"lines"`
	HasTimestamps bool        `json:"has_timestamps"`
	Source        string      `json:"source,omitempty"`
}

type Client struct {
	HelperPath  string
	ConfigDir   string
	CookiesPath string
	HeadersPath string
	YTDLPBin    string
	PythonBin   string
	EnvWrapper  func([]string) []string
}

func NewClient(configDir, helperPath string) *Client {
	return &Client{
		HelperPath:  helperPath,
		ConfigDir:   configDir,
		CookiesPath: filepath.Join(configDir, "cookies.txt"),
		HeadersPath: filepath.Join(configDir, "ytm_headers.json"),
		YTDLPBin:    "yt-dlp",
		PythonBin:   "python3",
	}
}

func ValidVideoID(id string) bool {
	return videoIDRe.MatchString(id)
}

func (c *Client) HasCookies() bool {
	_, err := os.Stat(c.HeadersPath)
	return err == nil
}

func (c *Client) YTDLPVersion() string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, c.YTDLPBin, "--version").Output()
	if err != nil {
		return "unavailable"
	}
	return strings.TrimSpace(string(out))
}

func (c *Client) runHelper(timeout time.Duration, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmdArgs := append([]string{c.HelperPath}, args...)
	cmd := exec.CommandContext(ctx, c.PythonBin, cmdArgs...)
	env := append(os.Environ(),
		"HQNODE_YTM_HEADERS="+c.HeadersPath,
		"HQNODE_COOKIES_PATH="+c.CookiesPath,
	)
	if c.EnvWrapper != nil {
		env = c.EnvWrapper(env)
	}
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		// Try parsing structured JSON error from stdout
		var errObj struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(stdout.Bytes(), &errObj) == nil && errObj.Error != "" {
			return nil, fmt.Errorf("%s", errObj.Error)
		}
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("%s", msg)
	}
	return stdout.Bytes(), nil
}

func (c *Client) SetupCookies(rawCookies string) (int, error) {
	if err := os.MkdirAll(c.ConfigDir, 0755); err != nil {
		return 0, err
	}
	tmpPath := filepath.Join(c.ConfigDir, "cookies_upload.tmp")
	if err := os.WriteFile(tmpPath, []byte(rawCookies), 0600); err != nil {
		return 0, err
	}
	defer os.Remove(tmpPath)

	out, err := c.runHelper(60*time.Second, "setup_cookies", tmpPath, c.CookiesPath, c.HeadersPath)
	if err != nil {
		return 0, err
	}
	var res struct {
		OK               bool `json:"ok"`
		LikedSampleCount int  `json:"liked_sample_count"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return 0, err
	}
	return res.LikedSampleCount, nil
}

func (c *Client) ClearCookies() {
	_ = os.Remove(c.CookiesPath)
	_ = os.Remove(c.HeadersPath)
}

func (c *Client) Search(query, filter string, limit int) ([]Track, error) {
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	if filter != "videos" {
		filter = "songs"
	}
	out, err := c.runHelper(25*time.Second, "search", query, filter, strconv.Itoa(limit))
	if err == nil {
		var res struct {
			Tracks []Track `json:"tracks"`
		}
		if json.Unmarshal(out, &res) == nil && len(res.Tracks) > 0 {
			return res.Tracks, nil
		}
	}
	// Fallback to yt-dlp search if ytmusicapi fails
	return c.searchWithYTDLP(query, limit)
}

func (c *Client) searchWithYTDLP(query string, limit int) ([]Track, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	args := []string{
		"--js-runtimes", "node",
		"--flat-playlist",
		"--no-warnings",
		"--dump-json",
		fmt.Sprintf("ytsearch%d:%s", limit, query),
	}
	if _, err := os.Stat(c.CookiesPath); err == nil {
		args = append([]string{"--cookies", c.CookiesPath}, args...)
	}
	cmd := exec.CommandContext(ctx, c.YTDLPBin, args...)
	if c.EnvWrapper != nil {
		cmd.Env = c.EnvWrapper(os.Environ())
	}
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("yt-dlp search failed: %w", err)
	}
	var tracks []Track
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var item struct {
			ID       string  `json:"id"`
			Title    string  `json:"title"`
			Uploader string  `json:"uploader"`
			Channel  string  `json:"channel"`
			Duration float64 `json:"duration"`
		}
		if json.Unmarshal([]byte(line), &item) != nil || item.ID == "" {
			continue
		}
		artist := item.Uploader
		if artist == "" {
			artist = item.Channel
		}
		tracks = append(tracks, Track{
			ID:        item.ID,
			Title:     item.Title,
			Artist:    artist,
			Duration:  int(item.Duration),
			Thumbnail: fmt.Sprintf("https://i.ytimg.com/vi/%s/hqdefault.jpg", item.ID),
		})
	}
	return tracks, nil
}

func (c *Client) LikedSongs(limit int) ([]Track, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	out, err := c.runHelper(30*time.Second, "liked", strconv.Itoa(limit))
	if err != nil {
		return nil, err
	}
	var res struct {
		Tracks []Track `json:"tracks"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return nil, err
	}
	return res.Tracks, nil
}

func (c *Client) LibraryPlaylists(limit int) ([]Playlist, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	out, err := c.runHelper(30*time.Second, "playlists", strconv.Itoa(limit))
	if err != nil {
		return nil, err
	}
	var res struct {
		Playlists []Playlist `json:"playlists"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return nil, err
	}
	return res.Playlists, nil
}

func (c *Client) PlaylistTracks(playlistID string, limit int) (string, []Track, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	out, err := c.runHelper(35*time.Second, "playlist", playlistID, strconv.Itoa(limit))
	if err != nil {
		return "", nil, err
	}
	var res struct {
		Title  string  `json:"title"`
		Tracks []Track `json:"tracks"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return "", nil, err
	}
	return res.Title, res.Tracks, nil
}

func (c *Client) Radio(videoID string, limit int) ([]Track, error) {
	if !ValidVideoID(videoID) {
		return nil, fmt.Errorf("invalid video id")
	}
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	out, err := c.runHelper(25*time.Second, "radio", videoID, strconv.Itoa(limit))
	if err != nil {
		return nil, err
	}
	var res struct {
		Tracks []Track `json:"tracks"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return nil, err
	}
	return res.Tracks, nil
}

func (c *Client) LibraryAlbums(limit int) ([]Album, error) {
	if limit <= 0 || limit > 150 {
		limit = 60
	}
	out, err := c.runHelper(30*time.Second, "albums", strconv.Itoa(limit))
	if err != nil {
		return nil, err
	}
	var res struct {
		Albums []Album `json:"albums"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return nil, err
	}
	return res.Albums, nil
}

func (c *Client) AlbumTracks(browseID string) (string, []Track, error) {
	out, err := c.runHelper(30*time.Second, "album", browseID)
	if err != nil {
		return "", nil, err
	}
	var res struct {
		Title  string  `json:"title"`
		Tracks []Track `json:"tracks"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return "", nil, err
	}
	return res.Title, res.Tracks, nil
}

func (c *Client) LibraryArtists(limit int) ([]Artist, error) {
	if limit <= 0 || limit > 150 {
		limit = 60
	}
	out, err := c.runHelper(35*time.Second, "artists", strconv.Itoa(limit))
	if err != nil {
		return nil, err
	}
	var res struct {
		Artists []Artist `json:"artists"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return nil, err
	}
	return res.Artists, nil
}

func (c *Client) ArtistDetail(channelID string) (*ArtistDetail, error) {
	out, err := c.runHelper(30*time.Second, "artist", channelID)
	if err != nil {
		return nil, err
	}
	var res ArtistDetail
	if err := json.Unmarshal(out, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) LibrarySongs(limit int) ([]Track, error) {
	if limit <= 0 || limit > 300 {
		limit = 100
	}
	out, err := c.runHelper(30*time.Second, "library_songs", strconv.Itoa(limit))
	if err != nil {
		return nil, err
	}
	var res struct {
		Tracks []Track `json:"tracks"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return nil, err
	}
	return res.Tracks, nil
}

func (c *Client) Home(limit int) ([]ShelfSection, error) {
	if limit <= 0 || limit > 12 {
		limit = 6
	}
	out, err := c.runHelper(35*time.Second, "home", strconv.Itoa(limit))
	if err != nil {
		return nil, err
	}
	var res struct {
		Sections []ShelfSection `json:"sections"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return nil, err
	}
	return res.Sections, nil
}

func (c *Client) Explore() (*ExploreData, error) {
	out, err := c.runHelper(35*time.Second, "explore")
	if err != nil {
		return nil, err
	}
	var res ExploreData
	if err := json.Unmarshal(out, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) MoodPlaylists(params string) ([]Playlist, error) {
	out, err := c.runHelper(30*time.Second, "mood", params)
	if err != nil {
		return nil, err
	}
	var res struct {
		Playlists []Playlist `json:"playlists"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return nil, err
	}
	return res.Playlists, nil
}

func (c *Client) YouTubeHome(limit int) ([]Track, error) {
	if limit <= 0 || limit > 100 {
		limit = 40
	}
	out, err := c.runHelper(35*time.Second, "yt_home", strconv.Itoa(limit))
	if err != nil {
		return nil, err
	}
	var res struct {
		Tracks []Track `json:"tracks"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return nil, err
	}
	return res.Tracks, nil
}

func (c *Client) YouTubePlaylists(limit int) ([]Playlist, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	out, err := c.runHelper(35*time.Second, "yt_playlists", strconv.Itoa(limit))
	if err != nil {
		return nil, err
	}
	var res struct {
		Playlists []Playlist `json:"playlists"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return nil, err
	}
	return res.Playlists, nil
}

func (c *Client) YouTubePlaylistTracks(playlistID string, limit int) (string, []Track, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	out, err := c.runHelper(35*time.Second, "yt_playlist", playlistID, strconv.Itoa(limit))
	if err != nil {
		return "", nil, err
	}
	var res struct {
		Title  string  `json:"title"`
		Tracks []Track `json:"tracks"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return "", nil, err
	}
	return res.Title, res.Tracks, nil
}

func (c *Client) Lyrics(videoID, title, artist string) (*LyricsData, error) {
	if !ValidVideoID(videoID) {
		return nil, fmt.Errorf("invalid video id")
	}
	out, err := c.runHelper(25*time.Second, "lyrics", videoID, title, artist)
	if err != nil {
		return nil, err
	}
	var res LyricsData
	if err := json.Unmarshal(out, &res); err != nil {
		return nil, err
	}
	if res.Lines == nil {
		res.Lines = []LyricLine{}
	}
	return &res, nil
}
