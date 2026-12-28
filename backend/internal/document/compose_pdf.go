package document

import (
	"context"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/yuxincs/loom/backend/internal/files"
	"github.com/yuxincs/loom/backend/internal/media"
	"github.com/yuxincs/loom/backend/internal/problem"
)

func compositionPageCount(ctx context.Context, path string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	count, err := media.PDFPageCount(ctx, path)
	if err != nil || count == 0 {
		return 0, problem.New(problem.Unprocessable, "Couldn’t read the PDF page count.")
	}
	return count, nil
}

// MuPDF copies PDF objects directly. Even intermediate image conversions
// have a durable reservation so startup can discard interrupted compositions.
func (s *Service) composePDF(ctx context.Context, sources []composeSource, order []int, pages int, pending *[]string) (string, string, error) {
	reserve := func(revision bool) (string, string, error) {
		name, path, file, err := s.deps.Files.Reserve("pdf", revision)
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
		err = media.ConvertPDF(ctx, "clean", "-gg", sources[0].path, path, strings.Join(selection, ","))
	} else {
		args := []string{"merge", "-o", path, "-O", "garbage=compact"}
		for _, src := range sources {
			input := src.path
			if src.mime != "application/pdf" {
				_, output, err := reserve(true)
				if err != nil {
					return "", "", err
				}
				if err := media.ConvertPDF(ctx, "convert", "-F", "pdf", "-o", output, input, "1"); err != nil {
					return "", "", err
				}
				input = output
			}
			args = append(args, input)
		}
		err = media.ConvertPDF(ctx, args...)
	}
	if err != nil {
		return "", "", err
	}
	n, err := compositionPageCount(ctx, path)
	if err != nil {
		return "", "", err
	}
	if n != pages {
		return "", "", problem.New(problem.Unprocessable, "PDF page count does not match the selected pages.")
	}
	// The converter can replace a file instead of truncating it in place.
	file, err := os.OpenFile(path, os.O_WRONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return "", "", err
	}
	return name, path, files.SyncUpload(path, file)
}
