package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

var version = "dev"

// maxSupportedRPCSchema is intentionally independent from the SDK's latest
// schema. Future hosts may negotiate down to this verified contract without
// the plugin claiming support for semantics it has not implemented.
const maxSupportedRPCSchema uint32 = 3

type lifecycleRequest struct {
	ConfigYAML    []byte `json:"config_yaml"`
	SchemaVersion uint32 `json:"schema_version"`
}

type registration struct {
	SchemaVersion uint32                   `json:"schema_version"`
	Metadata      pluginapi.Metadata       `json:"metadata"`
	Capabilities  registrationCapabilities `json:"capabilities"`
}

type registrationCapabilities struct {
	UsagePlugin   bool `json:"usage_plugin"`
	ManagementAPI bool `json:"management_api"`
}

type pluginRuntime struct {
	lifecycleMu       sync.Mutex
	priceSyncMu       sync.Mutex
	mu                sync.RWMutex
	store             *Store
	config            Config
	crypto            cryptoContext
	apiKeyGeneration  uint64
	apiKeyGenerations map[uint64]APIKeyCryptoGeneration
	routes            registeredRoutes
	modelsDevFetcher  *modelsDevFetcher
	modelsDevCache    *modelsDevCatalogCache
	exchangeRates     *exchangeRateService
	authResolver      *authIdentityResolver
	priceSyncing      bool
	priceLookupMu     sync.RWMutex
	priceLookupLoaded bool
	priceLookupEpoch  uint64
	priceLookupRev    uint64
	priceResolver     modelPriceResolver
	priceSettingsSig  string
	storeEpoch        uint64
	autoSyncMu        sync.Mutex
	autoSync          *autoPriceSyncWorker
	autoSyncDebounce  time.Duration
	fullModeMu        sync.Mutex
	fullModeSessions  map[[32]byte]fullModeSession
	fullModeUploads   map[string]fullModeUpload
}

var runtimeState = &pluginRuntime{}

func (r *pluginRuntime) register(raw []byte) (registration, error) {
	request, config, err := decodeLifecycle(raw)
	if err != nil {
		return registration{}, err
	}

	r.lifecycleMu.Lock()
	defer r.lifecycleMu.Unlock()
	if err := r.applyConfig(config); err != nil {
		return registration{}, err
	}
	return pluginRegistration(negotiateRPCSchema(request.SchemaVersion)), nil
}

func (r *pluginRuntime) reconfigure(raw []byte) (registration, error) {
	request, config, err := decodeLifecycle(raw)
	if err != nil {
		return registration{}, err
	}

	r.lifecycleMu.Lock()
	defer r.lifecycleMu.Unlock()
	if err := r.applyConfig(config); err != nil {
		return registration{}, err
	}
	return pluginRegistration(negotiateRPCSchema(request.SchemaVersion)), nil
}

func negotiateRPCSchema(hostSchema uint32) uint32 {
	if hostSchema == 0 {
		return 1
	}
	if hostSchema < maxSupportedRPCSchema {
		return hostSchema
	}
	return maxSupportedRPCSchema
}

func (r *pluginRuntime) applyConfig(config Config) error {
	crypto, err := deriveCryptoContext(config.APIKeySecret)
	if err != nil {
		return err
	}
	r.mu.RLock()
	current := r.store
	currentConfig := r.config
	r.mu.RUnlock()

	if current != nil && currentConfig.DataPath == config.DataPath {
		r.mu.Lock()
		if r.store != current || r.config.DataPath != config.DataPath {
			r.mu.Unlock()
			return errors.New("plugin storage changed during reconfiguration")
		}
		if err := current.ReconfigureWithCrypto(config, crypto); err != nil {
			r.mu.Unlock()
			return err
		}
		generation, generations := current.APIKeyCryptoState()
		r.config = config
		r.crypto = crypto
		r.apiKeyGeneration = generation
		r.apiKeyGenerations = generations
		r.mu.Unlock()
		r.restartAutoPriceSync(config)
		return nil
	}

	next, err := openStoreWithCrypto(config, crypto)
	if err != nil {
		return err
	}
	r.stopAutoPriceSync()
	r.mu.Lock()
	old := r.store
	r.store = next
	r.storeEpoch++
	r.config = config
	r.crypto = crypto
	r.apiKeyGeneration, r.apiKeyGenerations = next.APIKeyCryptoState()
	r.mu.Unlock()
	r.resetPriceLookupCache()
	r.clearModelsDevUnmatched()
	r.fullModeMu.Lock()
	r.fullModeSessions = nil
	r.fullModeUploads = nil
	r.fullModeMu.Unlock()
	var closeErr error
	if old != nil {
		if err := old.Close(); err != nil {
			closeErr = fmt.Errorf("close previous store: %w", err)
		}
	}
	r.restartAutoPriceSync(config)
	return closeErr
}

func (r *pluginRuntime) handleUsage(raw []byte) (map[string]any, error) {
	usage, err := decodeUsage(raw, nowUTC())
	if err != nil {
		return nil, withStatus(400, "%v", err)
	}
	r.resolveUsageIdentity(&usage)
	r.mu.RLock()
	if r.store == nil {
		r.mu.RUnlock()
		return nil, withStatus(503, "plugin storage is not initialized")
	}
	crypto := r.crypto
	generation := r.apiKeyGeneration
	if generation == 0 && crypto.enabled {
		generation, _ = r.store.APIKeyCryptoState()
	}
	plainKey := usage.Dimensions.APIKey
	if plainKey != "" && crypto.enabled {
		if generation == 0 {
			r.mu.RUnlock()
			return nil, errors.New("API key tracking has no active crypto generation")
		}
		fingerprint := apiKeyFingerprint(plainKey, crypto.indexKey)
		ciphertext, err := encryptAPIKeyForGeneration(crypto, plainKey, fingerprint, generation)
		if err != nil {
			r.mu.RUnlock()
			return nil, fmt.Errorf("encrypt api key: %w", err)
		}
		usage.Dimensions.APIKeyHash = fingerprint
		usage.Dimensions.APIKeyGeneration = generation
		usage.Dimensions.APIKey = ciphertext
		usage.Dimensions.APIKeyStatus = ""
	} else {
		usage.Dimensions.APIKey = ""
		usage.Dimensions.APIKeyHash = ""
		usage.Dimensions.APIKeyGeneration = 0
		usage.Dimensions.APIKeyStatus = ""
		if crypto.enabled {
			usage.Dimensions.APIKeyStatus = apiKeyStatusSourceMissing
		}
	}
	if err := r.store.Record(usage); err != nil {
		r.mu.RUnlock()
		return nil, err
	}
	r.mu.RUnlock()
	r.maybeScheduleAutoPriceSyncForUsage(usage.Dimensions.Model, usage.Dimensions.Alias)
	return map[string]any{}, nil
}

func (r *pluginRuntime) shutdown() error {
	r.lifecycleMu.Lock()
	defer r.lifecycleMu.Unlock()

	r.stopAutoPriceSync()
	r.mu.Lock()
	store := r.store
	r.store = nil
	r.storeEpoch++
	r.config = Config{}
	r.crypto = cryptoContext{}
	r.apiKeyGeneration = 0
	r.apiKeyGenerations = nil
	r.routes = registeredRoutes{}
	r.exchangeRates = nil
	r.authResolver = nil
	r.mu.Unlock()
	r.autoSyncMu.Lock()
	r.modelsDevCache = nil
	r.autoSyncMu.Unlock()
	r.resetPriceLookupCache()
	r.fullModeMu.Lock()
	r.fullModeSessions = nil
	r.fullModeUploads = nil
	r.fullModeMu.Unlock()
	if store == nil {
		return nil
	}
	return store.Close()
}

func decodeLifecycle(raw []byte) (lifecycleRequest, Config, error) {
	if len(raw) == 0 {
		raw = []byte(`{}`)
	}
	var envelope struct {
		ConfigYAML    json.RawMessage `json:"config_yaml"`
		SchemaVersion uint32          `json:"schema_version"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return lifecycleRequest{}, Config{}, fmt.Errorf("decode lifecycle request: %w", err)
	}
	configYAML, err := decodeLifecycleConfigYAML(envelope.ConfigYAML)
	if err != nil {
		return lifecycleRequest{}, Config{}, err
	}
	request := lifecycleRequest{ConfigYAML: configYAML, SchemaVersion: envelope.SchemaVersion}
	config, err := parseConfig(request.ConfigYAML)
	if err != nil {
		return lifecycleRequest{}, Config{}, err
	}
	return request, config, nil
}

// decodeLifecycleConfigYAML accepts the host's standard base64 encoding of a
// []byte field, while remaining compatible with hosts/tools that send a plain
// YAML string or an explicit JSON byte array.
func decodeLifecycleConfigYAML(raw json.RawMessage) ([]byte, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		if decoded, decodeErr := base64.StdEncoding.DecodeString(text); decodeErr == nil && strings.Contains(string(decoded), ":") {
			return decoded, nil
		}
		return []byte(text), nil
	}
	var bytes []byte
	if err := json.Unmarshal(raw, &bytes); err == nil {
		return bytes, nil
	}
	return nil, fmt.Errorf("config_yaml must be a base64/plain string or byte array")
}

func pluginRegistration(schemaVersion uint32) registration {
	return registration{
		SchemaVersion: schemaVersion,
		Metadata: pluginapi.Metadata{
			Name:             "CAP Token Usage Tracker (fork)",
			Version:          version,
			Author:           "in30mn1a",
			GitHubRepository: "https://github.com/in30mn1a/cap-token-usage-tracker",
			ConfigFields: []pluginapi.ConfigField{
				{Name: "data_path", Type: pluginapi.ConfigFieldTypeString, Description: "bbolt database path; defaults to the data directory next to the discovered plugins directory, while explicit relative paths use the CLIProxyAPI working directory."},
				{Name: "retention_days", Type: pluginapi.ConfigFieldTypeInteger, Description: "Number of UTC days of minute-level statistics and request details to retain (1-3650)."},
				{Name: "flush_interval", Type: pluginapi.ConfigFieldTypeString, Description: "Maximum delay before batched statistics are flushed, for example 5s."},
				{Name: "flush_max_records", Type: pluginapi.ConfigFieldTypeInteger, Description: "Flush after this many accepted usage records."},
				{Name: "sync_on_record", Type: pluginapi.ConfigFieldTypeBoolean, Description: "Commit every usage record before acknowledging it."},
				{Name: "api_key_secret", Type: pluginapi.ConfigFieldTypeString, Description: "Secret for API-key encryption and keyed fingerprints. Defaults to 123456; set a custom value of at least 32 bytes for protection against database disclosure. Empty disables API-key tracking. Changing the value starts a new crypto generation while preserving historical records."},
				{Name: "response_compression", Type: pluginapi.ConfigFieldTypeBoolean, Description: "Compress eligible public dashboard HTML and JSON responses with gzip when supported by the client. Defaults to true."},
				{Name: "response_compression_min_bytes", Type: pluginapi.ConfigFieldTypeInteger, Description: "Minimum eligible public response size in bytes before gzip compression. Defaults to 1024; range 0-16777216."},
				{Name: "auto_price_sync", Type: pluginapi.ConfigFieldTypeBoolean, Description: "Automatically synchronize observed model prices from models.dev on startup, when new unpriced models appear, and periodically. Manual prices are never overwritten. Defaults to true."},
				{Name: "auto_price_sync_interval", Type: pluginapi.ConfigFieldTypeString, Description: "Interval for periodic automatic models.dev price synchronization (5m-168h). Defaults to 6h."},
			},
		},
		Capabilities: registrationCapabilities{UsagePlugin: true, ManagementAPI: true},
	}
}

var nowUTC = func() time.Time { return time.Now().UTC() }
