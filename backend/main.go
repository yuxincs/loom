// Command loom runs the document library and its local administration tools.
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

type app struct {
	dir                                                       string
	db, reads                                                 *sql.DB
	models                                                    modelSettings
	ocr                                                       ocrEngine
	render                                                    chan struct{}
	imagePages                                                imagePages
	composition                                               sync.Mutex
	samples                                                   sync.WaitGroup
	wake, imageCleanup, fileWake, collectionWake, refreshWake chan struct{}
}

// SQLite owns the work. Each queue has one consumer and one buffered wakeup,
// including when a commit happens just before the consumer starts waiting.
func notify(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func waitFor(ctx context.Context, ch <-chan struct{}, delay time.Duration) bool {
	var due <-chan time.Time
	if delay >= 0 {
		t := time.NewTimer(delay)
		defer t.Stop()
		due = t.C
	}
	select {
	case <-ctx.Done():
		return false
	case <-ch:
	case <-due:
	}
	return ctx.Err() == nil
}

func env(key, fallback string) string {
	if value, ok := os.LookupEnv(key); ok {
		return value
	}
	return fallback
}

func lockLibrary(dir, name string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_CREATE|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, os.Args[1:]); err != nil && !errors.Is(err, context.Canceled) {
		log.Fatal(err)
	}
}

func run(ctx context.Context, args []string) error {
	dir := env("LOOM_DATA", ".loom")
	if len(args) == 0 {
		for _, name := range []string{"originals", "modified", "revisions"} {
			path := filepath.Join(dir, name)
			if err := os.MkdirAll(path, 0700); err != nil {
				return err
			}
			if info, err := os.Lstat(path); err != nil || !info.IsDir() {
				return errors.New("Expected a library directory")
			}
		}
	} else if info, err := os.Stat(filepath.Join(dir, "loom.sqlite")); err != nil || !info.Mode().IsRegular() {
		return errors.New("Specify an existing LOOM_DATA directory")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	dir, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return err
	}
	if len(args) == 0 || args[0] == "refresh" {
		if err := validateFixtures(dir); err != nil {
			return err
		}
	}
	a := &app{dir: dir, render: make(chan struct{}, 4), wake: make(chan struct{}, 1), imageCleanup: make(chan struct{}, 1), fileWake: make(chan struct{}, 1), collectionWake: make(chan struct{}, 1), refreshWake: make(chan struct{}, 1)}
	defer a.ocr.close()
	life, stop := context.WithCancel(ctx)
	defer stop()
	if err = a.configureModels(life); err != nil {
		return err
	}
	a.db, err = openDB(dir, true)
	if err != nil {
		return err
	}
	defer a.db.Close()
	a.reads, err = openDB(dir, false)
	if err != nil {
		return err
	}
	defer a.reads.Close()
	if len(args) > 0 {
		switch {
		case args[0] == "device":
			return deviceCommand(a.db, args[1:])
		case args[0] == "refresh" && len(args) == 2:
			if err := a.initRefresh(); err != nil {
				return err
			}
			return a.refreshCommand(ctx, args[1])
		case args[0] != "import-images" || len(args) != 4:
			return errors.New("Usage: loom [device create <name> | device list | device revoke <id> | refresh --start|--resume|--retry | import-images PLAN CROPS ORIGINALS]")
		}
	}
	lock, err := lockLibrary(dir, "core.lock")
	if err != nil {
		return fmt.Errorf("Cannot acquire exclusive Loom library lock: %w", err)
	}
	defer lock.Close()
	if len(args) > 0 {
		if err := a.initRefresh(); err != nil {
			return err
		}
		return a.importImages(args[1], args[2], args[3])
	}
	listeners, err := bindListeners()
	if err != nil {
		return err
	}
	defer listeners.close()
	if err = a.initialize(); err != nil {
		return fmt.Errorf("open Loom library: %w", err)
	}
	var jobs sync.WaitGroup
	defer func() { stop(); jobs.Wait(); a.samples.Wait() }()
	if err = a.startRefresh(life, &jobs); err != nil {
		return err
	}
	for _, worker := range []func(context.Context){a.imageWorker, a.fileWorker, a.indexWorker, a.collectionWorker} {
		jobs.Go(func() { worker(life) })
	}
	return a.serve(life, listeners)
}
