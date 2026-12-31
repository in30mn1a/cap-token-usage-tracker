package main

import (
	"fmt"
	"time"
)

const (
	defaultDashboardPageSize = 100
	maxDashboardPageSize     = 500
	defaultTimeRangeMode     = "custom"
)

// dashboardModelShareMetrics mirrors the data-model-share-metric values of the
// donut's metric switch; the parity test keeps the two in step.
var dashboardModelShareMetrics = map[string]struct{}{
	"requests": {}, "tokens": {}, "cost": {},
}

// dashboardGranularities mirrors the <option> values of the dashboard's
// granularity select; the parity test keeps the two in step.
var dashboardGranularities = map[string]struct{}{
	"minute": {}, "hour": {}, "day": {}, "week": {}, "month": {},
}

var dashboardTimeRangeModes = map[string]struct{}{
	"custom": {}, "last_24_hours": {}, "last_7_days": {}, "last_30_days": {}, "current_month": {}, "all": {},
}

type DashboardPreferences struct {
	RequestPageSize        int      `json:"request_page_size"`
	DimensionPageSize      int      `json:"dimension_page_size"`
	HiddenRequestColumns   []string `json:"hidden_request_columns"`
	HiddenDimensionColumns []string `json:"hidden_dimension_columns"`
	TimeRangeMode          string   `json:"time_range_mode"`
	TimeRangeStart         string   `json:"time_range_start,omitempty"`
	TimeRangeEnd           string   `json:"time_range_end,omitempty"`
	// Granularity is empty until the reader picks one, which keeps the trend
	// tracking the selected range instead of pinning a stale choice.
	Granularity string `json:"granularity,omitempty"`
	// ModelShareMetric is empty until the reader picks one.
	ModelShareMetric string `json:"model_share_metric,omitempty"`
}

var requestColumnKeys = []string{
	"time", "model", "source", "service_tier", "result", "ttft_ns", "generation_ns", "tps",
	"reasoning_effort", "input_tokens", "output_tokens", "reasoning_tokens", "cache_read_tokens",
	"cache_creation_tokens", "total_tokens", "cache_hit", "cache_hit_rate", "estimated_cost", "price_source",
}

var dimensionColumnKeys = []string{
	"model", "provider", "alias", "source", "executor_type", "auth_type", "service_tier",
	"reasoning_effort", "requests", "failed_requests", "input_tokens", "output_tokens",
	"reasoning_tokens", "cache_read_tokens", "cache_creation_tokens", "total_tokens",
	"estimated_cost", "average_latency_ns", "average_ttft_ns",
}

func defaultDashboardPreferences() DashboardPreferences {
	return DashboardPreferences{
		RequestPageSize:        defaultDashboardPageSize,
		DimensionPageSize:      defaultDashboardPageSize,
		HiddenRequestColumns:   []string{},
		HiddenDimensionColumns: []string{},
		TimeRangeMode:          defaultTimeRangeMode,
	}
}

func normalizeDashboardPreferences(input DashboardPreferences) (DashboardPreferences, error) {
	if input.RequestPageSize < 1 || input.RequestPageSize > maxDashboardPageSize {
		return DashboardPreferences{}, fmt.Errorf("request_page_size must be between 1 and %d", maxDashboardPageSize)
	}
	if input.DimensionPageSize < 1 || input.DimensionPageSize > maxDashboardPageSize {
		return DashboardPreferences{}, fmt.Errorf("dimension_page_size must be between 1 and %d", maxDashboardPageSize)
	}
	hiddenRequests, err := normalizeHiddenColumns(input.HiddenRequestColumns, requestColumnKeys, "hidden_request_columns")
	if err != nil {
		return DashboardPreferences{}, err
	}
	hiddenDimensions, err := normalizeHiddenColumns(input.HiddenDimensionColumns, dimensionColumnKeys, "hidden_dimension_columns")
	if err != nil {
		return DashboardPreferences{}, err
	}
	mode := input.TimeRangeMode
	if mode == "" {
		mode = defaultTimeRangeMode
	}
	// Preferences saved before last_5_hours became last_24_hours must still load.
	if mode == "last_5_hours" {
		mode = "last_24_hours"
	}
	if _, ok := dashboardTimeRangeModes[mode]; !ok {
		return DashboardPreferences{}, fmt.Errorf("time_range_mode is unsupported")
	}
	if granularity := input.Granularity; granularity != "" {
		if _, ok := dashboardGranularities[granularity]; !ok {
			return DashboardPreferences{}, fmt.Errorf("granularity is unsupported")
		}
	}
	if metric := input.ModelShareMetric; metric != "" {
		if _, ok := dashboardModelShareMetrics[metric]; !ok {
			return DashboardPreferences{}, fmt.Errorf("model_share_metric is unsupported")
		}
	}
	start, end := "", ""
	if mode == "custom" && (input.TimeRangeStart != "" || input.TimeRangeEnd != "") {
		if input.TimeRangeStart == "" || input.TimeRangeEnd == "" {
			return DashboardPreferences{}, fmt.Errorf("time_range_start and time_range_end must be supplied together")
		}
		startTime, startLegacy, startErr := parseDashboardRangeTime(input.TimeRangeStart)
		endTime, endLegacy, endErr := parseDashboardRangeTime(input.TimeRangeEnd)
		if startErr != nil || endErr != nil || startLegacy != endLegacy ||
			(startLegacy && endTime.Before(startTime)) ||
			(!startLegacy && !startTime.Before(endTime)) {
			return DashboardPreferences{}, fmt.Errorf("custom time range must contain ordered YYYY-MM-DD dates or RFC3339 timestamps")
		}
		start, end = input.TimeRangeStart, input.TimeRangeEnd
	}
	return DashboardPreferences{
		RequestPageSize:        input.RequestPageSize,
		DimensionPageSize:      input.DimensionPageSize,
		HiddenRequestColumns:   hiddenRequests,
		HiddenDimensionColumns: hiddenDimensions,
		TimeRangeMode:          mode,
		TimeRangeStart:         start,
		TimeRangeEnd:           end,
		Granularity:            input.Granularity,
		ModelShareMetric:       input.ModelShareMetric,
	}, nil
}

func parseDashboardRangeTime(value string) (time.Time, bool, error) {
	if date, err := time.Parse("2006-01-02", value); err == nil {
		return date, true, nil
	}
	timestamp, err := time.Parse(time.RFC3339, value)
	return timestamp, false, err
}

func normalizeHiddenColumns(input, allowed []string, field string) ([]string, error) {
	allowedSet := make(map[string]struct{}, len(allowed))
	for _, key := range allowed {
		allowedSet[key] = struct{}{}
	}
	hiddenSet := make(map[string]struct{}, len(input))
	for _, key := range input {
		if _, ok := allowedSet[key]; !ok {
			return nil, fmt.Errorf("%s contains unsupported column %q", field, key)
		}
		hiddenSet[key] = struct{}{}
	}
	if len(hiddenSet) >= len(allowed) {
		return nil, fmt.Errorf("%s must leave at least one column visible", field)
	}
	normalized := make([]string, 0, len(hiddenSet))
	for _, key := range allowed {
		if _, ok := hiddenSet[key]; ok {
			normalized = append(normalized, key)
		}
	}
	return normalized, nil
}

func cloneDashboardPreferences(value DashboardPreferences) DashboardPreferences {
	value.HiddenRequestColumns = append([]string{}, value.HiddenRequestColumns...)
	value.HiddenDimensionColumns = append([]string{}, value.HiddenDimensionColumns...)
	return value
}
