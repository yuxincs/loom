package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const refreshPipe = "refresh.pipe"

func openRefreshPipe(dir string, flags int) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, refreshPipe), flags|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		_ = f.Close()
		return nil, errors.New("Invalid refresh pipe")
	}
	return f, nil
}

func signalRefresh(dir string, event byte) error {
	pipe, err := openRefreshPipe(dir, os.O_WRONLY)
	if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENXIO) {
		return nil
	}
	if err != nil {
		return err
	}
	defer pipe.Close()
	_, err = unix.Write(int(pipe.Fd()), []byte{event})
	if errors.Is(err, unix.EPIPE) || event == '.' && errors.Is(err, unix.EAGAIN) {
		return nil
	}
	return err
}

func (a *app) startRefresh(ctx context.Context, jobs *sync.WaitGroup) error {
	var override *provider
	if raw, ok := os.LookupEnv("LOOM_REFRESH_PORT"); ok {
		port, err := strconv.ParseUint(raw, 10, 16)
		if err != nil || port == 0 {
			return errors.New("Invalid LOOM_REFRESH_PORT")
		}
		c := *a.client()
		c.ocr = endpoint{base: fmt.Sprintf("http://127.0.0.1:%d/v1/", port), legacy: true}
		override = &c
	}
	resume := override != nil || os.Getenv("LOOM_RESUME_REFRESH") == "1"
	if err := unix.Mkfifo(filepath.Join(a.dir, refreshPipe), 0600); err != nil && !errors.Is(err, unix.EEXIST) {
		return err
	}
	// Holding a writer prevents EOF between CLI calls. A signal only wakes
	// the consumer. It always derives the next action from durable state.
	reader, err := openRefreshPipe(a.dir, os.O_RDONLY)
	if err != nil {
		return err
	}
	writer, err := openRefreshPipe(a.dir, os.O_WRONLY)
	if err != nil {
		return errors.Join(err, reader.Close())
	}
	// Opening the reader has to be nonblocking until the writer exists.
	// Darwin does not put named pipes in Go's network poller. Switch back
	// to a blocking read and write a wake byte to stop it on shutdown.
	if err := unix.SetNonblock(int(reader.Fd()), false); err != nil {
		return errors.Join(err, reader.Close(), writer.Close())
	}
	jobs.Go(func() {
		defer reader.Close()
		defer writer.Close()
		stop := context.AfterFunc(ctx, func() { _, _ = writer.Write([]byte{0}) })
		defer stop()
		var buf [256]byte
		for ctx.Err() == nil {
			n, err := reader.Read(buf[:])
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				log.Printf("Refresh signal read error: %v", err)
				waitFor(ctx, nil, time.Second)
				notify(a.refreshWake)
				continue
			}
			if bytes.IndexByte(buf[:n], '+') >= 0 {
				notify(a.refreshWake)
			}
			if bytes.IndexByte(buf[:n], '.') >= 0 {
				notify(a.wake)
				notify(a.imageCleanup)
			}
		}
	})
	jobs.Go(func() {
		for ctx.Err() == nil {
			delay := time.Duration(-1)
			if err := a.afterWriter(ctx, resume, override); err != nil && ctx.Err() == nil {
				log.Printf("Bulk OCR recovery: %v", err)
				delay = 30 * time.Second
			}
			waitFor(ctx, a.refreshWake, delay)
		}
	})
	return nil
}

// A separate watch lock outlives the CLI's writer lock. If the CLI dies
// before signaling the last commit, release of the watch lock wakes recovery.
func (a *app) waitForLock(ctx context.Context, name string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(a.dir, name), os.O_WRONLY|os.O_CREATE|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	done := make(chan error)
	go func() {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX)
		select {
		case done <- err:
		case <-ctx.Done():
			_ = f.Close()
		}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case err = <-done:
		if err != nil {
			_ = f.Close()
			return nil, err
		}
		return f, nil
	}
}

func (a *app) refreshCommand(ctx context.Context, action string) error {
	writer, err := lockLibrary(a.dir, "refresh.lock")
	if err != nil {
		return fmt.Errorf("Another refresh is running: %w", err)
	}
	watch, err := a.waitForLock(ctx, "refresh.watch")
	if err != nil {
		return errors.Join(err, writer.Close())
	}
	defer watch.Close()
	defer writer.Close()
	if err = signalRefresh(a.dir, '+'); err != nil {
		return err
	}
	return a.processRefresh(ctx, action, true, false, nil)
}

func (a *app) afterWriter(ctx context.Context, resume bool, override *provider) error {
	watch, err := a.waitForLock(ctx, "refresh.watch")
	if err != nil {
		return err
	}
	if err := watch.Close(); err != nil {
		return err
	}
	notify(a.wake)
	notify(a.imageCleanup)
	job, err := a.nextRefresh(!resume)
	if err != nil || job == nil {
		return err
	}
	writer, err := a.waitForLock(ctx, "refresh.lock")
	if err != nil {
		return err
	}
	defer writer.Close()
	return a.processRefresh(ctx, "--resume", false, !resume, override)
}
