# SPDX-License-Identifier: GPL-3.0-or-later
"""Snapshot-memory targets and complete range-function geometry controls."""
from fold_position_cases import performance_cases
from info_cases import bits, series
from single_reset_cases import _records, _request
from native_endpoint_cases import _records as native_records

FUNCTIONS = (
    'rate', 'increase', 'delta', 'irate', 'idelta', 'deriv', 'predict_linear',
    'double_exponential_smoothing', 'mad_over_time', 'quantile_over_time',
    'count_over_time', 'present_over_time', 'absent_over_time', 'first_over_time',
    'last_over_time', 'min_over_time', 'max_over_time', 'sum_over_time', 'avg_over_time',
    'stdvar_over_time', 'stddev_over_time', 'ts_of_first_over_time', 'ts_of_last_over_time',
    'ts_of_min_over_time', 'ts_of_max_over_time', 'changes', 'resets',
)
OPTIONAL = {'double_exponential_smoothing', 'mad_over_time', 'ts_of_first_over_time',
            'ts_of_last_over_time', 'ts_of_min_over_time', 'ts_of_max_over_time'}


def expression(function, matrix):
    if function == 'predict_linear':
        return f'{function}({matrix}, 2)'
    if function == 'double_exponential_smoothing':
        return f'{function}({matrix}, 0.4, 0.6)'
    if function == 'quantile_over_time':
        return f'{function}(0.5, {matrix})'
    return f'{function}({matrix})'


def geometry_performance_cases():
    return performance_cases()


def geometry_cases():
    cases = geometry_performance_cases()
    for pattern in ('float', 'native', 'mixed', 'custom', 'stale', 'empty'):
        data = native_records(4, 8, 'float' if pattern == 'empty' else pattern)
        if pattern == 'empty':
            for row in data['series']:
                row['points'] = []
        for function in FUNCTIONS:
            profiles = ('upstream-tests',) if function in OPTIONAL else ('server-default', 'upstream-tests')
            for profile in profiles:
                for mode in ('instant', 'range'):
                    cases.append(
                        {
                            'shape': 'control',
                            'dataset': data,
                            'request': _request(
                                f'geometry-{pattern}-{function}-{profile}-{mode}',
                                expression(function, 'm_total[4s]'),
                                4,
                                mode,
                                profile,
                            ),
                        }
                    )
    for modifier in ('@ 4', '@ start()', '@ end()', 'offset 1s', 'offset -1s'):
        for function in ('rate', 'sum_over_time', 'deriv', 'quantile_over_time'):
            for mode in ('instant', 'range'):
                cases.append(
                    {
                        'shape': 'control',
                        'dataset': _records(4, 12, [3]),
                        'request': _request(
                            f'geometry-modified-{modifier}-{function}-{mode}',
                            expression(function, f'm_total[4s] {modifier}'),
                            8,
                            mode,
                        ),
                    }
                )
    for modifier, functions in [('anchored', ('rate', 'increase', 'delta', 'resets', 'changes')),
                                ('smoothed', ('rate', 'increase', 'delta'))]:
        for function in functions:
            for pattern in ('float', 'native'):
                for mode in ('instant', 'range'):
                    cases.append(
                        {
                            'shape': 'control',
                            'dataset': native_records(12, 8, pattern),
                            'request': _request(
                                f'geometry-{modifier}-{function}-{pattern}-{mode}',
                                expression(function, f'm_total[4s] {modifier}'),
                                8,
                                mode,
                                'upstream-tests',
                            ),
                        }
                    )
    for function in ('rate', 'sum_over_time', 'deriv', 'quantile_over_time', 'mad_over_time'):
        for profile in (('upstream-tests',) if function in OPTIONAL else ('server-default', 'upstream-tests')):
            for mode in ('instant', 'range'):
                cases.append(
                    {
                        'shape': 'control',
                        'dataset': _records(4, 8),
                        'request': _request(
                            f'geometry-derived-{function}-{profile}-{mode}',
                            expression(function, '(m_total+1)[4s:1s]'),
                            4,
                            mode,
                            profile,
                        ),
                    }
                )
    for function in ('rate', 'sum_over_time', 'count_over_time', 'deriv', 'quantile_over_time'):
        for profile in ('server-default', 'upstream-tests'):
            request = _request(
                f'geometry-disjoint-{function}-{profile}', expression(function, 'm_total[2s]'), 4, 'range', profile
            )
            request.update(end_ms=16000, step_ms=4000)
            cases.append({'shape': 'control', 'dataset': _records(4, 18), 'request': request})
    for function in ('rate', 'sum_over_time', 'deriv'):
        cases.append(
            {
                'shape': 'control',
                'dataset': _records(4, 8),
                'request': _request(
                    f'geometry-duration-{function}',
                    expression(function, 'm_total[2s+2s]'),
                    4,
                    'range',
                    'upstream-tests',
                ),
            }
        )
    # Direct quantiles over windows longer than one 1,024-sample page, without derived replay expansion.
    for count in (1025, 2049):
        data = {
            'schema_version': 1,
            'series': [
                series(
                    {'__name__': 'm_total', 'id': '0'},
                    [(tick, ((tick * 37) % 257) - 128, 'float') for tick in range(1, count + 1)],
                )
            ],
        }
        for function in ('quantile_over_time', 'mad_over_time'):
            request = _request(
                f'geometry-backed-{count}-{function}',
                expression(function, f'm_total[{count}ms]'),
                1,
                'instant',
                'upstream-tests',
            )
            request['time_ms'] = count
            cases.append({'shape': 'control', 'dataset': data, 'request': request})
    assert len({c['request']['id'] for c in cases}) == len(cases)
    return cases


def _aggregated_extended_data():
    records = []
    for identity in range(4):
        points = []
        value = 0
        for tick in range(7):
            value = 0.5 if identity == 2 and tick == 4 else value + (identity + 1) * (1.5 if tick % 3 == 0 else 1)
            points.append((300 + 1000 * tick + 150 * identity, value, 'float'))
        records.append(series({'__name__': 'm_total', 'id': str(identity), 'job': 'ab'[identity % 2]}, points))
    return {'schema_version': 1, 'series': records}


def aggregated_extended_cases():
    """Aggregations of anchored and smoothed windows, on uneven samples where the plain rate differs."""
    data = _aggregated_extended_data()
    shapes = [('sum', 'sum({x})'), ('by-job', 'sum by(job)({x})')]
    cases = []
    for modifier, functions in [('anchored', ('rate', 'increase', 'delta', 'resets', 'changes')),
                                ('smoothed', ('rate', 'increase', 'delta'))]:
        for function in functions:
            more = [('max-by-job', 'max by(job)({x})'), ('avg-without', 'avg without(id)({x})')]
            for shape, template in shapes + (more if function == 'rate' else []):
                for mode in ('instant', 'range'):
                    cases.append(
                        {
                            'shape': 'control',
                            'dataset': data,
                            'request': _request(
                                f'geometry-aggregated-{modifier}-{function}-{shape}-{mode}',
                                template.format(x=expression(function, f'm_total[2s] {modifier}')),
                                4,
                                mode,
                                'upstream-tests',
                            ),
                        }
                    )
    assert len({c['request']['id'] for c in cases}) == len(cases)
    return cases


def aggregated_extended_at_cases():
    """The same aggregations with windows fixed by @, which keep their anchored or smoothed extension."""
    data = _aggregated_extended_data()
    mixed = _aggregated_extended_data()
    native = mixed['series'][3]
    mixed['series'][3] = series(
        {'__name__': 'm_total', 'id': '3', 'job': 'b'},
        [(300 + 1000 * tick + 450, 4.0 * (tick + 1), 'float_histogram') for tick in range(7)],
    )
    assert native['labels'] == mixed['series'][3]['labels']
    cases = []

    def add(ident, query, dataset=data):
        for mode in ('instant', 'range'):
            cases.append(
                {
                    'shape': 'control',
                    'dataset': dataset,
                    'request': _request(f'geometry-aggregated-{ident}-{mode}', query, 4, mode, 'upstream-tests'),
                }
            )

    shapes = [('sum', 'sum({x})'), ('by-job', 'sum by(job)({x})')]
    for modifier, functions in [('anchored', ('rate', 'increase', 'delta', 'resets', 'changes')),
                                ('smoothed', ('rate', 'increase', 'delta'))]:
        for function in functions:
            more = [('max-by-job', 'max by(job)({x})'), ('avg-without', 'avg without(id)({x})')]
            for shape, template in shapes + (more if function == 'rate' else []):
                add(f'{modifier}-{function}-{shape}-at',
                    template.format(x=expression(function, f'm_total[2s] {modifier} @ 5')))
    # The request is 4 to 6 s: start(), end(), an offset, and times before and after it.
    for modifier, function in (('anchored', 'rate'), ('smoothed', 'rate'), ('anchored', 'changes')):
        for name, at in (('at-start', '@ start()'), ('at-end', '@ end()'), ('at-offset', '@ 5 offset 1s'),
                         ('at-before', '@ 2.5'), ('at-after', '@ 7.5')):
            add(f'{modifier}-{function}-sum-{name}', f'sum({expression(function, f"m_total[2s] {modifier} {at}")})')
    add('anchored-rate-subquery-at', 'max_over_time(sum(rate(m_total[2s] anchored @ 5))[3s:1s])')
    add('smoothed-increase-binary-at',
        'sum(increase(m_total[2s] smoothed @ 5)) - sum(increase(m_total[2s] smoothed))')
    add('anchored-changes-topk-by-job-at', 'topk(1, sum by(job)(changes(m_total[2s] anchored @ 5)))')
    add('anchored-rate-sum-at-histogram', 'sum(rate(m_total[2s] anchored @ 5))', mixed)
    add('smoothed-increase-by-job-at-histogram', 'sum by(job)(increase(m_total[2s] smoothed @ 5))', mixed)
    assert len({c['request']['id'] for c in cases}) == len(cases)
    return cases


def fixed_prediction_cases():
    """predict_linear over a window fixed with @ under maps that move at every step."""
    records = [series({'__name__': 'm_total', 'id': str(i), 'job': 'ab'[i % 2]},
                      [(t, (i + 1) * t / 1000 + (t // 1000 % 3), 'float') for t in range(0, 10001, 400)])
               for i in range(3)]
    records.append(series({'__name__': 'p'}, [(t, v, 'float') for t, v in
                                              zip(range(0, 10001, 1000), [2, 5, 1, 7, 3, 8, 4, 6, 9, 2, 5])]))
    data = {'schema_version': 1, 'series': records}
    expressions = [
        ('scaled', 'predict_linear(m_total[3s] @ 3, 1) * scalar(p)'),
        ('sort-scaled', 'sort(predict_linear(m_total[3s] @ 3, 1) * scalar(p))'),
        ('clamp-start', 'clamp(predict_linear(m_total[3s] @ start(), 1), 0, scalar(p))'),
        ('sort-moving-offset', 'sort_desc(predict_linear(m_total[3s] @ 4 offset 1s, scalar(p)))'),
        ('time-end', 'abs(predict_linear(m_total[3s] @ end(), 2)) - time()'),
        ('labels', 'label_replace(predict_linear(m_total[3s] @ 3, 1), "a", "b", "", "") * scalar(p)'),
        ('aggregation', 'sum by(job)(sort(predict_linear(m_total[3s] @ 3, 1) * scalar(p)))'),
    ]
    cases = []
    for shape, query in expressions:
        for profile in ('server-default', 'upstream-tests'):
            for mode in ('instant', 'range'):
                cases.append({'shape': 'control', 'dataset': data,
                              'request': {'id': f'geometry-fixed-prediction-{shape}-{profile}-{mode}',
                                          'query': query, 'profile': profile, 'mode': mode,
                                          'time_ms': 6000 if mode == 'instant' else 0,
                                          'start_ms': 0 if mode == 'instant' else 1000,
                                          'end_ms': 0 if mode == 'instant' else 9000, 'step_ms': 1000,
                                          'lookback_ms': 300000, 'subquery_step_ms': 1000}})
    assert len({c['request']['id'] for c in cases}) == len(cases)
    return cases


def reset_hint_cases():
    """Unknown reset hints under histogram_count, histogram_sum: Go derives them from the previous histogram it read,
    and forgets that histogram when its buffered iterator seeks past the sample the previous step stopped at."""
    stale = '7ff0000000000002'

    def h(time, count, hint):
        return (time, count, hint)

    def data(points):
        record = series({'__name__': 'h'}, [(t, v if hint is None else float(v), 'float' if hint is None
                                             else 'float_histogram') for t, v, hint in points])
        for point, (_, count, hint) in zip(record['points'], points):
            if hint is not None:
                point['float_histogram'].update(reset_hint=hint, count=bits(float(count)),
                                                zero_count=bits(float(count)))
        return {'schema_version': 1, 'series': [record]}

    window = [h(4100, 4, 0), h(5000, 5, 2)]
    # (name, points, step, range, offset, end): P, the histogram with count 8, precedes the window at the last
    # tick: (4000, 5000] for a 1s range, (4500, 5000] for 500ms. In gap-histogram and wide-moving a histogram
    # with count 7 lies between P and that window.
    geometries = [
        ('lookahead', [h(2600, 8, 2)] + window, 2000, '1s', '', 5000),
        ('endpoint', [h(3000, 8, 2)] + window, 2000, '1s', '', 5000),
        ('gap', [h(3500, 8, 2)] + window, 2000, '1s', '', 5000),
        ('seek-to-lower', [(3500, 1.0, None), h(4000, 8, 2)] + window, 2000, '1s', '', 5000),
        ('gap-stale', [h(2600, 8, 2), (3500, stale, None)] + window, 2000, '1s', '', 5000),
        ('gap-float', [h(2600, 8, 2), (3500, 1.0, None)] + window, 2000, '1s', '', 5000),
        ('gap-histogram', [h(2600, 8, 2), h(3500, 7, 0)] + window, 2000, '1s', '', 5000),
        ('touching', [h(4000, 8, 2)] + window, 1000, '1s', '', 5000),
        ('endpoint-rise', [h(3000, 8, 2), h(4100, 9, 0), h(5000, 10, 1)], 2000, '1s', '', 5000),
        ('wide-endpoint', [h(1000, 8, 2), h(4600, 4, 0), h(5000, 5, 2)], 4000, '500ms', '', 5000),
        ('wide-moving', [h(900, 8, 2), h(2000, 7, 0), h(4600, 4, 0), h(5000, 5, 2)], 4000, '500ms', '', 5000),
        ('offset-endpoint', [h(3000, 8, 2), h(4100, 4, 0), h(5000, 5, 2)], 2000, '1s', ' offset 1s', 6000),
    ]
    queries = [
        ('count-sum', 'histogram_count(sum_over_time({m}))'),
        ('sum-avg', 'histogram_sum(avg_over_time({m}))'),
        # A conflict drops the sum of two histograms, so the derived hint changes the result.
        ('count-last-pair', 'histogram_count(last_over_time({m}) + last_over_time({m2}))'),
        ('count-rate', 'histogram_count(rate({m}))'),
    ]
    cases = []
    for name, points, step, width, offset, end in geometries:
        dataset = data(points)
        matrix = f'h[{width}]{offset}'
        shifted = f'h[{width}] offset {100 + (1000 if offset else 0)}ms'
        for shape, template in queries:
            cases.append({'shape': 'control', 'dataset': dataset,
                          'request': {'id': f'geometry-reset-hint-{name}-{shape}',
                                      'query': template.format(m=matrix, m2=shifted),
                                      'profile': 'server-default', 'mode': 'range', 'time_ms': 0,
                                      'start_ms': end - 4000, 'end_ms': end, 'step_ms': step,
                                      'lookback_ms': 300000, 'subquery_step_ms': 1000}})
    assert len({c['request']['id'] for c in cases}) == len(cases) == 48
    return cases


def selected_reset_hint_cases():
    """Unknown reset hints of selected histograms: `falls` is reset at 11 s, `rises` at no time, and an aggregation of
    both warns. A selector with an offset reads on its own clock, so the end of the query is not its last lookup."""
    points = {'falls': ((10, 5), (11, 2), (12, 3)), 'rises': ((3, 1), (9, 2), (12, 4))}
    records = []
    for name, counts in points.items():
        record = series({'__name__': 'h', 'id': name},
                        [(time * 1000, count, 'float_histogram') for time, count in counts])
        for point, (_, count) in zip(record['points'], counts):
            point['float_histogram'].update(count=bits(float(count)), zero_count=bits(float(count)))
        records.append(record)
    dataset = {'schema_version': 1, 'series': records}
    return [{'shape': 'control', 'dataset': dataset,
             'request': {'id': f'geometry-selected-reset-hint-{shape}-{offset}-{end}', 'mode': 'range',
                         'query': template.format(m=f'h offset {offset}s'), 'profile': 'server-default', 'time_ms': 0,
                         'start_ms': end * 1000 - 2000, 'end_ms': end * 1000, 'step_ms': 1000,
                         'lookback_ms': 300000, 'subquery_step_ms': 1000}}
            for shape, template in (('sum', 'histogram_avg(sum({m}))'), ('avg', 'histogram_count(avg({m}))'),
                                    ('binary', 'histogram_sum(sum({m}) * 2)'))
            for offset in (-2, -1, 0, 1) for end in (9, 10, 11, 12)]


def mixed_schema_cases():
    """An aggregation of exponential and custom buckets warns with the metric name that its input still has: a range
    function removes the name, at once or (upstream-tests) at the end of the query."""
    records = []
    for name in ('exponential', 'custom'):
        record = series({'__name__': 'h', 'id': name},
                        [(time * 1000, float(time + 1), 'float_histogram') for time in range(6)])
        for point in record['points'] if name == 'custom' else ():
            point['float_histogram'].update(
                schema=-53, zero_threshold=bits(0.0), zero_count=bits(0.0), count=bits(3.0),
                positive_spans=[{'offset': 0, 'length': 2}], positive_buckets=[bits(1.0), bits(2.0)],
                custom_values=[bits(1.0)])
        records.append(record)
    dataset = {'schema_version': 1, 'series': records}
    return [{'shape': 'control', 'dataset': dataset,
             'request': {'id': f'geometry-mixed-schema-{shape}-{profile}-{mode}', 'mode': mode, 'query': query,
                         'profile': profile, 'time_ms': 5000, 'start_ms': 3000, 'end_ms': 5000, 'step_ms': 1000,
                         'lookback_ms': 300000, 'subquery_step_ms': 1000}}
            for shape, query in (
                ('rate', 'sum(rate(h[3s]))'), ('average', 'avg(delta(h[3s]))'), ('kept', 'sum(last_over_time(h[3s]))'),
                ('selected', 'avg(h)'), ('negated', 'sum(-h)'), ('fixed', 'sum(rate(h[3s] @ 5))'),
                ('grouped', 'sum by (id) (rate(h[3s]))'), ('subquery', 'sum(rate(h[3s:1s]))'),
                ('renamed', 'sum(label_replace(rate(h[3s]), "__name__", "z", "", ""))'),
                ('header', 'histogram_count(sum(sum_over_time(h[3s])))'))
            for profile in ('server-default', 'upstream-tests') for mode in ('instant', 'range')]


def _subquery_records():
    """`float`, `blend` (floats and histograms in turn) and `size` (custom buckets), at each second."""
    def record(name, native, custom=False):
        output = []
        for index in range(2):
            row = series({'__name__': name, 'id': str(index)},
                         [(time * 1000, float(time + index), 'float_histogram' if native(time) else 'float')
                          for time in range(11)])
            for point in row['points'] if custom else ():
                point['float_histogram'].update(
                    schema=-53, zero_threshold=bits(0.0), zero_count=bits(0.0), count=bits(3.0),
                    positive_spans=[{'offset': 0, 'length': 2}], positive_buckets=[bits(1.0), bits(2.0)],
                    custom_values=[bits(1.0)])
            output.append(row)
        return output

    return [*record('blend', lambda time: time % 3 == 0), *record('float', lambda time: False),
            *record('size', lambda time: True, custom=True)]


def _subquery_cases(name, expressions, modes):
    dataset = {'schema_version': 1, 'series': _subquery_records()}
    return [{'shape': 'control', 'dataset': dataset,
             'request': {'id': f'geometry-{name}-{shape}-{profile}-{mode}', 'query': expression, 'profile': profile,
                         'mode': mode, 'time_ms': 9000, 'start_ms': 6000, 'end_ms': 10000, 'step_ms': 2000,
                         'lookback_ms': 1000, 'subquery_step_ms': 1000}}
            for shape, expression in expressions
            for profile in ('server-default', 'upstream-tests') for mode in modes]


def subquery_matrix_cases():
    """A bare subquery returns the histograms of its expression with every field. Division by zero makes the zero count
    of custom buckets NaN, and only a copy of the histogram clears it."""
    return _subquery_cases('subquery-matrix', [
        ('zero', '(size / 0)[2s:1s]'),
        ('nan', '(size * NaN)[2s:1s]'),
        ('infinite', '(-size * Inf)[2s:1s]'),
        ('labels', '(label_replace(size / 0, "a", "b", "", ""))[2s:1s]'),
        ('set', '(size / 0 or float)[2s:1s]'),
        ('fixed', '(size @ 5 / 0)[2s:1s]'),
        ('fixed-labels', '(label_replace(size @ 5 / 0, "a", "b", "", ""))[2s:1s]'),
        # Each of these copies the histogram.
        ('sum', '(sum by(id)(size / 0))[2s:1s]'),
        ('scaled', '(size / 0 * 2)[2s:1s]'),
        ('nested', '(last_over_time((size / 0)[2s:1s]))[2s:1s]'),
    ], ('instant',))


def subquery_copy_cases():
    """A range function reads copies of the points of a subquery, also of the point at the end of the window. A copy has
    no zero count for custom buckets, so NaN or -0 there is no change."""
    return _subquery_cases('subquery-copy', [
        (f'{function}-{name}', f'{function}(({expression})[3s:1s])')
        for function in ('changes', 'resets', 'last_over_time', 'sum_over_time', 'avg_over_time', 'rate', 'increase',
                         'delta', 'irate', 'idelta', 'count_over_time')
        for name, expression in (('zero', 'size / 0'), ('negated', '-(size @ 5)'))
    ], ('instant', 'range'))


def subquery_annotation_cases():
    """The annotations of a function over a subquery point at the start of the query, wherever the call stands: Go
    evaluates the subquery into a matrix selector that has no position."""
    calls = [(function, f'{function}(blend[4s:1s])') for function in (
        'sum_over_time', 'avg_over_time', 'max_over_time', 'stddev_over_time', 'rate', 'irate', 'idelta', 'deriv')]
    calls += [
        ('delta', 'delta(size[4s:1s])'),
        ('predict', 'predict_linear(blend[4s:1s], 1)'),
        ('parenthesized', 'sum_over_time((blend[4s:1s]))'),
        ('fixed', 'sum_over_time(blend[4s:1s] @ 8)'),
        ('nested', 'last_over_time(sum_over_time(blend[4s:1s])[2s:1s])'),
        # The first argument is the parameter, which has a position.
        ('quantile', 'quantile_over_time(2, blend[4s:1s])'),
        ('stored', 'sum_over_time(blend[4s])'),
    ]
    return _subquery_cases('subquery-annotation', [(f'{shape}-{parent}', template.format(call))
                                                   for shape, call in calls for parent, template in (
        ('or', 'float or {}'), ('sum', 'sum({})'))], ('instant', 'range'))


def _extended_records():
    """`m`, `n`: uneven floats, so that a smoothed value differs from the last one; `h`: histograms and one float;
    `b`: a classic histogram; `e`: a series that starts late and one that ends early."""
    def points(factor, times=range(3700, 13000, 700)):
        return [(time, float(factor * (index * index % 7 + 1)), 'float') for index, time in enumerate(times)]

    records = [series({'__name__': 'b', 'id': '0', 'le': bound}, points(factor))
               for bound, factor in (('0.5', 1), ('1', 3), ('+Inf', 5))]
    records += [series({'__name__': 'e', 'id': '0'}, points(1, range(8900, 13000, 500))),
                series({'__name__': 'e', 'id': '1'}, points(2, range(2000, 8800, 500)))]
    records += [series({'__name__': 'h', 'id': str(index)},
                       [(time, float(time % 5 + index), 'float_histogram') for time in range(3700, 13000, 700)])
                for index in range(2)]
    records += [series({'__name__': name, 'id': str(index), 'job': 'ab'[index % 2]}, points(index + factor))
                for name, factor in (('m', 1), ('n', 5)) for index in range(3)]
    return records


def _extended_cases(name, expressions, contexts=(('instant', 1000), ('range', 1000))):
    """Each expression with and without delayed name removal; a range has steps of 500 ms or of the given length."""
    dataset = {'schema_version': 1, 'series': _extended_records()}
    return [{'shape': 'control', 'dataset': dataset,
             'request': {'id': f'geometry-{name}-{index}-{mode}-{step}-{int(delayed)}', 'query': expression,
                         'profile': 'upstream-tests', 'mode': mode, 'time_ms': 10000, 'start_ms': 7000,
                         'end_ms': 12000, 'step_ms': step, 'lookback_ms': 1000, 'subquery_step_ms': 1000,
                         'delayed_name_removal': delayed}}
            for index, expression in enumerate(expressions)
            for mode, step in contexts for delayed in (False, True)]


def rejected_modifier_cases():
    """A function that takes no anchored or smoothed range, in an operand of a binary operation."""
    return _extended_cases('rejected-modifier', (
        'last_over_time(m[1s] anchored) + n',
        'abs(last_over_time(m[1s] anchored) + n)',
        'sum by(job)(deriv(m[2s] smoothed) * n)',
        'topk(1, last_over_time(m[1s] smoothed) or n)',
        'max_over_time((last_over_time(m[1s] anchored) + n)[2s:1s])',
        'n + last_over_time(m[1s] anchored)',
        'abs(rate(m[2s] anchored) + last_over_time(n[1s] smoothed))',
    ))


def smoothing_failure_cases():
    """A smoothing factor that is out of range at a later step, over the rows of a subquery."""
    return _extended_cases('smoothing-failure', (
        'double_exponential_smoothing(m[3s:500ms], 1, time())',
        'double_exponential_smoothing(m[3s:500ms], time() / 9.5, 0.5)',
        'sum(double_exponential_smoothing(m[3s:500ms], 0.5, time() / 8))',
        'double_exponential_smoothing(m[1s:], 0.5, (12 - time()) / 4)',
        'double_exponential_smoothing(e[2s:500ms], 0.5, time() / 9.5)',
    ), (('range', 1000), ('range', 2000)))


def anchored_statistics_cases():
    """resets() and changes() of an anchored range of histograms, below a call that reads only their statistics."""
    calls = [f'{outer}({inner}(h[{width}] anchored))' for outer in ('histogram_count', 'histogram_sum', 'histogram_avg')
             for inner in ('resets', 'changes') for width in ('2s', '700ms')]
    return _extended_cases('anchored-statistics', (
        *calls,
        'sum(histogram_count(resets(h[2s] anchored)))',
        'histogram_count(resets(h[2s] anchored @ 9))',
        'histogram_count(changes({__name__=~"h|m"}[2s] anchored))',
        'last_over_time(histogram_count(resets(h[2s] anchored))[2s:500ms])',
    ))


def smoothed_selector_cases():
    """Smoothed and anchored instant selectors below every kind of parent."""
    return _extended_cases('smoothed-selector', (
        'm smoothed', 'm anchored', 'm smoothed offset 300ms', 'm smoothed @ 9.1', 'e smoothed', 'h smoothed',
        'sum(m smoothed)', 'sum by(job)(m smoothed)', 'avg by(job)(m smoothed offset 300ms)', 'sum(m smoothed @ 9.1)',
        'sum(m anchored)', 'topk(1, m smoothed)', 'topk by(job)(1, m anchored)', 'bottomk(2, m smoothed)',
        'quantile by(job)(0.5, m smoothed)', 'count_values("v", m smoothed)', 'limitk(2, m smoothed)',
        'stddev(e smoothed)', 'count(e smoothed)', 'sum(h smoothed)', 'sum(histogram_count(h smoothed))',
        'histogram_quantile(0.5, b smoothed)', 'histogram_quantiles(b smoothed, "q", 0.5, 0.9)',
        'histogram_count(h smoothed)', 'absent(m smoothed)', 'absent(e{id="1"} smoothed)', 'absent(x smoothed)',
        'scalar(m{id="1"} smoothed)', 'sort(m smoothed)', 'sort_desc(m smoothed)', 'sort_by_label(m smoothed, "id")',
        'sort(sum by(job)(m smoothed))', 'abs(m smoothed)', '-(m smoothed)', 'timestamp(m smoothed)',
        'day_of_week(m smoothed)', 'clamp_max(m smoothed, time())', 'round(m smoothed) > 2',
        'label_replace(m smoothed, "a", "$1", "id", "(.*)")', 'label_join(sort(m smoothed), "__name__", "-", "id")',
        'm smoothed + n smoothed', 'sum by(job)(m smoothed) / sum by(job)(n smoothed)', 'm smoothed + sum(m anchored)',
        'm smoothed or n anchored', 'max_over_time((m smoothed)[2s:500ms])',
        'sum(max_over_time((m smoothed)[2s:500ms]))',
        'max_over_time(sum by(job)(m smoothed)[2s:500ms])', 'sum(sum by(job)(m smoothed))',
    ))
