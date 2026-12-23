package main

import (
	"testing"
)

func TestValidateImageURL(t *testing.T) {
	allowed := []string{
		"https://lh3.googleusercontent.com/abc=w544-h544-l90-rj",
		"https://yt3.googleusercontent.com/xyz=s544-c-k-c0x00ffffff-no-rj",
		"https://i.ytimg.com/vi/QOPTkoK0MXI/hqdefault.jpg",
		"https://yt3.ggpht.com/abc=s88-c-k-c0x00ffffff-no-rj",
		"https://www.gstatic.com/youtube/media/ytm/images/sbg/liked.png",
		"https://music.youtube.com/img/favicon_144.png",
	}
	for _, raw := range allowed {
		if _, err := validateImageURL(raw); err != nil {
			t.Fatalf("expected %q to be allowed, got error: %v", raw, err)
		}
	}

	blocked := []string{
		"",
		"javascript:alert(1)",
		"file:///etc/passwd",
		"http://127.0.0.1:8890/api/state",
		"http://169.254.169.254/latest/meta-data/",
		"https://evil-ytimg.com/foo.jpg",
		"https://googleusercontent.com.evil.com/foo.jpg",
	}
	for _, raw := range blocked {
		if _, err := validateImageURL(raw); err == nil {
			t.Fatalf("expected %q to be rejected", raw)
		}
	}
}
