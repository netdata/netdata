// SPDX-License-Identifier: GPL-3.0-or-later

package azureprofiles

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	metrixselector "github.com/netdata/netdata/go/plugins/pkg/metrix/selector"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

const (
	SeriesKindGauge   = "gauge"
	SeriesKindCounter = "counter"
)

const (
	ResourceLabelValueRaw     = "raw"
	ResourceLabelValueARMName = "arm_name"
)

const (
	SelectionAuto     = "auto"
	SelectionExplicit = "explicit"

	ReaderAzureFileShares = "azure_file_shares"
	StorageAccountType    = "Microsoft.Storage/storageAccounts"
)

var (
	reResourceType     = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
	reIdentityID       = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	reResourceProperty = regexp.MustCompile(`^properties(\.[A-Za-z][A-Za-z0-9]*)+$`)
)

// ReservedLabelNames are the labels the collector sets on every resource series.
var ReservedLabelNames = []string{"resource_uid", "subscription_id", "resource_name", "resource_group", "region", "resource_type", "profile"}

var SupportedTimeGrains = map[string]time.Duration{
	"PT1M":  time.Minute,
	"PT5M":  5 * time.Minute,
	"PT15M": 15 * time.Minute,
	"PT30M": 30 * time.Minute,
	"PT1H":  time.Hour,
}

type Profile struct {
	DisplayName     string          `yaml:"display_name" json:"display_name,omitempty"`
	ResourceType    string          `yaml:"resource_type" json:"resource_type,omitempty"`
	Selection       string          `yaml:"selection,omitempty" json:"selection,omitempty"`
	Reader          string          `yaml:"reader,omitempty" json:"reader,omitempty"`
	MetricNamespace string          `yaml:"metric_namespace,omitempty" json:"metric_namespace,omitempty"`
	Metrics         []Metric        `yaml:"metrics" json:"metrics,omitempty"`
	ResourceLabels  []ResourceLabel `yaml:"resource_labels,omitempty" json:"resource_labels,omitempty"`
	ResourceStates  []ResourceState `yaml:"resource_states,omitempty" json:"resource_states,omitempty"`
	Template        charttpl.Group  `yaml:"template" json:"template"`
}

// ResourceLabel adds a series label read from an Azure Resource Graph property of each resource.
type ResourceLabel struct {
	Name     string `yaml:"name" json:"name,omitempty"`
	Property string `yaml:"property" json:"property,omitempty"`
	Value    string `yaml:"value,omitempty" json:"value,omitempty"`
}

// ResourceState exports an enum stateset from an Azure Resource Graph property
// of each resource. It reports state even when Azure Monitor has no metric data for it.
type ResourceState struct {
	ID       string        `yaml:"id" json:"id,omitempty"`
	Property string        `yaml:"property" json:"property,omitempty"`
	States   []StateOption `yaml:"states" json:"states,omitempty"`
}

type StateOption struct {
	Name  string `yaml:"name" json:"name,omitempty"`
	Value string `yaml:"value" json:"value,omitempty"`
}

type Metric struct {
	ID        string         `yaml:"id" json:"id,omitempty"`
	AzureName string         `yaml:"azure_name" json:"azure_name,omitempty"`
	TimeGrain string         `yaml:"time_grain,omitempty" json:"time_grain,omitempty"`
	Series    []MetricSeries `yaml:"series" json:"series,omitempty"`
}

type MetricSeries struct {
	Aggregation string `yaml:"aggregation" json:"aggregation,omitempty"`
	Kind        string `yaml:"kind" json:"kind,omitempty"`
}

func (p *Profile) Normalize(baseName string) error {
	p.Selection = normalizeKey(p.Selection)
	p.Reader = normalizeKey(p.Reader)
	visibleMetrics := p.visibleMetricNames(baseName)
	stateMetrics := make(map[string]struct{}, len(p.ResourceStates))
	for _, state := range p.ResourceStates {
		stateMetrics[ExportedStateName(baseName, state.ID)] = struct{}{}
	}
	normalizeGroupSelectors(baseName, visibleMetrics, stateMetrics, &p.Template)
	return nil
}

func (p Profile) Validate(prefix, baseName string) error {
	var errs []error

	if !IsValidProfileName(baseName) {
		errs = append(errs, fmt.Errorf("%s: profile basename must match %q", prefix, reIdentityID.String()))
	}
	if strings.TrimSpace(p.DisplayName) == "" {
		errs = append(errs, fmt.Errorf("%s: 'display_name' is required", prefix))
	}
	if !IsValidResourceType(p.ResourceType) {
		errs = append(errs, fmt.Errorf("%s: 'resource_type' is invalid", prefix))
	}
	if strings.TrimSpace(p.MetricNamespace) != "" && !IsValidResourceType(p.MetricNamespace) {
		errs = append(errs, fmt.Errorf("%s: 'metric_namespace' is invalid", prefix))
	}
	selection := normalizeKey(p.Selection)
	if selection != "" && selection != SelectionAuto && selection != SelectionExplicit {
		errs = append(errs, fmt.Errorf("%s: 'selection' must be one of %q or %q", prefix, SelectionAuto, SelectionExplicit))
	}
	reader := normalizeKey(p.Reader)
	switch reader {
	case "":
	case ReaderAzureFileShares:
		if selection != SelectionExplicit {
			errs = append(errs, fmt.Errorf("%s: reader %q requires 'selection: %s'", prefix, reader, SelectionExplicit))
		}
		if !strings.EqualFold(strings.TrimSpace(p.ResourceType), StorageAccountType) {
			errs = append(errs, fmt.Errorf("%s: reader %q requires resource_type %q", prefix, reader, StorageAccountType))
		}
	default:
		errs = append(errs, fmt.Errorf("%s: unsupported reader, expected %q", prefix, ReaderAzureFileShares))
	}
	if len(p.Metrics) == 0 && reader == "" {
		errs = append(errs, fmt.Errorf("%s: 'metrics' must contain at least one metric", prefix))
	}
	if len(p.Template.Metrics) > 0 {
		errs = append(errs, fmt.Errorf("%s: 'template.metrics' is collector-owned and must not be authored manually", prefix))
	}
	if countChartsInGroup(p.Template) == 0 {
		errs = append(errs, fmt.Errorf("%s: 'template' must contain at least one chart", prefix))
	}
	// Profile selector normalization handles dimension selectors only.
	if p.Template.HasChartVariables() {
		errs = append(
			errs,
			fmt.Errorf("%s: 'template': chart variables are not supported in Azure Monitor profiles", prefix),
		)
	}

	seenMetricIDs := map[string]struct{}{}
	seenAzureNames := map[string]struct{}{}
	for i, metric := range p.Metrics {
		if err := metric.validate(prefix, i); err != nil {
			errs = append(errs, err)
		}

		id := strings.ToLower(strings.TrimSpace(metric.ID))
		if id != "" {
			if _, ok := seenMetricIDs[id]; ok {
				errs = append(errs, fmt.Errorf("%s: duplicate metric id '%s'", prefix, metric.ID))
			}
			seenMetricIDs[id] = struct{}{}
		}

		azureName := strings.ToLower(strings.TrimSpace(metric.AzureName))
		if azureName != "" {
			if _, ok := seenAzureNames[azureName]; ok {
				errs = append(errs, fmt.Errorf("%s: duplicate azure metric name '%s'", prefix, metric.AzureName))
			}
			seenAzureNames[azureName] = struct{}{}
		}
	}

	seriesNames := metricSeriesNames(p.Metrics)
	if reader == ReaderAzureFileShares {
		for _, reserved := range []string{FileShareCapacityInstrument(""), FileShareCapacityMetric("")} {
			if _, ok := seriesNames[reserved]; ok {
				errs = append(errs, fmt.Errorf("%s: metric series %q is reserved by reader %q", prefix, baseName+reserved, reader))
			}
			seriesNames[reserved] = struct{}{}
		}
	}
	errs = append(errs, validateResourceLabels(prefix, p.ResourceLabels))
	errs = append(errs, validateResourceStates(prefix, p.ResourceStates, seriesNames))

	if errors.Join(errs...) == nil {
		if err := validateTemplate(prefix, baseName, p); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

func (m Metric) validate(profilePrefix string, idx int) error {
	prefix := fmt.Sprintf("%s.metrics[%d]", profilePrefix, idx)
	var errs []error

	if !IsValidIdentityID(m.ID) {
		errs = append(errs, fmt.Errorf("%s: 'id' must match %q", prefix, reIdentityID.String()))
	}
	if strings.TrimSpace(m.AzureName) == "" {
		errs = append(errs, fmt.Errorf("%s: 'azure_name' is required", prefix))
	}
	if strings.TrimSpace(m.TimeGrain) != "" {
		if _, ok := SupportedTimeGrains[strings.ToUpper(strings.TrimSpace(m.TimeGrain))]; !ok {
			errs = append(errs, fmt.Errorf("%s: unsupported time_grain '%s'", prefix, m.TimeGrain))
		}
	}
	if len(m.Series) == 0 {
		errs = append(errs, fmt.Errorf("%s: 'series' must contain at least one series", prefix))
	}

	seenAggregations := map[string]struct{}{}
	for i, series := range m.Series {
		if err := series.validate(prefix, i); err != nil {
			errs = append(errs, err)
		}
		aggregation := NormalizeAggregation(series.Aggregation)
		if aggregation == "" {
			continue
		}
		if _, ok := seenAggregations[aggregation]; ok {
			errs = append(errs, fmt.Errorf("%s: duplicate series aggregation '%s'", prefix, aggregation))
			continue
		}
		seenAggregations[aggregation] = struct{}{}
	}

	return errors.Join(errs...)
}

func (s MetricSeries) validate(metricPrefix string, idx int) error {
	prefix := fmt.Sprintf("%s.series[%d]", metricPrefix, idx)
	var errs []error

	if NormalizeAggregation(s.Aggregation) == "" {
		errs = append(errs, fmt.Errorf("%s: 'aggregation' must be one of average, minimum, maximum, total, count", prefix))
	}
	if NormalizeSeriesKind(s.Kind) == "" {
		errs = append(errs, fmt.Errorf("%s: 'kind' must be one of %q or %q", prefix, SeriesKindGauge, SeriesKindCounter))
	}

	return errors.Join(errs...)
}

func validateResourceLabels(prefix string, labels []ResourceLabel) error {
	var errs []error
	seen := map[string]struct{}{}
	for i, label := range labels {
		labelPrefix := fmt.Sprintf("%s.resource_labels[%d]", prefix, i)
		name := strings.TrimSpace(label.Name)
		if !IsValidIdentityID(name) {
			errs = append(errs, fmt.Errorf("%s: 'name' must match %q", labelPrefix, reIdentityID.String()))
		}
		for _, reserved := range ReservedLabelNames {
			if name == reserved {
				errs = append(errs, fmt.Errorf("%s: 'name' %q is reserved", labelPrefix, name))
			}
		}
		if _, ok := seen[name]; ok {
			errs = append(errs, fmt.Errorf("%s: duplicate label name %q", labelPrefix, name))
		}
		seen[name] = struct{}{}
		if !IsValidResourceProperty(label.Property) {
			errs = append(errs, fmt.Errorf("%s: 'property' must match %q", labelPrefix, reResourceProperty.String()))
		}
		if NormalizeResourceLabelValue(label.Value) == "" {
			errs = append(errs, fmt.Errorf("%s: 'value' must be one of %q or %q", labelPrefix, ResourceLabelValueRaw, ResourceLabelValueARMName))
		}
	}
	return errors.Join(errs...)
}

func metricSeriesNames(metrics []Metric) map[string]struct{} {
	names := make(map[string]struct{})
	for _, metric := range metrics {
		for _, series := range metric.Series {
			names[ExportedSeriesName("", metric.ID, series.Aggregation)] = struct{}{}
		}
	}
	return names
}

func validateResourceStates(prefix string, states []ResourceState, seriesNames map[string]struct{}) error {
	var errs []error
	seen := map[string]struct{}{}
	for i, state := range states {
		statePrefix := fmt.Sprintf("%s.resource_states[%d]", prefix, i)
		id := strings.TrimSpace(state.ID)
		if !IsValidIdentityID(id) {
			errs = append(errs, fmt.Errorf("%s: 'id' must match %q", statePrefix, reIdentityID.String()))
		}
		if _, ok := seen[id]; ok {
			errs = append(errs, fmt.Errorf("%s: duplicate state id %q", statePrefix, id))
		}
		if _, ok := seriesNames[ExportedStateName("", id)]; ok {
			errs = append(errs, fmt.Errorf("%s: id %q collides with a metric series", statePrefix, id))
		}
		seen[id] = struct{}{}
		if !IsValidResourceProperty(state.Property) {
			errs = append(errs, fmt.Errorf("%s: 'property' must match %q", statePrefix, reResourceProperty.String()))
		}
		if len(state.States) == 0 {
			errs = append(errs, fmt.Errorf("%s: 'states' must contain at least one state", statePrefix))
		}
		seenOptions := map[string]struct{}{}
		seenValues := map[string]struct{}{}
		for j, option := range state.States {
			optionPrefix := fmt.Sprintf("%s.states[%d]", statePrefix, j)
			name := strings.TrimSpace(option.Name)
			if !IsValidIdentityID(name) {
				errs = append(errs, fmt.Errorf("%s: 'name' must match %q", optionPrefix, reIdentityID.String()))
			}
			if _, ok := seenOptions[name]; ok {
				errs = append(errs, fmt.Errorf("%s: duplicate state name %q", optionPrefix, name))
			}
			seenOptions[name] = struct{}{}
			value := strings.ToLower(strings.TrimSpace(option.Value))
			if value == "" {
				errs = append(errs, fmt.Errorf("%s: 'value' is required", optionPrefix))
			} else if _, ok := seenValues[value]; ok {
				errs = append(errs, fmt.Errorf("%s: duplicate state value %q", optionPrefix, option.Value))
			}
			seenValues[value] = struct{}{}
		}
	}
	return errors.Join(errs...)
}

// ExportedStateName is the native stateset metric for one resource property.
func ExportedStateName(profileName, stateID string) string {
	return strings.TrimSpace(profileName) + "." + strings.TrimSpace(stateID)
}

// FileShareCapacityInstrument is the native measure set for one share's free capacity.
func FileShareCapacityInstrument(profileName string) string {
	return strings.TrimSpace(profileName) + ".free_capacity"
}

// FileShareCapacityMetric is the flattened bytes series selected by chart templates.
func FileShareCapacityMetric(profileName string) string {
	return FileShareCapacityInstrument(profileName) + "_bytes"
}

// FileShareUsageInstrument groups used and quota bytes. The namespace keeps
// both series distinct from user-defined metric and state IDs.
func FileShareUsageInstrument(profileName string) string {
	return strings.TrimSpace(profileName) + ".file_share.capacity"
}

// ResourcePropertyColumn is the discovery query column that carries a resource property.
// Property segments cannot contain underscores, so distinct properties never share a column.
func ResourcePropertyColumn(property string) string {
	return "nd_" + strings.ReplaceAll(strings.TrimSpace(property), ".", "_")
}

func IsValidResourceProperty(v string) bool {
	return reResourceProperty.MatchString(strings.TrimSpace(v))
}

func NormalizeResourceLabelValue(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", ResourceLabelValueRaw:
		return ResourceLabelValueRaw
	case ResourceLabelValueARMName:
		return ResourceLabelValueARMName
	default:
		return ""
	}
}

// ResourceProperties lists the resource properties a profile reads during discovery.
func (p Profile) ResourceProperties() []string {
	var properties []string
	for _, label := range p.ResourceLabels {
		properties = append(properties, strings.TrimSpace(label.Property))
	}
	for _, state := range p.ResourceStates {
		properties = append(properties, strings.TrimSpace(state.Property))
	}
	return properties
}

func ExportedSeriesName(profileName, metricID, aggregation string) string {
	return strings.TrimSpace(profileName) + "." + strings.TrimSpace(metricID) + "_" + NormalizeAggregation(aggregation)
}

func NormalizeAggregation(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "average":
		return "average"
	case "minimum", "min":
		return "minimum"
	case "maximum", "max":
		return "maximum"
	case "total", "sum":
		return "total"
	case "count":
		return "count"
	default:
		return ""
	}
}

func NormalizeSeriesKind(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case SeriesKindGauge:
		return SeriesKindGauge
	case SeriesKindCounter:
		return SeriesKindCounter
	default:
		return ""
	}
}

func IsValidIdentityID(v string) bool {
	return reIdentityID.MatchString(strings.TrimSpace(v))
}

func IsValidProfileName(v string) bool {
	return reIdentityID.MatchString(strings.TrimSpace(v))
}

func IsValidResourceType(v string) bool {
	return reResourceType.MatchString(strings.TrimSpace(v))
}

func validateTemplate(prefix, baseName string, profile Profile) error {
	root := profile.Template
	root.Metrics = profile.VisibleMetrics(baseName)

	spec := charttpl.Spec{
		Version:          charttpl.VersionV1,
		ContextNamespace: "azure_monitor",
		Groups:           []charttpl.Group{root},
	}
	yaml, err := spec.MarshalTemplate()
	if err != nil {
		return fmt.Errorf("%s.template: %w", prefix, err)
	}
	if _, err := chartengine.NewTemplateSetYAML([]byte(yaml)); err != nil {
		return fmt.Errorf("%s.template: %w", prefix, err)
	}
	return nil
}

// VisibleMetrics lists the sorted metric names available to chart selectors.
func (p Profile) VisibleMetrics(baseName string) []string {
	return slices.Sorted(maps.Keys(p.visibleMetricNames(baseName)))
}

func (p Profile) visibleMetricNames(baseName string) map[string]struct{} {
	visible := make(map[string]struct{})
	for _, metric := range p.Metrics {
		for _, series := range metric.Series {
			visible[ExportedSeriesName(baseName, metric.ID, series.Aggregation)] = struct{}{}
		}
	}
	for _, state := range p.ResourceStates {
		visible[ExportedStateName(baseName, state.ID)] = struct{}{}
	}
	if normalizeKey(p.Reader) == ReaderAzureFileShares {
		visible[FileShareCapacityMetric(baseName)] = struct{}{}
		capacity := FileShareUsageInstrument(baseName)
		visible[capacity+"_used_bytes"] = struct{}{}
		visible[capacity+"_quota_bytes"] = struct{}{}
	}
	return visible
}

func normalizeGroupSelectors(baseName string, visible, states map[string]struct{}, group *charttpl.Group) {
	if group == nil {
		return
	}

	for i := range group.Charts {
		normalizeChartSelectors(baseName, visible, states, &group.Charts[i])
	}
	for i := range group.Groups {
		normalizeGroupSelectors(baseName, visible, states, &group.Groups[i])
	}
}

func normalizeChartSelectors(baseName string, visible, states map[string]struct{}, chart *charttpl.Chart) {
	if chart == nil {
		return
	}

	for i := range chart.Dimensions {
		dim := &chart.Dimensions[i]
		dim.Selector = normalizeSelector(baseName, visible, dim.Selector)
		if strings.TrimSpace(dim.Name) != "" || strings.TrimSpace(dim.NameFromLabel) != "" {
			continue
		}
		selector, err := metrixselector.ParseCompiled(dim.Selector)
		if err != nil {
			continue // Validation reports malformed selectors.
		}
		names := selector.Meta().MetricNames
		if len(names) == 1 {
			if _, ok := states[names[0]]; ok {
				// Native statesets expose the selected state under the full metric name.
				dim.NameFromLabel = names[0]
			}
		}
	}
}

func normalizeSelector(baseName string, visible map[string]struct{}, selector string) string {
	metricName, suffix, ok := splitSelectorMetric(selector)
	if !ok {
		return selector
	}
	// A fully qualified user metric takes precedence over reader shorthand.
	if _, qualified := visible[metricName]; qualified {
		return selector
	}

	candidate := baseName + "." + metricName
	if _, ok := visible[candidate]; !ok {
		return selector
	}
	return candidate + suffix
}

func splitSelectorMetric(selector string) (metricName, suffix string, ok bool) {
	selector = strings.TrimSpace(selector)
	if selector == "" || strings.HasPrefix(selector, "{") {
		return "", "", false
	}

	if idx := strings.Index(selector, "{"); idx >= 0 {
		metricName = strings.TrimSpace(selector[:idx])
		if metricName == "" {
			return "", "", false
		}
		return metricName, selector[idx:], true
	}

	return selector, "", true
}

func countChartsInGroup(group charttpl.Group) int {
	total := len(group.Charts)
	for _, child := range group.Groups {
		total += countChartsInGroup(child)
	}
	return total
}
