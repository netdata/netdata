// SPDX-License-Identifier: GPL-3.0-or-later
package main

import (
	"github.com/prometheus/prometheus/model/histogram"
	"netdata-promql-conformance-oracle/wire"
)

const schemaVersion = wire.SchemaVersion
const referenceCommit = wire.ReferenceCommit
const referenceModule = wire.ReferenceModule

type binary64 = wire.Binary64
type floatHistogram = wire.FloatHistogram
type series = wire.Series
type dataset = wire.Dataset
type request = wire.Request
type failure = wire.Failure
type result = wire.Result

func encodeFloatHistogram(h *histogram.FloatHistogram) *floatHistogram {
	return wire.EncodeFloatHistogram(h)
}
