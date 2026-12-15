package main

import (
	"encoding/json"
	"testing"
	"time"
)

func TestDecodeLifecycleAcceptsConfigYAMLRepresentations(t *testing.T) {
	yamlConfig := []byte("retention_days: 45\nsync_on_record: true\n")
	standard, err := json.Marshal(lifecycleRequest{ConfigYAML: yamlConfig, SchemaVersion: 1})
	if err != nil {
		t.Fatal(err)
	}
	plain, err := json.Marshal(map[string]any{
		"config_yaml":    string(yamlConfig),
		"schema_version": 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	byteValues := make([]int, len(yamlConfig))
	for i, value := range yamlConfig {
		byteValues[i] = int(value)
	}
	array, err := json.Marshal(map[string]any{
		"config_yaml":    byteValues,
		"schema_version": 1,
	})
	if err != nil {
		t.Fatal(err)
	}

	for name, raw := range map[string][]byte{
		"base64": standard,
		"plain":  plain,
		"array":  array,
	} {
		t.Run(name, func(t *testing.T) {
			request, config, decodeErr := decodeLifecycle(raw)
			if decodeErr != nil {
				t.Fatal(decodeErr)
			}
			if string(request.ConfigYAML) != string(yamlConfig) {
				t.Fatalf("config yaml = %q", request.ConfigYAML)
			}
			if config.RetentionDays != 45 || !config.SyncOnRecord {
				t.Fatalf("unexpected config: %+v", config)
			}
		})
	}
}

func TestDecodeLifecycleEmptyUsesReliableDefaults(t *testing.T) {
	_, config, err := decodeLifecycle(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !config.SyncOnRecord {
		t.Fatal("sync_on_record should default to true")
	}
}


func TestDecodeLifecycleAutoPriceSyncDefaultsAndValidation(t *testing.T) {
	_, defaults, err := decodeLifecycle(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !defaults.AutoPriceSync || defaults.AutoPriceSyncInterval != defaultAutoPriceSyncInterval {
		t.Fatalf("unexpected auto price sync defaults: %+v", defaults)
	}

	raw, _ := json.Marshal(map[string]any{
		"config_yaml": "auto_price_sync: false\nauto_price_sync_interval: 1h\n",
	})
	_, parsed, err := decodeLifecycle(raw)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.AutoPriceSync || parsed.AutoPriceSyncInterval != time.Hour {
		t.Fatalf("unexpected parsed auto price sync config: %+v", parsed)
	}

	for _, bad := range []string{"auto_price_sync_interval: 0s\n", "auto_price_sync_interval: 1m\n", "auto_price_sync_interval: 200h\n", "auto_price_sync_interval: bad\n"} {
		badRaw, _ := json.Marshal(map[string]any{"config_yaml": bad})
		if _, _, err := decodeLifecycle(badRaw); err == nil {
			t.Fatalf("accepted invalid config %q", bad)
		}
	}
}
