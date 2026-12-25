package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSniff(t *testing.T) {
	ftyp := func(brand string) []byte { return []byte("\x00\x00\x00\x18ftyp" + brand + "\x00\x00\x00\x00") }
	for _, c := range []struct {
		name     string
		head     []byte
		kind     string
		loader   string
		lossless bool
	}{
		{"jpeg", []byte{0xFF, 0xD8, 0xFF, 0xE0, 0, 0x10}, KindImage, "jpegload", false},
		{"png", []byte("\x89PNG\r\n\x1a\n\x00\x00"), KindImage, "pngload", true},
		{"gif", []byte("GIF89a\x01\x00"), KindImage, "gifload", true},
		{"webp lossy", []byte("RIFF\x00\x00\x00\x00WEBPVP8 \x00\x00"), KindImage, "webpload", false},
		{"webp lossless", []byte("RIFF\x00\x00\x00\x00WEBPVP8L\x00\x00"), KindImage, "webpload", true},
		{"webp extended", []byte("RIFF\x00\x00\x00\x00WEBPVP8X\x0a\x00\x00\x00\x10\x00\x00\x00\x00\x00\x00\x00\x00\x00ALPH\x00\x00VP8L"), KindImage, "webpload", true},
		{"heic", ftyp("heic"), KindImage, "heifload", false},
		{"avif", ftyp("avif"), KindImage, "heifload", false},
		{"mp4", ftyp("isom"), KindVideo, "", false},
		{"mov", ftyp("qt  "), KindVideo, "", false},
		{"webm", []byte{0x1A, 0x45, 0xDF, 0xA3, 0x9F}, KindVideo, "", false},
		{"avi", []byte("RIFF\x00\x00\x00\x00AVI LIST"), KindVideo, "", false},
	} {
		src, ok := Sniff(c.head)
		if !ok || src.Kind != c.kind || src.Loader != c.loader || src.Lossless != c.lossless {
			t.Errorf("%s: got %+v %v", c.name, src, ok)
		}
	}
	for _, head := range []string{"", "<svg xmlns=", "%PDF-1.7", "<html>", "BM\x00\x00", "#EXTM3U\n", "ffconcat version 1.0", "RIFF\x00\x00\x00\x00WAVE"} {
		if src, ok := Sniff([]byte(head)); ok {
			t.Errorf("%q: accepted as %+v", head, src)
		}
	}
}

func TestID(t *testing.T) {
	seen := map[string]bool{}
	for range 10000 {
		id := newID()
		if !validID(id) {
			t.Fatalf("invalid id %q", id)
		}
		if seen[id] {
			t.Fatalf("duplicate id %q", id)
		}
		seen[id] = true
	}
	for _, id := range []string{"", "abc", "abcdefgh", "abc-def", "abc/def", defaultAvatar, "../abcd", "abcdéf"} {
		if validID(id) {
			t.Errorf("%q: valid", id)
		}
	}
}

func TestFullScopes(t *testing.T) {
	got := fullScopes("media:read,write  notifications:read bad PROFILE:Read")
	want := []string{"media:read", "media:write", "notifications:read", "profile:read"}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	tok := &Token{Scopes: got}
	if !tok.Can(ScopeWrite) || tok.Can("pms:read") {
		t.Error("Can")
	}
}

func TestGrants(t *testing.T) {
	for _, c := range []struct {
		scope       string
		read, write bool
	}{
		{"media:read", true, false},
		{"media:write", true, true},
		{"media:read,write", true, true},
		{"base:read", true, false},
		{"base:write", true, true},
		{"base:read,write", true, true},
		{"notifications:read profile:write", false, false},
		{"", false, false},
	} {
		tok := &Token{Scopes: fullScopes(c.scope)}
		if tok.Grants(ScopeRead) != c.read || tok.Grants(ScopeWrite) != c.write {
			t.Errorf("%q: read %v write %v, want %v %v", c.scope, tok.Grants(ScopeRead), tok.Grants(ScopeWrite), c.read, c.write)
		}
	}
}

func TestVideoFilter(t *testing.T) {
	sdr := videoFilter(&videoInfo{Transfer: "bt709"}, 1920)
	if strings.Contains(sdr, "tonemap") || !strings.HasSuffix(sdr, "format=yuv420p") {
		t.Errorf("sdr: %s", sdr)
	}
	hlg := videoFilter(&videoInfo{Transfer: "arib-std-b67", Primaries: "bt2020", Matrix: "bt2020nc"}, 1920)
	if !strings.Contains(hlg, "tin=arib-std-b67:pin=bt2020:min=bt2020nc") || !strings.Contains(hlg, "tonemap") {
		t.Errorf("hlg: %s", hlg)
	}
	// what ffprobe says goes in the filter only when zscale knows it
	odd := videoFilter(&videoInfo{Transfer: "smpte2084", Primaries: "x,scale=1:1", Matrix: "y'"}, 1920)
	if !strings.Contains(odd, "tin=smpte2084:pin=bt2020:min=bt2020nc") || strings.Contains(odd, "x,scale") {
		t.Errorf("odd: %s", odd)
	}
}

func TestConfig(t *testing.T) {
	dir := t.TempDir()
	write := func(s string) string {
		p := filepath.Join(dir, "c.json")
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	c, err := LoadConfig(write(`{"R2AccountID":"a","R2AccessKeyID":"k","R2SecretAccessKey":"s","PublicURL":"https://i.example/"}`))
	if err != nil {
		t.Fatal(err)
	}
	if c.PublicURL != "https://i.example" || c.MaxVideoSecs != 60 || c.MaxImageBytes != 20<<20 {
		t.Errorf("defaults: %+v", c)
	}
	if !strings.Contains(c.dsn(), "user='nerdz'") {
		t.Errorf("dsn: %s", c.dsn())
	}
	for _, bad := range []string{
		`{}`,
		`{"R2AccountID":"a","R2AccessKeyID":"k","R2SecretAccessKey":"s","PublicURL":"i.example"}`,
		`{"R2AccountID":"a","R2AccessKeyID":"k","R2SecretAccessKey":"s","CloudflareZoneID":"z"}`,
		`{"R2AccountID":"a","R2AccessKeyID":"k","R2SecretAccessKey":"s","MaxVideoSecs":0}`,
		`{"R2AccountID":"a","R2AccessKeyID":"k","R2SecretAccessKey":"s","Unknown":1}`,
	} {
		if _, err := LoadConfig(write(bad)); err == nil {
			t.Errorf("%s: accepted", bad)
		}
	}
}

// the same value as in nerdz-api (TestHashToken) and in the website
func TestHashToken(t *testing.T) {
	if got := hashToken("abc"); got != "sha256:ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Errorf("got %s", got)
	}
}
