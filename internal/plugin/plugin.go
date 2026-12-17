package plugin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"

	"cpa-credential-qwen/internal/catalog"
	"cpa-credential-qwen/internal/config"
	"cpa-credential-qwen/internal/errclass"
)

// ProviderID is the single provider key served by this plugin (FR-001).
const ProviderID = "qwen"

// pluginName / pluginVersion are reported in registration metadata.
const (
	pluginName = "cpa-credential-qwen"
	// pluginVersion is the maintained version of this repository.
	pluginVersion = generatedVersion
)

// githubRepoURL satisfies the host's validPlugin gate (host.go
// validPlugin rejects empty Metadata.GitHubRepository).
const githubRepoURL = "https://github.com/williamxhero/CPA-Qwen"

// registerRefreshTimeout bounds ONLY the synchronous initial/reconfigure
// refreshOnce so a slow catalog cannot block host startup/reconfigure for a
// full request-timeout (default 15m). On expiry registration proceeds per
// FR-002 empty/stale semantics; the ticker retries at refresh-interval with
// the full request-timeout.
const registerRefreshTimeout = 10 * time.Second

// Manager owns dispatcher state (config snapshot, catalog manager, refresh
// loop) and routes every RPC method. Safe for concurrent HandleCall use.
type Manager struct {
	bridge *HostBridge // immutable after NewManager

	// lifeMu serializes whole register/reconfigure/shutdown sequences so
	// their stop-wait-install steps cannot interleave into orphaned tickers.
	lifeMu sync.Mutex

	mu  sync.RWMutex
	cfg config.Config
	mgr *catalog.Manager
	// stop/done manage the one background refresh goroutine; both nil
	// when no loop is running.
	stop chan struct{}
	done chan struct{}

	// selMu guards selCats: memory-only catalogs for credentials Core
	// selected, keyed by host identity, credential digest, and address.
	// selGen invalidates attempts that started before a lifecycle swap.
	selMu   sync.Mutex
	selCats map[string]*selectedCatalogEntry
	selGen  uint64
}

// NewManager returns a dispatcher whose outbound traffic flows through bridge.
func NewManager(bridge *HostBridge) *Manager {
	return &Manager{bridge: bridge, selCats: make(map[string]*selectedCatalogEntry)}
}

// HandleCall dispatches one RPC method and returns envelope bytes. Handler
// failures travel inside the envelope; a recovered panic becomes a
// "plugin_error" envelope so the host process never dies with us.
func (m *Manager) HandleCall(method string, request []byte) (resp []byte, err error) {
	debugTrace("handle method_bytes=%d request_bytes=%d", len(method), len(request))
	defer func() {
		// Defensive: host-boundary panics are goroutine-contained (see
		// HostBridge.callWithTimeout); this guards future handler bugs.
		if r := recover(); r != nil {
			resp = ErrEnvelope("plugin_error", fmt.Sprintf("internal error handling %s", method))
			err = nil
		}
	}()
	switch method {
	case pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure:
		return m.handleLifecycle(request)
	case pluginabi.MethodModelStatic, pluginabi.MethodModelForAuth:
		return m.handleModels(method, request)
	case pluginabi.MethodPluginShutdown:
		return m.handleShutdown()
	case pluginabi.MethodExecutorExecute:
		return m.handleExecute(request)
	case pluginabi.MethodExecutorExecuteStream:
		return m.handleExecuteStream(request)
	case pluginabi.MethodAuthIdentifier:
		return okEnvelope(map[string]string{"identifier": ProviderID}), nil
	case pluginabi.MethodAuthParse:
		var req pluginapi.AuthParseRequest
		if json.Unmarshal(request, &req) != nil {
			return ErrEnvelope("invalid_request", "malformed auth parse request body"), nil
		}
		m.mu.RLock()
		cfg := m.cfg
		m.mu.RUnlock()
		resp, err := (authProvider{cfg: cfg}).ParseAuth(context.Background(), req)
		if err != nil {
			return ErrEnvelope("auth_failure", err.Error()), nil
		}
		debugTrace("auth parse response provider_match=%t id_present=%t attr_api_key_present=%t storage_json_bytes=%d", resp.Auth.Provider == ProviderID, resp.Auth.ID != "", strings.TrimSpace(resp.Auth.Attributes["api_key"]) != "", len(resp.Auth.StorageJSON))
		return okEnvelope(resp), nil
	case pluginabi.MethodAuthLoginStart:
		var req struct {
			pluginapi.AuthLoginStartRequest
		}
		if json.Unmarshal(request, &req) != nil {
			return ErrEnvelope("invalid_request", "malformed auth login request body"), nil
		}
		resp, err := (authProvider{}).StartLogin(context.Background(), req.AuthLoginStartRequest)
		if err != nil {
			return ErrEnvelope("auth_failure", err.Error()), nil
		}
		return okEnvelope(resp), nil
	case pluginabi.MethodAuthLoginPoll:
		var req struct{ pluginapi.AuthLoginPollRequest }
		if json.Unmarshal(request, &req) != nil {
			return ErrEnvelope("invalid_request", "malformed auth poll request body"), nil
		}
		_, err := (authProvider{}).PollLogin(context.Background(), req.AuthLoginPollRequest)
		return ErrEnvelope("unsupported", err.Error()), nil
	case pluginabi.MethodAuthRefresh:
		var req struct{ pluginapi.AuthRefreshRequest }
		if json.Unmarshal(request, &req) != nil {
			return ErrEnvelope("invalid_request", "malformed auth refresh request body"), nil
		}
		m.mu.RLock()
		cfg := m.cfg
		m.mu.RUnlock()
		resp, err := (authProvider{cfg: cfg}).RefreshAuth(context.Background(), req.AuthRefreshRequest)
		if err != nil {
			return ErrEnvelope("auth_failure", err.Error()), nil
		}
		return okEnvelope(resp), nil
	case pluginabi.MethodManagementRegister:
		return m.registerManagement(request)
	case pluginabi.MethodManagementHandle:
		return m.handleManagement(request)
	case pluginabi.MethodQuotaIdentifier:
		return okEnvelope(map[string]string{"identifier": ProviderID}), nil
	case pluginabi.MethodQuotaDescribe:
		m.mu.RLock()
		name := m.cfg.DisplayName
		m.mu.RUnlock()
		if name == "" {
			name = config.DefaultDisplayName
		}
		return okEnvelope(struct {
			pluginapi.QuotaDescribeResponse
			ScopedInferenceHTTP bool `json:"inference_scoped_http"`
		}{pluginapi.QuotaDescribeResponse{SupportedProviders: []string{ProviderID}, DisplayName: name}, true}), nil
	case pluginabi.MethodQuotaFetch:
		var req pluginapi.QuotaFetchRequest
		if json.Unmarshal(request, &req) != nil {
			return ErrEnvelope("invalid_request", "malformed quota request"), nil
		}
		result, err := m.FetchQuota(context.Background(), req)
		if err != nil {
			return ErrEnvelope("quota_failure", err.Error()), nil
		}
		return okEnvelope(result), nil
	case pluginabi.MethodQuotaReset:
		return ErrEnvelope("unsupported", "Qwen does not support quota resets"), nil
	case pluginabi.MethodExecutorIdentifier:
		return okEnvelope(map[string]string{"identifier": ProviderID}), nil
	case pluginabi.MethodExecutorCountTokens:
		return classEnvelope(&errclass.Error{
			Class:   errclass.ClassUnsupported,
			Message: "executor.count_tokens has no Qwen equivalent",
		}), nil
	case pluginabi.MethodExecutorHTTPRequest:
		return classEnvelope(&errclass.Error{
			Class:   errclass.ClassUnsupported,
			Message: fmt.Sprintf("%s endpoint is not supported by qwen", pluginabi.MethodExecutorHTTPRequest),
		}), nil
	default:
		return ErrEnvelope("unknown_method", "unknown method: "+method), nil
	}
}

// lifecycleRequest mirrors rpcLifecycleRequest: config_yaml is base64.
// The request's schema_version is decoded-and-ignored; registration echoes
// pluginabi.SchemaVersion.
type lifecycleRequest struct {
	ConfigYAML []byte `json:"config_yaml"`
}

type capabilities struct {
	ModelProvider         bool                         `json:"model_provider"`
	AuthProvider          bool                         `json:"auth_provider"`
	Executor              bool                         `json:"executor"`
	ExecutorModelScope    pluginapi.ExecutorModelScope `json:"executor_model_scope,omitempty"`
	ExecutorInputFormats  []string                     `json:"executor_input_formats,omitempty"`
	ExecutorOutputFormats []string                     `json:"executor_output_formats,omitempty"`
	QuotaProvider         bool                         `json:"quota_provider"`
	ManagementAPI         bool                         `json:"management_api"`
	SelectedModelRefresh  bool                         `json:"selected_model_refresh"`
}

type registrationResult struct {
	SchemaVersion uint32             `json:"schema_version"`
	Metadata      pluginapi.Metadata `json:"metadata"`
	Capabilities  capabilities       `json:"capabilities"`
}

func pluginConfigFields() []pluginapi.ConfigField {
	return []pluginapi.ConfigField{
		{Name: "api-keys", Type: pluginapi.ConfigFieldTypeArray, Description: "Qwen API keys; value supports ${ENV_VAR}, optional name supplies the label."},
		{Name: "base-url", Type: pluginapi.ConfigFieldTypeString, Description: "OpenAI-compatible upstream; defaults to Qwen Cloud Token Plan China for new connections. Inline api-keys retain the legacy Bailian default."},
		{Name: "model-prefix", Type: pluginapi.ConfigFieldTypeObject, Description: "enabled and value; defaults false and qwen."},
		{Name: "catalog", Type: pluginapi.ConfigFieldTypeObject, Description: "refresh-interval (30m), stale-while-unavailable (true)."},
		{Name: "protocols", Type: pluginapi.ConfigFieldTypeObject, Description: "Client chat-completions/messages switches; upstream is always chat completions."},
		{Name: "aggregate-chat-models", Type: pluginapi.ConfigFieldTypeArray, Description: "Legacy restriction on Core internal streaming. Omit for automatic selection, list upstream model IDs to restrict it, or use [] to disable."},
		{Name: "request-timeout", Type: pluginapi.ConfigFieldTypeString, Description: "Inference idle window and control-plane HTTP timeout (default: 5m)."},
		{Name: "max-response-bytes", Type: pluginapi.ConfigFieldTypeInteger, Description: "Response and stream byte budget; default 67108864."},
		{Name: "allow-http", Type: pluginapi.ConfigFieldTypeBoolean, Description: "Allow HTTP only for local mock testing."},
		{Name: "quota-source", Type: pluginapi.ConfigFieldTypeString, Description: "manager for account quota via the official qianwen CLI (default); command for a legacy Bailian quota integration."},
		{Name: "command", Type: pluginapi.ConfigFieldTypeString, Description: "Required in command mode; the executable is started directly without a shell."},
		{Name: "command-args", Type: pluginapi.ConfigFieldTypeArray, Description: "Argument slice; default [--json]."},
		{Name: "command-timeout", Type: pluginapi.ConfigFieldTypeString, Description: "Hard command deadline; default 90s."},
		{Name: "quota-resource-bindings", Type: pluginapi.ConfigFieldTypeArray, Description: "Explicit CPA resource target bindings enrolled for this Coding Plan CLI/cache source; each entry requires resource-id, identity-version, credential-version, config-version and membership-version."},
		{Name: "display-name", Type: pluginapi.ConfigFieldTypeString, Description: "Quota group display name."},
	}
}

func registrationEnvelope() []byte {
	formats := []string{"openai", "claude", "openai.chat_completions", "anthropic.messages"}
	return okEnvelope(registrationResult{
		SchemaVersion: pluginabi.SchemaVersion,
		Metadata: pluginapi.Metadata{
			Name:             "QWen Plan API Key",
			Logo:             "/v0/resource/plugins/" + pluginName + "/logo.svg",
			Version:          pluginVersion,
			Author:           pluginName,
			GitHubRepository: githubRepoURL,
			ConfigFields:     pluginConfigFields(),
		},
		Capabilities: capabilities{
			ModelProvider:         true,
			AuthProvider:          true,
			Executor:              true,
			ExecutorModelScope:    pluginapi.ExecutorModelScopeOAuth,
			ExecutorInputFormats:  formats,
			ExecutorOutputFormats: formats,
			QuotaProvider:         true,
			ManagementAPI:         true,
			SelectedModelRefresh:  true,
		},
	})
}

// handleLifecycle implements plugin.register / plugin.reconfigure: load
// config, refresh the catalog once, publish state, restart the refresh
// loop. Registration succeeds even when the initial refresh fails (FR-002).
func (m *Manager) handleLifecycle(request []byte) ([]byte, error) {
	var req lifecycleRequest
	if err := json.Unmarshal(request, &req); err != nil {
		return ErrEnvelope("invalid_request", "malformed lifecycle request body"), nil
	}
	cfg, err := config.Load(req.ConfigYAML)
	if err != nil {
		debugTrace("lifecycle config_error_present=%t", err != nil)
		return ErrEnvelope("invalid_config", err.Error()), nil
	}
	m.lifeMu.Lock()
	defer m.lifeMu.Unlock()
	debugTrace("lifecycle config_loaded key_count=%d prefix_enabled=%t prefix_present=%t", len(cfg.APIKeys), cfg.ModelPrefix.Enabled, cfg.ModelPrefix.Value != "")
	ctx, cancel := context.WithTimeout(context.Background(), registerRefreshTimeout)
	defer cancel()
	// Core-owned credentials: there is nothing to materialise and no
	// provider-wide catalog to fetch. Selected catalogs refresh on demand.
	if len(cfg.APIKeys) > 0 {
		if err := m.materializeAuthRecords(ctx, cfg); err != nil {
			return ErrEnvelope("auth_materialization_failed", err.Error()), nil
		}
	}
	// A nil *HostBridge must not enter the interface as a typed nil, or
	// catalog's nil-client guard never fires and Refresh panics inside Do.
	var client catalog.HostClient
	if m.bridge != nil {
		client = m.bridge
	}
	mgr := catalog.New(cfg, client)
	var refreshErr error
	if len(cfg.APIKeys) > 0 {
		refreshErr = refreshOnce(context.Background(), mgr, m.bridge, registerRefreshTimeout, cfg)
	}
	debugTrace("lifecycle refresh_complete model_count=%d refresh_error=%t", len(mgr.Models()), refreshErr != nil)

	// Retire any running loop and wait for its exit outside m.mu: a mid-refresh
	// tick must never stall readers holding RLock (F4). lifeMu keeps the
	// stop-wait-install sequence atomic against other lifecycles.
	if oldDone := m.closeStop(); oldDone != nil {
		<-oldDone
	}

	m.mu.Lock()
	m.cfg = cfg
	// FR-002 stale-while-unavailable: a failed refresh must neither wipe a
	// non-empty previous snapshot nor keep the OLD manager, whose stored cfg
	// would pin the old base-url/catalog-url/protocols/prefix so ticks
	// fetched the old URL with the new config's keys forever (F5). The NEW
	// manager is adopted unconditionally; when a previous snapshot exists
	// AND the NEW config keeps stale-while-unavailable enabled, it is
	// seeded into the new one, so serving is unchanged until the next
	// successful tick refreshes against the NEW config. Under fail-closed
	// (stale-while-unavailable:false) no seed happens — same as the ticker
	// failure path — so a reconfigure during an outage serves nothing until
	// a refresh succeeds, honoring the operator's policy on BOTH paths.
	if refreshErr != nil && cfg.Catalog.StaleWhileUnavailable && m.mgr != nil && len(m.mgr.Models()) > 0 {
		mgr.SeedFrom(m.mgr)
	}
	m.mgr = mgr
	var stop, done chan struct{}
	if len(cfg.APIKeys) > 0 {
		stop, done = make(chan struct{}), make(chan struct{})
		m.stop, m.done = stop, done
	}
	interval := cfg.Catalog.RefreshInterval
	m.mu.Unlock()

	// Every lifecycle swap invalidates per-selection snapshots and bumps the
	// generation, so a refresh that was already in flight cannot reinsert
	// state derived from the previous configuration.
	m.resetSelectedCatalogs()
	if stop == nil {
		// No provider-wide credential exists, so there is nothing to poll.
		return registrationEnvelope(), nil
	}
	m.startRefreshLoop(cfg, mgr, interval, stop, done)
	return registrationEnvelope(), nil
}

// materializeAuthRecords makes CPA-visible auth files idempotently. Existing
// records are discovered through CPA so their host-managed metadata is never
// overwritten. The full key digest is non-secret and independent of config
// ordering. The host ABI has no delete/disable callback, so removed keys remain
// stale records and are not claimed as removed.
func (m *Manager) materializeAuthRecords(ctx context.Context, cfg config.Config) error {
	if m.bridge == nil {
		return nil
	}
	entries, err := m.bridge.AuthList(ctx)
	if err != nil {
		return fmt.Errorf("list existing auth records: %s", redactSecrets(err.Error(), cfg, ""))
	}
	existing := make(map[string]struct{}, len(entries)*2)
	for _, entry := range entries {
		// Before the auth manager is ready, v8 lists disk files without IDs.
		// Recover identity from those host-reported paths to avoid duplicates
		// when a credential has a readable filename.
		if (entry.Provider == ProviderID || entry.Type == ProviderID) && !strings.HasPrefix(entry.ID, "qwen-key-") {
			// Records the host reports as plugin-managed may carry a path relative to its
			// own working directory. Resolve it, and never abort registration because one
			// record cannot be read: identity is still recoverable from the reported name.
			path := strings.TrimSpace(entry.Path)
			if path != "" && !filepath.IsAbs(path) {
				if abs, err := filepath.Abs(path); err == nil {
					path = abs
				}
			}
			if raw, err := os.ReadFile(path); err == nil {
				var record struct {
					APIKey string `json:"api_key"`
				}
				if json.Unmarshal(raw, &record) == nil && record.APIKey != "" {
					digest := sha256.Sum256([]byte(record.APIKey))
					existing["qwen-key-"+hex.EncodeToString(digest[:])] = struct{}{}
				}
			}
		}
		if name := strings.TrimSpace(entry.Name); name != "" {
			existing[name] = struct{}{}
		}
		if id := strings.TrimSpace(entry.ID); id != "" {
			existing[id] = struct{}{}
		}
	}
	for i, key := range cfg.APIKeys {
		digest := sha256.Sum256([]byte(key.Value))
		hash := hex.EncodeToString(digest[:])
		id := "qwen-key-" + hash
		name := id + ".json"
		if _, ok := existing[id]; ok {
			continue
		}
		if _, ok := existing[name]; ok {
			continue
		}
		// Filenames remain stable across labels and config ordering. base_url is
		// persisted so the record is self-describing: a management client that
		// reads the file, saves the form and re-reads it must see the same value.
		credentialKey := key.Value
		record, err := json.Marshal(struct {
			Type    string `json:"type"`
			ID      string `json:"id"`
			Label   string `json:"label"`
			APIKey  string `json:"api_key"`
			BaseURL string `json:"base_url,omitempty"`
		}{
			Type: "qwen", ID: id, Label: accountLabel(cfg, credentialKey, "", i), APIKey: credentialKey,
			BaseURL: cfg.BaseURL,
		})
		if err != nil {
			return fmt.Errorf("build auth record")
		}
		if err := m.bridge.AuthSave(ctx, pluginapi.HostAuthSaveRequest{
			Name: name, JSON: record,
		}); err != nil {
			return err
		}
		existing[id] = struct{}{}
		existing[name] = struct{}{}
		debugTrace("auth materialized id_present=%t file_present=%t", id != "", name != "")
	}
	return nil
}

// handleModels implements model.static / model.for_auth (FR-003). model.static
// and the legacy anonymous model.for_auth request keep serving the provider
// snapshot; a request carrying a selected credential serves that credential's
// own catalog and never another one's.
func (m *Manager) handleModels(method string, request []byte) ([]byte, error) {
	m.mu.RLock()
	cfg, mgr := m.cfg, m.mgr
	m.mu.RUnlock()
	if method != pluginabi.MethodModelForAuth {
		return okEnvelope(modelResponse(mgr)), nil
	}
	var req pluginapi.AuthModelRequest
	if len(request) > 0 {
		if err := json.Unmarshal(request, &req); err != nil {
			return ErrEnvelope("invalid_request", "malformed model request body"), nil
		}
	}
	if !hasSelectedCredential(req) {
		return okEnvelope(modelResponse(mgr)), nil
	}
	ext := decodeAuthModelExtensions(request)
	sel, err := resolveSelection(req.AuthID, req.Attributes, req.Metadata, req.StorageJSON, cfg)
	if err != nil {
		m.logSelectedModelFailure("selected auth catalog unavailable", err)
		return ErrEnvelope("unavailable", err.Error()), nil
	}
	endpoint, err := catalogEndpoint(sel, cfg)
	if err != nil {
		m.logSelectedModelFailure("selected auth catalog unavailable", err)
		return ErrEnvelope("unavailable", err.Error()), nil
	}
	cat, refreshErr := m.selectedCatalog(context.Background(), sel, endpoint, ext.HostCallbackID, selectedCatalogModeFor(ext), cfg)
	if refreshErr != nil {
		// Classified category text from the catalog package: no key, no URL.
		m.logSelectedModelFailure("selected auth catalog unavailable", refreshErr)
		// A successful answer is the credential's whole model set: never
		// acknowledge a fetch we could not complete, and never publish an empty
		// catalog in place of the last good snapshot. An honest empty upstream
		// answer still takes the success path above.
		message := "selected auth catalog unavailable"
		if ext.Refresh {
			message = "selected auth catalog refresh failed"
		}
		return ErrEnvelope("unavailable", message), nil
	}
	debugTrace("model for_auth selected_present=%t refresh=%t ensure=%t models=%d", true, ext.Refresh, ext.Ensure, len(modelResponse(cat).Models))
	return okEnvelope(modelResponse(cat)), nil
}

// modelResponse maps a snapshot to the wire shape; a nil snapshot is an
// explicit empty set, never a substitute.
func modelResponse(mgr *catalog.Manager) pluginapi.ModelResponse {
	models := make([]pluginapi.ModelInfo, 0)
	if mgr != nil {
		for _, rec := range mgr.Models() {
			models = append(models, pluginapi.ModelInfo{
				ID:                        rec.PublicID,
				Object:                    "model",
				OwnedBy:                   ProviderID,
				DisplayName:               rec.DisplayName,
				ContextLength:             rec.ContextLimit,
				MaxCompletionTokens:       rec.OutputLimit,
				SupportedInputModalities:  rec.InputModes,
				SupportedOutputModalities: rec.OutputModes,
				Thinking:                  rec.Thinking,
			})
		}
	}
	return pluginapi.ModelResponse{Provider: ProviderID, Models: models}
}

// logSelectedModelFailure records a redacted diagnostic: the record identity is
// reduced to a presence flag and the error is the plugin's own category text.
func (m *Manager) logSelectedModelFailure(message string, err error) {
	if m.bridge == nil {
		return
	}
	_ = m.bridge.Log("warn", message, map[string]any{"error": err.Error()})
}

// shutdownDrainTimeout bounds how long handleShutdown waits for orphaned
// host-callback goroutines (timed-out callbacks and their abandon/drain
// cleanup) to finish before returning. Package var so tests can shrink it.
var shutdownDrainTimeout = 15 * time.Second

// handleShutdown stops the refresh loop, drains orphaned host callbacks,
// and clears state. The drain matters on Unix: the SDK loader frees host_api
// and dlclose's the plugin immediately after this export returns
// (loader_unix.go), so a goroutine still calling into the host would crash
// the process — see COMPATIBILITY.md limitations.
func (m *Manager) handleShutdown() ([]byte, error) {
	m.lifeMu.Lock()
	defer m.lifeMu.Unlock()
	oldDone := m.closeStop()
	if oldDone != nil {
		<-oldDone
	}
	if m.bridge != nil && !m.bridge.WaitForInFlight(shutdownDrainTimeout) {
		// Non-Windows unload during this residual window can crash the
		// host; the warn makes the stall visible without blocking forever.
		_ = m.bridge.Log("warn", "shutdown proceeding with host callbacks still in flight", nil)
	}
	m.mu.Lock()
	m.cfg, m.mgr = config.Config{}, nil
	m.mu.Unlock()
	m.resetSelectedCatalogs()
	return okEnvelope(struct{}{}), nil
}

// startRefreshLoop spawns the single background ticker goroutine over the
// caller-supplied stop/done pair (already stored under m.mu) and the served
// catalog manager. The loop captures its own cfg/mgr/bridge snapshot so
// it never contends on m.mu; reconfigure swaps state and restarts the loop.
func (m *Manager) startRefreshLoop(cfg config.Config, mgr *catalog.Manager, interval time.Duration, stop, done chan struct{}) {
	// F4: tick refresh contexts derive from stopCtx so close(stop) aborts
	// an in-flight Refresh immediately instead of leaving lifeMu held until
	// the old config's request-timeout expires. The watcher goroutine is
	// required because the loop body blocks inside refreshOnce while a tick
	// runs and cannot select on stop itself.
	stopCtx, cancel := context.WithCancel(context.Background())
	go func() {
		<-stop
		cancel()
	}()
	go func() {
		ticker := time.NewTicker(interval)
		defer close(done)
		defer ticker.Stop()
		defer cancel()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				func() {
					defer func() {
						// CGO bridge calls can panic; a tick must never
						// take the host process down.
						if r := recover(); r != nil && m.bridge != nil {
							_ = m.bridge.Log("error", "catalog refresh panicked", nil)
						}
					}()
					refreshOnce(stopCtx, mgr, m.bridge, cfg.RequestTimeout, cfg)
				}()
			}
		}
	}()
}

// closeStop signals a running loop to exit and clears the stop/done pair.
// It returns the loop's done channel — nil when no loop was running — and
// the CALLER waits on it after this returns, never while holding m.mu (F4).
func (m *Manager) closeStop() chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stop == nil {
		return nil
	}
	done := m.done
	close(m.stop)
	m.stop, m.done = nil, nil
	return done
}

// refreshOnce runs one bounded catalog refresh. Catalog refresh is not a client
// request, so the fallback uses the first configured key only and has no client
// selection, rotation, cooldown, or retry state. parent bounds-and-cancels
// the attempt: the lifecycle path passes context.Background() plus
// registerRefreshTimeout; ticker ticks pass the loop's stop-derived context
// plus the full request-timeout, so close(stop) aborts an in-flight tick
// (F4). On failure it logs a warn via host.log — error text is a redacted
// category label from the catalog package, never key material (FR-011).
func refreshOnce(parent context.Context, mgr *catalog.Manager, bridge *HostBridge, timeout time.Duration, cfg config.Config) error {
	// Fallback: configured materialization input is catalog-only; CPA client
	// authentication remains owned by its AuthProvider and CPA. With no
	// configured key there is no provider-wide catalog to refresh.
	if len(cfg.APIKeys) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	err := mgr.Refresh(ctx, cfg.APIKeys[0].Value)
	if err != nil {
		if bridge != nil {
			_ = bridge.Log("warn", "catalog refresh failed", map[string]any{"error": err.Error()})
		}
		return err
	}
	// FR-010: surface normalization diagnostics with the post-refresh log.
	warnings := mgr.Warnings()
	if uns := mgr.Unsupported(); bridge != nil && len(uns) > 0 {
		parts := make([]string, len(uns))
		for i, u := range uns {
			parts[i] = fmt.Sprintf("%q: %s", u.UpstreamID, u.Reason)
		}
		fields := map[string]any{"models": strings.Join(parts, ", ")}
		if len(warnings) > 0 {
			fields["warnings"] = strings.Join(warnings, "; ")
		}
		_ = bridge.Log("warn", "unsupported models excluded from routable catalog", fields)
	} else if bridge != nil && len(warnings) > 0 {
		_ = bridge.Log("warn", "catalog normalization warnings",
			map[string]any{"warnings": strings.Join(warnings, "; ")})
	}
	return nil
}

func okEnvelope(result any) []byte {
	raw, _ := json.Marshal(result)
	out, _ := json.Marshal(pluginabi.Envelope{OK: true, Result: raw})
	return out
}

func ErrEnvelope(code, message string) []byte {
	out, _ := json.Marshal(pluginabi.Envelope{OK: false, Error: &pluginabi.Error{Code: code, Message: errclass.Redact(message)}})
	return out
}
