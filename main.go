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

// nerdz-media is the media host of NERDZ: the users upload images and videos, it strips
// their metadata, converts them to WebP and WebM and stores them in a bucket of Cloudflare R2,
// served by its custom domain (i.nerdz.eu) through the cache of Cloudflare.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := serve(log); err != nil {
		log.Error("exit", "err", err)
		os.Exit(1)
	}
}

func serve(log *slog.Logger) error {
	path := os.Getenv("CONF_FILE")
	if path == "" {
		return errors.New("CONF_FILE: the path of the configuration (see confSample.json)")
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// the uploads of a previous process are gone: their files are failed
	if err := os.MkdirAll(cfg.TempDir, 0o700); err != nil {
		return err
	}
	if old, _ := filepath.Glob(filepath.Join(cfg.TempDir, "upload-*")); len(old) > 0 {
		for _, dir := range old {
			_ = os.RemoveAll(dir)
		}
	}

	var store *Store
	for attempt := 1; ; attempt++ { // the database may start after us
		if store, err = OpenStore(ctx, cfg.dsn()); err == nil {
			break
		}
		if attempt == 30 || ctx.Err() != nil {
			return fmt.Errorf("database: %w", err)
		}
		log.Warn("database not ready", "err", err)
		time.Sleep(2 * time.Second)
	}
	defer func() { _ = store.Close() }()
	if n, err := store.FailInterrupted(ctx); err != nil {
		return err
	} else if n > 0 {
		log.Warn("interrupted uploads marked as failed", "n", n)
	}

	bucket, err := NewR2(cfg)
	if err != nil {
		return err
	}
	s := NewServer(cfg, store, bucket, NewPurger(cfg), log)
	if err := s.StoreDefaultAvatar(ctx); err != nil {
		return fmt.Errorf("the default profile picture: %w", err)
	}
	if err := s.StoreBasicReactions(ctx); err != nil {
		return fmt.Errorf("the basic reactions: %w", err)
	}
	s.Start(ctx)
	go s.Sweep(ctx)

	srv := &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.Port),
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		// a 100 MB upload from a slow phone; an image is converted in the request
		ReadTimeout:  15 * time.Minute,
		WriteTimeout: 20 * time.Minute,
		IdleTimeout:  2 * time.Minute,
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Info("listening", "addr", srv.Addr, "public", cfg.PublicURL)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("stopping")
	shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err = srv.Shutdown(shutdown)
	s.Wait()
	return err
}
