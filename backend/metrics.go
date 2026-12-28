package main

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/http"
	"time"
)

func elapsedMS(start time.Time) float64 {
	return float64(time.Since(start)) / float64(time.Millisecond)
}
func record(q dbtx, name string, ms float64) error {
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

func (a *app) metrics(w http.ResponseWriter, r *http.Request) error {
	metrics := []map[string]any{}
	var total, staged, applied, failed, pending int
	err := transactionContext(r.Context(), a.reads, func(tx *sql.Tx) error {
		for _, name := range []string{"ocr", "metadata", "embedding", "rerank", "search"} {
			samples, err := column[float64](tx, "SELECT duration_ms FROM latency_samples WHERE name=? ORDER BY duration_ms", name)
			if err != nil {
				return err
			}
			item := map[string]any{"name": name, "count": len(samples)}
			for _, p := range []int{25, 50, 75, 90, 99} {
				item[fmt.Sprint("p", p)] = percentile(samples, p)
			}
			metrics = append(metrics, item)
		}
		return tx.QueryRow(`SELECT count(*),count(*) FILTER(WHERE state='staged'),count(*) FILTER(WHERE state='applied'),count(*) FILTER(WHERE state='failed'),(SELECT count(*) FROM pending_embeddings) FROM ocr_refresh`).Scan(&total, &staged, &applied, &failed, &pending)
	})
	if err != nil {
		return err
	}
	return writeJSON(w, 200, map[string]any{"metrics": metrics, "unit": "ms", "pending_chunks": pending, "refresh": map[string]int{"total": total, "staged": staged, "applied": applied, "failed": failed}})
}

func (a *app) recordSearch(w http.ResponseWriter, r *http.Request) error {
	var payload map[string]*float64
	err := decodeJSON(r, &payload, true)
	ms := payload["duration_ms"]
	if err != nil || len(payload) != 1 || ms == nil || *ms < 0 || *ms > 1800000 {
		return bad("Expected only duration_ms between 0 and 1800000")
	}
	if err = record(a.db, "search", *ms); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}
