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
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"errors"
	"strings"
	"time"
)

//go:embed db/migrations/001_media.sql
var migrationMedia string

//go:embed db/migrations/002_avatars.sql
var migrationAvatars string

//go:embed db/migrations/003_reactions.sql
var migrationReactions string

//go:embed db/migrations/004_uploads.sql
var migrationUploads string

// Kinds and statuses of a Media.
const (
	KindImage    = "image"
	KindVideo    = "video"
	KindAvatar   = "avatar"   // a profile picture (avatar.go): not among the files of the user
	KindReaction = "reaction" // a custom reaction (reaction.go): not among them either

	StatusProcessing = "processing"
	StatusReady      = "ready"
	StatusFailed     = "failed"
	StatusDeleting   = "deleting" // its objects are being deleted: the row goes last
)

// Media is a row of the media table.
type Media struct {
	ID         string
	Owner      uint64
	Kind       string
	Status     string
	Error      string
	UploadSize int64
	Size       int64
	Width      int
	Height     int
	Duration   float64
	CreatedAt  time.Time
}

// Store is the database: the media table, and the OAuth2 tokens of nerdz-api.
type Store struct {
	db *sql.DB
}

var errNotFound = errors.New("not found")

// OpenStore connects to the database and creates the media table, if missing.
func OpenStore(ctx context.Context, dsn string) (*Store, error) {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(10)
	db.SetConnMaxIdleTime(5 * time.Minute)
	for _, migration := range []string{migrationMedia, migrationAvatars, migrationReactions, migrationUploads} {
		if _, err := db.ExecContext(ctx, migration); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	return &Store{db: db}, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// Token is what an access token of nerdz-api grants.
type Token struct {
	User   uint64
	Scopes []string // the full scopes: media:read,write is media:read and media:write
}

// Can reports whether the token has the scope, like name:write.
func (t *Token) Can(scope string) bool {
	for _, s := range t.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}

// Grants reports whether the token grants the scope of the media, as nerdz-api (rest.IsGranted)
// grants its own: the scope, or base with the same permission, base being every scope. Here
// write grants read too: media:read is granted by media:write and base:write as well.
func (t *Token) Grants(scope string) bool {
	_, perm, _ := strings.Cut(scope, ":")
	if t.Can(scope) || t.Can("base:"+perm) {
		return true
	}
	return scope == ScopeRead && t.Grants(ScopeWrite)
}

// hashedToken marks a hashed token in the database
const hashedToken = "sha256:"

// hashToken returns what the database keeps of an access token: nerdz-api (HashToken) and the
// website write it.
func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hashedToken + hex.EncodeToString(sum[:])
}

// TokenByAccess returns the token, when it exists, it is not expired and its user exists.
// It is the check of nerdz-api (OAuth2Storage.LoadAccess): the website issues its own tokens
// by inserting them in oauth2_access, and the API finds them there. Until the migration 017 of
// nerdz-api hashes them, the tokens issued before are stored as they are; a hash that a client
// sends as if it were a token finds nothing.
func (s *Store) TokenByAccess(ctx context.Context, access string) (*Token, error) {
	hash := hashToken(access)
	plain := access
	if strings.HasPrefix(access, hashedToken) {
		plain = hash
	}
	var t Token
	var scope string
	err := s.db.QueryRowContext(ctx, `
		SELECT a.user_id, a.scope
		FROM oauth2_access a
		JOIN oauth2_clients c ON c.id = a.client_id
		JOIN users u ON u.counter = a.user_id
		WHERE a.access_token IN ($1, $2)
		AND a.created_at + a.expires_in * INTERVAL '1 second' > timezone('utc', now())`, hash, plain).Scan(&t.User, &scope)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNotFound
	}
	if err != nil {
		return nil, err
	}
	t.Scopes = fullScopes(scope)
	return &t, nil
}

// fullScopes splits a scope string, "media:read,write profile:read", in its full scopes:
// media:read, media:write, profile:read.
func fullScopes(scope string) []string {
	var ret []string
	for _, s := range strings.Fields(scope) {
		name, perms, ok := strings.Cut(s, ":")
		if !ok {
			continue
		}
		for _, p := range strings.Split(perms, ",") {
			if p = strings.TrimSpace(p); p != "" {
				ret = append(ret, strings.ToLower(name)+":"+strings.ToLower(p))
			}
		}
	}
	return ret
}

// Limits are what a user can upload in 24 hours, and the videos that wait or are processed at once.
type Limits struct {
	Files  int
	Bytes  int64
	Videos int
}

var (
	errOverLimit     = errors.New("daily limit reached")
	errTooManyVideos = errors.New("too many videos of the user are being processed")
)

// Usage returns the files uploaded by owner in the last 24 hours, and their bytes: the deleted ones too.
func (s *Store) Usage(ctx context.Context, owner uint64) (files int, bytes int64, err error) {
	return usage(ctx, s.db, owner)
}

func usage(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, owner uint64) (files int, bytes int64, err error) {
	err = q.QueryRowContext(ctx, `
		SELECT count(*), coalesce(sum(size), 0) FROM media_uploads
		WHERE owner = $1 AND created_at > timezone('utc', now()) - INTERVAL '1 day'`, owner).Scan(&files, &bytes)
	return
}

// Create inserts m, processing, with a new random id, when the limits of its owner allow it:
// otherwise it returns errOverLimit or errTooManyVideos.
func (s *Store) Create(ctx context.Context, m *Media, limits Limits) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// one upload of a user at a time from here: the parallel ones count each other
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('nerdz-media-' || $1::bigint, 0))`, m.Owner); err != nil {
		return err
	}
	files, bytes, err := usage(ctx, tx, m.Owner)
	if err != nil {
		return err
	}
	if files+1 > limits.Files || bytes+m.UploadSize > limits.Bytes {
		return errOverLimit
	}
	if m.Kind == KindVideo {
		var videos int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM media WHERE owner = $1 AND kind = $2 AND status = $3`,
			m.Owner, KindVideo, StatusProcessing).Scan(&videos); err != nil {
			return err
		}
		if videos >= limits.Videos {
			return errTooManyVideos
		}
	}
	for range 5 {
		m.ID = newID()
		err := tx.QueryRowContext(ctx, `
			INSERT INTO media (id, owner, kind, status, upload_size, width, height, duration)
			SELECT $1::text, $2::bigint, $3::text, $4::text, $5::bigint, $6::integer, $7::integer, $8::double precision
			WHERE NOT EXISTS (SELECT 1 FROM media_uploads WHERE media = $1::text)
			ON CONFLICT DO NOTHING RETURNING created_at`,
			m.ID, m.Owner, m.Kind, StatusProcessing, m.UploadSize, m.Width, m.Height, m.Duration).Scan(&m.CreatedAt)
		if errors.Is(err, sql.ErrNoRows) { // the id is taken
			continue
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO media_uploads (media, owner, size) VALUES ($1, $2, $3)`,
			m.ID, m.Owner, m.UploadSize); err != nil {
			return err
		}
		m.Status = StatusProcessing
		return tx.Commit()
	}
	return errors.New("no free id after 5 attempts")
}

// Refuse deletes a file just created, as if it had not been uploaded: it does not count in the limits.
func (s *Store) Refuse(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `WITH m AS (DELETE FROM media WHERE id = $1) DELETE FROM media_uploads WHERE media = $1`, id)
	return err
}

// Ready marks the file as stored. It returns false when the file is no longer processing:
// it was deleted while it was being processed.
func (s *Store) Ready(ctx context.Context, id string, size int64, width, height int, duration float64) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE media SET status = $2, size = $3, width = $4, height = $5, duration = $6, error = ''
		WHERE id = $1 AND status = $7`, id, StatusReady, size, width, height, duration, StatusProcessing)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// Fail marks the file as failed, with the reason the user reads.
func (s *Store) Fail(ctx context.Context, id, reason string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE media SET status = $2, error = $3 WHERE id = $1 AND status = $4`,
		id, StatusFailed, reason, StatusProcessing)
	return err
}

const mediaColumns = `id, owner, kind, status, error, upload_size, size, width, height, duration, created_at`

func scanMedia(row interface{ Scan(...any) error }) (*Media, error) {
	var m Media
	err := row.Scan(&m.ID, &m.Owner, &m.Kind, &m.Status, &m.Error, &m.UploadSize, &m.Size,
		&m.Width, &m.Height, &m.Duration, &m.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNotFound
	}
	return &m, err
}

// SetAvatar sets the profile picture of user, users.avatar, and returns the file it was, "" when
// it was none of the service's: that one is marked as deleting, its objects have to go.
func (s *Store) SetAvatar(ctx context.Context, user uint64, avatar string) (old string, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	// locked: of two uploads at the same time, the second deletes the first
	if err := tx.QueryRowContext(ctx, `SELECT avatar FROM users WHERE counter = $1 FOR UPDATE`, user).Scan(&old); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE users SET avatar = $2 WHERE counter = $1`, user, avatar); err != nil {
		return "", err
	}
	if !validID(old) {
		return "", tx.Commit()
	}
	if _, err := tx.ExecContext(ctx, `UPDATE media SET status = $2 WHERE id = $1`, old, StatusDeleting); err != nil {
		return "", err
	}
	return old, tx.Commit()
}

// Get returns the file id of owner. The profile pictures and the reactions are not files of the user, here
// and in List: they are replaced and removed as such.
func (s *Store) Get(ctx context.Context, owner uint64, id string) (*Media, error) {
	return scanMedia(s.db.QueryRowContext(ctx,
		`SELECT `+mediaColumns+` FROM media WHERE id = $1 AND owner = $2 AND status <> $3 AND kind NOT IN ('avatar', 'reaction')`, id, owner, StatusDeleting))
}

// List returns the files of owner, the newest first: at most limit, older than the file
// older (its id) when it is not empty.
func (s *Store) List(ctx context.Context, owner uint64, older string, limit int) ([]*Media, error) {
	var rows *sql.Rows
	var err error
	if older == "" {
		rows, err = s.db.QueryContext(ctx, `SELECT `+mediaColumns+` FROM media WHERE owner = $1 AND status <> $3 AND kind NOT IN ('avatar', 'reaction')
			ORDER BY created_at DESC, id DESC LIMIT $2`, owner, limit, StatusDeleting)
	} else {
		rows, err = s.db.QueryContext(ctx, `SELECT `+mediaColumns+` FROM media m WHERE owner = $1 AND status <> $4 AND kind NOT IN ('avatar', 'reaction')
			AND (created_at, id) < (SELECT created_at, id FROM media WHERE id = $2 AND owner = $1)
			ORDER BY created_at DESC, id DESC LIMIT $3`, owner, older, limit, StatusDeleting)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	ret := []*Media{}
	for rows.Next() {
		m, err := scanMedia(rows)
		if err != nil {
			return nil, err
		}
		ret = append(ret, m)
	}
	return ret, rows.Err()
}

// MarkDeleting marks the file as being deleted: it is no longer listed, and its worker can't
// mark it ready.
func (s *Store) MarkDeleting(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE media SET status = $2 WHERE id = $1`, id, StatusDeleting)
	return err
}

// Delete deletes the row of the file.
func (s *Store) Delete(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM media WHERE id = $1`, id)
	return err
}

// FailInterrupted marks as failed the files still processing: at start, their uploads are
// gone with the previous process.
func (s *Store) FailInterrupted(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE media SET status = $1, error = $2 WHERE status = $3`,
		StatusFailed, "interrupted: upload it again", StatusProcessing)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// Leftovers returns the files that have to leave the bucket: the ones whose owner no longer
// exists, the ones whose deletion did not complete, and the reactions no longer listed (an
// administrator deleted them from reaction_images).
func (s *Store) Leftovers(ctx context.Context, limit int) ([]*Media, error) {
	return s.query(ctx, `SELECT `+mediaColumns+` FROM media m
		WHERE status = $2 OR NOT EXISTS (SELECT 1 FROM users u WHERE u.counter = m.owner)
			OR (kind = 'reaction' AND status = 'ready' AND NOT EXISTS (SELECT 1 FROM reaction_images r WHERE r.media = m.id))
		LIMIT $1`, limit, StatusDeleting)
}

// DeleteOldUploads deletes the uploads that no longer count in the daily limits.
func (s *Store) DeleteOldUploads(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM media_uploads WHERE created_at < timezone('utc', now()) - INTERVAL '2 days'`)
	return err
}

// FailedBefore returns the uploads that failed before t: a crash may have left something of them
// in the bucket.
func (s *Store) FailedBefore(ctx context.Context, t time.Time, limit int) ([]*Media, error) {
	return s.query(ctx, `SELECT `+mediaColumns+` FROM media WHERE status = $1 AND created_at < $2 LIMIT $3`, StatusFailed, t.UTC(), limit)
}

func (s *Store) query(ctx context.Context, query string, args ...any) ([]*Media, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ret []*Media
	for rows.Next() {
		m, err := scanMedia(rows)
		if err != nil {
			return nil, err
		}
		ret = append(ret, m)
	}
	return ret, rows.Err()
}
