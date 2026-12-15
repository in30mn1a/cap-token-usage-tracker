package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

func TestMatchModelsDevPricesUsesPrioritySuffixAndContextTiers(t *testing.T) {
	openAICost := modelsDevCost{Input: 1, Output: 2, CacheRead: 0.1, CacheWrite: 1.25}
	anthropicCost := modelsDevCost{
		Input: 3, Output: 15, CacheRead: 0.3, CacheWrite: 3.75,
		Tiers: []modelsDevCostTier{
			{Input: 6, Output: 22.5, CacheRead: 0.6, CacheWrite: 7.5, Tier: modelsDevTierKind{Type: "context", Size: 200_000}},
			{Input: 99, Tier: modelsDevTierKind{Type: "latency", Size: 1}},
		},
	}
	catalog := map[string]modelsDevProvider{
		"anthropic": {ID: "anthropic", Models: map[string]modelsDevModel{"claude-test": {Cost: &anthropicCost}}},
		"openai":    {ID: "openai", Models: map[string]modelsDevModel{"claude-test": {Cost: &openAICost}}},
	}
	settings := PriceSyncSettings{
		ProviderPriority: []string{"anthropic", "openai"},
		IgnoredSuffixes:  []string{"-thinking"},
	}
	result, err := matchModelsDevPrices(catalog, []string{"Claude-Test-Thinking", "missing"}, settings, time.Date(2026, 7, 16, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if result.Observed != 2 || result.Matched != 1 || result.Unmatched != 1 {
		t.Fatalf("match result = %+v", result)
	}
	price := result.Prices["Claude-Test-Thinking"]
	if price.CatalogProvider != "anthropic" || price.Input != 3 || price.CacheCreation != 3.75 {
		t.Fatalf("matched price = %+v", price)
	}
	if len(price.ContextTiers) != 1 || price.ContextTiers[0].Threshold != 200_000 || price.ContextTiers[0].CacheRead != 0.6 {
		t.Fatalf("matched tiers = %+v", price.ContextTiers)
	}
}

func TestMatchModelsDevPricesImportsServiceTierModes(t *testing.T) {
	baseCost := modelsDevCost{Input: 5, Output: 30, CacheRead: 0.5, CacheWrite: 6.25}
	priorityCost := modelsDevCost{
		Input: 10, Output: 60, CacheRead: 1, CacheWrite: 12.5,
		Tiers: []modelsDevCostTier{
			{Input: 20, Output: 90, CacheRead: 2, CacheWrite: 25, Tier: modelsDevTierKind{Type: "context", Size: 272_000}},
		},
	}
	catalog := map[string]modelsDevProvider{
		"openai": {
			ID: "openai",
			Models: map[string]modelsDevModel{
				"gpt-test": {
					Cost: &baseCost,
					Experimental: &modelsDevExperimental{Modes: map[string]modelsDevMode{
						"fast": {
							Cost:     &priorityCost,
							Provider: modelsDevModeProvider{Body: modelsDevModeBody{ServiceTier: "Priority"}},
						},
						"pro": {},
					}},
				},
			},
		},
	}

	result, err := matchModelsDevPrices(catalog, []string{"gpt-test"}, defaultPriceSyncSettings(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	price := result.Prices["gpt-test"]
	priority, ok := price.ServiceTiers["priority"]
	if !ok || priority.Input != 10 || priority.Output != 60 || priority.CacheRead != 1 || priority.CacheCreation != 12.5 {
		t.Fatalf("priority service tier = %+v, present=%v", priority, ok)
	}
	if len(priority.ContextTiers) != 1 || priority.ContextTiers[0].Threshold != 272_000 || priority.ContextTiers[0].Input != 20 {
		t.Fatalf("priority context tiers = %+v", priority.ContextTiers)
	}
}

func TestNormalizeSyncModelsValidatesCLIProxyAPIList(t *testing.T) {
	models, err := normalizeSyncModels([]string{" model-b ", "model-a", "model-b", ""})
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 2 || models[0] != "model-a" || models[1] != "model-b" {
		t.Fatalf("normalized models = %#v", models)
	}
	if _, err := normalizeSyncModels(nil); err == nil {
		t.Fatal("accepted empty CLIProxyAPI model list")
	}
	if _, err := normalizeSyncModels([]string{strings.Repeat("m", maxDimensionRunes+1)}); err == nil {
		t.Fatal("accepted overlong CLIProxyAPI model name")
	}
}

func TestMatchModelsDevPricesAppliesExplicitMapping(t *testing.T) {
	cost := modelsDevCost{Input: 2}
	catalog := map[string]modelsDevProvider{
		"provider": {Models: map[string]modelsDevModel{"catalog-model": {Cost: &cost}}},
	}
	settings := PriceSyncSettings{Mappings: []PriceSyncMapping{{Source: "local-model", Target: "catalog-model"}}}
	result, err := matchModelsDevPrices(catalog, []string{"local-model"}, settings, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if result.Prices["local-model"].Input != 2 {
		t.Fatalf("mapped prices = %+v", result.Prices)
	}
}

func TestModelsDevFetcherValidatesResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		response.Header().Set("Content-Type", "application/json")
		_, _ = response.Write([]byte(`{"provider":{"models":{"model":{"cost":{"input":1,"output":2},"experimental":{"modes":{"fast":{"cost":{"input":2,"output":4},"provider":{"body":{"service_tier":"priority"}}}}}}}}}`))
	}))
	defer server.Close()
	fetcher := &modelsDevFetcher{client: server.Client(), url: server.URL}
	catalog, err := fetcher.fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if catalog["provider"].Models["model"].Cost.Input != 1 {
		t.Fatalf("catalog = %+v", catalog)
	}
	fast := catalog["provider"].Models["model"].Experimental.Modes["fast"]
	if fast.Cost == nil || fast.Cost.Input != 2 || fast.Provider.Body.ServiceTier != "priority" {
		t.Fatalf("catalog fast mode = %+v", fast)
	}

	badContent := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		response.Header().Set("Content-Type", "text/plain")
		_, _ = response.Write([]byte(`{}`))
	}))
	defer badContent.Close()
	_, err = (&modelsDevFetcher{client: badContent.Client(), url: badContent.URL}).fetch(context.Background())
	if err == nil || !strings.Contains(err.Error(), "application/json") {
		t.Fatalf("bad content type error = %v", err)
	}
}

func TestModelsDevFetcherRejectsInvalidResponses(t *testing.T) {
	for name, fixture := range map[string]struct {
		status      int
		contentType string
		body        string
		want        string
	}{
		"non-200":       {status: http.StatusBadGateway, contentType: "application/json", body: `{"secret":"must-not-leak"}`, want: "HTTP 502"},
		"malformed":     {status: http.StatusOK, contentType: "application/json", body: `{`, want: "decode models.dev catalog"},
		"trailing":      {status: http.StatusOK, contentType: "application/json", body: `{} {}`, want: "trailing JSON value"},
		"empty catalog": {status: http.StatusOK, contentType: "application/json", body: `{}`, want: "no providers"},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				response.Header().Set("Content-Type", fixture.contentType)
				response.WriteHeader(fixture.status)
				_, _ = response.Write([]byte(fixture.body))
			}))
			defer server.Close()
			_, err := (&modelsDevFetcher{client: server.Client(), url: server.URL}).fetch(context.Background())
			if err == nil || !strings.Contains(err.Error(), fixture.want) {
				t.Fatalf("error = %v, want %q", err, fixture.want)
			}
			if strings.Contains(err.Error(), "must-not-leak") {
				t.Fatalf("remote response body leaked: %v", err)
			}
		})
	}
}

func TestModelsDevFetcherRejectsOversizedResponseAndTimeout(t *testing.T) {
	oversized := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		response.Header().Set("Content-Type", "application/json")
		_, _ = response.Write([]byte(strings.Repeat(" ", modelsDevMaxResponseSize+1)))
	}))
	defer oversized.Close()
	_, err := (&modelsDevFetcher{client: oversized.Client(), url: oversized.URL}).fetch(context.Background())
	if err == nil || !strings.Contains(err.Error(), "response exceeds") {
		t.Fatalf("oversized response error = %v", err)
	}

	blocked := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		<-request.Context().Done()
	}))
	defer blocked.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err = (&modelsDevFetcher{client: blocked.Client(), url: blocked.URL}).fetch(ctx)
	if err == nil || !strings.Contains(err.Error(), "fetch models.dev catalog") {
		t.Fatalf("timeout error = %v", err)
	}
	if public := publicModelsDevError(err); errorHTTPStatus(public) != http.StatusGatewayTimeout {
		t.Fatalf("public timeout status = %d, error=%v", errorHTTPStatus(public), public)
	}
}

func TestModelsDevRedirectPolicy(t *testing.T) {
	fetcher := newModelsDevFetcher()
	for _, rawURL := range []string{"http://models.dev/api.json", "https://example.com/api.json", "https://models.dev:444/api.json"} {
		request, err := http.NewRequest(http.MethodGet, rawURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := fetcher.client.CheckRedirect(request, []*http.Request{{}}); err == nil {
			t.Fatalf("redirect to %s was accepted", rawURL)
		}
	}
	request, _ := http.NewRequest(http.MethodGet, modelsDevCatalogURL, nil)
	if err := fetcher.client.CheckRedirect(request, []*http.Request{{}}); err != nil {
		t.Fatalf("same-host HTTPS redirect rejected: %v", err)
	}
}

func TestModelsDevPublicErrorsAreStable(t *testing.T) {
	generic := publicModelsDevError(context.Canceled)
	if errorHTTPStatus(generic) != http.StatusGatewayTimeout || generic.Error() != "models.dev synchronization timed out" {
		t.Fatalf("timeout public error = %v", generic)
	}
	generic = publicModelsDevError(assertionError("proxy secret"))
	if errorHTTPStatus(generic) != http.StatusBadGateway || strings.Contains(generic.Error(), "proxy secret") {
		t.Fatalf("gateway public error = %v", generic)
	}
}

type assertionError string

func (e assertionError) Error() string { return string(e) }

func TestStoreModelPriceSyncPreservesManualOverrides(t *testing.T) {
	config := testConfig(t)
	store, err := openStore(config)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.SaveModelPrices(map[string]ModelPrice{"manual": {Input: 1}}); err != nil {
		t.Fatal(err)
	}
	settings := defaultPriceSyncSettings()
	response, err := store.ApplyModelPriceSync(map[string]ModelPrice{
		"manual": {Input: 99, Source: priceSourceModelsDev},
		"synced": {Input: 2, Source: priceSourceModelsDev, CatalogProvider: "openai"},
	}, settings, PriceSyncMetadata{Observed: 2, Matched: 2, CompletedAt: time.Now().UTC()}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if response.Prices["manual"].Input != 1 || response.Prices["synced"].Input != 2 {
		t.Fatalf("synced price book = %+v", response.Prices)
	}
	if response.LastSync == nil || response.LastSync.SkippedManual != 1 || response.LastSync.Created != 1 {
		t.Fatalf("sync metadata = %+v", response.LastSync)
	}
	if response.Revision != 2 {
		t.Fatalf("revision = %d, want 2", response.Revision)
	}
}

func TestPriceBookPersistsSyncMetadata(t *testing.T) {
	config := testConfig(t)
	store, err := openStore(config)
	if err != nil {
		t.Fatal(err)
	}
	settings := PriceSyncSettings{ProviderPriority: []string{"anthropic"}, IgnoredSuffixes: []string{"-preview"}}
	if _, err := store.ApplyModelPriceSync(map[string]ModelPrice{
		"m": {Input: 3, Source: priceSourceModelsDev, ContextTiers: []ContextPriceTier{{Threshold: 200_000, Input: 6}}},
	}, settings, PriceSyncMetadata{Observed: 1, Matched: 1, CompletedAt: time.Now().UTC()}, 0); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = openStore(config)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	response, err := store.QueryPriceBook()
	if err != nil {
		t.Fatal(err)
	}
	if response.Revision != 1 || response.LastSync == nil || response.Prices["m"].ContextTiers[0].Input != 6 {
		t.Fatalf("persisted price book = %+v", response)
	}
	if len(response.SyncSettings.ProviderPriority) != 1 || response.SyncSettings.ProviderPriority[0] != "anthropic" {
		t.Fatalf("persisted settings = %+v", response.SyncSettings)
	}
}

func TestSavingUnchangedSyncedPricePreservesSource(t *testing.T) {
	config := testConfig(t)
	store, err := openStore(config)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	response, err := store.ApplyModelPriceSync(map[string]ModelPrice{
		"m": {Input: 3, Source: priceSourceModelsDev, CatalogProvider: "anthropic", CatalogModel: "m"},
	}, defaultPriceSyncSettings(), PriceSyncMetadata{Observed: 1, Matched: 1, CompletedAt: time.Now().UTC()}, 0)
	if err != nil {
		t.Fatal(err)
	}
	response, err = store.SavePriceBook(response.Prices, nil)
	if err != nil {
		t.Fatal(err)
	}
	if response.Prices["m"].Source != priceSourceModelsDev {
		t.Fatalf("unchanged sync source = %q", response.Prices["m"].Source)
	}
	changed := cloneModelPrices(response.Prices)
	price := changed["m"]
	price.Input = 4
	changed["m"] = price
	response, err = store.SavePriceBook(changed, nil)
	if err != nil {
		t.Fatal(err)
	}
	if response.Prices["m"].Source != priceSourceManual || response.Prices["m"].CatalogProvider != "" {
		t.Fatalf("edited sync price = %+v", response.Prices["m"])
	}
}

func TestPriceSaveDeletesEntriesByOmission(t *testing.T) {
	config := testConfig(t)
	store, err := openStore(config)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	response, err := store.ApplyModelPriceSync(map[string]ModelPrice{
		"synced": {Input: 3, Source: priceSourceModelsDev},
	}, defaultPriceSyncSettings(), PriceSyncMetadata{Observed: 1, Matched: 1, CompletedAt: time.Now().UTC()}, 0)
	if err != nil {
		t.Fatal(err)
	}
	prices := cloneModelPrices(response.Prices)
	prices["manual"] = ModelPrice{Input: 1}
	response, err = store.SavePriceBook(prices, nil)
	if err != nil {
		t.Fatal(err)
	}
	delete(prices, "synced")
	delete(prices, "manual")
	response, err = store.SavePriceBook(prices, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(response.Prices) != 0 {
		t.Fatalf("omitted prices were retained: %+v", response.Prices)
	}
}

func TestMatchModelsDevPricesMappingAfterSuffixAndDefaultProviders(t *testing.T) {
	officialDeepSeek := modelsDevCost{Input: 0.15, Output: 0.6}
	resellerDeepSeek := modelsDevCost{Input: 0.99, Output: 1.99}
	openAIGPT := modelsDevCost{Input: 2, Output: 8}
	catalog := map[string]modelsDevProvider{
		"302ai":    {ID: "302ai", Models: map[string]modelsDevModel{"deepseek-flash": {Cost: &resellerDeepSeek}}},
		"deepseek": {ID: "deepseek", Models: map[string]modelsDevModel{"deepseek-flash": {Cost: &officialDeepSeek}}},
		"openai":   {ID: "openai", Models: map[string]modelsDevModel{"gpt-5.1": {Cost: &openAIGPT}}},
	}
	settings := defaultPriceSyncSettings()
	settings.Mappings = []PriceSyncMapping{{Source: "gpt-5.1-sol", Target: "gpt-5.1"}}
	result, err := matchModelsDevPrices(catalog, []string{"deepseek-flash:free", "gpt-5.1-sol-high"}, settings, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if result.Matched != 2 || result.Unmatched != 0 {
		t.Fatalf("match result = %+v", result)
	}
	if ds := result.Prices["deepseek-flash:free"]; ds.CatalogProvider != "deepseek" || ds.Input != 0.15 {
		t.Fatalf("deepseek official provider did not win: %+v", ds)
	}
	if gpt := result.Prices["gpt-5.1-sol-high"]; gpt.CatalogProvider != "openai" || gpt.Input != 2 {
		t.Fatalf("mapping after suffix stripping failed: %+v", gpt)
	}
}

func TestApplyModelPriceSyncSkipNoOpPreservesRevision(t *testing.T) {
	config := testConfig(t)
	store, err := openStore(config)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	settings := defaultPriceSyncSettings()
	initial, err := store.ApplyModelPriceSyncWithOptions(map[string]ModelPrice{
		"m": {Input: 1, Output: 2, Source: priceSourceModelsDev, CatalogProvider: "openai", CatalogModel: "m"},
	}, settings, PriceSyncMetadata{Observed: 1, Matched: 1, CompletedAt: time.Now().UTC()}, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	if initial.Revision != 1 {
		t.Fatalf("initial revision = %d, want 1", initial.Revision)
	}

	unchanged, err := store.ApplyModelPriceSyncWithOptions(map[string]ModelPrice{
		"m": {Input: 1, Output: 2, Source: priceSourceModelsDev, CatalogProvider: "openai", CatalogModel: "m"},
	}, settings, PriceSyncMetadata{Observed: 1, Matched: 1, CompletedAt: time.Now().UTC()}, initial.Revision, true)
	if err != nil {
		t.Fatal(err)
	}
	if unchanged.Revision != initial.Revision {
		t.Fatalf("no-op sync bumped revision from %d to %d", initial.Revision, unchanged.Revision)
	}

	updated, err := store.ApplyModelPriceSyncWithOptions(map[string]ModelPrice{
		"m": {Input: 1.5, Output: 2, Source: priceSourceModelsDev, CatalogProvider: "openai", CatalogModel: "m"},
	}, settings, PriceSyncMetadata{Observed: 1, Matched: 1, CompletedAt: time.Now().UTC()}, unchanged.Revision, true)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Revision != 2 || updated.Prices["m"].Input != 1.5 {
		t.Fatalf("changed sync = %+v", updated)
	}
}


func TestAutoPriceSyncSkipsEmptyDBAndPricesObservedOnStartup(t *testing.T) {
	var fetches int
	var fetchMu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		fetchMu.Lock()
		fetches++
		fetchMu.Unlock()
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{
			"openai":{"id":"openai","models":{"gpt-5.6-sol":{"cost":{"input":4,"output":20}}}},
			"anthropic":{"id":"anthropic","models":{"claude-opus-5-5":{"cost":{"input":5,"output":25}}}},
			"google":{"id":"google","models":{"gemini-3.8-flash":{"cost":{"input":0.75,"output":3.75}}}}
		}`))
	}))
	defer server.Close()

	// Empty DB must not trigger any outbound models.dev HTTP requests on startup.
	emptyCfg := testConfig(t)
	emptyCfg.AutoPriceSync = true
	emptyStore, err := openStore(emptyCfg)
	if err != nil {
		t.Fatal(err)
	}
	emptyRuntime := &pluginRuntime{
		store:            emptyStore,
		config:           emptyCfg,
		modelsDevFetcher: &modelsDevFetcher{client: server.Client(), url: server.URL},
		autoSyncDebounce: 15 * time.Millisecond,
	}
	emptyRuntime.restartAutoPriceSync(emptyCfg)
	time.Sleep(40 * time.Millisecond)
	if err := emptyRuntime.shutdown(); err != nil {
		t.Fatal(err)
	}
	fetchMu.Lock()
	emptyFetches := fetches
	fetchMu.Unlock()
	if emptyFetches != 0 {
		t.Fatalf("empty DB triggered %d models.dev fetches, want 0", emptyFetches)
	}

	// Pre-populated DB automatically prices observed models on startup while preserving manual overrides.
	cfg := testConfig(t)
	cfg.AutoPriceSync = true
	store, err := openStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SaveModelPrices(map[string]ModelPrice{
		"gpt-5.6-sol": {Input: 99, Output: 199},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Record(normalizedUsage{
		Dimensions:  Dimensions{Provider: "openai", Model: "gpt-5.6-sol"},
		RequestedAt: time.Now().UTC(),
		Counters:    Counters{Requests: 1, InputTokens: 100},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Record(normalizedUsage{
		Dimensions:  Dimensions{Provider: "anthropic", Model: "claude-opus-5-5", Alias: "gemini-3.8-flash"},
		RequestedAt: time.Now().UTC(),
		Counters:    Counters{Requests: 1, InputTokens: 100},
	}); err != nil {
		t.Fatal(err)
	}

	runtime := &pluginRuntime{
		store:            store,
		config:           cfg,
		modelsDevFetcher: &modelsDevFetcher{client: server.Client(), url: server.URL},
		autoSyncDebounce: 15 * time.Millisecond,
	}
	defer runtime.shutdown()
	runtime.restartAutoPriceSync(cfg)

	deadline := time.Now().Add(2 * time.Second)
	for {
		book, queryErr := store.QueryPriceBook()
		if queryErr != nil {
			t.Fatal(queryErr)
		}
		if _, ok1 := book.Prices["claude-opus-5-5"]; ok1 {
			if _, ok2 := book.Prices["gemini-3.8-flash"]; ok2 {
				if book.Prices["gpt-5.6-sol"].Input != 99 || book.Prices["gpt-5.6-sol"].Source != priceSourceManual {
					t.Fatalf("manual override was overwritten: %+v", book.Prices["gpt-5.6-sol"])
				}
				if book.Prices["claude-opus-5-5"].Input != 5 || book.Prices["gemini-3.8-flash"].Input != 0.75 {
					t.Fatalf("unexpected auto-synced prices: %+v", book.Prices)
				}
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for startup auto-sync; prices = %+v", book.Prices)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func TestAutoPriceSyncNewUsageModelUsesCacheAndRetriesOnMappingChange(t *testing.T) {
	var fetches int
	var fetchMu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		fetchMu.Lock()
		fetches++
		fetchMu.Unlock()
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{
			"openai":{"id":"openai","models":{"gpt-5.6-sol":{"cost":{"input":4,"output":20}}}},
			"google":{"id":"google","models":{"gemini-3.8-flash":{"cost":{"input":0.75,"output":3.75}}}}
		}`))
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.SyncOnRecord = true
	cfg.AutoPriceSync = true
	store, err := openStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	runtime := &pluginRuntime{
		store:            store,
		config:           cfg,
		routes:           registeredRoutes{pluginID: "test", pricesPath: "/v0/management/plugins/test/prices"},
		modelsDevFetcher: &modelsDevFetcher{client: server.Client(), url: server.URL},
		autoSyncDebounce: 20 * time.Millisecond,
	}
	defer runtime.shutdown()
	runtime.restartAutoPriceSync(cfg)

	record := func(model string) {
		raw, _ := json.Marshal(map[string]any{
			"provider": "openai",
			"model":    model,
			"detail":   map[string]any{"input_tokens": 1000, "output_tokens": 100},
		})
		if _, handleErr := runtime.handleUsage(raw); handleErr != nil {
			t.Fatal(handleErr)
		}
	}

	// First new model triggers one fetch and prices it.
	record("gpt-5.6-sol")
	waitForPrice := func(model string, wantInput float64) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for {
			book, queryErr := store.QueryPriceBook()
			if queryErr != nil {
				t.Fatal(queryErr)
			}
			if price, ok := book.Prices[model]; ok && price.Input == wantInput {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for model %q price %.2f; prices=%+v", model, wantInput, book.Prices)
			}
			time.Sleep(15 * time.Millisecond)
		}
	}
	waitForPrice("gpt-5.6-sol", 4)

	// Second new model uses the warm in-memory catalog cache (no second HTTP fetch).
	record("gemini-3.8-flash")
	waitForPrice("gemini-3.8-flash", 0.75)

	// Unknown model does not cause repeated network fetches.
	for range 4 {
		record("my-unlisted-model")
	}
	time.Sleep(80 * time.Millisecond)

	fetchMu.Lock()
	totalFetches := fetches
	fetchMu.Unlock()
	if totalFetches != 1 {
		t.Fatalf("expected 1 cached catalog fetch across new/unknown models, got %d", totalFetches)
	}

	// Saving a mapping clears unmatched cache and triggers automatic pricing for my-unlisted-model.
	rawSave, _ := json.Marshal(pluginapi.ManagementRequest{
		Method:  http.MethodPut,
		Path:    runtime.routes.pricesPath,
		Headers: http.Header{"Content-Type": []string{"application/json"}},
		Body:    []byte(`{"merge":true,"prices":{},"sync_settings":{"mappings":[{"source":"my-unlisted-model","target":"gpt-5.6-sol"}]}}`),
	})
	resp, err := runtime.handleManagement(rawSave)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("save mapping response = %+v, err=%v", resp, err)
	}
	waitForPrice("my-unlisted-model", 4)
}


func TestSaveDeleteWithUnchangedSyncSettingsDoesNotImmediatelyResurrect(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"openai":{"id":"openai","models":{"gpt-5.6-sol":{"cost":{"input":4,"output":20}}}}}`))
	}))
	defer server.Close()

	cfg := testConfig(t)
	cfg.SyncOnRecord = true
	cfg.AutoPriceSync = true
	store, err := openStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Record(normalizedUsage{
		Dimensions:  Dimensions{Provider: "openai", Model: "gpt-5.6-sol"},
		RequestedAt: time.Now().UTC(),
		Counters:    Counters{Requests: 1},
	}); err != nil {
		t.Fatal(err)
	}
	runtime := &pluginRuntime{
		store:            store,
		config:           cfg,
		routes:           registeredRoutes{pluginID: "test", pricesPath: "/v0/management/plugins/test/prices"},
		modelsDevFetcher: &modelsDevFetcher{client: server.Client(), url: server.URL},
		autoSyncDebounce: 15 * time.Millisecond,
	}
	defer runtime.shutdown()
	runtime.restartAutoPriceSync(cfg)

	deadline := time.Now().Add(2 * time.Second)
	var syncedBook ModelPricesResponse
	for {
		book, queryErr := store.QueryPriceBook()
		if queryErr != nil {
			t.Fatal(queryErr)
		}
		if _, ok := book.Prices["gpt-5.6-sol"]; ok {
			syncedBook = book
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for startup auto-sync")
		}
		time.Sleep(15 * time.Millisecond)
	}

	savePayload, _ := json.Marshal(map[string]any{
		"merge":         true,
		"prices":        map[string]any{},
		"deleted":       []string{"gpt-5.6-sol"},
		"sync_settings": syncedBook.SyncSettings,
	})
	rawSave, _ := json.Marshal(pluginapi.ManagementRequest{
		Method:  http.MethodPut,
		Path:    runtime.routes.pricesPath,
		Headers: http.Header{"Content-Type": []string{"application/json"}},
		Body:    savePayload,
	})
	resp, err := runtime.handleManagement(rawSave)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("delete save response = %+v, err=%v", resp, err)
	}

	time.Sleep(80 * time.Millisecond)
	after, err := store.QueryPriceBook()
	if err != nil {
		t.Fatal(err)
	}
	if _, resurrected := after.Prices["gpt-5.6-sol"]; resurrected {
		t.Fatalf("deleted models.dev entry was immediately resurrected on unchanged sync_settings save")
	}
}

func TestModelsDevCatalogCacheDoesNotBackoffOnContextCanceled(t *testing.T) {
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		calls++
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"openai":{"id":"openai","models":{"m":{"cost":{"input":1,"output":2}}}}}`))
	}))
	defer server.Close()

	cache := &modelsDevCatalogCache{}
	fetcher := &modelsDevFetcher{client: server.Client(), url: server.URL}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	now := time.Now().UTC()
	if _, _, err := cache.get(canceledCtx, fetcher, false, now); err == nil {
		t.Fatal("expected canceled error")
	}
	catalog, _, err := cache.get(context.Background(), fetcher, false, now.Add(time.Second))
	if err != nil {
		t.Fatalf("subsequent fetch after context.Canceled was poisoned by backoff: %v", err)
	}
	if catalog["openai"].Models["m"].Cost.Input != 1 || calls == 0 {
		t.Fatalf("unexpected catalog after retry: %+v, calls=%d", catalog, calls)
	}
}
