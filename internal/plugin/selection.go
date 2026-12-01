package plugin

// Selected-credential resolution: Core persists one Qwen credential per
// connection, so discovery and execution must both read the credential and
// endpoint of the record CPA selected. Nothing here may substitute another
// credential, another endpoint, or a plan family inferred from a key prefix.

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"

	"cpa-credential-qwen/internal/config"
)

// authModelExtensions carries the additive model.for_auth fields this plugin
// understands. They are decoded from the raw request into a SEPARATE struct:
// encoding/json matches keys case-insensitively, and a dedicated struct keeps
// working when the SDK later adds its own Refresh field without a duplicate
// embedded field clash.
type authModelExtensions struct {
	// HostCallbackID binds host HTTP callbacks to the selected auth record.
	HostCallbackID string `json:"host_callback_id"`
	// Refresh marks an explicit host-driven refresh (never a passive GET).
	Refresh bool `json:"refresh"`
}

func decodeAuthModelExtensions(request []byte) authModelExtensions {
	var ext authModelExtensions
	if len(request) > 0 {
		_ = json.Unmarshal(request, &ext)
	}
	return ext
}

// selection is one resolved selected credential. Key is the secret and must
// never reach diagnostics; Digest is a non-secret identity used for cache
// keys.
type selection struct {
	AuthID  string
	Key     string
	BaseURL string
	Product config.Product
	Digest  [32]byte
}

func newSelection(authID, key, baseURL string, product config.Product) selection {
	sum := sha256.Sum256([]byte(key + "\x00" + baseURL))
	return selection{AuthID: authID, Key: key, BaseURL: baseURL, Product: product, Digest: sum}
}

// providerGlobalsAllowed reports whether provider-wide settings may supply
// defaults for a credential that omits its own. Only a legacy install (plugin
// api-keys configured, or an explicitly configured base-url) qualifies; a
// Core-owned install never inherits another credential's endpoint.
func providerGlobalsAllowed(cfg config.Config) bool {
	return len(cfg.APIKeys) > 0 || cfg.BaseURLConfigured
}

// credentialFields returns only the credential's own persisted values, from
// StorageJSON with host attributes as fallback. base_url survives host
// reloads in StorageJSON and auth.parse attributes.
func credentialFields(attributes map[string]string, storage []byte) (key, base string) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(storage, &fields) == nil {
		// Decode independently: an absent or undecodable field falls back
		// without discarding the other field's current persisted value.
		_ = json.Unmarshal(fields["api_key"], &key)
		_ = json.Unmarshal(fields["base_url"], &base)
	}
	key, base = strings.TrimSpace(key), strings.TrimSpace(base)
	attrKey, attrBase := strings.TrimSpace(attributes["api_key"]), strings.TrimSpace(attributes["base_url"])
	debugTrace("credential storage_attributes_conflict api_key=%t base_url=%t", key != "" && attrKey != "" && key != attrKey, base != "" && attrBase != "" && strings.TrimRight(base, "/") != strings.TrimRight(attrBase, "/"))
	if key == "" {
		key = attrKey
	}
	if base == "" {
		base = attrBase
	}
	return key, base
}

// declaredProduct reads the plan family the record declares, preferring the
// immutable attribute over host-managed metadata. An unknown value is an
// error: it must surface as unavailable instead of being treated as unset.
func declaredProduct(attributes map[string]string, metadata map[string]any) (config.Product, error) {
	raw := strings.TrimSpace(attributes["product"])
	if raw == "" {
		if value, ok := metadata["product"]; ok {
			if text, ok := value.(string); ok {
				raw = strings.TrimSpace(text)
			}
		}
	}
	if raw == "" {
		return config.ProductUnknown, nil
	}
	return config.ParseProduct(raw)
}

// resolveSelection validates the selected record's own credential and
// endpoint. Error text is fixed and key-free.
func resolveSelection(authID string, attributes map[string]string, metadata map[string]any, storage []byte, cfg config.Config) (selection, error) {
	key, base := credentialFields(attributes, storage)
	if key == "" {
		return selection{}, fmt.Errorf("selected auth has no api key")
	}
	if strings.ContainsAny(key, "\r\n\x00") {
		return selection{}, fmt.Errorf("selected auth has invalid api key")
	}
	if base == "" && providerGlobalsAllowed(cfg) {
		base = cfg.BaseURL
	}
	if base == "" {
		return selection{}, fmt.Errorf("selected auth has no endpoint")
	}
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if config.ValidateCredentialBaseURL(base) != nil || strings.Contains(base, key) {
		return selection{}, fmt.Errorf("selected auth has invalid endpoint")
	}
	product, err := declaredProduct(attributes, metadata)
	if err != nil {
		return selection{}, fmt.Errorf("selected auth declares an unsupported product")
	}
	return newSelection(authID, key, base, product), nil
}

// catalogEndpoint resolves the catalog address for a selection. An explicit
// product always wins and never crosses hosts; the operator's configured
// catalog applies only to the endpoint the operator configured; an official
// host may be classified without guessing. Anything ambiguous is unavailable.
func catalogEndpoint(sel selection, cfg config.Config) (string, error) {
	switch sel.Product {
	case config.ProductTokenPlan:
		// A selected Token Plan record is never redirected to the Coding Plan
		// catalog, whatever its key looks like.
		return sel.BaseURL + "/models", nil
	case config.ProductCodingPlan:
		if config.IsCodingPlanHost(sel.BaseURL) {
			return sel.BaseURL + "/models", nil
		}
		return "", fmt.Errorf("selected auth catalog unavailable: coding plan catalog has no compatible endpoint")
	}
	if providerGlobalsAllowed(cfg) && strings.TrimRight(cfg.BaseURL, "/") == sel.BaseURL && cfg.CatalogURL != "" {
		return cfg.CatalogURL, nil
	}
	switch config.InferProduct(sel.BaseURL) {
	case config.ProductTokenPlan, config.ProductCodingPlan:
		return sel.BaseURL + "/models", nil
	}
	return "", fmt.Errorf("selected auth catalog unavailable: product is not declared for this endpoint")
}

// hasSelectedCredential distinguishes per-auth discovery from the legacy
// anonymous provider-wide request.
func hasSelectedCredential(req pluginapi.AuthModelRequest) bool {
	return strings.TrimSpace(req.AuthID) != "" || len(req.StorageJSON) > 0 || len(req.Attributes) > 0
}

// selectedCatalogModeFor maps the additive refresh flag: Core sets it on
// initial discovery and on an explicit refresh, never on a read, so a plain
// read stays network-free.
func selectedCatalogModeFor(refresh bool) selectedCatalogMode {
	if refresh {
		return selectedCatalogRefresh
	}
	return selectedCatalogPassive
}
