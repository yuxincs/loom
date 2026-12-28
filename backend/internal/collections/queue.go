package collections

import "database/sql"

// QueueDocument invalidates stale automatic memberships and schedules a
// new comparison for each rule without an explicit user decision. Call it
// in the transaction that publishes the document's indexed passages.
func QueueDocument(tx *sql.Tx, id int64) error {
	if _, err := tx.Exec("DELETE FROM collection_jobs WHERE document_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM collection_members WHERE document_id=? AND source='automatic'", id); err != nil {
		return err
	}
	_, err := tx.Exec(`INSERT INTO collection_jobs(collection_id,document_id)
        SELECT id,?1 FROM collections c WHERE description IS NOT NULL AND NOT EXISTS
        (SELECT 1 FROM collection_members WHERE collection_id=c.id AND document_id=?1)`, id)
	return err
}

// ResetProgress restarts partially scored jobs when the reranker changes.
// Run it in the same transaction as the model settings update.
func ResetProgress(tx *sql.Tx) error {
	_, err := tx.Exec("UPDATE collection_jobs SET next_ordinal=0 WHERE next_ordinal<>0")
	return err
}

func resetMatches(tx *sql.Tx, id int64, smart bool) error {
	if _, err := tx.Exec("DELETE FROM collection_jobs WHERE collection_id=?", id); err != nil {
		return err
	}
	if smart {
		if _, err := tx.Exec("DELETE FROM collection_members WHERE collection_id=? AND source='automatic'", id); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO collection_jobs(collection_id,document_id)
            SELECT ?1,id FROM documents d WHERE status='ready' AND NOT EXISTS
            (SELECT 1 FROM collection_members WHERE collection_id=?1 AND document_id=d.id)`, id)
		return err
	}
	if _, err := tx.Exec("DELETE FROM collection_members WHERE collection_id=? AND source='excluded'", id); err != nil {
		return err
	}
	_, err := tx.Exec("UPDATE collection_members SET source='manual' WHERE collection_id=? AND source='automatic'", id)
	return err
}
