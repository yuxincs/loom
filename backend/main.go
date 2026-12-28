// Command loom runs the document library and its local administration tools.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/yuxincs/loom/backend/internal/httpapi"
	"github.com/yuxincs/loom/backend/internal/library"
	"github.com/yuxincs/loom/backend/internal/ocr"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, os.Args[1:]); err != nil && !errors.Is(err, context.Canceled) {
		log.Fatal(err)
	}
}

func run(ctx context.Context, args []string) error {
	dir, ok := os.LookupEnv("LOOM_DATA")
	if !ok {
		dir = ".loom"
	}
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
		if err := ocr.ValidateFixtures(dir); err != nil {
			return err
		}
	}
	lib, err := library.Open(ctx, dir)
	if err != nil {
		return err
	}
	defer lib.Close()
	if len(args) > 0 {
		switch {
		case args[0] == "device":
			return lib.Devices.Command(os.Stdout, args[1:])
		case args[0] == "refresh" && len(args) == 2:
			if err := lib.Refresh.Init(); err != nil {
				return err
			}
			return lib.Refresh.Command(ctx, args[1])
		case args[0] != "import-images" || len(args) != 4:
			return errors.New("Usage: loom [device create <name> | device list | device revoke <id> | refresh --start|--resume|--retry | import-images PLAN CROPS ORIGINALS]")
		}
	}
	if err := lib.Lock(); err != nil {
		return err
	}
	if len(args) > 0 {
		if err := lib.Refresh.Init(); err != nil {
			return err
		}
		documents, images, err := lib.Images.Import(args[1], args[2], args[3])
		if err != nil {
			return err
		}
		fmt.Printf("Verified %d documents and attached %d images.\n", documents, images)
		return nil
	}
	listeners, err := httpapi.Bind()
	if err != nil {
		return err
	}
	defer listeners.Close()
	if err := lib.Start(); err != nil {
		return err
	}
	return listeners.Serve(ctx, lib)
}
