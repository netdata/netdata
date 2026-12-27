"""Labels with an empty value in the input: a storage drops them, so every operation sees a series without the label.

`m` holds `a` as "", missing and "x"; `n` is the other side of the vector matches. No two series are equal without
their empty labels: such a dataset is refused, because a storage cannot hold it.
"""
from info_cases import series

QUERIES = (
    # Selection and output.
    'm', 'm{a=""}', 'm{a!=""}', 'm{a="x"}', 'm{a!="x"}', 'm{a=~".*"}', 'm{a=~".+"}', 'm{a!~".+"}', 'm{a=~"|x"}',
    'm{a="",b=""}', 'm+0', 'absent(m{a=""})', 'absent(m{a="",id="4"})', 'absent(m{a!="",id="1"})',
    'sum_over_time(m[2s])', 'sum_over_time(m{a=""}[2s])', 'sort_by_label(m,"a","id")',
    # Grouping.
    'sum by(a)(m)', 'sum by(a,b)(m)', 'sum by(a,job)(m+0)', 'sum by(b)(m)', 'sum without(id)(m)',
    'sum without(a,id)(m)', 'sum without(id,job)(m)', 'avg by(a)(rate(m[2s]))', 'topk by(a)(1,m)',
    'bottomk without(id)(1,m)', 'limitk by(a)(1,m)', 'quantile by(a)(0.5,m)', 'count_values by(a)("v",m)',
    'count_values without(id,job)("v",m)', 'count_values("a",m)',
    # Vector matching.
    'm*on(id)n', 'm*on(id,a)n', 'm*on(id,job,a,b)n', 'm*ignoring(a)n', 'm*ignoring(b)n', 'm*ignoring(a,b)n',
    'm*on(job)group_left(a)sum by(job,a)(n{id="1"})', 'm*on(id)group_left(a,b)n', 'm and on(id,a)n',
    'm and ignoring(a,b)n', 'm unless on(id,a)n', 'm unless ignoring(b)n', 'm or on(id,a)n', 'm or n',
    # Functions that read or write labels.
    'label_replace(m,"c","<$1>","a","(.*)")', 'label_replace(m,"a","","a","x")', 'label_join(m,"c","/","a","b")',
)


def empty_label_cases():
    def points(factor):
        return [(time * 1000, factor * (time + 1), 'float') for time in range(4)]

    data = {'schema_version': 1, 'series': [series(labels, points(factor)) for factor, labels in enumerate((
        {'__name__': 'm', 'id': '1', 'job': 'j', 'a': ''},
        {'__name__': 'm', 'id': '2', 'job': 'j'},
        {'__name__': 'm', 'id': '3', 'job': 'j', 'a': 'x', 'b': ''},
        {'__name__': 'm', 'id': '4', 'job': 'k', 'a': '', 'b': ''},
        {'__name__': 'n', 'id': '1', 'job': 'j'},
        {'__name__': 'n', 'id': '2', 'job': 'j', 'a': '', 'b': 'y'},
        {'__name__': 'n', 'id': '3', 'job': 'j', 'a': 'x'},
        {'__name__': 'n', 'id': '4', 'job': 'k', 'a': 'x', 'b': ''},
    ), 1)]}
    return [{'request': {
        'id': f'empty-label:{query}:{int(delayed)}:{mode}', 'query': query, 'profile': 'server-default', 'mode': mode,
        'time_ms': 2000, 'start_ms': 1000, 'end_ms': 3000, 'step_ms': 1000, 'lookback_ms': 1000,
        'delayed_name_removal': delayed}, 'dataset': data, 'faults': {}}
        for query in QUERIES for delayed in (False, True) for mode in ('instant', 'range')]
