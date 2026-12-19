# Context prefilters before dimension traversal

PromQL selection walks each host's contexts, instances and metrics. Previously every
metric of every context was visited, its UUID resolved and a sanitized metric-name
alias allocated, before the selector's `__name__`, `netdata_context` and
`netdata_host_id` equality/inequality predicates rejected it. These predicates now
run once per context, before its instance iterator opens; excluded contexts are
skipped entirely. `netdata_dimension_id` and `netdata_dimension_name` predicates
remain per metric, after the existing UUID-based physical reuse.

Name predicates still accept either the exact context name or its sanitized alias;
when several `__name__` predicates are present, one alternative must satisfy all of
them. Regex predicates remain downstream in normal matching. No index, cache or
persistent allocation is added; the temporary alias is now allocated once per
visited context instead of once per metric.

Selectors without a name, context or host predicate still visit every metric.

## Accepted behavior changes

- A series retained earlier in the same query whose chart moved to a context the
  selector excludes is no longer rediscovered through its UUID in that context.
  Retained series keep their original labels.
- Metadata identity errors inside excluded contexts no longer fail the query.
  Errors in matched contexts, host readiness checks and cancellation are unchanged.

## Tests

The `context-prefilters` storage fixture (`src/web/api/promql/metadata-test.c`) runs
in the read phase of the storage test, for each codec. Its scans cover exact and alias
names, alias collisions, contradictory and inequality name predicates, context and
host predicates, dimension rejection, included and excluded identity errors,
readiness before filtering, cancellation, and a real `rrdinstance_from_rrdset()`
chart migration with retained labels. The two accepted behavior changes above are
among its scans. It also checks that no provider or view memory remains.
