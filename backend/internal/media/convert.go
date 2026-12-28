package media

import (
	"context"
	"os"
	"os/exec"
	"time"

	"github.com/yuxincs/loom/backend/internal/problem"
)

// ConvertPDF runs a bounded MuPDF operation for composition or OCR page extraction.
func ConvertPDF(ctx context.Context, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "mutool", args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	if err := cmd.Run(); err != nil {
		return problem.New(problem.Unprocessable, "The original file could not be composed into a PDF.")
	}
	return nil
}
