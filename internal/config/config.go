// Package config loads Qwen configuration. Parsing and validation idioms are
// adapted from the MIT cpa-credential-opencode project (see NOTICE.md).
package config

import (
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	DefaultBaseURL          = "https://token-plan.maas.qianwenaiapi.com/compatible-mode/v1"
	LegacyBailianBaseURL    = "https://token-plan.cn-beijing.maas.aliyuncs.com/compatible-mode/v1"
	DefaultModelPrefix      = "qwen"
	DefaultRefreshInterval  = 30 * time.Minute
	DefaultRequestTimeout   = 5 * time.Minute
	DefaultCommandTimeout   = 90 * time.Second
	DefaultMaxResponseBytes = int64(67108864)
	DefaultDisplayName      = "千问 Token Plan 额度"
	CommandDisplayName      = "阿里云百炼额度（CLI）"
	QuotaSourceManager      = "manager"
	QuotaSourceCommand      = "command"
)

type ModelPrefix struct {
	Enabled bool
	Value   string
}
type APIKey struct {
	Name  string
	Value string
}
type Catalog struct {
	RefreshInterval       time.Duration
	StaleWhileUnavailable bool
}

// Protocol switches govern accepted client formats, not upstream routing.
type Protocols struct {
	ChatCompletions bool
	Messages        bool
}
type Config struct {
	AggregateChatModels []string
	BaseURL             string
	// BaseURLConfigured reports whether the operator set base-url explicitly.
	// Only an explicit value (or configured api-keys) may supply a
	// provider-level endpoint default for a credential that omits its own.
	BaseURLConfigured bool
	CatalogURL        string
	ModelPrefix       ModelPrefix
	APIKeys           []APIKey
	Catalog           Catalog
	Protocols         Protocols
	AllowHTTP         bool
	RequestTimeout    time.Duration
	MaxResponseBytes  int64
	QuotaSource       string
	Command           string
	CommandArgs       []string
	CommandTimeout    time.Duration
	DisplayName       string

	// apiKeysExplicitlyEmpty records an operator-declared empty api-keys
	// list, which stays invalid while an omitted field means host-owned
	// credentials.
	apiKeysExplicitlyEmpty bool
}

type rawConfig struct {
	AggregateChatModels []string `yaml:"aggregate-chat-models"`
	BaseURL             *string  `yaml:"base-url"`
	ModelPrefix         struct {
		Enabled *bool   `yaml:"enabled"`
		Value   *string `yaml:"value"`
	} `yaml:"model-prefix"`
	APIKeys []struct {
		Name  string `yaml:"name"`
		Value string `yaml:"value"`
	} `yaml:"api-keys"`
	Catalog struct {
		RefreshInterval       *string `yaml:"refresh-interval"`
		StaleWhileUnavailable *bool   `yaml:"stale-while-unavailable"`
	} `yaml:"catalog"`
	Protocols struct {
		ChatCompletions *bool `yaml:"chat-completions"`
		Messages        *bool `yaml:"messages"`
	} `yaml:"protocols"`
	AllowHTTP        bool      `yaml:"allow-http"`
	RequestTimeout   *string   `yaml:"request-timeout"`
	MaxResponseBytes *int64    `yaml:"max-response-bytes"`
	QuotaSource      *string   `yaml:"quota-source"`
	Command          string    `yaml:"command"`
	CommandArgs      *[]string `yaml:"command-args"`
	CommandTimeout   *string   `yaml:"command-timeout"`
	DisplayName      *string   `yaml:"display-name"`
}

func Load(body []byte) (Config, error) {
	var raw rawConfig
	if err := yaml.Unmarshal(body, &raw); err != nil {
		if n := regexp.MustCompile(`line (\d+)`).FindStringSubmatch(err.Error()); n != nil {
			return Config{}, fmt.Errorf("decode config: invalid YAML structure near line %s", n[1])
		}
		return Config{}, fmt.Errorf("decode config: invalid YAML structure")
	}
	refresh, err := parseDuration("catalog.refresh-interval", raw.Catalog.RefreshInterval, DefaultRefreshInterval)
	if err != nil {
		return Config{}, err
	}
	timeout, err := parseDuration("request-timeout", raw.RequestTimeout, DefaultRequestTimeout)
	if err != nil {
		return Config{}, err
	}
	commandTimeout, err := parseDuration("command-timeout", raw.CommandTimeout, DefaultCommandTimeout)
	if err != nil {
		return Config{}, err
	}
	baseURL := DefaultBaseURL
	if len(raw.APIKeys) > 0 {
		// Previously configured inline keys have no per-key endpoint in YAML.
		// Keep their historical upstream unless the operator specifies one.
		baseURL = LegacyBailianBaseURL
	}
	command := strings.TrimSpace(raw.Command)
	quotaSource := QuotaSourceManager
	if command != "" {
		quotaSource = QuotaSourceCommand
	}
	quotaSource = orDefault(raw.QuotaSource, quotaSource)
	displayName := DefaultDisplayName
	if quotaSource == QuotaSourceCommand {
		displayName = CommandDisplayName
	}
	c := Config{
		BaseURL:           strings.TrimRight(orDefault(raw.BaseURL, baseURL), "/"),
		BaseURLConfigured: raw.BaseURL != nil,
		ModelPrefix:       ModelPrefix{Enabled: orDefault(raw.ModelPrefix.Enabled, false), Value: orDefault(raw.ModelPrefix.Value, DefaultModelPrefix)},
		Catalog:           Catalog{RefreshInterval: refresh, StaleWhileUnavailable: orDefault(raw.Catalog.StaleWhileUnavailable, true)},
		Protocols:         Protocols{ChatCompletions: orDefault(raw.Protocols.ChatCompletions, true), Messages: orDefault(raw.Protocols.Messages, true)},
		AllowHTTP:         raw.AllowHTTP, RequestTimeout: timeout, AggregateChatModels: raw.AggregateChatModels, MaxResponseBytes: orDefault(raw.MaxResponseBytes, DefaultMaxResponseBytes),
		QuotaSource: quotaSource, Command: command, CommandTimeout: commandTimeout, DisplayName: orDefault(raw.DisplayName, displayName),
		CommandArgs:            append([]string(nil), orDefault(raw.CommandArgs, []string{"--json"})...),
		apiKeysExplicitlyEmpty: raw.APIKeys != nil && len(raw.APIKeys) == 0,
	}
	for _, k := range raw.APIKeys {
		c.APIKeys = append(c.APIKeys, APIKey{Name: strings.TrimSpace(k.Name), Value: strings.TrimSpace(os.ExpandEnv(k.Value))})
	}
	c.CatalogURL = c.BaseURL + "/models"
	if err := c.validate(); err != nil {
		return Config{}, err
	}
	return c, nil
}

// LegacyCredentialBaseURL preserves the locator and refresh endpoint of a
// persisted credential that predates base_url. The new plugin default is for
// new configuration, and cannot identify the domain of an existing key.
func (c Config) LegacyCredentialBaseURL() string {
	if c.BaseURL == "" || !c.BaseURLConfigured && c.BaseURL == DefaultBaseURL {
		return LegacyBailianBaseURL
	}
	return c.BaseURL
}

func PublicID(c Config, id string) string {
	if c.ModelPrefix.Enabled {
		return c.ModelPrefix.Value + "/" + id
	}
	return id
}

func (c Config) validate() error {
	if err := validateURL("base-url", c.BaseURL, c.AllowHTTP); err != nil {
		return err
	}
	// An OMITTED api-keys field means the host owns credentials: Core saves
	// one copy per connection and the plugin discovers each selected
	// credential's catalog on demand. An explicitly empty list still declares
	// key material that does not exist, so it stays an operator error.
	if c.apiKeysExplicitlyEmpty {
		return fmt.Errorf("api-keys: at least one key is required when the field is present")
	}
	seen := map[string]bool{}
	for i, k := range c.APIKeys {
		if k.Value == "" {
			return fmt.Errorf("api-keys[%d].value: expanded to empty", i)
		}
		if strings.ContainsAny(k.Value, "\r\n\x00") {
			return fmt.Errorf("api-keys[%d].value: invalid control character", i)
		}
		if seen[k.Value] {
			return fmt.Errorf("api-keys: duplicate key values are not allowed")
		}
		seen[k.Value] = true
	}
	if c.ModelPrefix.Enabled && !validPrefix(c.ModelPrefix.Value) {
		return fmt.Errorf("model-prefix.value: invalid provider-ID characters")
	}
	if c.Catalog.RefreshInterval < time.Minute {
		return fmt.Errorf("catalog.refresh-interval: must be at least 1m")
	}
	if c.RequestTimeout <= 0 {
		return fmt.Errorf("request-timeout: must be positive")
	}
	if c.MaxResponseBytes <= 0 {
		return fmt.Errorf("max-response-bytes: must be positive")
	}
	switch c.QuotaSource {
	case QuotaSourceManager:
	case QuotaSourceCommand:
		if c.Command == "" {
			return fmt.Errorf("command: executable path is required for quota-source command")
		}
	default:
		return fmt.Errorf("quota-source: expected manager or command")
	}
	if strings.ContainsRune(c.Command, '\x00') {
		return fmt.Errorf("command: invalid executable path")
	}
	for _, arg := range c.CommandArgs {
		if strings.ContainsRune(arg, '\x00') {
			return fmt.Errorf("command-args: invalid argument")
		}
	}
	if c.CommandTimeout <= 0 {
		return fmt.Errorf("command-timeout: must be positive")
	}
	if strings.TrimSpace(c.DisplayName) == "" {
		return fmt.Errorf("display-name: must not be empty")
	}
	return nil
}

func validateURL(name, raw string, allowHTTP bool) error {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.Scheme == "" {
		return fmt.Errorf("%s: invalid URL", name)
	}
	if u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") || u.User != nil {
		return fmt.Errorf("%s: must not contain query, fragment, or userinfo", name)
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !allowHTTP {
			return fmt.Errorf("%s: http scheme requires allow-http", name)
		}
	default:
		return fmt.Errorf("%s: unsupported scheme; use https", name)
	}
	return nil
}

// ValidateCredentialBaseURL shares config URL rules, allowing explicit HTTP
// credentials as well as HTTPS. Validation errors never include the URL.
func ValidateCredentialBaseURL(raw string) error {
	return validateURL("base_url", raw, true)
}

func validPrefix(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		alnum := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
		if i == 0 && !alnum || !alnum && r != '.' && r != '_' && r != '-' {
			return false
		}
	}
	return true
}
func parseDuration(name string, p *string, def time.Duration) (time.Duration, error) {
	if p == nil {
		return def, nil
	}
	d, err := time.ParseDuration(*p)
	if err != nil {
		return 0, fmt.Errorf("%s: invalid duration", name)
	}
	return d, nil
}
func orDefault[T any](p *T, def T) T {
	if p != nil {
		return *p
	}
	return def
}
