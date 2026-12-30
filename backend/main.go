// Command loom runs the document library and its local administration tools.
package main

import (
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/yuxincs/loom/backend/internal/config"
	"github.com/yuxincs/loom/backend/internal/httpapi"
	"github.com/yuxincs/loom/backend/internal/library"
)

const usage = "Usage: loom [--dir DIR] [device create <name> | device list | device revoke <id> | refresh --start|--resume|--retry | import-images PLAN CROPS ORIGINALS]"

//go:embed config.example.yaml
var defaultConfig string

func main() {
	dir := flag.String("dir", ".", "Library directory (creates config.yaml if missing)")
	flag.Usage = func() {
		_, _ = fmt.Fprintln(flag.CommandLine.Output(), usage)
		flag.PrintDefaults()
	}
	flag.Parse()
	if *dir == "" {
		flag.Usage()
		os.Exit(2)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, *dir, flag.Args()); err != nil && !errors.Is(err, context.Canceled) {
		log.Fatal(err)
	}
}

func run(ctx context.Context, dir string, args []string) error {
	if len(args) == 0 {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
	} else if info, err := os.Stat(filepath.Join(dir, "loom.sqlite")); err != nil || !info.Mode().IsRegular() {
		return errors.New("Run this command from an existing Loom library or specify one with --dir")
	}
	cfg, err := config.Load(dir, defaultConfig)
	if err != nil {
		return err
	}
	if len(args) == 0 {
		for _, name := range []string{"originals", "modified", "revisions"} {
			path := filepath.Join(cfg.Dir, name)
			if err := os.MkdirAll(path, 0700); err != nil {
				return err
			}
			if info, err := os.Lstat(path); err != nil || !info.IsDir() {
				return errors.New("Expected a library directory")
			}
		}
	}
	lib, err := library.Open(ctx, cfg)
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
			return errors.New(usage)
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
	listeners, err := httpapi.Bind(cfg.Bind, cfg.HTTPS)
	if err != nil {
		return err
	}
	defer listeners.Close()
	if err := lib.Start(cfg.ImportDir, cfg.Refresh); err != nil {
		return err
	}
	return listeners.Serve(ctx, lib)
}
