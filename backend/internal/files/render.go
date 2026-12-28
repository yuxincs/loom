package files

import (
	"bytes"
	"errors"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/yuxincs/loom/backend/internal/media"
	"github.com/yuxincs/loom/backend/internal/pages"
	"golang.org/x/sys/unix"
)

func renderModified(source string, destination *os.File, mime, corrections string) error {
	file, err := OpenAt(unix.AT_FDCWD, source, false)
	if err != nil {
		return err
	}
	defer file.Close()
	var magic [12]byte
	if _, err := file.ReadAt(magic[:], 0); err != nil {
		return err
	}
	if bytes.HasPrefix(magic[:], []byte("%PDF-")) {
		return correctPDF(file, destination, corrections)
	}
	changes, err := pages.RestoreCorrections(&corrections, 1)
	if err != nil {
		return err
	}
	angle, tilt := changes.At(1)
	heic := string(magic[4:8]) == "ftyp"
	var src *image.RGBA
	if heic {
		src, err = decodeManagedHEIC(source, tilt)
	} else {
		src, err = DecodeScanImage(file, tilt)
	}
	if err != nil {
		return err
	}
	out := media.Rotate(src, angle, tilt)
	if !heic && mime == "image/jpeg" {
		return jpeg.Encode(destination, out, &jpeg.Options{Quality: 95})
	}
	return png.Encode(destination, out)
}

func decodeManagedHEIC(source string, tilt float64) (*image.RGBA, error) {
	dir, err := os.MkdirTemp("", "loom-render-")
	if err != nil {
		return nil, err
	}
	defer RemoveScratchDir(dir)
	path := filepath.Join(dir, "decoded.png")
	if err := exec.Command("/usr/bin/sips", "-s", "format", "png", source, "--out", path).Run(); err != nil {
		return nil, err
	}
	return decodeManagedImage(path, tilt)
}

func decodeManagedImage(path string, tilt float64) (*image.RGBA, error) {
	file, err := OpenAt(unix.AT_FDCWD, path, false)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return DecodeScanImage(file, tilt)
}

// DecodeScanImage bounds the source and deskewed pixel counts before decoding.
func DecodeScanImage(file *os.File, tilt float64) (*image.RGBA, error) {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	cfg, _, err := image.DecodeConfig(file)
	if err != nil {
		return nil, err
	}
	w, h := float64(cfg.Width), float64(cfg.Height)
	s, c := math.Sincos(math.Abs(tilt) * math.Pi / 180)
	// A very narrow input can expand substantially during deskew.
	if w*h < 1 || w*h > 40000000 || math.Ceil(w*c+h*s)*math.Ceil(h*c+w*s) > 80000000 {
		return nil, errors.New("image too large")
	}
	if _, err = file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	src, _, err := image.Decode(file)
	if err != nil {
		return nil, err
	}
	return media.OnWhite(src), nil
}
