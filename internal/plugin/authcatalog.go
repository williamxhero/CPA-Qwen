package plugin

// Memory-only catalogs for credentials Core selected. Discovery for a
// selection must use that selection's own credential, endpoint, and an
// auth-bound host callback; nothing here writes to disk, and a snapshot is
// never shared between two selections.

import (
	"context"
	"encoding/hex"
	"fmt"
	"time"

	"cpa-credential-qwen/internal/catalog"
	"cpa-credential-qwen/internal/config"
)

// selectedCatalogLimit bounds how many selected snapshots stay in memory.
// Eviction only costs a bounded refetch: model.for_auth with the explicit
// refresh flag, or an execution-time ensure, rebuilds the same selection's
// snapshot from the same credential and endpoint. It never falls back to
// another credential's models.
const selectedCatalogLimit = 16

// Bounds for one selected discovery attempt. Package vars so tests can shrink
// them; both keep a failing credential from retrying on every read.
var (
	selectedCatalogTimeout = 10 * time.Second
	selectedCatalogBackoff = 30 * time.Second
)

// selectedCatalogMode decides whether a lookup may reach the network.
type selectedCatalogMode int

const (
	// selectedCatalogPassive serves memory only. An ordinary model.for_auth
	// read (a host GET) must never issue catalog traffic: Core polls reads,
	// and a cold read reports unavailability instead of fetching.
	selectedCatalogPassive selectedCatalogMode = iota
	// selectedCatalogEnsure fetches only when the snapshot is cold, stale, or
	// past its failure backoff. Execution uses it so a still-registered
	// selection stays routable after eviction, always with its own credential
	// and endpoint.
	selectedCatalogEnsure
	// selectedCatalogRefresh is the additive explicit-refresh path Core uses
	// for initial discovery and operator refresh; it always attempts exactly
	// one fetch.
	selectedCatalogRefresh
)

type selectedCatalogEntry struct {
	mgr      *catalog.Manager
	fetched  time.Time
	failedAt time.Time
	lastUsed time.Time
}

// selectedCatalogKey identifies a snapshot without holding the credential:
// host identity, credential digest, and catalog address. A changed credential
// or address therefore never reuses another selection's models.
func selectedCatalogKey(authID string, digest [32]byte, endpoint string) string {
	return authID + "|" + hex.EncodeToString(digest[:]) + "|" + endpoint
}

// selectedCatalog serves the snapshot for sel according to mode. A failed
// fetch keeps any previous snapshot serving and returns the classified error
// so callers can log a category, never the credential.
func (m *Manager) selectedCatalog(ctx context.Context, sel selection, endpoint, callbackID string, mode selectedCatalogMode, cfg config.Config) (*catalog.Manager, error) {
	key := selectedCatalogKey(sel.AuthID, sel.Digest, endpoint)
	now := time.Now()

	m.selMu.Lock()
	entry := m.selCats[key]
	if entry != nil {
		entry.lastUsed = now
	}
	usable := entry != nil && entry.mgr != nil
	fresh := usable && !entry.fetched.IsZero() && now.Sub(entry.fetched) < cfg.Catalog.RefreshInterval
	// A recent failure suppresses retries for ordinary reads and execution;
	// only an explicit refresh is allowed past the backoff.
	backoff := entry == nil || entry.failedAt.IsZero() || now.Sub(entry.failedAt) >= selectedCatalogBackoff
	epoch := m.selGen
	if mode == selectedCatalogPassive {
		var mgr *catalog.Manager
		if usable {
			mgr = entry.mgr
		}
		// A failed attempt that never published a snapshot is unavailable, not
		// an honest empty catalog: acknowledging it would clear publication.
		unavailable := entry != nil && !entry.failedAt.IsZero() && entry.fetched.IsZero()
		m.selMu.Unlock()
		if unavailable {
			return mgr, fmt.Errorf("selected auth catalog unavailable")
		}
		return mgr, nil
	}
	if mode == selectedCatalogEnsure && usable && (fresh || !backoff) {
		mgr := entry.mgr
		m.selMu.Unlock()
		return mgr, nil
	}
	m.selMu.Unlock()

	// Discovery runs under the record's own credential with a bounded
	// deadline, through the callback bound to that auth record.
	authCfg := cfg
	authCfg.BaseURL = sel.BaseURL
	authCfg.CatalogURL = endpoint
	authCfg.APIKeys = nil
	var client catalog.HostClient
	if m.bridge != nil {
		client = m.bridge
	}
	attemptMgr := catalog.New(authCfg, client)
	attemptCtx, cancel := context.WithTimeout(context.WithValue(ctx, inferenceCallbackContextKey{}, callbackID), selectedCatalogTimeout)
	defer cancel()
	err := attemptMgr.Refresh(attemptCtx, sel.Key)

	m.selMu.Lock()
	defer m.selMu.Unlock()
	if m.selGen != epoch {
		// A reconfigure or shutdown superseded this attempt: answer this call
		// only, never reinsert state derived from the old configuration.
		if err != nil {
			return nil, err
		}
		return attemptMgr, nil
	}
	if entry == nil {
		m.evictSelectedLocked()
		entry = &selectedCatalogEntry{}
		m.selCats[key] = entry
	}
	entry.lastUsed = now
	if err != nil {
		entry.failedAt = now
		if entry.mgr == nil {
			// An empty snapshot: callers publish "unavailable", never a
			// substitution from another credential.
			entry.mgr = attemptMgr
		}
		return entry.mgr, err
	}
	entry.mgr, entry.fetched, entry.failedAt = attemptMgr, now, time.Time{}
	return attemptMgr, nil
}

// peekSelectedCatalog returns the cached snapshot for a selection without any
// network access: execution tries memory before deciding to fetch.
func (m *Manager) peekSelectedCatalog(sel selection, endpoint string) *catalog.Manager {
	key := selectedCatalogKey(sel.AuthID, sel.Digest, endpoint)
	m.selMu.Lock()
	defer m.selMu.Unlock()
	entry := m.selCats[key]
	if entry == nil || entry.mgr == nil {
		return nil
	}
	entry.lastUsed = time.Now()
	return entry.mgr
}

// evictSelectedLocked drops the least recently used snapshot.
func (m *Manager) evictSelectedLocked() {
	for len(m.selCats) >= selectedCatalogLimit {
		oldestKey := ""
		var oldest time.Time
		for key, entry := range m.selCats {
			if oldestKey == "" || entry.lastUsed.Before(oldest) {
				oldestKey, oldest = key, entry.lastUsed
			}
		}
		if oldestKey == "" {
			return
		}
		delete(m.selCats, oldestKey)
	}
}

// resetSelectedCatalogs drops every per-selection snapshot and advances the
// generation so an in-flight attempt cannot reinsert stale state.
func (m *Manager) resetSelectedCatalogs() {
	m.selMu.Lock()
	m.selCats = make(map[string]*selectedCatalogEntry)
	m.selGen++
	m.selMu.Unlock()
}
