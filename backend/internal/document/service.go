// Package document manages the library's documents, including uploads, page edits and merges.
package document

import (
	"context"
	"database/sql"
	"sync"

	"github.com/yuxincs/loom/backend/internal/files"
	"github.com/yuxincs/loom/backend/internal/metrics"
	"github.com/yuxincs/loom/backend/internal/settings"
	"github.com/yuxincs/loom/backend/internal/workflow"
)

// Dependencies are fixed for the lifetime of an open library.
type Dependencies struct {
	Dir       string
	DB, Reads *sql.DB
	Root      context.Context
	Files     *files.Store
	Models    *settings.Manager
	Metrics   *metrics.Recorder
	Workflows *workflow.Store

	WakeIndex       func()
	WakeImages      func()
	WakeCollections func()
}

// Service coordinates document operations without exposing the database to callers.
type Service struct {
	deps        Dependencies
	composition sync.Mutex
}

func New(deps Dependencies) *Service {
	return &Service{deps: deps}
}
