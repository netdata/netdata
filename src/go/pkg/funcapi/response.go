// SPDX-License-Identifier: GPL-3.0-or-later

package funcapi

// FunctionConfig describes a Function provided by a module or process provider.
type FunctionConfig struct {
	ID string // Function ID (e.g., "top-queries")
	// FunctionName overrides the public Function name.
	// Empty uses the default "<module>:<method>" name.
	FunctionName string
	// FIXME: aliases are currently honored only for module/static Functions.
	// Job method registration still publishes only the canonical module:method name.
	Aliases      []string // Additional function names to register for this method
	Name         string   // Display name (e.g., "Top Queries")
	UpdateEvery  int      // Default UI refresh interval
	Help         string   // Description for UI
	Tags         string   // Function tags for registration; empty defaults to "top"
	ResponseType string   // Response schema type; empty defaults to "table" when dispatched
	// Version advertises the Function protocol version. Zero defaults to v3.
	// V1 is for GET-only snapshots that own both the raw request and response.
	Version int
	// TimeoutSeconds is the advertised request budget. Zero defaults to 60 seconds.
	TimeoutSeconds int

	RequireSameSpace  bool // Requires a signed-in member of the Agent's Space.
	RequireCloud      bool // Requires same-Space membership and sensitive-data access.
	RequireCommercial bool // Implies RequireCloud and also requires a commercial Space.

	// Available gates publication of agent/process-backed Functions. Nil means available.
	// Process providers are rechecked on the process tick even without jobs;
	// collector AgentFunctions are rechecked while their module has scheduled jobs.
	// Once published, later false results do not withdraw it or prevent dispatch.
	Available func() bool
	// RawRequest routes the complete Function request to a RawMethodHandler.
	// Use this for Function APIs that need raw payloads, args, or full response envelopes.
	RawRequest bool
	// ManagedInfo uses framework metadata for raw-input methods. For selectable
	// jobs, info without __job returns declarations without invoking a handler;
	// scoped info calls HandleRaw, which supplies domain RequiredParams.
	// Requires RawRequest. RawResponse still bypasses managed serialization.
	ManagedInfo bool
	// DynamicInfo calls MethodParams for structured info on a bound method.
	// Without a running available job, job-backed methods retain static info.
	// Unselected shared-job info remains static. Not valid with RawRequest.
	DynamicInfo bool
	// HasHistory advertises time-range support in managed info and data responses.
	HasHistory bool
	// AcceptedParams advertises inputs in addition to required selector IDs.
	// Requires RawRequest; structured handlers receive only resolved selectors.
	// The raw handler owns parsing and validation of these extra inputs.
	AcceptedParams []string
	RequiredParams []ParamConfig // Required parameters for this method (including __sort if used)
	// FIXME: Presentation is intentionally untyped here, while the shared UI schema
	// currently defines only topology-specific presentation payloads.
	presentation any
}

// WithPresentation returns an updated copy with optional presentation metadata attached.
// This uses builder-style value semantics so it can be chained from composite literals.
func (cfg FunctionConfig) WithPresentation(v any) FunctionConfig {
	cfg.presentation = v
	return cfg
}

// Presentation returns optional presentation metadata for the method info response.
func (cfg FunctionConfig) Presentation() any {
	return cfg.presentation
}

// FunctionResponse is the response from a module's HandleMethod.
type FunctionResponse struct {
	Status            int            // HTTP-like status code (200, 400, 403, 500, 503)
	Message           string         // Error message (if Status != 200)
	Help              string         // Help text for this response
	ResponseType      string         // Override response schema type (defaults to FunctionConfig.ResponseType)
	Columns           map[string]any // Column definitions for the table
	Data              any            // Row data: [][]any (array of arrays, ordered by column index)
	DefaultSortColumn string         // Default sort column ID

	// RawResponse is a complete Function response envelope sent unchanged.
	// When set, Status/Message/Columns/Data and framework response wrapping are ignored.
	RawResponse map[string]any

	// Optional dynamic required params (override FunctionConfig.RequiredParams)
	RequiredParams []ParamConfig

	// RowLinks are actions offered on every row of a data response; info responses never carry them.
	// Ignored with RawResponse: a raw producer writes row_links into its own envelope.
	RowLinks []RowLink

	// TimeChart is a chart over time shown with the table. Only data responses carry it, info responses never do.
	// Ignored with RawResponse: a raw producer writes histogram into its own envelope.
	TimeChart *TimeChart

	// Chart configuration for visualization (embedded for JSON compatibility)
	ChartingConfig
}

// ChartingConfig groups chart visualization settings.
// Embedded in FunctionResponse - JSON fields are promoted to top level.
type ChartingConfig struct {
	Charts        map[string]ChartConfig   // Chart definitions (chartID -> config)
	DefaultCharts DefaultCharts            // Default charts to display
	GroupBy       map[string]GroupByConfig // Group-by options (groupByID -> config)
}

// DefaultChart represents a chart with its grouping.
type DefaultChart struct {
	Chart   string // Chart ID to display
	GroupBy string // Column to group by
}

// DefaultCharts is a list of default charts.
type DefaultCharts []DefaultChart

// Build converts DefaultCharts to [][]string for JSON response.
// Output format: [["chartID", "groupByID"], ...]
func (dc DefaultCharts) Build() [][]string {
	if len(dc) == 0 {
		return nil
	}
	result := make([][]string, len(dc))
	for i, c := range dc {
		result[i] = []string{c.Chart, c.GroupBy}
	}
	return result
}

// ChartConfig defines a chart for visualization.
type ChartConfig struct {
	Name    string   `json:"name"`
	Type    string   `json:"type"`    // "stacked-bar", "line", etc.
	Columns []string `json:"columns"` // Column IDs to include in chart
}

// GroupByConfig defines a grouping option for function responses.
type GroupByConfig struct {
	Name    string   `json:"name"`
	Columns []string `json:"columns"` // Columns to group by
}
