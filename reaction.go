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
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/lib/pq"
)

// The reactions: small animations everyone can add to the posts and the comments. The table
// reaction_images of nerdz-api (db/migrations/013_reactions.sql there) lists them, and the website
// and nerdz-api read it:
//   - the basic set: its rows come from the migration, its files from reactions/, in this service;
//   - the custom ones, uploaded by the users: files of kind reaction, whose rows only this service
//     writes. Who uploaded one can delete it, and it leaves the messages too.
//
// Each is <media>.webp, the animation, and <media>.thumb.webp, its first frame: the keys of an image.

const (
	reactionSide    = 128     // a custom reaction fits this square: it is shown at 48 pixels at most
	reactionQuality = 75      // lossy, also for a GIF: a page shows many of them
	maxReaction     = 8 << 20 // the largest upload
	maxReactions    = 50      // the most custom reactions of a user
)

var reactionName = regexp.MustCompile(`^[a-z0-9_]{2,32}$`)

//go:embed reactions/*.webp
var basicReactions embed.FS

// ReactionJSON is a custom reaction, as the API returns it.
type ReactionJSON struct {
	Name   string `json:"name"`
	URL    string `json:"url"`
	Still  string `json:"still"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

// Reaction converts the image at path, checked by ProbeImage, into dir: with every frame, at most
// reactionSide a side, and its first frame.
func (p *Processor) Reaction(ctx context.Context, path string, src Source, info *imageInfo, dir string) (*Output, error) {
	in := path
	if src.Animated && info.Pages > 1 {
		in += "[n=-1]"
	}
	o := &Output{Main: filepath.Join(dir, "main.webp"), Thumb: filepath.Join(dir, "thumb.webp")}
	if err := thumbnail(ctx, in, webp(o.Main, false, reactionQuality), reactionSide); err != nil {
		return nil, err
	}
	if err := thumbnail(ctx, o.Main, webp(o.Thumb, false, reactionQuality), reactionSide); err != nil {
		return nil, err
	}
	out, err := p.imageHeader(ctx, o.Main)
	if err != nil {
		return nil, err
	}
	o.Width, o.Height = out.Width, out.Height
	return o, nil
}

// errReactionTaken is the error of a name that another reaction has.
var errReactionTaken = userErr(http.StatusConflict, "there is already a reaction with this name")

// putReaction adds the custom reaction {name}, the image of the request, sent as upload takes it.
func (s *Server) putReaction(w http.ResponseWriter, r *http.Request) {
	t, name := tokenOf(r), r.PathValue("name")
	if !reactionName.MatchString(name) {
		writeError(w, http.StatusBadRequest, "the name of a reaction has 2 to 32 lowercase letters, digits or _")
		return
	}
	if err := s.store.CanAddReaction(r.Context(), t.User, name); err != nil {
		s.fail(w, r, err)
		return
	}
	up, err := s.receive(w, r, t.User, min(maxReaction, s.cfg.MaxImageBytes))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	defer func() { _ = os.RemoveAll(up.dir) }()
	if up.src.Kind != KindImage {
		writeError(w, http.StatusUnsupportedMediaType, "a reaction is an image: GIF, WebP, PNG, JPEG, HEIC or AVIF")
		return
	}

	select {
	case s.images <- struct{}{}:
		defer func() { <-s.images }()
	case <-r.Context().Done():
		return
	}
	info, err := s.proc.ProbeImage(r.Context(), up.path, up.src)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	m := &Media{Owner: t.User, Kind: KindReaction, UploadSize: up.size}
	if err := s.store.Create(r.Context(), m); err != nil {
		s.fail(w, r, err)
		return
	}
	// from here the row exists: whatever happens, it is completed or deleted
	ctx := context.WithoutCancel(r.Context())
	out, err := s.proc.Reaction(ctx, up.path, up.src, info, up.dir)
	if err != nil {
		_ = s.remove(ctx, m)
		s.log.Error("reaction failed", "id", m.ID, "err", err)
		writeError(w, http.StatusUnprocessableEntity, "the image could not be converted")
		return
	}
	if err := s.storeReaction(ctx, m, name, out); err != nil {
		_ = s.remove(ctx, m)
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, &ReactionJSON{
		Name: name, URL: s.cfg.PublicURL + "/" + mainKey(m.ID, m.Kind), Still: s.cfg.PublicURL + "/" + thumbKey(m.ID),
		Width: out.Width, Height: out.Height,
	}, "ok")
}

// storeReaction uploads the files of m, then lists it as the reaction name.
func (s *Server) storeReaction(ctx context.Context, m *Media, name string, out *Output) error {
	for key, path := range map[string]string{mainKey(m.ID, m.Kind): out.Main, thumbKey(m.ID): out.Thumb} {
		if err := s.bucket.Put(ctx, key, path, "image/webp"); err != nil {
			return fmt.Errorf("put %s: %w", key, err)
		}
	}
	return s.store.AddReaction(ctx, m, name, out)
}

// deleteReaction deletes the custom reaction {name} of the user: it leaves the list and the messages.
func (s *Server) deleteReaction(w http.ResponseWriter, r *http.Request) {
	ctx := context.WithoutCancel(r.Context())
	user := tokenOf(r).User
	id, err := s.store.DeleteReaction(ctx, user, r.PathValue("name"))
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, "you have no such reaction")
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if err := s.remove(ctx, &Media{ID: id, Owner: user, Kind: KindReaction, Status: StatusDeleting}); err != nil {
		s.log.Error("reaction: its files are left to the sweep", "id", id, "err", err)
	}
	writeJSON(w, http.StatusOK, nil, "deleted")
}

// StoreBasicReactions puts the files of the basic set in the bucket.
func (s *Server) StoreBasicReactions(ctx context.Context) error {
	files, err := basicReactions.ReadDir("reactions")
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp(s.cfg.TempDir, "upload-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	for _, f := range files {
		data, err := basicReactions.ReadFile("reactions/" + f.Name())
		if err != nil {
			return err
		}
		path := filepath.Join(dir, f.Name())
		if err := os.WriteFile(path, data, 0o600); err != nil {
			return err
		}
		if err := s.bucket.Put(ctx, f.Name(), path, "image/webp"); err != nil {
			return fmt.Errorf("put %s: %w", f.Name(), err)
		}
	}
	return nil
}

// CanAddReaction returns why user can't add the reaction name, nil when they can: their rank is
// too low (reaction_upload_missing, in the database), they have too many, or the name is taken.
func (s *Store) CanAddReaction(ctx context.Context, user uint64, name string) error {
	var missing int64
	var own int
	var taken bool
	if err := s.db.QueryRowContext(ctx, `
		SELECT reaction_upload_missing($1), (SELECT count(*) FROM reaction_images WHERE "from" = $1),
			EXISTS (SELECT 1 FROM reaction_images WHERE name = $2)`, user, name).Scan(&missing, &own, &taken); err != nil {
		return err
	}
	switch {
	case missing > 0:
		return userErr(http.StatusForbidden, "you can add your own reactions after %d more comments", missing)
	case own >= maxReactions:
		return userErr(http.StatusConflict, "you already have %d reactions: delete one first", maxReactions)
	case taken:
		return errReactionTaken
	}
	return nil
}

// AddReaction marks m as ready and lists it as the reaction name, together: the sweep deletes a
// reaction that is ready and not listed.
func (s *Store) AddReaction(ctx context.Context, m *Media, name string, out *Output) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE media SET status = $2, size = $3, width = $4, height = $5 WHERE id = $1`,
		m.ID, StatusReady, out.Size(), out.Width, out.Height); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO reaction_images (name, media, "from", width, height) VALUES ($1, $2, $3, $4, $5)`,
		name, m.ID, m.Owner, out.Width, out.Height)
	var pqErr *pq.Error
	if errors.As(err, &pqErr) && pqErr.Code == "23505" { // unique_violation: taken in the meantime
		return errReactionTaken
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteReaction takes the reaction name of user off the list, and off the messages with it (a
// foreign key), and marks its file as deleting: it returns its id.
func (s *Store) DeleteReaction(ctx context.Context, user uint64, name string) (id string, err error) {
	err = s.db.QueryRowContext(ctx, `
		WITH gone AS (DELETE FROM reaction_images WHERE name = $1 AND "from" = $2 RETURNING media)
		UPDATE media SET status = $3 WHERE id = (SELECT media FROM gone) RETURNING id`,
		strings.ToLower(name), user, StatusDeleting).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errNotFound
	}
	return id, err
}
