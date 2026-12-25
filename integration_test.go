package main

// The tests of the service with a database and the tools: MEDIA_TEST_DSN names a database
// for the tests (its name must contain "test": the tables are emptied), and vips, vipsheader,
// ffmpeg and ffprobe are in PATH, the versions of the image (ci/test.sh runs them in it).

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type memBucket struct {
	mu      sync.Mutex
	objects map[string][]byte
	types   map[string]string
}

func newMemBucket() *memBucket {
	return &memBucket{objects: map[string][]byte{}, types: map[string]string{}}
}

func (b *memBucket) Put(_ context.Context, key, path, contentType string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.objects[key], b.types[key] = data, contentType
	return nil
}

func (b *memBucket) Delete(_ context.Context, key string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.objects, key)
	delete(b.types, key)
	return nil
}

func (b *memBucket) get(key string) ([]byte, string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.objects[key], b.types[key]
}

type recPurger struct {
	mu   sync.Mutex
	urls []string
}

func (p *recPurger) Purge(_ context.Context, urls []string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.urls = append(p.urls, urls...)
	return nil
}

type env struct {
	t      *testing.T
	store  *Store
	bucket *memBucket
	purger *recPurger
	srv    *Server
	url    string
}

// setup starts the service on an empty database, with change applied to its configuration.
func setup(t *testing.T, change func(*Config)) *env {
	dsn := os.Getenv("MEDIA_TEST_DSN")
	if dsn == "" {
		t.Skip("MEDIA_TEST_DSN not set")
	}
	for _, tool := range []string{"vips", "vipsheader", "ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not in PATH", tool)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	store, err := OpenStore(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	var name string
	if err := store.db.QueryRow(`SELECT current_database()`).Scan(&name); err != nil || !strings.Contains(name, "test") {
		t.Fatalf("MEDIA_TEST_DSN: the database %q is not a test database (%v)", name, err)
	}
	// the tables of nerdz the service reads, as much of them as it reads
	if _, err := store.db.Exec(`
		CREATE TABLE IF NOT EXISTS users (counter bigint PRIMARY KEY, avatar varchar(16) NOT NULL DEFAULT '');
		CREATE TABLE IF NOT EXISTS oauth2_clients (id bigint PRIMARY KEY);
		CREATE TABLE IF NOT EXISTS oauth2_access (
			id bigserial PRIMARY KEY, client_id bigint NOT NULL, access_token text NOT NULL,
			created_at timestamp without time zone DEFAULT timezone('utc'::text, now()) NOT NULL,
			expires_in bigint NOT NULL, scope text NOT NULL, user_id bigint NOT NULL);
		CREATE TABLE IF NOT EXISTS reaction_images (
			name varchar(32) NOT NULL UNIQUE, media varchar(48) NOT NULL UNIQUE,
			"from" bigint REFERENCES users(counter) ON DELETE CASCADE, width integer NOT NULL, height integer NOT NULL);
		-- user 2 has too few comments to upload reactions
		CREATE OR REPLACE FUNCTION reaction_upload_missing(me bigint) RETURNS bigint LANGUAGE sql AS
			'SELECT CASE me WHEN 2 THEN 7 ELSE 0 END::bigint';
		TRUNCATE media, media_uploads, users, oauth2_clients, oauth2_access, reaction_images;
		INSERT INTO reaction_images VALUES ('heart', 'reaction-heart', NULL, 96, 96);
		INSERT INTO users VALUES (1), (2);
		INSERT INTO oauth2_clients VALUES (1);
		INSERT INTO oauth2_access (client_id, access_token, expires_in, scope, user_id) VALUES
			(1, 'write1', 3600, 'media:write', 1),
			(1, 'read1', 3600, 'media:read', 1),
			(1, 'sha256:' || encode(sha256('hashed1'), 'hex'), 3600, 'media:read', 1),
			(1, 'all2', 3600, 'media:read,write profile:read', 2),
			(1, 'stream1', 3600, 'notifications:read', 1),
			(1, 'expired1', 1, 'media:write', 1);
		UPDATE oauth2_access SET created_at = created_at - INTERVAL '1 hour' WHERE access_token = 'expired1';`); err != nil {
		t.Fatal(err)
	}

	cfg := defaultConfig()
	cfg.TempDir = t.TempDir()
	cfg.PublicURL = "https://i.example"
	cfg.VideoThreads = 2
	if change != nil {
		change(&cfg)
	}
	e := &env{t: t, store: store, bucket: newMemBucket(), purger: &recPurger{}}
	e.srv = NewServer(&cfg, store, e.bucket, e.purger, slog.New(slog.NewTextHandler(io.Discard, nil)))
	e.srv.Start(ctx)
	hs := httptest.NewServer(e.srv.Handler())
	t.Cleanup(hs.Close)
	e.url = hs.URL
	return e
}

type apiResponse struct {
	Data    json.RawMessage `json:"data"`
	Message string          `json:"message"`
	Status  int             `json:"status"`
	Success bool            `json:"success"`
}

// do sends a request with the token (none when empty): the status and the response.
func (e *env) do(method, path, token, contentType string, body io.Reader) (int, apiResponse) {
	e.t.Helper()
	req, err := http.NewRequest(method, e.url+path, body)
	if err != nil {
		e.t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var r apiResponse
	if err := json.NewDecoder(res.Body).Decode(&r); err != nil {
		e.t.Fatalf("%s %s: %d, not JSON: %v", method, path, res.StatusCode, err)
	}
	if r.Status != res.StatusCode || r.Success != (res.StatusCode < 400) {
		e.t.Errorf("%s %s: envelope %+v of a %d", method, path, r, res.StatusCode)
	}
	return res.StatusCode, r
}

// upload sends the file in a multipart form.
func (e *env) upload(token string, file []byte) (int, *MediaJSON, string) {
	e.t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("other", "ignored")
	fw, _ := mw.CreateFormFile("file", "whatever.bin")
	_, _ = fw.Write(file)
	_ = mw.Close()
	status, r := e.do(http.MethodPost, "/v1/media", token, mw.FormDataContentType(), &buf)
	var m MediaJSON
	if r.Success {
		if err := json.Unmarshal(r.Data, &m); err != nil {
			e.t.Fatal(err)
		}
	}
	return status, &m, r.Message
}

func (e *env) get(token, id string) (int, *MediaJSON) {
	e.t.Helper()
	status, r := e.do(http.MethodGet, "/v1/media/"+id, token, "", nil)
	var m MediaJSON
	if r.Success {
		_ = json.Unmarshal(r.Data, &m)
	}
	return status, &m
}

// header is what vipsheader -a says of an image.
func header(t *testing.T, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "image.webp")
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("vipsheader", "-a", p).CombinedOutput()
	if err != nil {
		t.Fatalf("vipsheader: %v: %s", err, out)
	}
	return string(out)
}

// exifSegment is an APP1 EXIF segment with a camera, an author and an orientation (6: the
// image is shown turned by 90°).
func exifSegment() []byte {
	type entry struct {
		tag, typ uint16
		count    uint32
		val      []byte
	}
	entries := []entry{
		{0x010F, 2, 6, []byte("Apple\x00")},              // Make
		{0x0112, 3, 1, []byte{6, 0, 0, 0}},               // Orientation
		{0x013B, 2, 12, []byte("Secret Name\x00")},       // Artist
		{0x8298, 2, 15, []byte("Do not publish\x00")},    // Copyright
		{0x9C9B, 1, 4, []byte{'P', 0, 'r', 0}},           // XPTitle
		{0x013C, 2, 16, []byte("Host computer 1\x00")},   // HostComputer
		{0xA430, 2, 13, []byte("Owner of it!\x00")},      // CameraOwnerName
		{0x0131, 2, 10, []byte("Software\x00\x00")[:10]}, // Software
	}
	le := binary.LittleEndian
	tiff := []byte{'I', 'I', 42, 0, 8, 0, 0, 0}
	ifd := le.AppendUint16(nil, uint16(len(entries)))
	data := []byte{}
	off := uint32(8 + 2 + 12*len(entries) + 4)
	// the entries of an IFD are sorted by tag
	for i := range entries {
		for j := i + 1; j < len(entries); j++ {
			if entries[j].tag < entries[i].tag {
				entries[i], entries[j] = entries[j], entries[i]
			}
		}
	}
	for _, en := range entries {
		ifd = le.AppendUint16(ifd, en.tag)
		ifd = le.AppendUint16(ifd, en.typ)
		ifd = le.AppendUint32(ifd, en.count)
		if len(en.val) <= 4 {
			ifd = append(ifd, append(en.val, make([]byte, 4-len(en.val))...)...)
			continue
		}
		ifd = le.AppendUint32(ifd, off+uint32(len(data)))
		data = append(data, en.val...)
		if len(data)%2 == 1 {
			data = append(data, 0)
		}
	}
	ifd = le.AppendUint32(ifd, 0)
	payload := append(append(append([]byte("Exif\x00\x00"), tiff...), ifd...), data...)
	seg := []byte{0xFF, 0xE1}
	seg = binary.BigEndian.AppendUint16(seg, uint16(len(payload)+2))
	return append(seg, payload...)
}

func picture(w, h int) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Set(x, y, color.RGBA{uint8(x * 255 / w), uint8(y * 255 / h), 128, 255})
		}
	}
	return img
}

// photo is a w × h JPEG with EXIF: shown upright it is h × w.
func photo(t *testing.T, w, h int) []byte {
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, picture(w, h), &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	j := buf.Bytes()
	return append(append(append([]byte{}, j[:2]...), exifSegment()...), j[2:]...)
}

// clip is a MOV of secs seconds, 320×240 turned by 90° (shown 240×320), with a location
// and a creation date.
func clip(t *testing.T, secs int) []byte {
	p := filepath.Join(t.TempDir(), "clip.mov")
	out, err := exec.Command("ffmpeg", "-nostdin", "-loglevel", "error", "-y",
		"-display_rotation", "90", "-f", "lavfi", "-i", "testsrc2=s=320x240:r=25",
		"-f", "lavfi", "-i", "sine=f=440:r=44100", "-t", fmt.Sprint(secs),
		"-c:v", "mpeg4", "-q:v", "5", "-c:a", "aac",
		"-metadata", "location=+45.4642+009.1900/", "-metadata", "com.apple.quicktime.location.ISO6709=+45.4642+009.1900/",
		"-metadata", "creation_time=2026-01-01T10:00:00Z", "-metadata", "title=Secret title",
		"-movflags", "use_metadata_tags", p).CombinedOutput()
	if err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, out)
	}
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestAuth(t *testing.T) {
	e := setup(t, nil)
	for _, c := range []struct {
		method, token string
		want          int
	}{
		{http.MethodGet, "", 401},
		{http.MethodGet, "nope", 401},
		{http.MethodPost, "expired1", 401},
		{http.MethodGet, "stream1", 403},
		{http.MethodPost, "stream1", 403},
		{http.MethodPost, "read1", 403},
		{http.MethodGet, "read1", 200},
		{http.MethodGet, "write1", 200}, // write grants read
		{http.MethodGet, "hashed1", 200},
		{http.MethodGet, hashToken("hashed1"), 401}, // who reads the database can't use it
	} {
		if got, r := e.do(c.method, "/v1/media", c.token, "", nil); got != c.want {
			t.Errorf("%s with %q: got %d (%s), want %d", c.method, c.token, got, r.Message, c.want)
		}
	}
	// the preflight of a browser
	req, _ := http.NewRequest(http.MethodOptions, e.url+"/v1/media", nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != 204 || !strings.Contains(res.Header.Get("Access-Control-Allow-Headers"), "Authorization") {
		t.Errorf("preflight: %d %v", res.StatusCode, res.Header)
	}
}

func TestImages(t *testing.T) {
	e := setup(t, func(c *Config) { c.MaxImageBytes = 1 << 20 })

	// a photo: no metadata left, turned upright, lossy, with its thumbnail
	status, m, msg := e.upload("write1", photo(t, 640, 320))
	if status != 201 || m.Status != StatusReady || m.Type != KindImage {
		t.Fatalf("photo: %d %s %+v", status, msg, m)
	}
	if m.Width != 320 || m.Height != 640 {
		t.Errorf("photo: %d×%d, want 320×640 (upright)", m.Width, m.Height)
	}
	if m.URL != "https://i.example/"+m.ID+".webp" || m.Thumbnail != "https://i.example/"+m.ID+".thumb.webp" || m.Poster != "" {
		t.Errorf("photo: urls %+v", m)
	}
	data, ct := e.bucket.get(m.ID + ".webp")
	if ct != "image/webp" || !bytes.HasPrefix(data, []byte("RIFF")) {
		t.Fatalf("photo: stored %q %q", ct, data[:min(len(data), 16)])
	}
	h := header(t, data)
	for _, leak := range []string{"exif", "xmp", "iptc", "icc", "orientation", "Apple", "Secret"} {
		if strings.Contains(strings.ToLower(h), strings.ToLower(leak)) {
			t.Errorf("photo: %q left in the stored file:\n%s", leak, h)
		}
	}
	for _, leak := range []string{"Exif", "Apple", "Secret Name", "Owner of it", "XMP"} {
		if bytes.Contains(data, []byte(leak)) {
			t.Errorf("photo: %q in the bytes of the stored file", leak)
		}
	}
	if bytes.Contains(data, []byte("VP8L")) {
		t.Error("photo: stored lossless")
	}
	thumb, _ := e.bucket.get(m.ID + ".thumb.webp")
	if th := header(t, thumb); !strings.Contains(th, "width: 200") || !strings.Contains(th, "height: 400") {
		t.Errorf("thumbnail: %s", th)
	}

	// a screenshot: lossless
	var buf bytes.Buffer
	_ = png.Encode(&buf, picture(300, 200))
	status, shot, msg := e.upload("write1", buf.Bytes())
	if status != 201 || shot.Width != 300 || shot.Height != 200 {
		t.Fatalf("png: %d %s %+v", status, msg, shot)
	}
	if data, _ := e.bucket.get(shot.ID + ".webp"); !bytes.Contains(data[:64], []byte("VP8L")) {
		t.Error("png: not stored lossless")
	}

	// refused
	if status, _, msg := e.upload("write1", []byte("<svg xmlns='http://www.w3.org/2000/svg'/>")); status != 415 {
		t.Errorf("svg: %d %s", status, msg)
	}
	if status, _, msg := e.upload("write1", nil); status != 400 {
		t.Errorf("empty: %d %s", status, msg)
	}
	big := append(photo(t, 64, 64), make([]byte, 1<<20)...)
	if status, _, msg := e.upload("write1", big); status != 413 {
		t.Errorf("too large: %d %s", status, msg)
	}
	broken := []byte{0xFF, 0xD8, 0xFF, 0xE0, 1, 2, 3, 4, 5, 6}
	if status, _, msg := e.upload("write1", broken); status != 422 {
		t.Errorf("broken jpeg: %d %s", status, msg)
	}
	// a raw body works too
	status, r := e.do(http.MethodPost, "/v1/media", "write1", "image/jpeg", bytes.NewReader(photo(t, 32, 32)))
	if status != 201 {
		t.Errorf("raw body: %d %s", status, r.Message)
	}

	// the list: the newest first, only the owner's, by pages
	var list []MediaJSON
	_, r = e.do(http.MethodGet, "/v1/media?n=2", "read1", "", nil)
	_ = json.Unmarshal(r.Data, &list)
	if len(list) != 2 || list[1].ID != shot.ID {
		t.Fatalf("list: %+v", list)
	}
	_, r = e.do(http.MethodGet, "/v1/media?n=2&older="+list[1].ID, "read1", "", nil)
	list = nil
	_ = json.Unmarshal(r.Data, &list)
	if len(list) != 1 || list[0].ID != m.ID {
		t.Errorf("list, older: %+v", list)
	}
	_, r = e.do(http.MethodGet, "/v1/media", "all2", "", nil)
	if string(r.Data) != "[]" {
		t.Errorf("list of another user: %s", r.Data)
	}

	// only the owner reads and deletes
	if status, _ := e.get("all2", m.ID); status != 404 {
		t.Errorf("get by another user: %d", status)
	}
	if status, _ := e.do(http.MethodDelete, "/v1/media/"+m.ID, "all2", "", nil); status != 404 {
		t.Errorf("delete by another user: %d", status)
	}
	if status, _ := e.do(http.MethodDelete, "/v1/media/"+m.ID, "read1", "", nil); status != 403 {
		t.Errorf("delete with media:read: %d", status)
	}
	if status, r := e.do(http.MethodDelete, "/v1/media/"+m.ID, "write1", "", nil); status != 200 {
		t.Fatalf("delete: %d %s", status, r.Message)
	}
	for _, k := range keys(m.ID, KindImage) {
		if data, _ := e.bucket.get(k); data != nil {
			t.Errorf("delete: %s still in the bucket", k)
		}
	}
	if len(e.purger.urls) != 2 || e.purger.urls[0] != m.URL {
		t.Errorf("delete: purged %v", e.purger.urls)
	}
	if status, _ := e.get("write1", m.ID); status != 404 {
		t.Errorf("get after delete: %d", status)
	}
}

// putAvatar sends the picture as the body of the request.
func (e *env) putAvatar(token string, file []byte) (int, *AvatarJSON, string) {
	e.t.Helper()
	status, r := e.do(http.MethodPut, "/v1/media/avatar", token, "application/octet-stream", bytes.NewReader(file))
	var a AvatarJSON
	if r.Success {
		if err := json.Unmarshal(r.Data, &a); err != nil {
			e.t.Fatal(err)
		}
	}
	return status, &a, r.Message
}

// avatarOf is users.avatar, that the website and nerdz-api read.
func (e *env) avatarOf(user int) string {
	e.t.Helper()
	var a string
	if err := e.store.db.QueryRow(`SELECT avatar FROM users WHERE counter = $1`, user).Scan(&a); err != nil {
		e.t.Fatal(err)
	}
	return a
}

func TestAvatar(t *testing.T) {
	e := setup(t, nil)
	if err := e.srv.StoreDefaultAvatar(context.Background()); err != nil {
		t.Fatal(err)
	}

	// refused: nothing changes
	if status, _, _ := e.putAvatar("read1", photo(t, 64, 64)); status != 403 {
		t.Errorf("media:read: %d", status)
	}
	if status, _, _ := e.putAvatar("write1", []byte("<svg/>")); status != 415 {
		t.Errorf("svg: %d", status)
	}
	if status, _, _ := e.putAvatar("write1", clip(t, 1)); status != 415 {
		t.Errorf("video: %d", status)
	}
	if status, _, _ := e.putAvatar("write1", []byte{0xFF, 0xD8, 0xFF, 0xE0, 1, 2, 3, 4, 5, 6}); status != 422 {
		t.Errorf("broken: %d", status)
	}
	if a := e.avatarOf(1); a != "" {
		t.Fatalf("refused, but users.avatar is %q", a)
	}

	// a large photo and a tiny one: every size, square, lossy, no metadata
	var previous string
	for _, src := range [][]byte{photo(t, 1200, 700), photo(t, 40, 30)} {
		status, a, msg := e.putAvatar("write1", src)
		if status != 200 || a.Default {
			t.Fatalf("put: %d %s %+v", status, msg, a)
		}
		id := e.avatarOf(1)
		if !validID(id) || a.URL != "https://i.example/"+id+".256.webp" || a.Sizes[64] != "https://i.example/"+id+".64.webp" {
			t.Fatalf("users.avatar %q, answer %+v", id, a)
		}
		for _, side := range avatarSides {
			data, ct := e.bucket.get(avatarKey(id, side))
			if ct != "image/webp" || bytes.Contains(data, []byte("VP8L")) || bytes.Contains(data, []byte("Exif")) {
				t.Errorf("%d: stored %q, %d bytes", side, ct, len(data))
			}
			if h := header(t, data); !strings.Contains(h, fmt.Sprintf("width: %d\n", side)) || !strings.Contains(h, fmt.Sprintf("height: %d\n", side)) {
				t.Errorf("%d: %s", side, h)
			}
		}
		// the previous one is gone, from the bucket and from the cache
		if previous != "" {
			if data, _ := e.bucket.get(avatarKey(previous, 256)); data != nil {
				t.Error("the previous picture is still in the bucket")
			}
			if len(e.purger.urls) != len(avatarSides) {
				t.Errorf("purged %v", e.purger.urls)
			}
		}
		previous = id
	}

	// it is not one of the user's files
	if _, r := e.do(http.MethodGet, "/v1/media", "write1", "", nil); string(r.Data) != "[]" {
		t.Errorf("list: %s", r.Data)
	}
	if status, _ := e.do(http.MethodDelete, "/v1/media/"+previous, "write1", "", nil); status != 404 {
		t.Errorf("deleted as a file: %d", status)
	}

	// removed: the default one, that is there; twice is fine
	for range 2 {
		status, r := e.do(http.MethodDelete, "/v1/media/avatar", "write1", "", nil)
		var a AvatarJSON
		_ = json.Unmarshal(r.Data, &a)
		if status != 200 || !a.Default || a.Sizes[128] != "https://i.example/avatar.128.webp" || e.avatarOf(1) != defaultAvatar {
			t.Fatalf("delete: %d %+v, users.avatar %q", status, a, e.avatarOf(1))
		}
	}
	for _, side := range avatarSides {
		data, _ := e.bucket.get(avatarKey(defaultAvatar, side))
		if h := header(t, data); !strings.Contains(h, fmt.Sprintf("width: %d\n", side)) {
			t.Errorf("default %d: %s", side, h)
		}
	}
	if len(e.bucket.objects) != len(avatarSides) {
		t.Errorf("left in the bucket: %d objects", len(e.bucket.objects))
	}

	// the user is deleted: the sweep deletes the picture
	if status, _, msg := e.putAvatar("all2", photo(t, 64, 64)); status != 200 {
		t.Fatalf("%d %s", status, msg)
	}
	if _, err := e.store.db.Exec(`DELETE FROM users WHERE counter = 2`); err != nil {
		t.Fatal(err)
	}
	e.srv.sweepOnce(context.Background())
	if len(e.bucket.objects) != len(avatarSides) {
		t.Errorf("after the sweep: %d objects", len(e.bucket.objects))
	}
}

// gifClip is an animated GIF of one second.
func gifClip(t *testing.T) []byte {
	t.Helper()
	p := filepath.Join(t.TempDir(), "anim.gif")
	if out, err := exec.Command("ffmpeg", "-nostdin", "-loglevel", "error", "-y", "-f", "lavfi",
		"-i", "testsrc2=s=160x120:r=10", "-t", "1", p).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, out)
	}
	gif, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return gif
}

func TestGIF(t *testing.T) {
	e := setup(t, nil)
	status, m, msg := e.upload("write1", gifClip(t))
	if status != 201 || m.Width != 160 || m.Height != 120 {
		t.Fatalf("gif: %d %s %+v", status, msg, m)
	}
	data, _ := e.bucket.get(m.ID + ".webp")
	if !bytes.Contains(data, []byte("ANIM")) || !bytes.Contains(data, []byte("VP8L")) {
		t.Error("gif: not stored as a lossless animation")
	}
}

func TestVideo(t *testing.T) {
	e := setup(t, func(c *Config) { c.MaxVideoSecs = 3 })

	if status, _, msg := e.upload("write1", clip(t, 5)); status != 413 {
		t.Errorf("too long: %d %s", status, msg)
	}

	status, m, msg := e.upload("write1", clip(t, 2))
	if status != 202 || m.Status != StatusProcessing || m.Type != KindVideo {
		t.Fatalf("video: %d %s %+v", status, msg, m)
	}
	deadline := time.Now().Add(2 * time.Minute)
	for m.Status == StatusProcessing && time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond)
		_, m = e.get("write1", m.ID)
	}
	if m.Status != StatusReady {
		t.Fatalf("video: %+v", m)
	}
	if m.Width != 240 || m.Height != 320 || m.Duration < 1.9 || m.Duration > 2.1 {
		t.Errorf("video: %d×%d %.2fs, want 240×320 2s", m.Width, m.Height, m.Duration)
	}
	if m.URL != "https://i.example/"+m.ID+".webm" || m.Poster != "https://i.example/"+m.ID+".poster.webp" || m.Mime != "video/webm" {
		t.Errorf("video: urls %+v", m)
	}
	data, ct := e.bucket.get(m.ID + ".webm")
	if ct != "video/webm" || data == nil {
		t.Fatalf("video: stored %q", ct)
	}
	for _, leak := range []string{"45.4642", "location", "Secret title", "2026-01-01", "creation_time"} {
		if bytes.Contains(data, []byte(leak)) {
			t.Errorf("video: %q in the stored file", leak)
		}
	}
	p := filepath.Join(t.TempDir(), "out.webm")
	_ = os.WriteFile(p, data, 0o600)
	out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream=codec_name", "-of", "csv=p=0", p).Output()
	if err != nil || strings.Fields(string(out))[0] != "vp9" || strings.Fields(string(out))[1] != "opus" {
		t.Errorf("video: streams %q %v", out, err)
	}
	poster, _ := e.bucket.get(m.ID + ".poster.webp")
	if h := header(t, poster); !strings.Contains(h, "width: 240") || !strings.Contains(h, "height: 320") {
		t.Errorf("poster: %s", h)
	}
	if thumb, _ := e.bucket.get(m.ID + ".thumb.webp"); thumb == nil {
		t.Error("no thumbnail")
	}

	// deleted while it is processed: nothing is left
	status, m2, _ := e.upload("write1", clip(t, 2))
	if status != 202 {
		t.Fatal(status)
	}
	if status, _ := e.do(http.MethodDelete, "/v1/media/"+m2.ID, "write1", "", nil); status != 200 {
		t.Fatal(status)
	}
	time.Sleep(5 * time.Second)
	for _, k := range keys(m2.ID, KindVideo) {
		if data, _ := e.bucket.get(k); data != nil {
			t.Errorf("deleted while processing: %s in the bucket", k)
		}
	}
}

func TestQuotaAndSweep(t *testing.T) {
	e := setup(t, func(c *Config) { c.DailyUploads = 2 })
	var ids []string
	for range 2 {
		status, m, msg := e.upload("all2", photo(t, 16, 16))
		if status != 201 {
			t.Fatalf("%d %s", status, msg)
		}
		ids = append(ids, m.ID)
	}
	if status, _, _ := e.upload("all2", photo(t, 16, 16)); status != 429 {
		t.Errorf("over the daily limit: %d", status)
	}

	// the user is deleted: the sweep deletes the files
	if _, err := e.store.db.Exec(`DELETE FROM users WHERE counter = 2`); err != nil {
		t.Fatal(err)
	}
	e.srv.sweepOnce(context.Background())
	for _, id := range ids {
		if data, _ := e.bucket.get(id + ".webp"); data != nil {
			t.Errorf("%s: still in the bucket", id)
		}
	}
	var n int
	_ = e.store.db.QueryRow(`SELECT count(*) FROM media`).Scan(&n)
	if n != 0 {
		t.Errorf("%d rows left", n)
	}
}

// The daily limit counts the deleted files, and the parallel uploads.
func TestQuotaDeletedAndParallel(t *testing.T) {
	e := setup(t, func(c *Config) { c.DailyUploads = 3 })
	status, m, msg := e.upload("write1", photo(t, 16, 16))
	if status != 201 {
		t.Fatalf("%d %s", status, msg)
	}
	if status, _ := e.do(http.MethodDelete, "/v1/media/"+m.ID, "write1", "", nil); status != 200 {
		t.Fatal(status)
	}
	file := photo(t, 16, 16)
	got := make(chan int, 6)
	for range cap(got) {
		go func() {
			status, _ := e.do(http.MethodPost, "/v1/media", "write1", "application/octet-stream", bytes.NewReader(file))
			got <- status
		}()
	}
	count := map[int]int{}
	for range cap(got) {
		count[<-got]++
	}
	if count[201] != 2 || count[429] != 4 {
		t.Errorf("after 1 of 3 uploads, deleted, 6 parallel ones answered %v: want 2 created and 4 refused", count)
	}
}

func TestReactions(t *testing.T) {
	e := setup(t, nil)
	put := func(token, name string, file []byte) (int, *ReactionJSON, string) {
		t.Helper()
		status, r := e.do(http.MethodPut, "/v1/media/reactions/"+name, token, "application/octet-stream", bytes.NewReader(file))
		var j ReactionJSON
		if r.Success {
			if err := json.Unmarshal(r.Data, &j); err != nil {
				t.Fatal(err)
			}
		}
		return status, &j, r.Message
	}
	rows := func(table string) (n int) {
		t.Helper()
		if err := e.store.db.QueryRow(`SELECT count(*) FROM ` + table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// the basic set: an animation and a still for each
	if err := e.srv.StoreBasicReactions(context.Background()); err != nil {
		t.Fatal(err)
	}
	basic := len(e.bucket.objects)
	if data, ct := e.bucket.get("reaction-heart.webp"); basic != 40 || ct != "image/webp" || !bytes.Contains(data, []byte("ANIM")) {
		t.Fatalf("the basic set: %d objects, heart %q", basic, ct)
	}
	if data, _ := e.bucket.get("reaction-heart.thumb.webp"); data == nil || bytes.Contains(data, []byte("ANIM")) {
		t.Error("the still of heart")
	}

	// refused: nothing is stored
	gif := gifClip(t)
	for _, c := range []struct {
		token, name string
		file        []byte
		status      int
	}{
		{"read1", "party_cat", gif, 403},
		{"all2", "party_cat", gif, 403}, // too few comments
		{"write1", "heart", gif, 409},
		{"write1", "Party", gif, 400},
		{"write1", "x", gif, 400},
		{"write1", "party_cat", []byte("<svg/>"), 415},
		{"write1", "party_cat", clip(t, 1), 415},
		{"write1", "party_cat", []byte("GIF89a broken"), 422},
	} {
		if status, _, msg := put(c.token, c.name, c.file); status != c.status {
			t.Errorf("%s %s: %d %s, want %d", c.token, c.name, status, msg, c.status)
		}
	}
	if len(e.bucket.objects) != basic || rows("media") != 0 {
		t.Fatalf("refused, but stored: %d objects, %d rows", len(e.bucket.objects), rows("media"))
	}

	// a GIF: still animated, small, lossy; its still is not animated
	status, r, msg := put("write1", "party_cat", gif)
	if status != 201 || r.Name != "party_cat" || r.Width != 128 || r.Height != 96 {
		t.Fatalf("put: %d %s %+v", status, msg, r)
	}
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL, "https://i.example/"), ".webp")
	data, _ := e.bucket.get(id + ".webp")
	if !validID(id) || !bytes.Contains(data, []byte("ANIM")) || bytes.Contains(data, []byte("VP8L")) {
		t.Errorf("%s: %d bytes", id, len(data))
	}
	if data, _ := e.bucket.get(id + ".thumb.webp"); data == nil || bytes.Contains(data, []byte("ANIM")) {
		t.Error("the still")
	}
	if status, _, _ := put("write1", "party_cat", gif); status != 409 {
		t.Errorf("the same name: %d", status)
	}

	// it is not one of the user's files, and stays through a sweep
	if _, l := e.do(http.MethodGet, "/v1/media", "write1", "", nil); string(l.Data) != "[]" {
		t.Errorf("list: %s", l.Data)
	}
	if status, _ := e.do(http.MethodDelete, "/v1/media/"+id, "write1", "", nil); status != 404 {
		t.Errorf("deleted as a file: %d", status)
	}
	e.srv.sweepOnce(context.Background())
	if len(e.bucket.objects) != basic+2 {
		t.Fatalf("after a sweep: %d objects", len(e.bucket.objects))
	}

	// only who uploaded it deletes it, never one of the basic set
	for _, c := range []struct{ token, name string }{{"all2", "party_cat"}, {"write1", "heart"}, {"write1", "nope"}} {
		if status, _ := e.do(http.MethodDelete, "/v1/media/reactions/"+c.name, c.token, "", nil); status != 404 {
			t.Errorf("%s deletes %s: %d", c.token, c.name, status)
		}
	}
	if status, _ := e.do(http.MethodDelete, "/v1/media/reactions/party_cat", "write1", "", nil); status != 200 {
		t.Errorf("delete: %d", status)
	}
	if len(e.bucket.objects) != basic || rows("media") != 0 || rows("reaction_images") != 1 || len(e.purger.urls) != 2 {
		t.Errorf("after the deletion: %d objects, %d media, %d reactions, purged %v",
			len(e.bucket.objects), rows("media"), rows("reaction_images"), e.purger.urls)
	}

	// an administrator deletes the row: the sweep deletes the files
	if status, _, msg := put("write1", "party_cat", gif); status != 201 {
		t.Fatalf("%d %s", status, msg)
	}
	if _, err := e.store.db.Exec(`DELETE FROM reaction_images WHERE name = 'party_cat'`); err != nil {
		t.Fatal(err)
	}
	e.srv.sweepOnce(context.Background())
	if len(e.bucket.objects) != basic || rows("media") != 0 {
		t.Errorf("after the sweep: %d objects, %d rows", len(e.bucket.objects), rows("media"))
	}
}
