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
	"embed"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// The profile pictures: a square WebP in each of avatarSides, <id>.<side>.webp. users.avatar
// (a column of nerdz-api) names the picture of a user, and the website and nerdz-api read it:
//   - "": never set here, they show the one of Gravatar;
//   - defaultAvatar: removed, they show the default picture, stored as any other;
//   - an id: the file, of kind avatar.

// avatarSides are the sizes, in pixels: for a post, for a list, for a profile (each fits the
// screens with two pixels a point). The website, nerdz-api and the app know them.
var avatarSides = []int{64, 128, 256}

// defaultAvatar is the name of the default picture. It can't be an id: it is 6 letters long.
const defaultAvatar = "avatar"

// the default picture, made from avatar/default.svg. The caches keep it for a year: a new
// drawing needs a new name.
//
//go:embed avatar/default.*.webp
var defaultAvatarFiles embed.FS

func avatarKey(id string, side int) string { return id + "." + strconv.Itoa(side) + ".webp" }

// Avatar converts the image at path, checked by ProbeImage, into dir: its central square, in
// each of avatarSides (a smaller one is enlarged), upright, in sRGB, without metadata. An
// animation gives its first frame. It returns the path of each side.
func (p *Processor) Avatar(ctx context.Context, path, dir string) (map[int]string, error) {
	// the large source is decoded once
	largest := avatarSides[len(avatarSides)-1]
	square := filepath.Join(dir, "square.webp")
	if err := squareThumbnail(ctx, path, webp(square, true, 0), largest); err != nil {
		return nil, err
	}
	out := map[int]string{}
	for _, side := range avatarSides {
		out[side] = filepath.Join(dir, avatarKey("main", side))
		if err := squareThumbnail(ctx, square, webp(out[side], false, p.cfg.AvatarQuality), side); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// squareThumbnail runs vips thumbnail: the central square of in, side × side.
func squareThumbnail(ctx context.Context, in, out string, side int) error {
	s := strconv.Itoa(side)
	_, err := run(ctx, 2*time.Minute, "vips", "thumbnail", in, out, s, "--height", s,
		"--crop", "centre", "--size", "both", "--output-profile", "srgb")
	return err
}

// AvatarJSON is the profile picture of a user, as the API returns it.
type AvatarJSON struct {
	Default bool           `json:"default"` // the default one: the user removed theirs
	URL     string         `json:"url"`     // the largest
	Sizes   map[int]string `json:"sizes"`   // by side, in pixels
}

func (s *Server) avatarJSON(id string) *AvatarJSON {
	j := &AvatarJSON{Default: id == defaultAvatar, Sizes: map[int]string{}}
	for _, side := range avatarSides {
		j.URL = s.cfg.PublicURL + "/" + avatarKey(id, side)
		j.Sizes[side] = j.URL
	}
	return j
}

// putAvatar makes the image of the request, sent as upload takes it, the profile picture of the
// user. The previous one is deleted.
func (s *Server) putAvatar(w http.ResponseWriter, r *http.Request) {
	t := tokenOf(r)
	up, err := s.receive(w, r, t.User, s.cfg.MaxImageBytes)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	defer func() { _ = os.RemoveAll(up.dir) }()
	if up.src.Kind != KindImage {
		writeError(w, http.StatusUnsupportedMediaType, "the profile picture is an image: JPEG, PNG, GIF, WebP, HEIC or AVIF")
		return
	}

	select {
	case s.images <- struct{}{}:
		defer func() { <-s.images }()
	case <-r.Context().Done():
		return
	}
	if _, err := s.proc.ProbeImage(r.Context(), up.path, up.src); err != nil {
		s.fail(w, r, err)
		return
	}
	m := &Media{Owner: t.User, Kind: KindAvatar, UploadSize: up.size}
	if err := s.store.Create(r.Context(), m); err != nil {
		s.fail(w, r, err)
		return
	}
	// from here the row exists: whatever happens, it is completed or deleted
	ctx := context.WithoutCancel(r.Context())
	files, err := s.proc.Avatar(ctx, up.path, up.dir)
	if err != nil {
		_ = s.remove(ctx, m)
		s.log.Error("avatar failed", "id", m.ID, "err", err)
		writeError(w, http.StatusUnprocessableEntity, "the image could not be converted")
		return
	}
	if err := s.storeAvatar(ctx, m, files); err != nil {
		_ = s.remove(ctx, m)
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, s.avatarJSON(m.ID), "ok")
}

// storeAvatar uploads the files of m, by side, and makes it the picture of its owner.
func (s *Server) storeAvatar(ctx context.Context, m *Media, files map[int]string) error {
	for side, path := range files {
		fi, err := os.Stat(path)
		if err != nil {
			return err
		}
		m.Size += fi.Size()
		if err := s.bucket.Put(ctx, avatarKey(m.ID, side), path, "image/webp"); err != nil {
			return fmt.Errorf("put %s: %w", avatarKey(m.ID, side), err)
		}
	}
	largest := avatarSides[len(avatarSides)-1]
	ok, err := s.store.Ready(ctx, m.ID, m.Size, largest, largest, 0)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("the row is gone")
	}
	return s.setAvatar(ctx, m.Owner, m.ID)
}

// deleteAvatar removes the profile picture of the user: the default one is shown, in place of
// theirs or of the one of Gravatar.
func (s *Server) deleteAvatar(w http.ResponseWriter, r *http.Request) {
	if err := s.setAvatar(context.WithoutCancel(r.Context()), tokenOf(r).User, defaultAvatar); err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, s.avatarJSON(defaultAvatar), "deleted")
}

// setAvatar sets users.avatar and deletes the file it named before. When only the deletion
// fails, the sweep completes it.
func (s *Server) setAvatar(ctx context.Context, user uint64, avatar string) error {
	old, err := s.store.SetAvatar(ctx, user, avatar)
	if err != nil || old == "" {
		return err
	}
	if err := s.remove(ctx, &Media{ID: old, Owner: user, Kind: KindAvatar, Status: StatusDeleting}); err != nil {
		s.log.Error("avatar: the previous one is left to the sweep", "id", old, "err", err)
	}
	return nil
}

// StoreDefaultAvatar puts the default picture in the bucket.
func (s *Server) StoreDefaultAvatar(ctx context.Context) error {
	dir, err := os.MkdirTemp(s.cfg.TempDir, "upload-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	for _, side := range avatarSides {
		data, err := defaultAvatarFiles.ReadFile(fmt.Sprintf("avatar/default.%d.webp", side))
		if err != nil {
			return err
		}
		key := avatarKey(defaultAvatar, side)
		path := filepath.Join(dir, key)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			return err
		}
		if err := s.bucket.Put(ctx, key, path, "image/webp"); err != nil {
			return fmt.Errorf("put %s: %w", key, err)
		}
	}
	return nil
}
