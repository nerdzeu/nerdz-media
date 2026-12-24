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
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
)

// Config is the configuration, a JSON file named by CONF_FILE (see confSample.json).
// A field left out of the file keeps the value of defaultConfig.
type Config struct {
	Port int

	DbUsername string
	DbPassword string
	DbName     string
	DbHost     string
	DbPort     int
	DbSSLMode  string

	// R2: the bucket, and the S3 credentials of a token that can write it.
	// R2Endpoint, when set, replaces https://<R2AccountID>.r2.cloudflarestorage.com:
	// the tests use a local S3 (versitygw), with its R2Region.
	R2AccountID       string
	R2AccessKeyID     string
	R2SecretAccessKey string
	R2Bucket          string
	R2Endpoint        string
	R2Region          string // auto for R2

	// PublicURL is where the bucket is served, the R2 custom domain: https://i.nerdz.eu
	PublicURL string

	// The zone of PublicURL and a token that can purge its cache: a deleted file must
	// leave the cache too. Both empty: no purge (development).
	CloudflareZoneID   string
	CloudflareAPIToken string

	// TempDir holds the uploads while they are processed: the original is never kept.
	TempDir string

	MaxImageBytes  int64 // the largest image upload
	MaxVideoBytes  int64 // the largest video upload
	MaxImagePixels int64 // the largest image (width × height): a small file can decode to gigabytes
	MaxImageFrames int   // the most frames of an animation
	MaxImageSide   int   // a larger image is scaled down to fit this square
	MaxVideoSide   int   // a larger video is scaled down to fit this square
	MaxVideoSecs   int   // the longest video
	ThumbSide      int   // the thumbnails fit this square

	ImageQuality  int // WebP quality of the photos; the lossless sources stay lossless
	AvatarQuality int // WebP quality of the profile pictures
	VideoCRF      int // VP9 constant quality (lower: better and larger)
	VideoThreads  int // threads of an ffmpeg encode

	ImageWorkers int // images processed at the same time
	VideoWorkers int // videos encoded at the same time
	VideoQueue   int // videos waiting: when full, an upload is refused (503)

	// The uploads of a user in the last 24 hours: at most DailyUploads files and DailyBytes
	// bytes (what was uploaded, not what is stored).
	DailyUploads int
	DailyBytes   int64
}

func defaultConfig() Config {
	return Config{
		Port:           8080,
		DbUsername:     "nerdz",
		DbName:         "nerdz",
		DbHost:         "127.0.0.1",
		DbPort:         5432,
		DbSSLMode:      "disable",
		R2Bucket:       "nerdz-media",
		R2Region:       "auto",
		PublicURL:      "https://i.nerdz.eu",
		TempDir:        os.TempDir(),
		MaxImageBytes:  20 << 20,
		MaxVideoBytes:  100 << 20,
		MaxImagePixels: 50_000_000,
		MaxImageFrames: 1000,
		MaxImageSide:   4096,
		MaxVideoSide:   1920,
		MaxVideoSecs:   60,
		ThumbSide:      400,
		ImageQuality:   90,
		AvatarQuality:  85,
		VideoCRF:       32,
		VideoThreads:   4,
		ImageWorkers:   2,
		VideoWorkers:   1,
		VideoQueue:     16,
		DailyUploads:   100,
		DailyBytes:     1 << 30,
	}
}

// LoadConfig reads the configuration file at path.
func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c := defaultConfig()
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &c, c.validate()
}

func (c *Config) validate() error {
	var errs []error
	if c.R2Endpoint == "" && c.R2AccountID == "" {
		errs = append(errs, errors.New("R2AccountID (or R2Endpoint) is required"))
	}
	if c.R2AccessKeyID == "" || c.R2SecretAccessKey == "" || c.R2Bucket == "" {
		errs = append(errs, errors.New("R2AccessKeyID, R2SecretAccessKey and R2Bucket are required"))
	}
	if u, err := url.Parse(c.PublicURL); err != nil || u.Scheme == "" || u.Host == "" {
		errs = append(errs, errors.New("PublicURL must be an absolute URL, like https://i.nerdz.eu"))
	}
	c.PublicURL = strings.TrimRight(c.PublicURL, "/")
	if (c.CloudflareZoneID == "") != (c.CloudflareAPIToken == "") {
		errs = append(errs, errors.New("CloudflareZoneID and CloudflareAPIToken go together"))
	}
	for name, v := range map[string]int64{
		"MaxImageBytes": c.MaxImageBytes, "MaxVideoBytes": c.MaxVideoBytes, "MaxImagePixels": c.MaxImagePixels,
		"MaxImageFrames": int64(c.MaxImageFrames), "MaxImageSide": int64(c.MaxImageSide), "MaxVideoSide": int64(c.MaxVideoSide),
		"MaxVideoSecs": int64(c.MaxVideoSecs), "ThumbSide": int64(c.ThumbSide), "VideoThreads": int64(c.VideoThreads),
		"ImageWorkers": int64(c.ImageWorkers), "VideoWorkers": int64(c.VideoWorkers), "VideoQueue": int64(c.VideoQueue),
		"DailyUploads": int64(c.DailyUploads), "DailyBytes": c.DailyBytes,
	} {
		if v <= 0 {
			errs = append(errs, fmt.Errorf("%s must be positive", name))
		}
	}
	if c.ImageQuality < 1 || c.ImageQuality > 100 {
		errs = append(errs, errors.New("ImageQuality is between 1 and 100"))
	}
	if c.AvatarQuality < 1 || c.AvatarQuality > 100 {
		errs = append(errs, errors.New("AvatarQuality is between 1 and 100"))
	}
	if c.VideoCRF < 0 || c.VideoCRF > 63 {
		errs = append(errs, errors.New("VideoCRF is between 0 and 63"))
	}
	return errors.Join(errs...)
}

// dsn is the connection string of the database.
func (c *Config) dsn() string {
	kv := func(k, v string) string {
		return k + "='" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(v) + "'"
	}
	parts := []string{
		kv("user", c.DbUsername), kv("dbname", c.DbName), kv("host", c.DbHost),
		kv("sslmode", c.DbSSLMode), fmt.Sprintf("port=%d", c.DbPort),
	}
	if c.DbPassword != "" {
		parts = append(parts, kv("password", c.DbPassword))
	}
	return strings.Join(parts, " ")
}
