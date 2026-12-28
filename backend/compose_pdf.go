package main

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

func compositionPageCount(ctx context.Context, path string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	count, err := pdfPageCount(ctx, path)
	if err != nil || count == 0 {
		return 0, fail(422, "Couldn’t read the PDF page count.")
	}
	return count, nil
}

func convertPDF(ctx context.Context, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "mutool", args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	if err := cmd.Run(); err != nil {
		return fail(422, "The original file could not be composed into a PDF.")
	}
	return nil
}

// MuPDF copies PDF objects directly. Even intermediate image conversions
// have a durable reservation so startup can discard interrupted compositions.
func (a *app) composePDF(ctx context.Context, sources []composeSource, order []int, pages int, pending *[]string) (string, string, error) {
	reserve := func(revision bool) (string, string, error) {
		name, path, file, err := a.reserveUpload("pdf", revision)
		if err != nil {
			return "", "", err
		}
		*pending = append(*pending, name)
		return name, path, file.Close()
	}
	name, path, err := reserve(order != nil)
	if err != nil {
		return "", "", err
	}
	if order != nil {
		selection := make([]string, len(order))
		for i, n := range order {
			selection[i] = strconv.Itoa(n)
		}
		err = convertPDF(ctx, "clean", "-gg", sources[0].path, path, strings.Join(selection, ","))
	} else {
		args := []string{"merge", "-o", path, "-O", "garbage=compact"}
		for _, s := range sources {
			input := s.path
			if s.mime != "application/pdf" {
				_, output, err := reserve(true)
				if err != nil {
					return "", "", err
				}
				if err := convertPDF(ctx, "convert", "-F", "pdf", "-o", output, input, "1"); err != nil {
					return "", "", err
				}
				input = output
			}
			args = append(args, input)
		}
		err = convertPDF(ctx, args...)
	}
	if err != nil {
		return "", "", err
	}
	n, err := compositionPageCount(ctx, path)
	if err != nil {
		return "", "", err
	}
	if n != pages {
		return "", "", fail(422, "PDF page count does not match the selected pages.")
	}
	// The converter can replace a file instead of truncating it in place.
	file, err := os.OpenFile(path, os.O_WRONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return "", "", err
	}
	return name, path, syncUpload(path, file)
}
