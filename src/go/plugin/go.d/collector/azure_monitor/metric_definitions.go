// SPDX-License-Identifier: GPL-3.0-or-later

package azure_monitor

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"
	"time"
)

type definitionKey struct{ resourceID, namespace string }

// Keep the spelling returned by discovery for the wire request, but compare ARM identities case-insensitively.
func (k definitionKey) canonical() definitionKey {
	return definitionKey{strings.ToLower(k.resourceID), strings.ToLower(k.namespace)}
}

type metricAvailability struct{ TimeGrain string }

type metricDefinition struct {
	Name                      struct{ Value string }
	SupportedAggregationTypes []string
	MetricAvailabilities      []metricAvailability
}
type metricDefinitions map[string]metricDefinition

func (c *managementClient) definitionHeld(key definitionKey, now time.Time) bool {
	return !c.reads.hold(armDefinitionsRequest(key), now).until.IsZero()
}

func (c *managementClient) listMetricDefinitions(ctx context.Context, key definitionKey) (metricDefinitions, error) {
	endpoint, err := url.Parse(c.Endpoint())
	if err != nil {
		return nil, err
	}
	endpoint.Path = strings.TrimRight(endpoint.Path, "/") + "/" + strings.Trim(key.resourceID, "/") + "/providers/Microsoft.Insights/metricDefinitions"
	endpoint.RawQuery = url.Values{"api-version": {"2023-10-01"}, "metricnamespace": {key.namespace}}.Encode()
	var result struct{ Value []metricDefinition }
	if err := c.get(ctx, endpoint, armDefinitionsRequest(key), &result); err != nil {
		return nil, err
	}
	if result.Value == nil {
		return nil, errors.New("missing value in Azure metric definitions response")
	}
	defs := make(metricDefinitions, len(result.Value))
	for _, d := range result.Value {
		if d.Name.Value == "" {
			return nil, errors.New("unnamed Azure metric definition")
		}
		defs[stringsLowerTrim(d.Name.Value)] = d
	}
	return defs, nil
}

func (defs metricDefinitions) supports(name, aggregation, grain string) bool {
	d, ok := defs[stringsLowerTrim(name)]
	if !ok {
		return false
	}
	if len(d.SupportedAggregationTypes) > 0 && !slices.ContainsFunc(d.SupportedAggregationTypes, func(value string) bool {
		return strings.EqualFold(value, aggregation)
	}) {
		return false
	}
	return len(d.MetricAvailabilities) == 0 || slices.ContainsFunc(d.MetricAvailabilities, func(a metricAvailability) bool {
		return strings.EqualFold(a.TimeGrain, grain)
	})
}
