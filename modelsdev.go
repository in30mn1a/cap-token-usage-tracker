package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	modelsDevCatalogURL       = "https://models.dev/api.json"
	modelsDevRequestTimeout   = 15 * time.Second
	modelsDevMaxResponseSize  = 16 << 20
	modelsDevMaxModels        = 20_000
	modelsDevCatalogFreshTTL  = 6 * time.Hour
	modelsDevRetryBackoff     = 5 * time.Minute
	modelsDevNewModelDebounce = 2 * time.Second
)

type priceSyncOptions struct {
	IncludeObserved bool
	UseCache        bool
	SkipNoOp        bool
	ForceRefresh    bool
}

type modelsDevCatalogCache struct {
	mu                 sync.Mutex
	catalog            map[string]modelsDevProvider
	catalogURL         string
	fetchedAt          time.Time
	freshUntil         time.Time
	retryAfter         time.Time
	lastError          error
	unmatched          map[string]struct{}
	unmatchedCatalogAt time.Time
	unmatchedSettings  string
}

type autoPriceSyncTrigger struct {
	immediate    bool
	forceRefresh bool
}

type autoPriceSyncWorker struct {
	cancel context.CancelFunc
	done   chan struct{}
	wake   chan autoPriceSyncTrigger
}

type modelsDevFetcher struct {
	client *http.Client
	url    string
}

type modelsDevProvider struct {
	ID     string                    `json:"id"`
	Name   string                    `json:"name"`
	Label  string                    `json:"label"`
	Models map[string]modelsDevModel `json:"models"`
}

type modelsDevModel struct {
	ID           string                 `json:"id"`
	Name         string                 `json:"name"`
	Cost         *modelsDevCost         `json:"cost"`
	Experimental *modelsDevExperimental `json:"experimental"`
}

type modelsDevExperimental struct {
	Modes map[string]modelsDevMode `json:"modes"`
}

type modelsDevMode struct {
	Cost     *modelsDevCost        `json:"cost"`
	Provider modelsDevModeProvider `json:"provider"`
}

type modelsDevModeProvider struct {
	Body modelsDevModeBody `json:"body"`
}

type modelsDevModeBody struct {
	ServiceTier string `json:"service_tier"`
}

type modelsDevCost struct {
	Input      float64             `json:"input"`
	Output     float64             `json:"output"`
	CacheRead  float64             `json:"cache_read"`
	CacheWrite float64             `json:"cache_write"`
	Tiers      []modelsDevCostTier `json:"tiers"`
}

type modelsDevCostTier struct {
	Input      float64           `json:"input"`
	Output     float64           `json:"output"`
	CacheRead  float64           `json:"cache_read"`
	CacheWrite float64           `json:"cache_write"`
	Tier       modelsDevTierKind `json:"tier"`
}

type modelsDevTierKind struct {
	Type string `json:"type"`
	Size uint64 `json:"size"`
}

type modelsDevCandidate struct {
	provider string
	model    string
	price    ModelPrice
	rank     int
}

type modelsDevMatchResult struct {
	Prices    map[string]ModelPrice
	Observed  int
	Matched   int
	Unmatched int
}

func (c *modelsDevCatalogCache) get(ctx context.Context, fetcher *modelsDevFetcher, forceRefresh bool, now time.Time) (map[string]modelsDevProvider, time.Time, error) {
	if fetcher == nil {
		fetcher = newModelsDevFetcher()
	}
	c.mu.Lock()
	if c.catalogURL != "" && c.catalogURL != fetcher.url {
		c.catalog = nil
		c.fetchedAt = time.Time{}
		c.freshUntil = time.Time{}
		c.retryAfter = time.Time{}
		c.lastError = nil
		c.unmatched = nil
		c.unmatchedCatalogAt = time.Time{}
		c.unmatchedSettings = ""
	}
	if !forceRefresh && c.catalog != nil && now.Before(c.freshUntil) {
		catalog, fetchedAt := c.catalog, c.fetchedAt
		c.mu.Unlock()
		return catalog, fetchedAt, nil
	}
	if !forceRefresh && c.lastError != nil && now.Before(c.retryAfter) {
		if c.catalog != nil {
			catalog, fetchedAt := c.catalog, c.fetchedAt
			c.mu.Unlock()
			return catalog, fetchedAt, nil
		}
		err := c.lastError
		c.mu.Unlock()
		return nil, time.Time{}, err
	}
	c.mu.Unlock()

	catalog, err := fetcher.fetch(ctx)

	c.mu.Lock()
	defer c.mu.Unlock()
	if err == nil {
		c.catalog = catalog
		c.catalogURL = fetcher.url
		c.fetchedAt = now
		c.freshUntil = now.Add(modelsDevCatalogFreshTTL)
		c.retryAfter = time.Time{}
		c.lastError = nil
		c.unmatched = nil
		c.unmatchedCatalogAt = time.Time{}
		c.unmatchedSettings = ""
		return catalog, now, nil
	}
	if errors.Is(err, context.Canceled) || ctx.Err() == context.Canceled {
		return nil, time.Time{}, err
	}
	c.catalogURL = fetcher.url
	c.retryAfter = now.Add(modelsDevRetryBackoff)
	c.lastError = err
	if !forceRefresh && c.catalog != nil {
		return c.catalog, c.fetchedAt, nil
	}
	return nil, time.Time{}, err
}

func (c *modelsDevCatalogCache) shouldSkipAutoSync(comparisons []string, settingsSig string, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	inBackoff := c.lastError != nil && now.Before(c.retryAfter)
	if inBackoff && c.catalog == nil {
		return true
	}
	if c.catalog == nil || (!now.Before(c.freshUntil) && !inBackoff) || c.unmatchedSettings != settingsSig {
		return false
	}
	for _, comparison := range comparisons {
		if comparison == "" {
			continue
		}
		if _, ok := c.unmatched[comparison]; !ok {
			return false
		}
	}
	return true
}

func (c *modelsDevCatalogCache) recordUnmatched(models []string, matched map[string]ModelPrice, settings PriceSyncSettings, catalogAt time.Time) {
	if catalogAt.IsZero() {
		return
	}
	sig := priceSyncSettingsSignature(settings)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.unmatchedCatalogAt != catalogAt || c.unmatchedSettings != sig {
		c.unmatched = make(map[string]struct{})
		c.unmatchedCatalogAt = catalogAt
		c.unmatchedSettings = sig
	}
	for _, model := range models {
		if _, ok := matched[model]; ok {
			continue
		}
		if comp := comparisonModelName(model, settings); comp != "" {
			c.unmatched[comp] = struct{}{}
		}
	}
}

func (c *modelsDevCatalogCache) clearUnmatched() {
	c.mu.Lock()
	c.unmatched = nil
	c.unmatchedCatalogAt = time.Time{}
	c.unmatchedSettings = ""
	c.mu.Unlock()
}

func priceSyncSettingsSignature(settings PriceSyncSettings) string {
	encoded, err := json.Marshal(settings)
	if err != nil {
		return ""
	}
	return string(encoded)
}

func (r *pluginRuntime) ensureModelsDevCache() *modelsDevCatalogCache {
	r.autoSyncMu.Lock()
	defer r.autoSyncMu.Unlock()
	if r.modelsDevCache == nil {
		r.modelsDevCache = &modelsDevCatalogCache{}
	}
	return r.modelsDevCache
}

func (r *pluginRuntime) clearModelsDevUnmatched() {
	r.autoSyncMu.Lock()
	cache := r.modelsDevCache
	r.autoSyncMu.Unlock()
	if cache != nil {
		cache.clearUnmatched()
	}
}

func (r *pluginRuntime) updatePriceLookupCache(epoch uint64, book ModelPricesResponse) {
	resolver := newModelPriceResolver(book.Prices, book.SyncSettings)
	sig := priceSyncSettingsSignature(resolver.settings)
	r.priceLookupMu.Lock()
	defer r.priceLookupMu.Unlock()
	if r.priceLookupLoaded {
		if epoch < r.priceLookupEpoch {
			return
		}
		if epoch == r.priceLookupEpoch && book.Revision < r.priceLookupRev {
			return
		}
	}
	r.priceLookupLoaded = true
	r.priceLookupEpoch = epoch
	r.priceLookupRev = book.Revision
	r.priceResolver = resolver
	r.priceSettingsSig = sig
}

func (r *pluginRuntime) resetPriceLookupCache() {
	r.priceLookupMu.Lock()
	r.priceLookupLoaded = false
	r.priceLookupEpoch = 0
	r.priceLookupRev = 0
	r.priceResolver = modelPriceResolver{}
	r.priceSettingsSig = ""
	r.priceLookupMu.Unlock()
}

func (r *pluginRuntime) autoPriceSyncRunning() bool {
	r.autoSyncMu.Lock()
	running := r.autoSync != nil
	r.autoSyncMu.Unlock()
	return running
}

func (r *pluginRuntime) restartAutoPriceSync(config Config) {
	r.stopAutoPriceSync()
	if !config.AutoPriceSync {
		return
	}
	r.mu.RLock()
	store := r.store
	epoch := r.storeEpoch
	debounce := r.autoSyncDebounce
	r.mu.RUnlock()
	if store == nil {
		return
	}
	if book, err := store.QueryPriceBook(); err == nil {
		r.updatePriceLookupCache(epoch, book)
	}
	interval := config.AutoPriceSyncInterval
	if interval <= 0 {
		interval = defaultAutoPriceSyncInterval
	}
	if debounce <= 0 {
		debounce = modelsDevNewModelDebounce
	}
	ctx, cancel := context.WithCancel(context.Background())
	worker := &autoPriceSyncWorker{
		cancel: cancel,
		done:   make(chan struct{}),
		wake:   make(chan autoPriceSyncTrigger, 1),
	}
	r.autoSyncMu.Lock()
	r.autoSync = worker
	r.autoSyncMu.Unlock()

	go r.runAutoPriceSyncLoop(ctx, worker, interval, debounce)
}

func (r *pluginRuntime) stopAutoPriceSync() {
	r.autoSyncMu.Lock()
	worker := r.autoSync
	r.autoSync = nil
	r.autoSyncMu.Unlock()
	if worker == nil {
		return
	}
	worker.cancel()
	<-worker.done
}

func (r *pluginRuntime) triggerAutoPriceSync(immediate, forceRefresh bool) {
	r.autoSyncMu.Lock()
	worker := r.autoSync
	r.autoSyncMu.Unlock()
	if worker == nil {
		return
	}
	trigger := autoPriceSyncTrigger{immediate: immediate, forceRefresh: forceRefresh}
	select {
	case worker.wake <- trigger:
	default:
		if immediate || forceRefresh {
			select {
			case existing := <-worker.wake:
				trigger.immediate = trigger.immediate || existing.immediate
				trigger.forceRefresh = trigger.forceRefresh || existing.forceRefresh
			default:
			}
			select {
			case worker.wake <- trigger:
			default:
			}
		}
	}
}

func (r *pluginRuntime) maybeScheduleAutoPriceSyncForUsage(model, alias string) {
	if !r.autoPriceSyncRunning() {
		return
	}
	model = strings.TrimSpace(model)
	alias = strings.TrimSpace(alias)
	if model == "" && alias == "" {
		return
	}
	r.priceLookupMu.RLock()
	loaded := r.priceLookupLoaded
	resolver := r.priceResolver
	settingsSig := r.priceSettingsSig
	r.priceLookupMu.RUnlock()

	if loaded {
		if model != "" {
			if _, ok := resolver.resolve(model); ok {
				return
			}
		}
		if alias != "" {
			if _, ok := resolver.resolve(alias); ok {
				return
			}
		}
		cache := r.ensureModelsDevCache()
		now := nowUTC()
		comparisons := make([]string, 0, 2)
		if model != "" {
			comparisons = append(comparisons, comparisonModelName(model, resolver.settings))
		}
		if alias != "" {
			comparisons = append(comparisons, comparisonModelName(alias, resolver.settings))
		}
		if cache.shouldSkipAutoSync(comparisons, settingsSig, now) {
			return
		}
	}
	r.triggerAutoPriceSync(false, false)
}

func (r *pluginRuntime) runAutoPriceSyncLoop(ctx context.Context, worker *autoPriceSyncWorker, interval, debounce time.Duration) {
	defer close(worker.done)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var debounceTimer *time.Timer
	var debounceC <-chan time.Time
	pendingForceRefresh := false
	armDebounce := func(forceRefresh bool) {
		pendingForceRefresh = pendingForceRefresh || forceRefresh
		if debounceTimer == nil {
			debounceTimer = time.NewTimer(debounce)
			debounceC = debounceTimer.C
		}
	}
	stopDebounce := func() {
		if debounceTimer != nil {
			if !debounceTimer.Stop() {
				select {
				case <-debounceTimer.C:
				default:
				}
			}
			debounceTimer = nil
			debounceC = nil
		}
		pendingForceRefresh = false
	}
	defer stopDebounce()

	runOnce := func(forceRefresh bool) {
		_, err := r.syncModelsDevWithOptions(ctx, nil, nil, priceSyncOptions{
			IncludeObserved: true,
			UseCache:        !forceRefresh,
			SkipNoOp:        true,
			ForceRefresh:    forceRefresh,
		})
		if err != nil && ctx.Err() == nil && errorHTTPStatus(err) == http.StatusConflict {
			armDebounce(forceRefresh)
		}
	}

	// Startup sync prices any existing unpriced observed models immediately;
	// empty databases skip network I/O completely.
	runOnce(false)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			stopDebounce()
			runOnce(true)
		case trigger := <-worker.wake:
			if trigger.immediate {
				force := trigger.forceRefresh || pendingForceRefresh
				stopDebounce()
				runOnce(force)
			} else {
				armDebounce(trigger.forceRefresh)
			}
		case <-debounceC:
			force := pendingForceRefresh
			debounceTimer = nil
			debounceC = nil
			pendingForceRefresh = false
			runOnce(force)
		}
	}
}

func (r *pluginRuntime) syncModelsDev(settings *PriceSyncSettings, sourceModels []string) (ModelPricesResponse, error) {
	return r.syncModelsDevWithOptions(context.Background(), settings, sourceModels, priceSyncOptions{
		IncludeObserved: false,
		ForceRefresh:    true,
	})
}

func (r *pluginRuntime) syncModelsDevWithOptions(ctx context.Context, settings *PriceSyncSettings, sourceModels []string, opts priceSyncOptions) (ModelPricesResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	r.priceSyncMu.Lock()
	if r.priceSyncing {
		r.priceSyncMu.Unlock()
		return ModelPricesResponse{}, withStatus(http.StatusConflict, "model price synchronization is already running")
	}
	r.priceSyncing = true
	r.priceSyncMu.Unlock()
	defer func() {
		r.priceSyncMu.Lock()
		r.priceSyncing = false
		r.priceSyncMu.Unlock()
	}()

	r.mu.RLock()
	store := r.store
	epoch := r.storeEpoch
	fetcher := r.modelsDevFetcher
	r.mu.RUnlock()
	if store == nil {
		return ModelPricesResponse{}, withStatus(http.StatusServiceUnavailable, "plugin storage is not initialized")
	}
	priceBook, err := store.QueryPriceBook()
	if err != nil {
		return ModelPricesResponse{}, err
	}
	activeSettings := priceBook.SyncSettings
	if settings != nil {
		activeSettings, err = normalizePriceSyncSettings(*settings)
		if err != nil {
			return ModelPricesResponse{}, withStatus(http.StatusBadRequest, "%v", err)
		}
	}

	collectTargets := func(book ModelPricesResponse) ([]string, error) {
		if !opts.IncludeObserved {
			return normalizeSyncModels(sourceModels)
		}
		observed, obsErr := store.ObservedModels()
		if obsErr != nil {
			return nil, obsErr
		}
		combined := make([]string, 0, len(sourceModels)+len(observed)+len(book.Prices))
		combined = append(combined, sourceModels...)
		combined = append(combined, observed...)
		for model, price := range book.Prices {
			if price.Source == priceSourceModelsDev {
				combined = append(combined, model)
			}
		}
		return normalizeSyncModelsAllowEmpty(combined)
	}

	models, err := collectTargets(priceBook)
	if err != nil {
		return ModelPricesResponse{}, withStatus(http.StatusBadRequest, "%v", err)
	}
	if opts.IncludeObserved && len(models) == 0 {
		if opts.SkipNoOp {
			r.updatePriceLookupCache(epoch, priceBook)
			return priceBook, nil
		}
		return ModelPricesResponse{}, withStatus(http.StatusBadRequest, "model synchronization requires at least one CLIProxyAPI or observed model")
	}

	if fetcher == nil {
		fetcher = newModelsDevFetcher()
	}
	cache := r.ensureModelsDevCache()
	fetchCtx, cancel := context.WithTimeout(ctx, modelsDevRequestTimeout)
	defer cancel()
	now := nowUTC()
	catalog, fetchedAt, err := cache.get(fetchCtx, fetcher, opts.ForceRefresh || !opts.UseCache, now)
	if err != nil {
		return ModelPricesResponse{}, publicModelsDevError(err)
	}

	applyOnce := func(book ModelPricesResponse, targetModels []string) (ModelPricesResponse, error) {
		r.mu.RLock()
		currentEpoch := r.storeEpoch
		currentStore := r.store
		r.mu.RUnlock()
		if currentEpoch != epoch || currentStore != store {
			return ModelPricesResponse{}, withStatus(http.StatusConflict, "plugin storage changed while synchronization was running")
		}
		currentSettings := book.SyncSettings
		if settings != nil {
			currentSettings = activeSettings
		}
		appliedAt := nowUTC()
		matched, matchErr := matchModelsDevPrices(catalog, targetModels, currentSettings, appliedAt)
		if matchErr != nil {
			return ModelPricesResponse{}, withStatus(http.StatusBadGateway, "models.dev returned an invalid price catalog")
		}
		cache.recordUnmatched(targetModels, matched.Prices, currentSettings, fetchedAt)
		metadata := PriceSyncMetadata{
			Source:      priceSourceModelsDev,
			CompletedAt: appliedAt,
			Observed:    matched.Observed,
			Matched:     matched.Matched,
			Unmatched:   matched.Unmatched,
		}
		return store.ApplyModelPriceSyncWithOptions(matched.Prices, currentSettings, metadata, book.Revision, opts.SkipNoOp)
	}

	updated, err := applyOnce(priceBook, models)
	if err != nil && opts.SkipNoOp && errorHTTPStatus(err) == http.StatusConflict {
		r.mu.RLock()
		sameStore := r.storeEpoch == epoch && r.store == store
		r.mu.RUnlock()
		if sameStore {
			if latestBook, queryErr := store.QueryPriceBook(); queryErr == nil {
				if latestModels, targetErr := collectTargets(latestBook); targetErr == nil {
					if len(latestModels) == 0 {
						r.updatePriceLookupCache(epoch, latestBook)
						return latestBook, nil
					}
					updated, err = applyOnce(latestBook, latestModels)
				}
			}
		}
	}
	if err != nil {
		return ModelPricesResponse{}, err
	}
	r.updatePriceLookupCache(epoch, updated)
	return updated, nil
}

func normalizeSyncModels(input []string) ([]string, error) {
	models, err := normalizeSyncModelsAllowEmpty(input)
	if err != nil {
		return nil, err
	}
	if len(models) == 0 {
		return nil, fmt.Errorf("model synchronization requires at least one CLIProxyAPI model")
	}
	return models, nil
}

func normalizeSyncModelsAllowEmpty(input []string) ([]string, error) {
	seen := make(map[string]struct{}, len(input))
	models := make([]string, 0, len(input))
	for _, raw := range input {
		model := strings.TrimSpace(raw)
		if model == "" {
			continue
		}
		if !utf8.ValidString(model) || utf8.RuneCountInString(model) > maxDimensionRunes {
			return nil, fmt.Errorf("synchronized model name %q is invalid or too long", model)
		}
		if _, exists := seen[model]; exists {
			continue
		}
		seen[model] = struct{}{}
		models = append(models, model)
		if len(models) > maxModelPriceEntries {
			return nil, fmt.Errorf("model synchronization must contain at most %d models", maxModelPriceEntries)
		}
	}
	sort.Strings(models)
	return models, nil
}

func publicModelsDevError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return withStatus(http.StatusGatewayTimeout, "models.dev synchronization timed out")
	}
	return withStatus(http.StatusBadGateway, "models.dev synchronization failed")
}

func newModelsDevFetcher() *modelsDevFetcher {
	expected, _ := url.Parse(modelsDevCatalogURL)
	client := &http.Client{
		Timeout: modelsDevRequestTimeout,
		CheckRedirect: func(request *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return errors.New("models.dev redirected too many times")
			}
			if request.URL.Scheme != "https" || !strings.EqualFold(request.URL.Host, expected.Host) {
				return errors.New("models.dev redirect must remain on the HTTPS models.dev host")
			}
			return nil
		},
	}
	return &modelsDevFetcher{client: client, url: modelsDevCatalogURL}
}

func (f *modelsDevFetcher) fetch(ctx context.Context) (map[string]modelsDevProvider, error) {
	if f == nil || f.client == nil {
		return nil, errors.New("models.dev HTTP client is unavailable")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, f.url, nil)
	if err != nil {
		return nil, fmt.Errorf("create models.dev request: %w", err)
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "cap-token-usage-tracker/"+version)
	response, err := f.client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("fetch models.dev catalog: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch models.dev catalog: HTTP %d", response.StatusCode)
	}
	mediaType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return nil, fmt.Errorf("fetch models.dev catalog: expected application/json response")
	}

	body, err := io.ReadAll(io.LimitReader(response.Body, modelsDevMaxResponseSize+1))
	if err != nil {
		return nil, fmt.Errorf("read models.dev catalog: %w", err)
	}
	if len(body) > modelsDevMaxResponseSize {
		return nil, fmt.Errorf("read models.dev catalog: response exceeds %d bytes", modelsDevMaxResponseSize)
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	var catalog map[string]modelsDevProvider
	if err := decoder.Decode(&catalog); err != nil {
		return nil, fmt.Errorf("decode models.dev catalog: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, errors.New("decode models.dev catalog: trailing JSON value")
		}
		return nil, fmt.Errorf("decode models.dev catalog: %w", err)
	}
	if len(catalog) == 0 {
		return nil, errors.New("decode models.dev catalog: no providers found")
	}
	count := 0
	for _, provider := range catalog {
		count += len(provider.Models)
		if count > modelsDevMaxModels {
			return nil, fmt.Errorf("decode models.dev catalog: more than %d models", modelsDevMaxModels)
		}
	}
	return catalog, nil
}

func matchModelsDevPrices(catalog map[string]modelsDevProvider, observed []string, settings PriceSyncSettings, now time.Time) (modelsDevMatchResult, error) {
	normalizedSettings, err := normalizePriceSyncSettings(settings)
	if err != nil {
		return modelsDevMatchResult{}, err
	}
	priority := make(map[string]int, len(normalizedSettings.ProviderPriority))
	for rank, provider := range normalizedSettings.ProviderPriority {
		priority[provider] = rank
	}

	candidates := make(map[string]modelsDevCandidate)
	for providerKey, provider := range catalog {
		providerName := firstNonEmpty(provider.ID, provider.Name, provider.Label, providerKey)
		normalizedProvider := normalizeCatalogName(providerName)
		rank, prioritized := priority[normalizedProvider]
		if !prioritized {
			rank = len(priority)
		}
		for modelKey, model := range provider.Models {
			if model.Cost == nil {
				continue
			}
			catalogModel := firstNonEmpty(model.ID, modelKey, model.Name)
			comparison := comparisonModelName(catalogModel, normalizedSettings)
			if comparison == "" {
				continue
			}
			price := modelPriceFromModelsDev(model, normalizedProvider, catalogModel, now)
			candidate := modelsDevCandidate{provider: normalizedProvider, model: catalogModel, price: price, rank: rank}
			current, exists := candidates[comparison]
			if !exists || candidateLess(candidate, current) {
				candidates[comparison] = candidate
			}
		}
	}

	uniqueObserved := make(map[string]struct{}, len(observed))
	for _, raw := range observed {
		model := strings.TrimSpace(raw)
		if model != "" {
			uniqueObserved[model] = struct{}{}
		}
	}
	models := make([]string, 0, len(uniqueObserved))
	for model := range uniqueObserved {
		models = append(models, model)
	}
	sort.Strings(models)

	result := modelsDevMatchResult{Prices: make(map[string]ModelPrice), Observed: len(models)}
	for _, model := range models {
		candidate, ok := candidates[comparisonModelName(model, normalizedSettings)]
		if !ok {
			result.Unmatched++
			continue
		}
		result.Prices[model] = candidate.price
		result.Matched++
	}
	normalized, err := normalizeModelPrices(result.Prices)
	if err != nil {
		return modelsDevMatchResult{}, fmt.Errorf("validate synchronized model prices: %w", err)
	}
	result.Prices = normalized
	return result, nil
}

func modelPriceFromModelsDev(catalogModel modelsDevModel, provider, model string, now time.Time) ModelPrice {
	cost := *catalogModel.Cost
	price := ModelPrice{
		Input:           cost.Input,
		Output:          cost.Output,
		CacheRead:       cost.CacheRead,
		CacheCreation:   cost.CacheWrite,
		Source:          priceSourceModelsDev,
		CatalogProvider: provider,
		CatalogModel:    model,
		UpdatedAt:       now.UTC(),
	}
	for _, tier := range cost.Tiers {
		if tier.Tier.Type != "context" || tier.Tier.Size == 0 {
			continue
		}
		price.ContextTiers = append(price.ContextTiers, ContextPriceTier{
			Threshold:     tier.Tier.Size,
			Input:         tier.Input,
			Output:        tier.Output,
			CacheRead:     tier.CacheRead,
			CacheCreation: tier.CacheWrite,
		})
	}
	if catalogModel.Experimental != nil {
		modeNames := make([]string, 0, len(catalogModel.Experimental.Modes))
		for name := range catalogModel.Experimental.Modes {
			modeNames = append(modeNames, name)
		}
		sort.Strings(modeNames)
		for _, name := range modeNames {
			mode := catalogModel.Experimental.Modes[name]
			serviceTier := strings.ToLower(strings.TrimSpace(mode.Provider.Body.ServiceTier))
			if mode.Cost == nil || serviceTier == "" {
				continue
			}
			if price.ServiceTiers == nil {
				price.ServiceTiers = make(map[string]ServiceTierPrice)
			}
			if _, exists := price.ServiceTiers[serviceTier]; exists {
				continue
			}
			price.ServiceTiers[serviceTier] = serviceTierPriceFromModelsDev(*mode.Cost)
		}
	}
	return price
}

func serviceTierPriceFromModelsDev(cost modelsDevCost) ServiceTierPrice {
	price := ServiceTierPrice{
		Input: cost.Input, Output: cost.Output, CacheRead: cost.CacheRead, CacheCreation: cost.CacheWrite,
	}
	for _, tier := range cost.Tiers {
		if tier.Tier.Type != "context" || tier.Tier.Size == 0 {
			continue
		}
		price.ContextTiers = append(price.ContextTiers, ContextPriceTier{
			Threshold: tier.Tier.Size, Input: tier.Input, Output: tier.Output,
			CacheRead: tier.CacheRead, CacheCreation: tier.CacheWrite,
		})
	}
	return price
}

func comparisonModelName(value string, settings PriceSyncSettings) string {
	value = normalizeCatalogName(value)
	applyMapping := func(current string) string {
		for _, mapping := range settings.Mappings {
			if current == mapping.Source {
				return mapping.Target
			}
		}
		return current
	}
	stripSuffixes := func(current string) string {
		for {
			previous := current
			for _, suffix := range settings.IgnoredSuffixes {
				if strings.HasSuffix(current, suffix) {
					current = strings.TrimSpace(strings.TrimSuffix(current, suffix))
					break
				}
			}
			if current == previous {
				return current
			}
		}
	}
	mapped := applyMapping(value)
	stripped := stripSuffixes(mapped)
	if remapped := applyMapping(stripped); remapped != stripped {
		return stripSuffixes(remapped)
	}
	return stripped
}

func normalizeCatalogName(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	parts := strings.Split(value, "/")
	return strings.TrimSpace(parts[len(parts)-1])
}

func candidateLess(left, right modelsDevCandidate) bool {
	if left.rank != right.rank {
		return left.rank < right.rank
	}
	if left.provider != right.provider {
		return left.provider < right.provider
	}
	return left.model < right.model
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
