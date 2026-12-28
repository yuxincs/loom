package refresh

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

	"github.com/yuxincs/loom/backend/internal/files"
	"github.com/yuxincs/loom/backend/internal/inference"
	"github.com/yuxincs/loom/backend/internal/worker"
	"golang.org/x/sys/unix"
)

const pipeName = "refresh.pipe"

func openPipe(dir string, flags int) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, pipeName), flags|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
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

func signal(dir string, event byte) error {
	pipe, err := openPipe(dir, os.O_WRONLY)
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

// Start listens for requests and recovers unfinished work after an interrupted CLI run.
func (r *Service) Start(ctx context.Context, jobs *sync.WaitGroup) error {
	var override *inference.Client
	if raw, ok := os.LookupEnv("LOOM_REFRESH_PORT"); ok {
		port, err := strconv.ParseUint(raw, 10, 16)
		if err != nil || port == 0 {
			return errors.New("Invalid LOOM_REFRESH_PORT")
		}
		override = r.deps.Models.Client().WithLegacyOCR(uint16(port))
	}
	resume := override != nil || os.Getenv("LOOM_RESUME_REFRESH") == "1"
	if err := unix.Mkfifo(filepath.Join(r.deps.Dir, pipeName), 0600); err != nil && !errors.Is(err, unix.EEXIST) {
		return err
	}
	// Holding a writer prevents EOF between CLI calls. A signal only wakes
	// the consumer. It always derives the next action from durable state.
	reader, err := openPipe(r.deps.Dir, os.O_RDONLY)
	if err != nil {
		return err
	}
	writer, err := openPipe(r.deps.Dir, os.O_WRONLY)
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
				worker.Signal(nil).Wait(ctx, time.Second)
				r.wake.Notify()
				continue
			}
			if bytes.IndexByte(buf[:n], '+') >= 0 {
				r.wake.Notify()
			}
			if bytes.IndexByte(buf[:n], '.') >= 0 {
				r.wakeConsumers()
			}
		}
	})
	jobs.Go(func() {
		for ctx.Err() == nil {
			delay := time.Duration(-1)
			if err := r.afterWriter(ctx, resume, override); err != nil && ctx.Err() == nil {
				log.Printf("Bulk OCR recovery: %v", err)
				delay = 30 * time.Second
			}
			r.wake.Wait(ctx, delay)
		}
	})
	return nil
}

// A separate watch lock outlives the CLI's writer lock. If the CLI dies
// before signaling the last commit, release of the watch lock wakes recovery.
func (r *Service) waitForLock(ctx context.Context, name string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(r.deps.Dir, name), os.O_WRONLY|os.O_CREATE|unix.O_NOFOLLOW, 0600)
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

// Command runs a bulk refresh in the CLI process, notifying a running server of changes.
func (r *Service) Command(ctx context.Context, action string) error {
	writer, err := files.Lock(r.deps.Dir, "refresh.lock")
	if err != nil {
		return fmt.Errorf("Another refresh is running: %w", err)
	}
	watch, err := r.waitForLock(ctx, "refresh.watch")
	if err != nil {
		return errors.Join(err, writer.Close())
	}
	defer watch.Close()
	defer writer.Close()
	if err = signal(r.deps.Dir, '+'); err != nil {
		return err
	}
	return r.process(ctx, action, true, false, nil)
}

func (r *Service) afterWriter(ctx context.Context, resume bool, override *inference.Client) error {
	watch, err := r.waitForLock(ctx, "refresh.watch")
	if err != nil {
		return err
	}
	if err := watch.Close(); err != nil {
		return err
	}
	r.wakeConsumers()
	job, err := r.next(!resume)
	if err != nil || job == nil {
		return err
	}
	writer, err := r.waitForLock(ctx, "refresh.lock")
	if err != nil {
		return err
	}
	defer writer.Close()
	return r.process(ctx, "--resume", false, !resume, override)
}
