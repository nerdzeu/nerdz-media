/*
Copyright (C) 2026 Paolo Galeone <nessuno@nerdz.eu>

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as published by
the Free Software Foundation, either version 3 of the License, or
(at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program.  If not, see <http://www.gnu.org/licenses/>.
*/

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The scopes of the media: the tokens of nerdz-api grant them, as base does (the website issues
// its own, media:write, like the one of its live notifications).
const (
	ScopeRead  = "media:read"
	ScopeWrite = "media:write"
)

// Server is the HTTP API, under /v1/media.
type Server struct {
	cfg    *Config
	store  *Store
	bucket Bucket
	purger Purger
	proc   *Processor
	log    *slog.Logger

	images chan struct{} // the images processed now (a semaphore)
	videos chan *videoJob
	jobs   sync.WaitGroup
}

type videoJob struct {
	media *Media
	path  string // the upload: removed once processed
	info  *videoInfo
}

// NewServer returns the server; Start starts its video workers.
func NewServer(cfg *Config, store *Store, bucket Bucket, purger Purger, log *slog.Logger) *Server {
	return &Server{
		cfg: cfg, store: store, bucket: bucket, purger: purger, log: log,
		proc:   &Processor{cfg: cfg},
		images: make(chan struct{}, cfg.ImageWorkers),
		videos: make(chan *videoJob, cfg.VideoQueue),
	}
}

// Handler returns the routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/media", s.auth(ScopeWrite, s.upload))
	mux.HandleFunc("GET /v1/media", s.auth(ScopeRead, s.list))
	mux.HandleFunc("GET /v1/media/{id}", s.auth(ScopeRead, s.get))
	mux.HandleFunc("DELETE /v1/media/{id}", s.auth(ScopeWrite, s.delete))
	mux.HandleFunc("PUT /v1/media/avatar", s.auth(ScopeWrite, s.putAvatar))
	mux.HandleFunc("DELETE /v1/media/avatar", s.auth(ScopeWrite, s.deleteAvatar))
	mux.HandleFunc("PUT /v1/media/reactions/{name}", s.auth(ScopeWrite, s.putReaction))
	mux.HandleFunc("DELETE /v1/media/reactions/{name}", s.auth(ScopeWrite, s.deleteReaction))
	mux.HandleFunc("GET /v1/media/health", s.health)
	return cors(mux)
}

// cors lets any page call the API: it is authorized by a token, never by a cookie.
func cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
		h.Set("Access-Control-Max-Age", "86400")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// response is the envelope of nerdz-api.
type response struct {
	Data         any    `json:"data"`
	HumanMessage string `json:"humanMessage"`
	Message      string `json:"message"`
	Status       int    `json:"status"`
	Success      bool   `json:"success"`
}

func writeJSON(w http.ResponseWriter, status int, data any, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(&response{
		Data: data, HumanMessage: message, Message: message, Status: status, Success: status < 400,
	})
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, nil, message)
}

// fail answers err: a UserError as it is, anything else as an internal error, logged.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	var ue *UserError
	if errors.As(err, &ue) {
		writeError(w, ue.Status, ue.Msg)
		return
	}
	s.log.Error("request failed", "method", r.Method, "path", r.URL.Path, "err", err)
	writeError(w, http.StatusInternalServerError, "internal error")
}

type ctxKey struct{}

func tokenOf(r *http.Request) *Token { return r.Context().Value(ctxKey{}).(*Token) }

// auth requires an access token of nerdz-api, in Authorization: Bearer, with scope:
// media:write grants media:read too, and base:read and base:write grant the same (Token.Grants).
func (s *Server) auth(scope string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		access, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || access == "" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="nerdz"`)
			writeError(w, http.StatusUnauthorized, "access token required")
			return
		}
		t, err := s.store.TokenByAccess(r.Context(), strings.TrimSpace(access))
		if errors.Is(err, errNotFound) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="nerdz", error="invalid_token"`)
			writeError(w, http.StatusUnauthorized, "invalid or expired access token")
			return
		}
		if err != nil {
			s.fail(w, r, err)
			return
		}
		if !t.Grants(scope) {
			writeError(w, http.StatusForbidden, "Required scope ("+scope+") is missing")
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, t)))
	}
}

// MediaJSON is a file, as the API returns it.
type MediaJSON struct {
	ID        string    `json:"id"`
	Type      string    `json:"type"` // image, video
	Status    string    `json:"status"`
	Error     string    `json:"error,omitempty"`
	URL       string    `json:"url"`
	Poster    string    `json:"poster,omitempty"` // videos
	Thumbnail string    `json:"thumbnail"`
	Mime      string    `json:"mime"`
	Size      int64     `json:"size"`
	Width     int       `json:"width"`
	Height    int       `json:"height"`
	Duration  float64   `json:"duration,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

func (s *Server) toJSON(m *Media) *MediaJSON {
	j := &MediaJSON{
		ID: m.ID, Type: m.Kind, Status: m.Status, Error: m.Error,
		URL:       s.cfg.PublicURL + "/" + mainKey(m.ID, m.Kind),
		Thumbnail: s.cfg.PublicURL + "/" + thumbKey(m.ID),
		Mime:      "image/webp",
		Size:      m.Size, Width: m.Width, Height: m.Height, Duration: m.Duration,
		CreatedAt: m.CreatedAt.UTC(),
	}
	if m.Kind == KindVideo {
		j.Poster = s.cfg.PublicURL + "/" + posterKey(m.ID)
		j.Mime = "video/webm"
	}
	return j
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	if err := s.store.db.PingContext(ctx); err != nil {
		writeError(w, http.StatusServiceUnavailable, "database unreachable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"queued_videos": len(s.videos)}, "ok")
}

func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	limit := 20
	if v := r.URL.Query().Get("n"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 100 {
			writeError(w, http.StatusBadRequest, "n is between 1 and 100")
			return
		}
		limit = n
	}
	older := r.URL.Query().Get("older")
	if older != "" && !validID(older) {
		writeError(w, http.StatusBadRequest, "older is the id of a file")
		return
	}
	media, err := s.store.List(r.Context(), tokenOf(r).User, older, limit)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := make([]*MediaJSON, len(media))
	for i, m := range media {
		out[i] = s.toJSON(m)
	}
	writeJSON(w, http.StatusOK, out, "ok")
}

func (s *Server) get(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validID(id) {
		writeError(w, http.StatusNotFound, "no such file")
		return
	}
	m, err := s.store.Get(r.Context(), tokenOf(r).User, id)
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, "no such file")
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, s.toJSON(m), "ok")
}

func (s *Server) delete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validID(id) {
		writeError(w, http.StatusNotFound, "no such file")
		return
	}
	m, err := s.store.Get(r.Context(), tokenOf(r).User, id)
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, "no such file")
		return
	}
	if err == nil {
		err = s.remove(r.Context(), m)
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, nil, "deleted")
}

// remove deletes a file: it is marked as deleting, then its objects and their cached copies
// go, then its row. A video still processing can't be marked ready any more: its worker
// deletes what it uploaded. When this fails halfway, the sweep completes it.
func (s *Server) remove(ctx context.Context, m *Media) error {
	if err := s.store.MarkDeleting(ctx, m.ID); err != nil {
		return err
	}
	var urls []string
	for _, k := range keys(m.ID, m.Kind) {
		if err := s.bucket.Delete(ctx, k); err != nil {
			return fmt.Errorf("delete %s: %w", k, err)
		}
		urls = append(urls, s.cfg.PublicURL+"/"+k)
	}
	// processing or failed, it was never served
	if m.Status == StatusReady || m.Status == StatusDeleting {
		if err := s.purger.Purge(ctx, urls); err != nil {
			// the objects are gone: the cached copies leave the cache in time anyway
			s.log.Error("cache purge failed", "id", m.ID, "err", err)
		}
	}
	return s.store.Delete(ctx, m.ID)
}

// userVideos are the videos of one user that wait or are processed at once: the queue is of everybody.
const userVideos = 5

func (s *Server) overLimit() error {
	return userErr(http.StatusTooManyRequests, "daily limit reached: %d files or %d MB in 24 hours",
		s.cfg.DailyUploads, s.cfg.DailyBytes>>20)
}

// create creates the row of m, when the limits of its owner allow it.
func (s *Server) create(ctx context.Context, m *Media) error {
	err := s.store.Create(ctx, m, Limits{Files: s.cfg.DailyUploads, Bytes: s.cfg.DailyBytes, Videos: userVideos})
	switch {
	case errors.Is(err, errOverLimit):
		return s.overLimit()
	case errors.Is(err, errTooManyVideos):
		return userErr(http.StatusTooManyRequests, "%d of your videos are being processed: wait for one to finish", userVideos)
	}
	return err
}

// received is an upload, saved and recognized: dir is its temporary directory, the caller's to remove.
type received struct {
	dir, path string
	size      int64
	src       Source
}

// receive saves the file of the request, the body itself or the part "file" of a
// multipart/form-data body, when the daily limits of owner and limit, its largest size, allow it.
func (s *Server) receive(w http.ResponseWriter, r *http.Request, owner uint64, limit int64) (up *received, err error) {
	files, bytes, err := s.store.Usage(r.Context(), owner)
	if err != nil {
		return nil, err
	}
	// before receiving it; create checks again, with its size and the parallel uploads
	if files >= s.cfg.DailyUploads || bytes >= s.cfg.DailyBytes {
		return nil, s.overLimit()
	}

	r.Body = http.MaxBytesReader(w, r.Body, limit+64<<10) // and the multipart headers
	body, err := uploadBody(r)
	if err != nil {
		return nil, err
	}

	up = &received{}
	if up.dir, err = os.MkdirTemp(s.cfg.TempDir, "upload-"); err != nil {
		return nil, err
	}
	defer func(dir string) {
		if err != nil {
			_ = os.RemoveAll(dir)
		}
	}(up.dir)

	up.path = up.dir + "/upload"
	size, head, err := saveUpload(up.path, body, limit)
	if err != nil {
		return nil, err
	}
	if size == 0 {
		return nil, userErr(http.StatusBadRequest, "empty file")
	}
	up.size = size
	var ok bool
	if up.src, ok = Sniff(head); !ok {
		return nil, userErr(http.StatusUnsupportedMediaType,
			"unsupported format: images are JPEG, PNG, GIF, WebP, HEIC or AVIF; videos are MP4, MOV, WebM, MKV or AVI")
	}
	switch {
	case up.src.Kind == KindImage && size > s.cfg.MaxImageBytes:
		return nil, userErr(http.StatusRequestEntityTooLarge, "the image is too large: at most %d MB", s.cfg.MaxImageBytes>>20)
	case up.src.Kind == KindVideo && size > s.cfg.MaxVideoBytes:
		return nil, userErr(http.StatusRequestEntityTooLarge, "the video is too large: at most %d MB", s.cfg.MaxVideoBytes>>20)
	}
	if files+1 > s.cfg.DailyUploads || bytes+size > s.cfg.DailyBytes {
		return nil, s.overLimit()
	}
	return up, nil
}

// upload stores the file of the request. An image is processed at once (201, ready); a video is
// queued (202, processing): GET /v1/media/{id} says when it is ready.
func (s *Server) upload(w http.ResponseWriter, r *http.Request) {
	t := tokenOf(r)
	up, err := s.receive(w, r, t.User, max(s.cfg.MaxImageBytes, s.cfg.MaxVideoBytes))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	dir, path, src := up.dir, up.path, up.src
	keep := false // a queued video keeps its directory: the worker removes it
	defer func() {
		if !keep {
			_ = os.RemoveAll(dir)
		}
	}()

	m := &Media{Owner: t.User, Kind: src.Kind, UploadSize: up.size}
	if src.Kind == KindVideo {
		info, err := s.proc.ProbeVideo(r.Context(), path)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		m.Width, m.Height, m.Duration = info.Width, info.Height, info.Duration
		if err := s.create(r.Context(), m); err != nil {
			s.fail(w, r, err)
			return
		}
		select {
		case s.videos <- &videoJob{media: m, path: path, info: info}:
			keep = true
			writeJSON(w, http.StatusAccepted, s.toJSON(m), "processing")
		default:
			_ = s.store.Refuse(context.WithoutCancel(r.Context()), m.ID)
			w.Header().Set("Retry-After", "120")
			writeError(w, http.StatusServiceUnavailable, "too many videos are being processed: try again in a few minutes")
		}
		return
	}

	// an image: processed now, a few at a time
	select {
	case s.images <- struct{}{}:
		defer func() { <-s.images }()
	case <-r.Context().Done():
		return
	}
	info, err := s.proc.ProbeImage(r.Context(), path, src)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if err := s.create(r.Context(), m); err != nil {
		s.fail(w, r, err)
		return
	}
	// from here the row exists: whatever happens, it is completed or deleted
	ctx := context.WithoutCancel(r.Context())
	out, err := s.proc.Image(ctx, path, src, info, dir)
	if err == nil {
		err = s.storeOutput(ctx, m, out)
	}
	if err != nil {
		_ = s.remove(ctx, m)
		s.log.Error("image failed", "id", m.ID, "err", err)
		writeError(w, http.StatusUnprocessableEntity, "the image could not be converted")
		return
	}
	writeJSON(w, http.StatusCreated, s.toJSON(m), "ok")
}

// storeOutput uploads the output of m and marks it ready, updating m. When the row is gone (deleted
// while processing), the objects are deleted too.
func (s *Server) storeOutput(ctx context.Context, m *Media, out *Output) error {
	files := map[string]string{mainKey(m.ID, m.Kind): out.Main, thumbKey(m.ID): out.Thumb}
	if m.Kind == KindVideo {
		files[posterKey(m.ID)] = out.Poster
	}
	for key, path := range files {
		ct := "image/webp"
		if strings.HasSuffix(key, ".webm") {
			ct = "video/webm"
		}
		if err := s.bucket.Put(ctx, key, path, ct); err != nil {
			return fmt.Errorf("put %s: %w", key, err)
		}
	}
	size := out.Size()
	ok, err := s.store.Ready(ctx, m.ID, size, out.Width, out.Height, out.Duration)
	if err != nil {
		return err
	}
	if !ok {
		for key := range files {
			_ = s.bucket.Delete(ctx, key)
		}
		return nil
	}
	m.Status, m.Size, m.Width, m.Height, m.Duration = StatusReady, size, out.Width, out.Height, out.Duration
	return nil
}

// uploadBody returns the file of the request.
func uploadBody(r *http.Request) (io.Reader, error) {
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if ct != "multipart/form-data" {
		return r.Body, nil
	}
	mr, err := r.MultipartReader()
	if err != nil {
		return nil, userErr(http.StatusBadRequest, "malformed multipart body")
	}
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			return nil, userErr(http.StatusBadRequest, `no "file" in the form`)
		}
		if err != nil {
			return nil, uploadErr(err)
		}
		if part.FormName() == "file" {
			return part, nil
		}
		_ = part.Close()
	}
}

func uploadErr(err error) error {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return userErr(http.StatusRequestEntityTooLarge, "the file is too large")
	}
	return userErr(http.StatusBadRequest, "the upload did not complete")
}

// saveUpload writes at most limit bytes of r at path: it returns their size and the first 512.
func saveUpload(path string, r io.Reader, limit int64) (int64, []byte, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, nil, err
	}
	n, err := io.Copy(f, io.LimitReader(r, limit+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return 0, nil, uploadErr(err)
	}
	if n > limit {
		return 0, nil, userErr(http.StatusRequestEntityTooLarge, "the file is too large")
	}
	f, err = os.Open(path)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = f.Close() }()
	head := make([]byte, 512)
	k, _ := io.ReadFull(f, head)
	return n, head[:k], nil
}

// Start starts the video workers; they stop when ctx is done.
func (s *Server) Start(ctx context.Context) {
	for range s.cfg.VideoWorkers {
		s.jobs.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case job := <-s.videos:
					s.processVideo(ctx, job)
				}
			}
		})
	}
}

// Wait waits for the workers to stop.
func (s *Server) Wait() { s.jobs.Wait() }

func (s *Server) processVideo(ctx context.Context, job *videoJob) {
	dir := job.path[:strings.LastIndexByte(job.path, '/')]
	defer func() { _ = os.RemoveAll(dir) }()
	m := job.media
	start := time.Now()
	// deleted while it waited: nothing to do
	if _, err := s.store.Get(ctx, m.Owner, m.ID); errors.Is(err, errNotFound) {
		return
	}
	out, err := s.proc.Video(ctx, job.path, job.info, dir)
	if err == nil {
		err = s.storeOutput(ctx, m, out)
	}
	if err != nil {
		s.log.Error("video failed", "id", m.ID, "err", err)
		for _, k := range keys(m.ID, m.Kind) {
			_ = s.bucket.Delete(context.WithoutCancel(ctx), k)
		}
		_ = s.store.Fail(context.WithoutCancel(ctx), m.ID, "the video could not be converted")
		return
	}
	s.log.Info("video ready", "id", m.ID, "secs", time.Since(start).Round(time.Second).Seconds(), "size", m.Size)
}

// Sweep runs sweepOnce every hour, until ctx is done.
func (s *Server) Sweep(ctx context.Context) {
	for {
		s.sweepOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Hour):
		}
	}
}

// sweepOnce deletes the files of the users who no longer exist, completes the deletions that
// failed, and deletes the failed uploads older than a day.
func (s *Server) sweepOnce(ctx context.Context) {
	leftovers, err := s.store.Leftovers(ctx, 500)
	if err != nil && ctx.Err() == nil {
		s.log.Error("sweep: leftovers", "err", err)
	}
	for _, m := range leftovers {
		if err := s.remove(ctx, m); err != nil {
			s.log.Error("sweep: delete", "id", m.ID, "err", err)
		}
	}
	failed, err := s.store.FailedBefore(ctx, time.Now().Add(-24*time.Hour), 500)
	if err != nil && ctx.Err() == nil {
		s.log.Error("sweep: failed uploads", "err", err)
	}
	for _, m := range failed {
		if err := s.remove(ctx, m); err != nil {
			s.log.Error("sweep: delete", "id", m.ID, "err", err)
		}
	}
	if err := s.store.DeleteOldUploads(ctx); err != nil && ctx.Err() == nil {
		s.log.Error("sweep: uploads", "err", err)
	}
	if len(failed) > 0 || len(leftovers) > 0 {
		s.log.Info("sweep", "deleted", len(leftovers), "failed", len(failed))
	}
}
