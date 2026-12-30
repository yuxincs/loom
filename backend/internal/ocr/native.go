//go:build !loomfixtures

package ocr

import (
	"context"
	"errors"
	"fmt"
	"image"
	"sync"

	ort "github.com/microsoft/onnxruntime/go/onnxruntime"
	"github.com/yuxincs/loom/backend/internal/config"
	"github.com/yuxincs/loom/backend/internal/inference"
	"github.com/yuxincs/loom/backend/internal/media"
	"github.com/yuxincs/loom/backend/internal/pages"
)

// Engine shares warm CPU sessions across ingestion and bulk refresh. It
// serializes preparation to bound memory and CPU usage during remote OCR.
type Engine struct {
	modelsDir, runtime  string
	once                sync.Once
	gate                chan struct{}
	orientation, layout *ort.Session
}

// New keeps model loading lazy so administration needs no local runtime.
func New(cfg *config.Config) (*Engine, error) {
	return &Engine{modelsDir: cfg.ModelsDir, runtime: cfg.ONNXRuntime}, nil
}

// Close releases native sessions after all in-flight requests have completed.
func (e *Engine) Close() {
	if e.orientation != nil {
		_ = e.orientation.Close()
	}
	if e.layout != nil {
		_ = e.layout.Close()
	}
	if ort.IsInitialized() {
		_ = ort.Shutdown()
	}
}

func loadSession(path string, threads int) (*ort.Session, error) {
	opts, err := ort.NewSessionOptions()
	if err != nil {
		return nil, err
	}
	defer opts.Close()
	if err = opts.SetIntraOpNumThreads(threads); err != nil {
		return nil, err
	}
	if err = opts.SetInterOpNumThreads(1); err != nil {
		return nil, err
	}
	if err = opts.AddConfigEntry("session.intra_op.allow_spinning", "0"); err != nil {
		return nil, err
	}
	// The exported Paddle graphs contain unused initializers. Request
	// error-level logging to avoid hundreds of warnings at first load.
	if err = opts.AddConfigEntry("session.log_severity_level", "3"); err != nil {
		return nil, err
	}
	return ort.NewSession(path, opts)
}

// Keep setup retryable. The backend can start before the models are
// installed, and pending jobs can recover without a process restart.
func (e *Engine) load() error {
	if e.layout != nil {
		return nil
	}
	root := e.modelsDir
	library, err := runtimePath(root, e.runtime)
	if err != nil {
		return fmt.Errorf("ONNX Runtime (run sh backend/fetch-runtime.sh): %w", err)
	}
	ort.SetSharedLibraryPath(library)
	if err = ort.Init(); err != nil {
		return err
	}
	if err = ort.DisableTelemetry(); err != nil {
		return err
	}
	orientation, err := modelPath(root, "orientation.onnx")
	if err != nil {
		return err
	}
	layout, err := modelPath(root, "layout-v4.onnx")
	if err != nil {
		return err
	}
	first, err := loadSession(orientation, 2)
	if err != nil {
		return err
	}
	second, err := loadSession(layout, 3)
	if err != nil {
		return errors.Join(err, first.Close())
	}
	e.orientation, e.layout = first, second
	return nil
}

func (e *Engine) extract(ctx context.Context, c *inference.Client, data []byte, count int, out *extraction) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	queue := make(chan ocrPage, 1)
	finished := make(chan error, 1)
	go func() {
		finished <- e.produce(ctx, data, out.pdf, count, queue)
		close(queue)
	}()
	var err error
	for page := range queue {
		if err = page.appendTo(ctx, c, out); err != nil {
			cancel()
			break
		}
	}
	// Join the producer on cancellation, and never publish partial text
	// after a late PPM read or model error.
	preparation := <-finished
	if err != nil {
		return err
	}
	return preparation
}

func (e *Engine) produce(ctx context.Context, data []byte, pdf bool, count int, queue chan<- ocrPage) error {
	e.once.Do(func() { e.gate = make(chan struct{}, 1) })
	select {
	case e.gate <- struct{}{}:
		defer func() { <-e.gate }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := e.load(); err != nil {
		return err
	}
	return readScan(ctx, data, pdf, count, func(n int, pixels *image.RGBA) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		clockwise, confidence, err := classifyOrientation(ctx, e.orientation, pixels)
		if err != nil {
			return fmt.Errorf("orientation classification: %w", err)
		}
		pixels = media.Rotate(pixels, clockwise, 0)
		deskew := estimateDeskew(pixels)
		pixels = media.Rotate(pixels, 0, deskew)
		regions, err := detectLayout(ctx, e.layout, pixels)
		if err != nil {
			return fmt.Errorf("layout detection: %w", err)
		}
		page := ocrPage{number: n, pixels: pixels, regions: regions}
		if clockwise != 0 || deskew != 0 {
			page.correction = &pages.Correction{Page: n, Clockwise: clockwise, Confidence: confidence, Deskew: deskew}
		}
		select {
		case queue <- page:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
}

type modelInput struct {
	name   string
	shape  []int64
	values []float32
}

// The official Go binding uses context cancellation to terminate ONNX runs.
// Keep each input pinned only for the duration of Run. Output views remain
// valid until the caller has decoded them and closes the returned tensors.
func predictScan(ctx context.Context, session *ort.Session, inputs ...modelInput) ([]*ort.Tensor, error) {
	tensors := make(map[string]*ort.Tensor, len(inputs))
	for _, arg := range inputs {
		input, err := ort.CreateTensor(arg.shape, arg.values)
		if err != nil {
			return nil, err
		}
		defer input.Close()
		tensors[arg.name] = input
	}
	output, err := session.Run(ctx, tensors, nil)
	if err != nil {
		return nil, err
	}
	fields := session.Outputs()
	values := make([]*ort.Tensor, len(fields))
	for i, field := range fields {
		v := output[field.Name]
		if v == nil {
			for _, t := range output {
				_ = t.Close()
			}
			return nil, errors.New("missing ONNX output")
		}
		values[i] = v
	}
	return values, nil
}

func closeTensors(outputs []*ort.Tensor) {
	for _, tensor := range outputs {
		_ = tensor.Close()
	}
}
