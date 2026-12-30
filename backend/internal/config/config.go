// Package config reads deployment settings for a single Loom library.
package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"

	"go.yaml.in/yaml/v3"
)

// Config is read once at startup. Dir defaults to the working directory.
type Config struct {
	Dir         string    `yaml:"-"`
	Bind        string    `yaml:"bind"`
	HTTPS       *HTTPS    `yaml:"https"`
	ModelsDir   string    `yaml:"models_dir"`
	ONNXRuntime string    `yaml:"onnx_runtime"`
	ImportDir   string    `yaml:"import_dir"`
	Refresh     Refresh   `yaml:"refresh"`
	Inference   Inference `yaml:"inference"`
}

type HTTPS struct {
	Bind string `yaml:"bind"`
	Cert string `yaml:"cert"`
	Key  string `yaml:"key"`
}

type Refresh struct {
	Resume bool    `yaml:"resume"`
	Defer  bool    `yaml:"defer"`
	Port   *uint16 `yaml:"port"`
}

// Omitted fields inherit defaults. Empty strings can explicitly clear a
// credential or prefix, disable reranking, or select local title extraction.
type Provider struct {
	URL    *string `yaml:"url"`
	APIKey *string `yaml:"api_key"`
	Model  *string `yaml:"model"`
}

type Inference struct {
	URL       *string `yaml:"url"`
	LegacyURL *string `yaml:"legacy_url"`
	APIKey    string  `yaml:"api_key"`
	OCR       struct {
		Provider    `yaml:",inline"`
		Concurrency int `yaml:"concurrency"`
	} `yaml:"ocr"`
	Metadata  Provider `yaml:"metadata"`
	Embedding struct {
		Provider      `yaml:",inline"`
		Dimensions    *int    `yaml:"dimensions"`
		ID            *string `yaml:"id"`
		QueryPrefix   *string `yaml:"query_prefix"`
		PassagePrefix *string `yaml:"passage_prefix"`
	} `yaml:"embedding"`
	Rerank struct {
		Provider `yaml:",inline"`
		Score    *string `yaml:"score"`
	} `yaml:"rerank"`
}

var yamlLine = regexp.MustCompile(`\bline [0-9]+\b`)

// Load creates missing config.yaml from the embedded template and resolves
// paths relative to the library. Never log raw YAML errors, which can include
// an offending value such as an API key.
func Load(dir, defaults string) (*Config, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, fmt.Errorf("locate config.yaml: %w", err)
	}
	path := filepath.Join(dir, "config.yaml")
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := createDefault(path, defaults); err != nil {
			return nil, fmt.Errorf("create config.yaml: %w", err)
		}
		f, err = os.Open(path)
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	c := &Config{Dir: dir, Bind: "127.0.0.1:8020", ModelsDir: "models"}
	c.Inference.OCR.Concurrency = 1
	dec := yaml.NewDecoder(f)
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		if line := yamlLine.FindString(err.Error()); line != "" {
			return nil, fmt.Errorf("invalid config.yaml at %s (check syntax, field names, duplicate keys and types)", line)
		}
		return nil, errors.New("invalid config.yaml: expected a YAML mapping")
	}
	if c == nil || dec.Decode(new(yaml.Node)) != io.EOF {
		return nil, errors.New("config.yaml must contain exactly one YAML mapping")
	}
	if c.ModelsDir == "" {
		return nil, errors.New("config.yaml: models_dir cannot be empty")
	}
	if c.Refresh.Port != nil && *c.Refresh.Port == 0 {
		return nil, errors.New("config.yaml: refresh.port must be between 1 and 65535")
	}
	if h := c.HTTPS; h != nil {
		if h.Bind == "" || h.Cert == "" || h.Key == "" {
			return nil, errors.New("config.yaml: device access requires https.bind, https.cert and https.key together")
		}
		h.Cert, h.Key = resolve(dir, h.Cert), resolve(dir, h.Key)
	}
	c.ModelsDir = resolve(dir, c.ModelsDir)
	c.ONNXRuntime = resolve(dir, c.ONNXRuntime)
	c.ImportDir = resolve(dir, c.ImportDir)
	return c, nil
}

// Link a complete, owner-only file into place. If another process created
// config.yaml first, Load reads that file without replacing it.
func createDefault(path, defaults string) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".config.yaml-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if _, err = f.WriteString(defaults); err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err = os.Link(f.Name(), path); errors.Is(err, os.ErrExist) {
		return nil
	}
	return err
}

func resolve(dir, path string) string {
	if path == "" || filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(dir, path)
}
