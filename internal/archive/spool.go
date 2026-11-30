package archive

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

const (
	defaultSpoolBytes = 1 << 30
	// MaxIngestBytes includes base64 expansion for up to three 64 MiB bodies
	// and leaves room for the remaining record fields.
	MaxIngestBytes = 272 << 20
	CommitHeader   = "X-CPA-Archive-Commit"
	CommitVersion  = "sqlite-v1"
)

type spool struct {
	db       *sql.DB
	maxBytes int64
}

func openSpool(path, endpoint string, maxBytes int64) (_ *spool, err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	uriPath := filepath.ToSlash(path)
	if !strings.HasPrefix(uriPath, "/") {
		uriPath = "/" + uriPath
	}
	dsn := url.URL{Scheme: "file", Path: uriPath, RawQuery: "_busy_timeout=5000&_journal_mode=DELETE&_synchronous=EXTRA"}
	db, err := sql.Open("sqlite3", dsn.String())
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = db.Close()
		}
	}()
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS pending(
			id INTEGER PRIMARY KEY AUTOINCREMENT, request_id TEXT NOT NULL UNIQUE, body BLOB NOT NULL
		);
		CREATE TABLE IF NOT EXISTS spool_state(
			id INTEGER PRIMARY KEY CHECK(id = 1), endpoint TEXT NOT NULL, pending_bytes INTEGER NOT NULL
		);
		CREATE TRIGGER IF NOT EXISTS pending_insert AFTER INSERT ON pending BEGIN
			UPDATE spool_state SET pending_bytes = pending_bytes + length(NEW.body) WHERE id = 1;
		END;
		CREATE TRIGGER IF NOT EXISTS pending_delete AFTER DELETE ON pending BEGIN
			UPDATE spool_state SET pending_bytes = pending_bytes - length(OLD.body) WHERE id = 1;
		END;`)
	if err != nil {
		return nil, err
	}
	_, err = db.Exec(`INSERT INTO spool_state(id, endpoint, pending_bytes) VALUES(1, ?, 0)
		ON CONFLICT(id) DO UPDATE SET endpoint = excluded.endpoint WHERE spool_state.pending_bytes = 0`, endpoint)
	if err != nil {
		return nil, err
	}
	var current string
	if err = db.QueryRow("SELECT endpoint FROM spool_state WHERE id = 1").Scan(&current); err != nil {
		return nil, err
	}
	if current != endpoint {
		return nil, errors.New("spool has pending records for a different collector")
	}
	return &spool{db: db, maxBytes: maxBytes}, nil
}

func (s *spool) append(endpoint, requestID string, body []byte) error {
	result, err := s.db.Exec(`INSERT INTO pending(request_id, body)
		SELECT ?, ? FROM spool_state WHERE id = 1 AND endpoint = ? AND pending_bytes <= ?
		ON CONFLICT(request_id) DO NOTHING`, requestID, body, endpoint, s.maxBytes-int64(len(body)))
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil || n > 0 {
		return err
	}
	var duplicate bool
	err = s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM pending WHERE request_id = ?)
		FROM spool_state WHERE id = 1 AND endpoint = ?`, requestID, endpoint).Scan(&duplicate)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("spool belongs to a different collector")
	}
	if err != nil || duplicate {
		return err
	}
	return fmt.Errorf("spool capacity exceeded (%d pending bytes allowed)", s.maxBytes)
}

type pendingRecord struct {
	id        int64
	requestID string
	body      []byte
}

func (s *spool) next(endpoint string) (pendingRecord, error) {
	var record pendingRecord
	err := s.db.QueryRow(`SELECT p.id, p.request_id, p.body FROM pending AS p
		JOIN spool_state AS st ON st.id = 1 AND st.endpoint = ? ORDER BY p.id LIMIT 1`, endpoint).
		Scan(&record.id, &record.requestID, &record.body)
	return record, err
}

func (s *spool) remove(id int64) error {
	_, err := s.db.Exec("DELETE FROM pending WHERE id = ?", id)
	return err
}
