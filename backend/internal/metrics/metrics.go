// Package metrics records latency samples and computes the development dashboard percentiles.
package metrics

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"math"
	"sync"
	"time"

	"github.com/yuxincs/loom/backend/internal/db"
)

func ElapsedMS(start time.Time) float64 {
	return float64(time.Since(start)) / float64(time.Millisecond)
}
func Record(q db.Querier, name string, ms float64) error {
	if ms < 0 || math.IsNaN(ms) || math.IsInf(ms, 0) {
		return errors.New("Invalid latency")
	}
	_, err := q.Exec("INSERT INTO latency_samples(name,duration_ms) VALUES(?,?)", name, ms)
	return err
}

func percentile(sorted []float64, p int) any {
	if len(sorted) == 0 {
		return nil
	}
	rank := (len(sorted) - 1) * p
	lo, hi := sorted[rank/100], sorted[(rank+99)/100]
	return lo + (hi-lo)*(float64(rank%100)/100)
}

// Recorder tracks asynchronous samples so shutdown can wait for database writes.
type Recorder struct {
	write, reads *sql.DB
	samples      sync.WaitGroup
}

func New(write, reads *sql.DB) *Recorder { return &Recorder{write: write, reads: reads} }
func (r *Recorder) Wait()                { r.samples.Wait() }

func (r *Recorder) Latency(name string, start time.Time, async bool) {
	ms := ElapsedMS(start)
	save := func() {
		if err := Record(r.write, name, ms); err != nil {
			log.Printf("Failed recording %s latency: %v", name, err)
		}
	}
	if async {
		r.samples.Go(save)
	} else {
		save()
	}
}

func (r *Recorder) RecordSearch(ms float64) error { return Record(r.write, "search", ms) }

func (r *Recorder) Snapshot(ctx context.Context) (map[string]any, error) {
	summary := []map[string]any{}
	var total, staged, applied, failed, pending int
	err := db.TransactionContext(ctx, r.reads, func(tx *sql.Tx) error {
		for _, name := range []string{"ocr", "metadata", "embedding", "rerank", "search"} {
			samples, err := db.Column[float64](tx, "SELECT duration_ms FROM latency_samples WHERE name=? ORDER BY duration_ms", name)
			if err != nil {
				return err
			}
			item := map[string]any{"name": name, "count": len(samples)}
			for _, p := range []int{25, 50, 75, 90, 99} {
				item[fmt.Sprint("p", p)] = percentile(samples, p)
			}
			summary = append(summary, item)
		}
		return tx.QueryRow(`SELECT count(*),count(*) FILTER(WHERE state='staged'),count(*) FILTER(WHERE state='applied'),count(*) FILTER(WHERE state='failed'),(SELECT count(*) FROM pending_embeddings) FROM ocr_refresh`).Scan(&total, &staged, &applied, &failed, &pending)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"metrics": summary, "unit": "ms", "pending_chunks": pending, "refresh": map[string]int{"total": total, "staged": staged, "applied": applied, "failed": failed}}, nil
}
