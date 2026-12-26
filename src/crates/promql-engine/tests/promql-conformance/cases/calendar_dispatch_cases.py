# SPDX-License-Identifier: GPL-3.0-or-later
"""Bounded complete calendar queries and date-dependent dispatch controls."""
from copy import deepcopy
from info_cases import series

FUNCTIONS = ('hour', 'minute', 'day_of_week', 'days_in_month', 'day_of_month',
             'day_of_year', 'month', 'year')
TARGETS = FUNCTIONS[:3]


def calendar_performance_cases():
    epoch = 1704110400000
    cases = []

    def add(ident, expression, count, steps, shape):
        records = [series({'__name__': 'm', 'id': str(i)},
                          [(epoch + tick * 1000, epoch / 1000 + tick + i, 'float')
                           for tick in range(steps)]) for i in range(count)]
        cases.append({'shape': shape, 'dataset': {'schema_version': 1, 'series': records},
                      'request': {'id': ident, 'query': expression, 'profile': 'server-default',
                                  'mode': 'range', 'time_ms': 0, 'start_ms': epoch,
                                  'end_ms': epoch + (steps - 1) * 1000, 'step_ms': 1000,
                                  'lookback_ms': 300000, 'subquery_step_ms': 60000}})

    for function in FUNCTIONS:
        shape = function if function in TARGETS else 'control'
        for steps in (1, 1024):
            add(f'{function}-clock-{steps}', f'{function}()', 0, steps, shape)
        for steps in (1, 64):
            add(f'{function}-values-{steps}', f'{function}(m)', 32, steps, shape)
    for function in TARGETS:
        add(function + '-timestamps', f'{function}(timestamp(m))', 32, 64, function)
    for steps in (1, 64):
        add(f'abs-control-{steps}', 'abs(m)', 32, steps, 'control')
    add('hour-business', 'hour() >= 9 and hour() < 17', 0, 1024, 'hour')
    add('weekday-business', 'day_of_week() >= 1 and day_of_week() <= 5', 0, 1024, 'day_of_week')
    assert len(cases) == 39
    return cases


def calendar_cases():
    primary = calendar_performance_cases()
    other = deepcopy(primary)
    for case in other:
        case['request']['id'] = 'opposite-' + case['request']['id']
        case['request']['profile'] = 'upstream-tests'
    return primary + other


def fixed_timestamp_cases():
    """timestamp() of a selector or window fixed with @ under maps that move at every step."""
    records = [series({'__name__': 'm', 'id': str(i)},
                      [(t, 10.0 * i + t / 1000, 'float') for t in range(0, 10001, 700)]) for i in range(3)]
    records.append(series({'__name__': 'p'}, [(t, v, 'float') for t, v in
                                              zip(range(0, 10001, 1000), [2, 5, 1, 7, 3, 8, 4, 6, 9, 2, 5])]))
    dataset = {'schema_version': 1, 'series': records}
    expressions = [
        ('scaled', 'timestamp(m @ 3) * scalar(p)'),
        ('sort-scaled', 'sort(timestamp(m @ 3) * scalar(p))'),
        ('time', 'timestamp(m @ 3) - time()'),
        ('clamp-end', 'clamp(timestamp(m @ end()), 0, scalar(p))'),
        ('sort-clamp-offset', 'sort_desc(clamp(timestamp(m @ 4 offset 1s), 0, scalar(p)))'),
        ('labels-start', 'label_replace(timestamp(m @ start()), "a", "b", "", "") * scalar(p)'),
        ('window', 'sort(timestamp(last_over_time(m[2s] @ 4)) * scalar(p))'),
        ('hour', 'hour(timestamp(m @ 3) * scalar(p))'),
    ]
    cases = []
    for shape, expression in expressions:
        for profile in ('server-default', 'upstream-tests'):
            for mode in ('range', 'instant'):
                cases.append({'dataset': dataset,
                              'request': {'id': f'fixed-timestamp-{shape}-{profile}-{mode}', 'query': expression,
                                          'profile': profile, 'mode': mode,
                                          'time_ms': 6000 if mode == 'instant' else 0,
                                          'start_ms': 0 if mode == 'instant' else 1000,
                                          'end_ms': 0 if mode == 'instant' else 9000, 'step_ms': 1000,
                                          'lookback_ms': 300000, 'subquery_step_ms': 1000}})
    return cases
