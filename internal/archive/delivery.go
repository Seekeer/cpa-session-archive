package archive

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

type delivery struct {
	spool    *spool
	path     string
	endpoint string
	client   *http.Client
	timeout  atomic.Int64
	wake     chan struct{}
	done     chan struct{}
	cancel   context.CancelFunc
	mu       sync.RWMutex // Keeps the spool open while enqueue is in progress.
	closed   bool
}

func startDelivery(spool *spool, path, endpoint string, transport http.RoundTripper, timeout time.Duration) *delivery {
	ctx, cancel := context.WithCancel(context.Background())
	d := &delivery{
		spool: spool, path: path, endpoint: endpoint,
		client: &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
		wake: make(chan struct{}, 1), done: make(chan struct{}), cancel: cancel,
	}
	d.timeout.Store(int64(timeout))
	go d.run(ctx)
	return d
}

func (d *delivery) enqueue(record Record) error {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		return errors.New("archive delivery is closed")
	}
	body, err := json.Marshal(record)
	if err == nil {
		if len(body) > MaxIngestBytes {
			err = errors.New("record exceeds the collector ingest limit")
		} else {
			err = d.spool.append(d.endpoint, record.RequestID, body)
		}
	}
	if err != nil {
		return fmt.Errorf("persist archive request %s: %w", record.RequestID, err)
	}
	select {
	case d.wake <- struct{}{}:
	default: // Only the wake-up is coalesced. The record has already committed.
	}
	return nil
}

func (d *delivery) run(ctx context.Context) {
	defer close(d.done)
	const initialBackoff = 250 * time.Millisecond
	backoff := initialBackoff
	for ctx.Err() == nil {
		record, err := d.spool.next(d.endpoint)
		if errors.Is(err, sql.ErrNoRows) {
			select {
			case <-ctx.Done():
			case <-d.wake:
			}
			continue
		}
		if err == nil {
			err = d.send(ctx, record)
		}
		if err == nil {
			err = d.spool.remove(record.id)
		}
		if err == nil {
			backoff = initialBackoff
			continue
		}
		if ctx.Err() != nil {
			return
		}
		log.Printf("archive delivery failed request_id=%s: %v; pending record retained, retrying in %s", record.requestID, err, backoff)
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
		timer.Stop()
		backoff = min(2*backoff, 30*time.Second)
	}
}

func (d *delivery) send(ctx context.Context, record pendingRecord) error {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(d.timeout.Load()))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.endpoint, bytes.NewReader(record.body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent || resp.Header.Get(CommitHeader) != CommitVersion {
		return fmt.Errorf("collector did not confirm SQLite commit (HTTP %d)", resp.StatusCode)
	}
	return nil
}

func (d *delivery) close() {
	d.cancel()
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return
	}
	d.closed = true
	<-d.done
	_ = d.spool.db.Close()
}
