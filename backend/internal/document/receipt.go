package document

import (
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"

	"github.com/yuxincs/loom/backend/internal/db"
	"github.com/yuxincs/loom/backend/internal/problem"
)

// RequestKey scopes a caller's idempotency key to its device.
type RequestKey struct {
	DeviceID int64
	Hash     [sha256.Size]byte
}

type receipt struct {
	key     RequestKey
	payload [sha256.Size]byte
}

// Outcome includes the snapshot that belongs to this write or replay.
type Outcome struct {
	Document          Document
	Created, Replayed bool
}

type writeResult struct {
	id                           int64
	created, duplicate, replayed bool
}

var errDeletedUpload = problem.New(problem.Gone, "Uploaded document has been deleted")

// Resolve only after the write transaction has committed. A duplicate or
// replay can be deleted between the receipt lookup and this read.
func (s *Service) resolve(result *writeResult) (*Outcome, error) {
	doc, err := s.Get(result.id)
	if err != nil {
		if (result.duplicate || result.replayed) && errors.Is(err, problem.ErrMissing) {
			return nil, errDeletedUpload
		}
		return nil, err
	}
	if result.duplicate {
		doc["upload_duplicate"] = true
	}
	return &Outcome{Document: doc, Created: result.created, Replayed: result.replayed}, nil
}

func uploadReceipt(key *RequestKey, title string, data []byte) *receipt {
	if key == nil {
		return nil
	}
	payload := sha256.New()
	payload.Write(binary.BigEndian.AppendUint64(nil, uint64(len(title))))
	payload.Write([]byte(title))
	payload.Write(data)
	rec := &receipt{key: *key}
	copy(rec.payload[:], payload.Sum(nil))
	return rec
}

func mergeReceipt(key RequestKey, sources []Source, deleteSources bool) (*receipt, error) {
	// Keep receipt fingerprints compatible with older non-destructive merges.
	var payload any = sources
	if deleteSources {
		payload = []any{sources, true}
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return &receipt{key: key, payload: sha256.Sum256(append([]byte("loom:merge:1\x00"), encoded...))}, nil
}

func (r *receipt) record(tx *sql.Tx, id int64, duplicate bool) error {
	if r == nil {
		return nil
	}
	_, err := tx.Exec(`INSERT INTO upload_receipts(device_id,key_hash,payload_hash,document_id,duplicate)
        VALUES(?,?,?,?,?)`, r.key.DeviceID, r.key.Hash[:], r.payload[:], id, duplicate)
	return err
}

func (r *receipt) lookup(q db.Querier) (*writeResult, error) {
	if r == nil {
		return nil, nil
	}
	var same, duplicate bool
	var id sql.NullInt64
	err := q.QueryRow(`SELECT payload_hash=?1,document_id,duplicate FROM upload_receipts
        WHERE device_id=?2 AND key_hash=?3`, r.payload[:], r.key.DeviceID, r.key.Hash[:]).Scan(&same, &id, &duplicate)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !same {
		return nil, problem.New(problem.Conflict, "Idempotency-Key already used for another upload")
	}
	if !id.Valid {
		return nil, errDeletedUpload
	}
	return &writeResult{id: id.Int64, duplicate: duplicate, replayed: true}, nil
}
