"""Absence inference must observe the source's visited argument edges."""

from copy import deepcopy

from info_cases import series


def cases():
    forms = []
    for matcher in (r'job="a"', r'job="",foo="b"', r'job="a",job="a"', r'job="\xff"'):
        selector = f"missing{{{matcher}}}"
        for depth in (0, 1, 2):
            argument = "(" * depth + selector + ")" * depth
            call = f"absent({argument})"
            for owner, value in (("topk", 1), ("quantile", 0)):
                expression = f"{owner}(scalar({call} + on(job) vector({value})), m)"
                forms.append((expression, False))
                if matcher == r'job="a"' and depth < 2:
                    forms.append((expression, True))
    forms += [(expression, False) for expression in (
        'absent(missing{job="a"})',
        r'absent(((missing{job="\xff"})))',
        'absent_over_time(missing{job="a"}[2s])',
        'absent_over_time((missing{job="a"}[2s]))',
        'quantile(scalar(absent_over_time((missing{job="a"}[2s])) + on(job) vector(0)),m)',
        'quantile(scalar(absent_over_time((missing{job="a"}[2s:1s])) + on(job) vector(0)),m)',
        'quantile(scalar(absent((abs(missing{job="a"}))) + on(job) vector(0)),m)',
        'quantile(scalar(absent_over_time(missing{job="a"}[2s]) + on(job) vector(0)),m)',
    )]
    # The absence of a step-invariant argument under maps, which apply at every step.
    forms += [(expression, False) for expression in (
        'absent(missing{job="a"} @ 2) == bool 2',
        'absent(missing{job="a"} @ 2) * 3',
        '-absent_over_time(missing{job="a"}[2s] @ 2)',
        'label_replace(absent(missing{job="a"} @ 2), "x", "y", "", "") + 1',
        'sort(absent(missing{job="a"} @ 2) * scalar(m{id="b"} @ 2))',
        'max_over_time((absent(missing{job="a"} @ 2) * 2)[2s:1s])',
        'sum(absent(m{id="a"} @ 2 > 100) * 2)',
        'clamp_min(absent(missing{job="a"} @ 2), 5)',
        'hour(absent(missing{job="a"} @ 2))',
    )]
    forms += [('absent(missing{job="a"} @ 2) * 3', True), ('-absent(missing{job="a"}) + 1', False)]
    # Two metrics whose labels are equal without the name: only the present function publishes them, and fails.
    both = '{__name__=~"m|n"}'
    forms += [(expression, "n") for expression in (
        f'absent_over_time({both}[2s:1s])',
        f'absent_over_time({both}[1s:1s] offset 2s)',
        f'sum(absent_over_time({both}[2s:1s] offset 1s))',
        f'absent_over_time((last_over_time({both}[1s]))[2s:1s])',
        f'max_over_time(absent_over_time({both}[1s:1s])[3s:1s])',
        f'present_over_time({both}[2s:1s])',
    )]
    # The absence of a moving map over a step-invariant window.
    forms += [(expression, False) for expression in (
        'absent(last_over_time(m{id="a"}[2s] @ 2) + time())',
        'absent(last_over_time(m{id="a"}[2s] @ 2) > time())',
        'absent(day_of_week(last_over_time(m{id="a"}[2s] @ 2)))',
        'absent(timestamp(-last_over_time(m{id="a"}[2s] @ 2)) > 1)',
        'absent(time() </ last_over_time(m{id="a"}[2s] @ 2))',
        'absent(last_over_time(missing{job="a"}[2s] @ 2) + time())',
    )]
    base = [series({'__name__': 'm', 'id': name, 'job': 'worker'},
                   [(1000, value, 'float'), (2000, value, 'float')])
            for name, value in [('a', 1), ('b', 2), ('c', 3)]]
    output = []
    for expression, present in forms:
        records = deepcopy(base)
        if present == "n":
            records.append(series({'__name__': 'n', 'id': 'a', 'job': 'worker'},
                                  [(1000, 1, 'float'), (2000, 1, 'float')]))
        elif present:
            records.append(series({'__name__': 'missing', 'job': 'a'},
                                  [(1000, 1, 'float'), (2000, 1, 'float')]))
        for profile in ('server-default', 'upstream-tests'):
            for mode in ('instant', 'range'):
                output.append({
                    'request': {
                        'id': f'absence-edge-{len(output):03d}', 'query': expression,
                        'profile': profile, 'mode': mode, 'time_ms': 2000,
                        'start_ms': 1000, 'end_ms': 2000, 'step_ms': 1000,
                        'lookback_ms': 1000, 'subquery_step_ms': 1000,
                    },
                    'dataset': {'schema_version': 1, 'series': records},
                    'faults': {},
                })
    return output
