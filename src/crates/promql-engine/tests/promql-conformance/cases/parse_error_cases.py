"""Queries with a syntax error: the complete list of errors, which Go's generated parser makes in its recovery.

The answer has the errors in order, with their positions. Prometheus shows only the first one to the user.
"""

QUERIES = (
    'sum(m offset (1s * 2) + m)',
    'm offset (1s * 2) / (3 atan2 5)',
    'm[(2]',
    'm[5m:(1 2)]',
    'sum(1 (2))',
    'sum(m 1) by (a)',
    'topk(1, m n)',
    'abs(m n)',
    '(m n)',
    '(m offset (1 2) n * n',
    '(m offset (1 2) * n) n',
    'm @ (1) + n',
    'm @ (1) 1',
    'sum by a (m)',
    'sum by (a b) (m, m)',
    'sum by (a 1) 2',
    'm + on a n',
    'm + on (a) group_left ) n',
    'm + on (a) fill(x) n',
    'm + on (a) fill 1) n',
    '(m, ',
    'm n "\\q"',
    'sum(m (',
    'sum(m, m) )',
    '( sum(m, m) 5 )',
    'm[5m 3s] + n[1s:2 3]',
    'm[5m,1m]',
    'topk(1, sum(m m), n)',
    'sum(sum(m m) m)',
    'm offset m offset 5m',
    'topk(m) by (1',
    'm @ start m',
    'sum(m by',
    'm[1m:2 1',
    'm + on group_left',
    '(m @ start 1 + )',
    'm + on ,',
    'sum by (without) (m)',
    'm + on (without) n',
    'm{a="b" "c",}',
    '{a=~"(" b}',
    'quantile(m)))',
    '(quantile(m) #)\n)',
    '(quantile(m) # c\n)',
    '(quantile(m)\r)',
    'm{=',
    'm{a a',
    'm{a = a',
    'm{"b" =~ "("}',
    '{"b" !~ "(", c="1"}',
)


def parse_error_cases():
    return [{'request': {'id': f'parse-error:{index:02d}:{profile}', 'query': query, 'profile': profile,
                         'mode': 'instant', 'time_ms': 0},
             'dataset': {'schema_version': 1, 'series': []}, 'faults': {}}
            for index, query in enumerate(QUERIES) for profile in ('server-default', 'upstream-tests')]
