// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// LogsConfig configures the logs Function of one namespace.
type LogsConfig struct {
	// ObservedTimePaging selects events by source time and pages by unique journal
	// realtime. The caller must guarantee unique timestamps across the files
	// selected by each query. A single SDK Log chain guarantees uniqueness.
	ObservedTimePaging bool
	// Dir is the namespace directory, normally NamespaceDir(namespace). Each subdirectory is one log source.
	Dir string
	// Method is the method ID the handler answers.
	Method string
	// FunctionName is the public Function name.
	FunctionName string
	// SourceSelectorName and SourceSelectorHelp label the source (owner) selector.
	SourceSelectorName string
	SourceSelectorHelp string
	// DefaultFacets are used when a request omits facets or sends an empty list.
	DefaultFacets []string
	// DefaultViewKeys are the columns shown by default.
	DefaultViewKeys []string
	// DefaultHistogram is the field the histogram groups by.
	DefaultHistogram string
	// VisibleColumns are columns forced visible in data responses.
	VisibleColumns []string
	// CompareColumns maps a column to the column that holds an earlier version of its value. Data responses
	// declare each pair whose columns are both present, so the dashboard can offer a comparison.
	CompareColumns map[string]string
	// SQLColumns are the columns that hold SQL text. Data responses declare them, so the dashboard can highlight it.
	SQLColumns []string
	// FieldNames maps journal fields to the names the dashboard shows for their columns, facets and histograms.
	// Responses then ask the dashboard to show names instead of field keys; requests and selections keep using the
	// keys. A field without a name shows its key.
	FieldNames map[string]string
	// RowLinks are offered on the rows of data responses that have every column they read. Their sources are row
	// columns: a logs Function has no job selector to copy.
	RowLinks []funcapi.RowLink
	// Subject starts error messages, such as "<Subject> logs query failed".
	Subject string
	// Help, when set, replaces the journal SDK's generic help in responses.
	Help string
}

// JournalFunction builds the configured journal SDK Function with its default paging semantics.
func (c LogsConfig) JournalFunction() sdkjournal.NetdataJournalFunction {
	cfg := sdkjournal.SystemdJournalNetdataFunctionConfig()
	cfg.FunctionName = c.FunctionName
	cfg.SourceSelectorName = c.SourceSelectorName
	cfg.SourceSelectorHelp = c.SourceSelectorHelp
	cfg.DefaultFacets = c.DefaultFacets
	cfg.DefaultViewKeys = c.DefaultViewKeys
	cfg.DefaultHistogram = c.DefaultHistogram
	return sdkjournal.NewNetdataJournalFunction(cfg, sdkjournal.SystemdJournalProfile{})
}

// LogsHandler answers raw logs Function requests over one namespace directory.
type LogsHandler struct {
	cfg LogsConfig
	run func(string, []byte, sdkjournal.NetdataFunctionRunOptions) (map[string]any, error)
}

var _ funcapi.RawMethodHandler = (*LogsHandler)(nil)

func NewLogsHandler(cfg LogsConfig) *LogsHandler {
	logs := cfg.JournalFunction()
	run := logs.RunDirectoryRequestBytesWithOptions
	if cfg.ObservedTimePaging {
		run = logs.WithObservedTimePaging().RunDirectoryRequestBytesWithOptions
	}
	return &LogsHandler{cfg: cfg, run: run}
}

func (h *LogsHandler) MethodParams(context.Context, string) ([]funcapi.ParamConfig, error) {
	return nil, nil
}

func (h *LogsHandler) Handle(_ context.Context, method string, _ funcapi.ResolvedParams) *funcapi.FunctionResponse {
	return funcapi.NotFoundResponse(method)
}

func (h *LogsHandler) HandleRaw(ctx context.Context, req funcapi.RawMethodRequest) *funcapi.FunctionResponse {
	return h.handleRaw(ctx, req, nil)
}

// HandleRawWithFiles also returns the journal paths the SDK discovered for
// the request, in discovery order and before source or time filters.
func (h *LogsHandler) HandleRawWithFiles(ctx context.Context, req funcapi.RawMethodRequest) (*funcapi.FunctionResponse, []string) {
	var paths []string
	resp := h.handleRaw(ctx, req, &paths)
	return resp, paths
}

func (h *LogsHandler) handleRaw(ctx context.Context, req funcapi.RawMethodRequest, paths *[]string) *funcapi.FunctionResponse {
	if req.Method != h.cfg.Method {
		return funcapi.NotFoundResponse(req.Method)
	}
	root := h.cfg.Dir
	if err := h.validateRoot(root); err != nil {
		return funcapi.UnavailableResponse(err.Error())
	}
	payload := h.requestPayload(req)
	if err := validateRequestPayload(payload); err != nil {
		return funcapi.ErrorResponse(400, "%s logs query failed: %v", h.cfg.Subject, err)
	}

	state := &sourceState{root: root, paths: paths}
	var resp map[string]any
	err := catchFault(func() (err error) {
		resp, err = h.run(root, payload, runOptions(ctx, req.Timeout, state))
		return err
	})
	if errors.Is(err, errJournalFault) {
		return funcapi.UnavailableResponse(h.cfg.Subject + " logs query failed: " + err.Error())
	}
	if err != nil {
		return funcapi.ErrorResponse(400, "%s logs query failed: %v", h.cfg.Subject, err)
	}
	for _, key := range h.cfg.VisibleColumns {
		setColumnVisible(resp, key)
	}
	for key, earlier := range h.cfg.CompareColumns {
		setColumnCompare(resp, key, earlier)
	}
	for _, key := range h.cfg.SQLColumns {
		setColumnSQL(resp, key)
	}
	if len(h.cfg.FieldNames) > 0 {
		setFieldNames(resp, h.cfg.FieldNames)
	}
	if !req.Info {
		setRowLinks(resp, h.cfg.RowLinks)
	}
	if h.cfg.Help != "" {
		resp["help"] = h.cfg.Help
	}
	return funcapi.RawResponse(resp)
}

func (h *LogsHandler) Cleanup(context.Context) {
	// No owned resources: the SDK journal function is stateless between calls.
}

func (h *LogsHandler) requestPayload(req funcapi.RawMethodRequest) []byte {
	if req.Info {
		return []byte(`{"info":true}`)
	}
	if len(bytes.TrimSpace(req.Payload)) == 0 {
		return []byte(`{}`)
	}
	return h.withDefaultFacets(req.Payload)
}

// withDefaultFacets replaces an explicitly empty facets list with the defaults. Anything it cannot rewrite is passed
// through for the SDK to accept or reject.
func (h *LogsHandler) withDefaultFacets(payload []byte) []byte {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(payload, &object); err != nil {
		return payload
	}
	facetsRaw, ok := object["facets"]
	if !ok {
		return payload
	}
	var facets []json.RawMessage
	if err := json.Unmarshal(facetsRaw, &facets); err != nil || len(facets) != 0 {
		return payload
	}
	defaultFacets, err := json.Marshal(h.cfg.DefaultFacets)
	if err != nil {
		return payload
	}
	object["facets"] = defaultFacets
	normalized, err := json.Marshal(object)
	if err != nil {
		return payload
	}
	return normalized
}

func setColumnVisible(resp map[string]any, key string) {
	if column, ok := responseColumn(resp, key); ok {
		column["visible"] = true
	}
}

func setColumnCompare(resp map[string]any, key, earlier string) {
	column, ok := responseColumn(resp, key)
	if !ok {
		return
	}
	if _, ok := responseColumn(resp, earlier); ok {
		column["compare_with"] = earlier
	}
}

func setColumnSQL(resp map[string]any, key string) {
	column, ok := responseColumn(resp, key)
	if !ok {
		return
	}
	if options, ok := column["value_options"].(map[string]any); ok {
		options["transform"] = funcapi.FieldTransformSQL.String()
	}
}

// setFieldNames gives the response's fields their display names: the columns, the facets and the histograms of a
// full or a delta response. The journal SDK names each after its field key and asks the dashboard to show keys.
func setFieldNames(resp map[string]any, names map[string]string) {
	resp["show_ids"] = false
	if columns, ok := resp["columns"].(map[string]any); ok {
		for key, column := range columns {
			setEntryName(column, key, names)
		}
	}
	for _, key := range []string{"facets", "facets_delta", "available_histograms"} {
		entries, _ := resp[key].([]any)
		for _, entry := range entries {
			setEntryName(entry, "", names)
		}
	}
	for _, key := range []string{"histogram", "histogram_delta"} {
		setEntryName(resp[key], "", names)
		setHistogramTitle(resp[key], names)
	}
}

// setHistogramTitle puts the display name into the title of the chart, which ends with the key of the field.
func setHistogramTitle(raw any, names map[string]string) {
	histogram, _ := raw.(map[string]any)
	key, _ := histogram["id"].(string)
	chart, _ := histogram["chart"].(map[string]any)
	view, _ := chart["view"].(map[string]any)
	title, _ := view["title"].(string)
	if name, ok := names[key]; ok {
		if prefix, ok := strings.CutSuffix(title, key); ok {
			view["title"] = prefix + name
		}
	}
}

// setEntryName names a column, keyed by its map key, or a facet or histogram, keyed by its "id".
func setEntryName(raw any, key string, names map[string]string) {
	entry, ok := raw.(map[string]any)
	if !ok {
		return
	}
	if key == "" {
		key, _ = entry["id"].(string)
	}
	if name, ok := names[key]; ok {
		entry["name"] = name
	}
}

// setRowLinks declares the links whose columns the response has.
func setRowLinks(resp map[string]any, links []funcapi.RowLink) {
	columns, _ := resp["columns"].(map[string]any)
	var offered []funcapi.RowLink
	for _, link := range links {
		if funcapi.ValidateRowLinks([]funcapi.RowLink{link}, columns, nil) == nil {
			offered = append(offered, link)
		}
	}
	if len(offered) > 0 {
		resp["row_links"] = offered
	}
}

func responseColumn(resp map[string]any, key string) (map[string]any, bool) {
	columns, ok := resp["columns"].(map[string]any)
	if !ok {
		return nil, false
	}
	column, ok := columns[key].(map[string]any)
	return column, ok
}

func runOptions(ctx context.Context, timeout time.Duration, state *sourceState) sdkjournal.NetdataFunctionRunOptions {
	opts := sdkjournal.DefaultNetdataFunctionRunOptions()
	if timeout > 0 {
		opts.Timeout = &timeout
	}
	opts.State = state
	opts.CancellationCallback = func() bool {
		return ctx.Err() != nil
	}
	return opts
}

func (h *LogsHandler) validateRoot(root string) error {
	info, err := os.Stat(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return errors.New(h.cfg.Subject + " direct journal output has no sources")
		}
		return errors.New(h.cfg.Subject + " direct journal output is unavailable: " + err.Error())
	}
	if !info.IsDir() {
		return errors.New(h.cfg.Subject + " direct journal output path is not a directory")
	}
	return nil
}

func validateRequestPayload(payload []byte) error {
	var value any
	if err := json.Unmarshal(payload, &value); err != nil {
		return err
	}
	if _, ok := value.(map[string]any); !ok {
		return errors.New("Netdata function request must be a JSON object")
	}
	return nil
}

// sourceState names each journal file's source after its owner directory: the first path segment under root.
type sourceState struct {
	root  string
	paths *[]string
}

func (s *sourceState) FileMetadata(path string) *sdkjournal.NetdataJournalFileMetadata {
	if s.paths != nil {
		*s.paths = append(*s.paths, path)
	}
	rel, err := filepath.Rel(s.root, path)
	if err != nil {
		return nil
	}
	rel = filepath.Clean(rel)
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return nil
	}

	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) == 0 || parts[0] == "" {
		return nil
	}

	sourceType := uint64(sdkjournal.NetdataSourceTypeAll)
	return &sdkjournal.NetdataJournalFileMetadata{
		SourceType: &sourceType,
		SourceName: parts[0],
	}
}

func (s *sourceState) UpdateFileJournalVsRealtimeDeltaUsec(string, uint64) {
	// Per-file reader lag metrics are not published.
}
