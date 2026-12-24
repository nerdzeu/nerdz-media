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
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// The ids are random, 7 letters and digits, like imgur's: 62^7, 3.5 trillion of them.
const (
	idAlphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	idLength   = 7
)

func newID() string {
	out := make([]byte, 0, idLength)
	buf := make([]byte, 16)
	for {
		_, _ = rand.Read(buf) // never fails (crypto/rand, Go 1.24+)
		for _, b := range buf {
			// 248 = 4 × 62: the bytes above it would make the first letters more likely
			if b < 248 {
				out = append(out, idAlphabet[b%62])
				if len(out) == idLength {
					return string(out)
				}
			}
		}
	}
}

// validID reports whether id can be an id: anything else is not looked up.
func validID(id string) bool {
	if len(id) != idLength {
		return false
	}
	for i := range len(id) {
		if !strings.ContainsRune(idAlphabet, rune(id[i])) {
			return false
		}
	}
	return true
}

// The objects of a file. An image: <id>.webp and <id>.thumb.webp. A video: <id>.webm,
// <id>.poster.webp (a frame, the poster of the player) and <id>.thumb.webp.
func mainKey(id, kind string) string {
	if kind == KindVideo {
		return id + ".webm"
	}
	return id + ".webp"
}

func posterKey(id string) string { return id + ".poster.webp" }
func thumbKey(id string) string  { return id + ".thumb.webp" }

// keys returns every object of a file. A profile picture has one for each of avatarSides.
func keys(id, kind string) []string {
	if kind == KindAvatar {
		var k []string
		for _, side := range avatarSides {
			k = append(k, avatarKey(id, side))
		}
		return k
	}
	k := []string{mainKey(id, kind), thumbKey(id)}
	if kind == KindVideo {
		k = append(k, posterKey(id))
	}
	return k
}

// Bucket is where the files are stored.
type Bucket interface {
	// Put uploads the file at path as key.
	Put(ctx context.Context, key, path, contentType string) error
	// Delete deletes key; a missing key is not an error.
	Delete(ctx context.Context, key string) error
}

// The objects never change (a new upload is a new id): every cache keeps them for a year.
const cacheControl = "public, max-age=31536000, immutable"

type r2Bucket struct {
	client *minio.Client
	bucket string
}

// NewR2 returns the R2 bucket of the configuration (or the S3 of R2Endpoint).
func NewR2(c *Config) (Bucket, error) {
	endpoint := c.R2AccountID + ".r2.cloudflarestorage.com"
	secure := true
	if c.R2Endpoint != "" {
		u, err := url.Parse(c.R2Endpoint)
		if err != nil || u.Host == "" {
			return nil, fmt.Errorf("R2Endpoint %q: not an URL", c.R2Endpoint)
		}
		endpoint, secure = u.Host, u.Scheme == "https"
	}
	client, err := minio.New(endpoint, &minio.Options{
		Creds:        credentials.NewStaticV4(c.R2AccessKeyID, c.R2SecretAccessKey, ""),
		Secure:       secure,
		Region:       c.R2Region,
		BucketLookup: minio.BucketLookupPath,
	})
	if err != nil {
		return nil, err
	}
	return &r2Bucket{client: client, bucket: c.R2Bucket}, nil
}

func (b *r2Bucket) Put(ctx context.Context, key, path, contentType string) error {
	_, err := b.client.FPutObject(ctx, b.bucket, key, path, minio.PutObjectOptions{
		ContentType:  contentType,
		CacheControl: cacheControl,
		// one request up to 128 MiB: a video is never larger
		PartSize: 128 << 20,
	})
	return err
}

func (b *r2Bucket) Delete(ctx context.Context, key string) error {
	return b.client.RemoveObject(ctx, b.bucket, key, minio.RemoveObjectOptions{})
}

// Purger removes URLs from the cache of Cloudflare.
type Purger interface {
	Purge(ctx context.Context, urls []string) error
}

type noPurge struct{}

func (noPurge) Purge(context.Context, []string) error { return nil }

type cloudflarePurger struct {
	zone, token string
	client      *http.Client
	api         string
}

// NewPurger returns the purger of the configuration: none without a zone.
func NewPurger(c *Config) Purger {
	if c.CloudflareZoneID == "" {
		return noPurge{}
	}
	return &cloudflarePurger{
		zone: c.CloudflareZoneID, token: c.CloudflareAPIToken,
		client: &http.Client{Timeout: 30 * time.Second},
		api:    "https://api.cloudflare.com/client/v4",
	}
}

func (p *cloudflarePurger) Purge(ctx context.Context, urls []string) error {
	body, _ := json.Marshal(map[string][]string{"files": urls})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.api+"/zones/"+p.zone+"/purge_cache", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+p.token)
	req.Header.Set("Content-Type", "application/json")
	res, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	var out struct {
		Success bool `json:"success"`
		Errors  []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&out); err != nil {
		return fmt.Errorf("purge: HTTP %d", res.StatusCode)
	}
	if !out.Success {
		return fmt.Errorf("purge: HTTP %d: %v", res.StatusCode, out.Errors)
	}
	return nil
}
