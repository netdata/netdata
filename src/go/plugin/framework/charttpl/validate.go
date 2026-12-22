// SPDX-License-Identifier: GPL-3.0-or-later

package charttpl

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/netdata/netdata/go/plugins/pkg/matcher"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	metrixselector "github.com/netdata/netdata/go/plugins/pkg/metrix/selector"
)

var (
	validAlgorithms = []string{
		"absolute", "incremental", "percentage-of-absolute-row", "percentage-of-incremental-row",
	}
	validChartTypes   = []string{"line", "area", "stacked", "heatmap"}
	validAggregations = []Aggregation{AggregationSum, AggregationMin, AggregationMax, AggregationAvg}
)

// Validation contains immutable runtime artifacts derived while validating a
// spec. It is separate from Spec so validation never mutates caller-owned data.
type Validation struct {
	autogenRules []ValidatedAutogenRule
}

// ValidatedAutogenRule is an immutable compiled autogen rule.
type ValidatedAutogenRule struct {
	scope    matcher.Matcher
	selector metrixselector.Selector
}

// ScopeMatches reports whether the rule applies to a source metric family.
func (r ValidatedAutogenRule) ScopeMatches(metricName string) bool {
	return r.scope != nil && r.scope.MatchString(metricName)
}

// Selects reports whether the rule permits fallback for a source series.
func (r ValidatedAutogenRule) Selects(metricName string, labels metrix.LabelView) bool {
	return r.selector != nil && r.selector.Matches(metricName, labels)
}

// AutogenRules returns the validated compiled autogen rules.
func (v Validation) AutogenRules() []ValidatedAutogenRule {
	return slices.Clone(v.autogenRules)
}

// ValidatedCounterRawCharts is the compiled engine.autogen.counter_raw_charts
// pattern list. The zero value selects nothing.
type ValidatedCounterRawCharts struct {
	names matcher.Matcher
}

// Selects reports whether a scalar counter metric also gets a raw-value chart.
func (v ValidatedCounterRawCharts) Selects(metricName string) bool {
	return v.names != nil && v.names.MatchString(metricName)
}

// CompileCounterRawCharts validates and compiles counter raw-chart patterns.
// Each item is one glob, optionally negated with a leading `!`; items are
// evaluated in order and the first match wins. Items must not contain
// whitespace (a space would be a literal character, so "a !b" in one item
// silently matches nothing), and at least one item must be positive. Item
// errors name the item by index and value.
func CompileCounterRawCharts(patterns []string) (ValidatedCounterRawCharts, error) {
	if len(patterns) == 0 {
		return ValidatedCounterRawCharts{}, nil
	}
	var errs []error
	for i, pattern := range patterns {
		glob := strings.TrimPrefix(pattern, "!")
		switch {
		case strings.TrimSpace(pattern) == "":
			errs = append(errs, fmt.Errorf("item %d: must not be blank", i))
		case strings.IndexFunc(pattern, unicode.IsSpace) >= 0:
			errs = append(errs, fmt.Errorf("item %d (%q): must not contain whitespace; put each pattern in its own item", i, pattern))
		case glob == "":
			errs = append(errs, fmt.Errorf("item %d (%q): negation needs a pattern", i, pattern))
		default:
			if _, err := matcher.NewGlobMatcher(glob); err != nil {
				errs = append(errs, fmt.Errorf("item %d (%q): %v", i, pattern, err))
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		return ValidatedCounterRawCharts{}, err
	}
	names, err := matcher.NewSimplePatternListMatcher(patterns)
	if err != nil {
		return ValidatedCounterRawCharts{}, err
	}
	return ValidatedCounterRawCharts{names: names}, nil
}

// Validate performs semantic checks for one chart template spec.
func (s *Spec) Validate() error {
	_, err := Validate(s)
	return err
}

// Validate performs semantic checks and returns immutable derived artifacts.
func Validate(s *Spec) (Validation, error) {
	if s == nil {
		return Validation{}, semErr("", "nil spec")
	}
	var errs []error
	if s.Version != VersionV1 {
		errs = append(errs, semErr("version", fmt.Sprintf("expected %q", VersionV1)))
	}
	if len(s.Groups) == 0 {
		errs = append(errs, semErr("groups", "groups[] is required"))
	}
	rules, err := validateEngine(s.Engine)
	errs = append(errs, err)

	for i := range s.Groups {
		errs = append(errs, validateGroup(s.Groups[i], fmt.Sprintf("groups[%d]", i), nil, false, false))
	}
	return Validation{autogenRules: rules}, errors.Join(errs...)
}

func validateGroup(
	group Group,
	path string,
	inheritedMetrics map[string]struct{},
	inheritedFamily bool,
	requireFamily bool,
) error {
	var errs []error
	family := strings.TrimSpace(group.Family)
	if family == "" {
		if requireFamily {
			errs = append(errs, semErr(path+".family", "must not be empty"))
		} else if group.Family != "" {
			errs = append(errs, semErr(path+".family", "must not be whitespace-only"))
		}
	}
	effectiveFamily := inheritedFamily || family != ""
	errs = append(errs, validateChartDefaults(group.ChartDefaults, path))

	ownMetrics := make(map[string]struct{}, len(group.Metrics))
	for i, name := range group.Metrics {
		name = strings.TrimSpace(name)
		if name == "" {
			errs = append(errs, semErr(fmt.Sprintf("%s.metrics[%d]", path, i), "metric name must not be empty"))
			continue
		}
		if _, ok := ownMetrics[name]; ok {
			errs = append(errs, semErr(fmt.Sprintf("%s.metrics[%d]", path, i), fmt.Sprintf("duplicate metric %q", name)))
		}
		ownMetrics[name] = struct{}{}
	}

	effective := make(map[string]struct{}, len(inheritedMetrics)+len(ownMetrics))
	for k := range inheritedMetrics {
		effective[k] = struct{}{}
	}
	for k := range ownMetrics {
		effective[k] = struct{}{}
	}

	for i := range group.Charts {
		if !effectiveFamily && strings.TrimSpace(group.Charts[i].Family) == "" {
			errs = append(errs, semErr(fmt.Sprintf("%s.charts[%d].family", path, i),
				"must not be empty when no group family is set"))
		}
		errs = append(errs, validateChart(group.Charts[i], fmt.Sprintf("%s.charts[%d]", path, i), effective))
	}
	for i := range group.Groups {
		errs = append(errs, validateGroup(
			group.Groups[i],
			fmt.Sprintf("%s.groups[%d]", path, i),
			effective,
			effectiveFamily,
			true,
		))
	}
	return errors.Join(errs...)
}

func validateChartDefaults(defaults *ChartDefaults, path string) error {
	if defaults == nil {
		return nil
	}
	return errors.Join(
		validateLabelPromotion(defaults.LabelPromoted, path+".chart_defaults.label_promotion"),
		validateInstances(defaults.Instances, path+".chart_defaults"),
	)
}

func validateChart(chart Chart, path string, effectiveMetrics map[string]struct{}) error {
	return errors.Join(
		validateChartCore(chart, path),
		validateLabelPromotion(chart.LabelPromoted, path+".label_promotion"),
		validateLifecycle(chart.Lifecycle, path),
		validateInstances(chart.Instances, path),
		validateDimensions(chart.Dimensions, path, effectiveMetrics),
		validateVariables(chart.Variables, chart.Dimensions, path, effectiveMetrics),
	)
}

func validateChartCore(chart Chart, path string) error {
	var errs []error
	if strings.TrimSpace(chart.Title) == "" {
		errs = append(errs, semErr(path+".title", "must not be empty"))
	}
	if strings.TrimSpace(chart.Context) == "" {
		errs = append(errs, semErr(path+".context", "must not be empty"))
	}
	if strings.TrimSpace(chart.Units) == "" {
		errs = append(errs, semErr(path+".units", "must not be empty"))
	}
	if chart.Algorithm != "" && !slices.Contains(validAlgorithms, chart.Algorithm) {
		errs = append(errs, semErr(path+".algorithm", fmt.Sprintf("must be one of %v", validAlgorithms)))
	}
	if err := validateAggregation(chart.Aggregation, path+".aggregation"); err != nil {
		errs = append(errs, err)
	}
	if chart.Type != "" && !slices.Contains(validChartTypes, chart.Type) {
		errs = append(errs, semErr(path+".type", fmt.Sprintf("must be one of %v", validChartTypes)))
	}
	return errors.Join(errs...)
}

func validateLifecycle(lifecycle *Lifecycle, path string) error {
	if lifecycle == nil {
		return nil
	}
	var errs []error
	if lifecycle.MaxInstances < 0 {
		errs = append(errs, semErr(path+".lifecycle.max_instances", "must be >= 0"))
	}
	if lifecycle.ExpireAfterCycles != nil && *lifecycle.ExpireAfterCycles < 0 {
		errs = append(errs, semErr(path+".lifecycle.expire_after_cycles", "must be >= 0"))
	}
	if lifecycle.Dimensions != nil {
		if lifecycle.Dimensions.MaxDims < 0 {
			errs = append(errs, semErr(path+".lifecycle.dimensions.max_dims", "must be >= 0"))
		}
		if lifecycle.Dimensions.ExpireAfterCycles < 0 {
			errs = append(errs, semErr(path+".lifecycle.dimensions.expire_after_cycles", "must be >= 0"))
		}
	}
	return errors.Join(errs...)
}

func validateInstances(instances *Instances, path string) error {
	if instances == nil {
		return nil
	}
	if len(instances.ByLabels) == 0 && len(instances.OptionalByLabels) == 0 {
		if instances.ByLabels != nil {
			return semErr(path+".instances.by_labels", "must contain at least one token when instances is set")
		}
		if instances.OptionalByLabels != nil {
			return semErr(path+".instances.optional_by_labels", "must contain at least one label key when instances is set")
		}
		return semErr(path+".instances", "must contain at least one required or optional label")
	}

	var errs []error
	hasPositive := false
	seen := make(map[string]struct{}, len(instances.ByLabels))
	requiredKeys := make(map[string]struct{}, len(instances.ByLabels))
	includeAll := false
	for i, token := range instances.ByLabels {
		token = strings.TrimSpace(token)
		if token == "" {
			errs = append(errs, semErr(fmt.Sprintf("%s.instances.by_labels[%d]", path, i), "must not be empty"))
			continue
		}
		switch {
		case token == "*":
			hasPositive = true
			includeAll = true
		case strings.HasPrefix(token, "!"):
			key := strings.TrimPrefix(token, "!")
			if key == "" {
				errs = append(errs, semErr(fmt.Sprintf("%s.instances.by_labels[%d]", path, i), "exclude token must include label key"))
				continue
			}
			if strings.TrimSpace(key) != key {
				errs = append(errs, semErr(fmt.Sprintf("%s.instances.by_labels[%d]", path, i), "exclude token must use !label_key syntax"))
				continue
			}
			requiredKeys[key] = struct{}{}
		default:
			hasPositive = true
			requiredKeys[token] = struct{}{}
		}
		if _, ok := seen[token]; ok {
			errs = append(errs, semErr(fmt.Sprintf("%s.instances.by_labels[%d]", path, i), fmt.Sprintf("duplicate token %q", token)))
		}
		seen[token] = struct{}{}
	}
	if len(instances.ByLabels) > 0 && !hasPositive {
		errs = append(errs, semErr(path+".instances.by_labels", "must include at least one positive selector ('*' or label key)"))
	}

	seenOptional := make(map[string]struct{}, len(instances.OptionalByLabels))
	for i, raw := range instances.OptionalByLabels {
		key := strings.TrimSpace(raw)
		optionalPath := fmt.Sprintf("%s.instances.optional_by_labels[%d]", path, i)
		if key == "" {
			errs = append(errs, semErr(optionalPath, "must not be empty"))
			continue
		}
		if key == "*" || strings.HasPrefix(key, "!") {
			errs = append(errs, semErr(optionalPath, "must be an explicit label key, not a wildcard or exclusion"))
			continue
		}
		if _, ok := seenOptional[key]; ok {
			errs = append(errs, semErr(optionalPath, fmt.Sprintf("duplicate label key %q", key)))
			continue
		}
		seenOptional[key] = struct{}{}
		if includeAll {
			errs = append(errs, semErr(optionalPath, "cannot be combined with instances.by_labels wildcard"))
			continue
		}
		if _, ok := requiredKeys[key]; ok {
			errs = append(errs, semErr(optionalPath, fmt.Sprintf("label key %q conflicts with instances.by_labels", key)))
		}
	}
	return errors.Join(errs...)
}

func validateDimensions(dimensions []Dimension, path string, effectiveMetrics map[string]struct{}) error {
	if len(dimensions) == 0 {
		return semErr(path+".dimensions", "at least one dimension is required")
	}

	var errs []error
	seenDimNames := make(map[string]struct{}, len(dimensions))
	for i := range dimensions {
		d := dimensions[i]
		errs = append(
			errs,
			validateScopedSelector(d.Selector, fmt.Sprintf("%s.dimensions[%d].selector", path, i), effectiveMetrics),
		)

		name := strings.TrimSpace(d.Name)
		nameFrom := strings.TrimSpace(d.NameFromLabel)
		if d.Name != "" && name == "" {
			errs = append(errs, semErr(fmt.Sprintf("%s.dimensions[%d].name", path, i), "must not be whitespace-only"))
		}
		if d.NameFromLabel != "" && nameFrom == "" {
			errs = append(errs, semErr(fmt.Sprintf("%s.dimensions[%d].name_from_label", path, i), "must not be whitespace-only"))
		}
		if name != "" && nameFrom != "" {
			errs = append(errs, semErr(fmt.Sprintf("%s.dimensions[%d]", path, i), "use either name or name_from_label, not both"))
		}
		if name != "" {
			if _, ok := seenDimNames[name]; ok {
				errs = append(errs, semErr(fmt.Sprintf("%s.dimensions[%d].name", path, i), fmt.Sprintf("duplicate dimension name %q", name)))
			} else {
				seenDimNames[name] = struct{}{}
			}
		}
	}
	return errors.Join(errs...)
}

// validateScopedSelector checks a dimension or variable selector: it names an
// explicit metric that the current group scope declares.
func validateScopedSelector(expr, path string, effectiveMetrics map[string]struct{}) error {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return semErr(path, "must not be empty")
	}
	metricName, ok := selectorMetricName(expr)
	if !ok {
		return semErr(path, "selector must include explicit metric name")
	}
	if _, ok := effectiveMetrics[metricName]; !ok {
		return semErr(path, fmt.Sprintf("metric %q is not visible in current group scope", metricName))
	}
	return nil
}

// maxVariableNameLen is the longest name a health expression can read: the
// expression lexer keeps EVAL_MAX_VARIABLE_NAME_LENGTH-1 (299) bytes of `$name`
// (src/libnetdata/eval/eval.h), while the Agent stores up to RRDVAR_MAX_LENGTH
// (1024), so a longer variable would be stored but never read.
const maxVariableNameLen = 299

// healthBuiltinVariables are the names Netdata health resolves before the
// chart's dimensions and variables (src/health/health_variable.c), so a chart
// variable with one of these names would never be read.
var healthBuiltinVariables = []string{
	"this", "now", "after", "before", "status", "REMOVED", "UNINITIALIZED", "UNDEFINED",
	"CLEAR", "WARNING", "CRITICAL", "last_collected_t", "update_every",
}

// healthDimensionSuffixes make health strip the suffix and resolve the base
// name as a dimension before it reads a chart variable.
var healthDimensionSuffixes = []string{"_raw", "_last_collected_t"}

func validateVariables(
	variables []ChartVariable,
	dimensions []Dimension,
	path string,
	effectiveMetrics map[string]struct{},
) error {
	if len(variables) == 0 {
		return nil
	}
	staticDimNames := make(map[string]struct{}, len(dimensions))
	for _, d := range dimensions {
		if name := strings.TrimSpace(d.Name); name != "" {
			staticDimNames[name] = struct{}{}
		}
	}

	var errs []error
	seen := make(map[string]struct{}, len(variables))
	for i, v := range variables {
		varPath := fmt.Sprintf("%s.variables[%d]", path, i)
		if err := validateVariableName(v.Name); err != nil {
			errs = append(errs, semErr(varPath+".name", err.Error()))
		} else if _, ok := seen[v.Name]; ok {
			errs = append(errs, semErr(varPath+".name", fmt.Sprintf("duplicate variable name %q", v.Name)))
		} else if _, ok := staticDimNames[v.Name]; ok {
			errs = append(errs, semErr(varPath+".name", fmt.Sprintf(
				"variable %q has the name of a dimension of this chart; health would read the dimension", v.Name)))
		}
		seen[v.Name] = struct{}{}
		errs = append(errs, validateScopedSelector(v.Selector, varPath+".selector", effectiveMetrics))
	}
	return errors.Join(errs...)
}

func validateVariableName(name string) error {
	switch {
	case name == "":
		return errors.New("must not be empty")
	case len(name) > maxVariableNameLen:
		return fmt.Errorf("must be at most %d bytes", maxVariableNameLen)
	case !isVariableName(name):
		return errors.New("must start with a letter or underscore and contain only letters, digits and underscores")
	case slices.Contains(healthBuiltinVariables, name):
		return fmt.Errorf("%q is a health built-in variable", name)
	}
	for _, suffix := range healthDimensionSuffixes {
		if strings.HasSuffix(name, suffix) {
			return fmt.Errorf("must not end in %q; health reads it as a dimension selector", suffix)
		}
	}
	return nil
}

func isVariableName(name string) bool {
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c == '_', c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
		case c >= '0' && c <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

func validateAggregation(aggregation Aggregation, path string) error {
	if aggregation == "" || slices.Contains(validAggregations, aggregation) {
		return nil
	}
	return semErr(path, fmt.Sprintf("must be one of %v", validAggregations))
}

func validateEngine(engine *Engine) ([]ValidatedAutogenRule, error) {
	if engine == nil {
		return nil, nil
	}

	var errs []error
	if engine.Selector != nil {
		errs = append(errs, validateSelectorExpr(*engine.Selector, "engine.selector", false))
	}

	var rules []ValidatedAutogenRule
	if engine.Autogen != nil {
		var err error
		rules, err = CompileAutogenRules(engine.Autogen.Rules)
		if err != nil {
			errs = append(errs, err)
		}
		if _, err := CompileCounterRawCharts(engine.Autogen.CounterRawCharts); err != nil {
			errs = append(errs, semErr("engine.autogen.counter_raw_charts", err.Error()))
		}
		if engine.Autogen.MaxTypeIDLen < 0 {
			errs = append(errs, semErr("engine.autogen.max_type_id_len", "must be >= 0"))
		}
		if engine.Autogen.MaxTypeIDLen > 0 && engine.Autogen.MaxTypeIDLen < 4 {
			errs = append(errs, semErr("engine.autogen.max_type_id_len", "must be >= 4 when set"))
		}
	}

	return rules, errors.Join(errs...)
}

// CompileAutogenRules validates and compiles generic conditional autogen rules.
func CompileAutogenRules(rules []EngineAutogenRule) ([]ValidatedAutogenRule, error) {
	if len(rules) == 0 {
		return nil, nil
	}

	var errs []error
	compiled := make([]ValidatedAutogenRule, len(rules))
	for i, rule := range rules {
		path := fmt.Sprintf("engine.autogen.rules[%d]", i)
		scope := strings.TrimSpace(rule.Scope)
		if scope == "" {
			errs = append(errs, semErr(path+".scope", "must not be empty"))
		} else {
			m, err := matcher.NewSimplePatternsMatcher(scope)
			if err != nil {
				errs = append(errs, semErr(path+".scope", err.Error()))
			} else {
				compiled[i].scope = m
			}
		}

		if err := validateSelectorExpr(rule.Selector, path+".selector", true); err != nil {
			errs = append(errs, err)
		} else {
			selector, err := rule.Selector.Parse()
			if err != nil {
				errs = append(errs, semErr(path+".selector", err.Error()))
			} else {
				compiled[i].selector = selector
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return compiled, nil
}

func validateSelectorExpr(expr metrixselector.Expr, path string, requireNonEmpty bool) error {
	var errs []error
	if requireNonEmpty && expr.Empty() {
		errs = append(errs, semErr(path, "must contain at least one allow or deny selector"))
	}
	for i, item := range expr.Allow {
		if strings.TrimSpace(item) == "" {
			errs = append(errs, semErr(fmt.Sprintf("%s.allow[%d]", path, i), "must not be empty"))
		}
	}
	for i, item := range expr.Deny {
		if strings.TrimSpace(item) == "" {
			errs = append(errs, semErr(fmt.Sprintf("%s.deny[%d]", path, i), "must not be empty"))
		}
	}
	return errors.Join(errs...)
}

func validateLabelPromotion(labels []string, path string) error {
	var errs []error
	for i, label := range labels {
		if strings.TrimSpace(label) == "" {
			errs = append(errs, semErr(fmt.Sprintf("%s[%d]", path, i), "must not be empty"))
		}
	}
	return errors.Join(errs...)
}

func selectorMetricName(expr string) (string, bool) {
	s := strings.TrimSpace(expr)
	if s == "" {
		return "", false
	}
	if strings.HasPrefix(s, "{") {
		return "", false
	}
	if idx := strings.IndexByte(s, '{'); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	if s == "" {
		return "", false
	}
	return s, true
}

func semErr(path, reason string) error {
	return fmt.Errorf("%w: %v", errSemanticCheck, fieldError{
		Path:   path,
		Reason: reason,
	})
}
