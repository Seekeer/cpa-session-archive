package archive

import (
	"context"
	"database/sql"
	"sync"
)

const turnCacheSchema = `
CREATE TABLE IF NOT EXISTS turn_cache_versions (
	key TEXT PRIMARY KEY,
	version INTEGER NOT NULL
) WITHOUT ROWID;
CREATE TRIGGER IF NOT EXISTS turn_cache_projection_insert AFTER INSERT ON turn_records BEGIN
	INSERT INTO turn_cache_versions VALUES ('session:' || NEW.session_id,1)
	ON CONFLICT(key) DO UPDATE SET version=version+1;
END;
CREATE TRIGGER IF NOT EXISTS turn_cache_projection_update AFTER UPDATE ON turn_records BEGIN
	INSERT INTO turn_cache_versions VALUES ('session:' || NEW.session_id,1)
	ON CONFLICT(key) DO UPDATE SET version=version+1;
	INSERT INTO turn_cache_versions SELECT 'session:' || OLD.session_id,1
	WHERE OLD.session_id<>NEW.session_id
	ON CONFLICT(key) DO UPDATE SET version=version+1;
END;
CREATE TRIGGER IF NOT EXISTS turn_cache_projection_delete AFTER DELETE ON turn_records BEGIN
	INSERT INTO turn_cache_versions VALUES ('session:' || OLD.session_id,1)
	ON CONFLICT(key) DO UPDATE SET version=version+1;
END;
CREATE TRIGGER IF NOT EXISTS turn_cache_alias_insert AFTER INSERT ON credential_principals BEGIN
	INSERT INTO turn_cache_versions VALUES ('aliases',1)
	ON CONFLICT(key) DO UPDATE SET version=version+1;
END;
CREATE TRIGGER IF NOT EXISTS turn_cache_alias_update AFTER UPDATE ON credential_principals BEGIN
	INSERT INTO turn_cache_versions VALUES ('aliases',1)
	ON CONFLICT(key) DO UPDATE SET version=version+1;
END;
CREATE TRIGGER IF NOT EXISTS turn_cache_alias_delete AFTER DELETE ON credential_principals BEGIN
	INSERT INTO turn_cache_versions VALUES ('aliases',1)
	ON CONFLICT(key) DO UPDATE SET version=version+1;
END;`

const turnCacheSessions = 8
const turnCacheSessionBytes = 2 << 20

type turnPageVersion struct {
	ingest, movedFrom, projection, aliases int64
}

type cachedTurnSummaries struct {
	sessionID string
	version   turnPageVersion
	summaries []TurnSummary
}

type turnPageCache struct {
	mu      sync.Mutex
	entries []cachedTurnSummaries
}

func (s *Store) sessionTurnSummaries(ctx context.Context, sessionID string) ([]TurnSummary, error) {
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	// The version and rows must come from the same SQLite view. Projection
	// backfills and alias edits can change the page without touching records.
	var version turnPageVersion
	err = tx.QueryRowContext(ctx, `SELECT
		COALESCE((SELECT MAX(sequence) FROM archive_ingest_events WHERE session_id=?),0),
		COALESCE((SELECT MAX(sequence) FROM archive_ingest_events WHERE previous_session_id=?),0),
		COALESCE((SELECT version FROM turn_cache_versions WHERE key='session:' || ?),0),
		COALESCE((SELECT version FROM turn_cache_versions WHERE key='aliases'),0)`,
		sessionID, sessionID, sessionID).Scan(&version.ingest, &version.movedFrom, &version.projection, &version.aliases)
	if err != nil {
		return nil, err
	}
	if summaries := s.turnPages.get(sessionID, version); summaries != nil {
		return summaries, nil
	}
	groups, err := readSessionTurnGroups(ctx, tx, sessionID)
	if err != nil {
		return nil, err
	}
	summaries := make([]TurnSummary, len(groups))
	for i := range groups {
		summaries[i] = groups[i].summary
	}
	if len(summaries) > 0 && turnSummariesBytes(summaries) <= turnCacheSessionBytes {
		s.turnPages.put(cachedTurnSummaries{sessionID, version, summaries})
	}
	return summaries, nil
}

func (c *turnPageCache) get(sessionID string, version turnPageVersion) []TurnSummary {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, entry := range c.entries {
		if entry.sessionID == sessionID && entry.version == version {
			copy(c.entries[1:i+1], c.entries[:i])
			c.entries[0] = entry
			return entry.summaries
		}
	}
	return nil
}

func (c *turnPageCache) put(entry cachedTurnSummaries) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range c.entries {
		if c.entries[i].sessionID == entry.sessionID {
			copy(c.entries[1:i+1], c.entries[:i])
			c.entries[0] = entry
			return
		}
	}
	if len(c.entries) < turnCacheSessions {
		c.entries = append(c.entries, cachedTurnSummaries{})
	}
	copy(c.entries[1:], c.entries)
	c.entries[0] = entry
}

func turnSummariesBytes(summaries []TurnSummary) int {
	// Include slice and string headers as well as their contents in the budget.
	size := len(summaries) * 256
	for _, s := range summaries {
		size += len(s.TurnID) + len(s.SessionID) + len(s.UserText) + len(s.FinalText) +
			len(s.KeyID) + len(s.PrincipalID) + len(s.CredentialHash) + len(s.PrincipalAlias) + len(s.Model) + len(s.Outcome)
		for _, name := range s.ToolNames {
			size += 16 + len(name)
		}
	}
	return size
}
