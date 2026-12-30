// Package library owns a running document library and coordinates its stores and workers.
package library

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"sync"

	"github.com/yuxincs/loom/backend/internal/collections"
	"github.com/yuxincs/loom/backend/internal/config"
	"github.com/yuxincs/loom/backend/internal/db"
	"github.com/yuxincs/loom/backend/internal/device"
	"github.com/yuxincs/loom/backend/internal/document"
	"github.com/yuxincs/loom/backend/internal/files"
	"github.com/yuxincs/loom/backend/internal/images"
	"github.com/yuxincs/loom/backend/internal/inference"
	"github.com/yuxincs/loom/backend/internal/ingest"
	"github.com/yuxincs/loom/backend/internal/metrics"
	"github.com/yuxincs/loom/backend/internal/ocr"
	"github.com/yuxincs/loom/backend/internal/processing"
	"github.com/yuxincs/loom/backend/internal/refresh"
	"github.com/yuxincs/loom/backend/internal/settings"
	"github.com/yuxincs/loom/backend/internal/worker"
	"github.com/yuxincs/loom/backend/internal/workflow"
)

// Library coordinates operations that span multiple stores. SQL transactions
// and background workers share these stores for exactly one library lifetime.
type Library struct {
	dir        string
	db, reads  *sql.DB
	lock       *os.File
	root       context.Context
	stop       context.CancelFunc
	jobs       sync.WaitGroup
	wake       worker.Signal
	recognizer *processing.Recognizer

	Documents   *document.Service
	Files       *files.Store
	Images      *images.Store
	Collections *collections.Store
	Metrics     *metrics.Recorder
	Devices     *device.Store
	Models      *settings.Manager
	Refresh     *refresh.Service
	Workflows   *workflow.Store
}

// Open sets up the stores without migrating the database or starting jobs.
// Local administration commands use only the stores they need.
func Open(ctx context.Context, cfg *config.Config) (*Library, error) {
	defaults, err := inference.Load(cfg.Inference)
	if err != nil {
		return nil, fmt.Errorf("config.yaml: %w", err)
	}
	engine, err := ocr.New(cfg)
	if err != nil {
		return nil, err
	}
	dir := cfg.Dir
	root, stop := context.WithCancel(ctx)
	models := settings.New(root, defaults)
	write, err := db.Open(dir, true)
	if err != nil {
		stop()
		return nil, err
	}
	reads, err := db.Open(dir, false)
	if err != nil {
		stop()
		_ = write.Close()
		return nil, err
	}
	l := &Library{
		dir: dir, db: write, reads: reads, root: root, stop: stop, wake: worker.NewSignal(),
		Files:       files.New(dir, write, reads),
		Images:      images.New(dir, write),
		Collections: collections.New(write, reads),
		Metrics:     metrics.New(write, reads),
		Devices:     device.New(write, reads),
		Models:      models,
		Workflows:   workflow.New(dir, write, reads),
	}
	l.recognizer = processing.NewRecognizer(l.Images, engine)
	l.Documents = document.New(document.Dependencies{
		Dir: dir, DB: write, Reads: reads, Root: root, Files: l.Files, Models: models, Metrics: l.Metrics,
		Workflows: l.Workflows,
		WakeIndex: l.wake.Notify, WakeImages: l.Images.Wake, WakeCollections: l.Collections.Wake,
	})
	l.Refresh = refresh.New(refresh.Dependencies{
		Dir: dir, DB: write, Reads: reads, Models: models, Images: l.Images, Files: l.Files,
		WakeIndex: l.wake.Notify, Recognizer: l.recognizer,
	})
	return l, nil
}

// Lock excludes competing document writers. The refresh CLI uses its own locks.
func (l *Library) Lock() error {
	lock, err := files.Lock(l.dir, "core.lock")
	if err != nil {
		return fmt.Errorf("Cannot acquire exclusive Loom library lock: %w", err)
	}
	l.lock = lock
	return nil
}

// Start migrates the locked library before serving requests or running workers.
func (l *Library) Start(importDir string, opts config.Refresh) error {
	if err := l.initialize(importDir); err != nil {
		return fmt.Errorf("open Loom library: %w", err)
	}
	if err := l.Refresh.Start(l.root, &l.jobs, opts); err != nil {
		return err
	}
	l.jobs.Go(func() { l.Images.Worker(l.root) })
	l.jobs.Go(func() { l.Files.Worker(l.root) })
	l.Workflows.Start(l.root, &l.jobs)
	uploads := &ingest.Worker{
		DeferRefresh: opts.Defer,
		DB:           l.db, Reads: l.reads, Models: l.Models, Images: l.Images, Files: l.Files, Refresh: l.Refresh,
		Wake: l.wake, WakeCollections: l.Collections.Wake, Recognizer: l.recognizer, Metrics: l.Metrics,
	}
	l.jobs.Go(func() { uploads.Run(l.root) })
	l.jobs.Go(func() { l.Collections.Worker(l.root, l.Models.MatchingState, l.Metrics.Latency) })
	return nil
}

// Close keeps the library locked until workers and asynchronous samples have drained.
func (l *Library) Close() {
	l.stop()
	l.jobs.Wait()
	l.Metrics.Wait()
	if l.lock != nil {
		_ = l.lock.Close()
	}
	_ = l.reads.Close()
	_ = l.db.Close()
	l.recognizer.Close()
}

func (l *Library) SetModels(raw []byte) (map[string]any, error) {
	view, updated, rankChanged, err := l.Models.Update(l.db, raw)
	if err != nil {
		return nil, err
	}
	if updated {
		l.wake.Notify()
	}
	if rankChanged {
		l.Collections.Wake()
	}
	return view, nil
}
