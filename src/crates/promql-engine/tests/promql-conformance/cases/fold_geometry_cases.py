# SPDX-License-Identifier: GPL-3.0-or-later
"""Snapshot-memory targets and complete range-function geometry controls."""
from fold_position_cases import performance_cases
from info_cases import series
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
