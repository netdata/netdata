#!/usr/bin/env python3
# SPDX-License-Identifier: GPL-3.0-or-later
"""Measure catalogue expressions through a supplied PromQL endpoint; never mutate the server."""

import argparse
import gzip
import hashlib
import json
import re
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request
from concurrent.futures import ThreadPoolExecutor, as_completed
from itertools import repeat as repeat_cases
from pathlib import Path

HERE = Path(__file__).resolve().parent


def interpolate(expression, hosts, step, duration):
    # Match Prometheus multi-select regex escaping, then escape the PromQL string.
    host = '.+' if not hosts else '|'.join(re.escape(value) for value in hosts)
    host = json.dumps(host)[1:-1]
    substitutions = {'${host}': host, '${application}': '.+', '${device}': '.+', '${disk}': '.+',
                     '${interface}': '.+', '${mount}': '.+',
                     '$__rate_interval': f'{max(step + 1, 4)}s', '$__interval': f'{step}s',
                     '$__range': f'{duration}s'}
    for key, value in substitutions.items():
        expression = expression.replace(key, value)
    if re.search(r'\$\{|\$__', expression):
        raise ValueError('unresolved dashboard variable')
    return expression


def workloads(selected):
    catalogue = json.loads((HERE / 'workload-catalogue.json').read_text())
    dashboards = {}
    result = []
    for case in catalogue['workloads']:
        if selected and not any(value in case['id'] for value in selected):
            continue
        dashboard = dashboards.setdefault(case['file'], json.loads((HERE / case['file']).read_text()))
        panel = next(p for p in dashboard['panels'] if p['id'] == case['panel'])
        target = next(t for t in panel['targets'] if t['refId'] == case['target'])
        result.append((case, target))
    return result


def result_fingerprints(data):
    rows = data.get('result', [])
    ordered = json.dumps(rows, sort_keys=True).encode()
    # Preserve complete rows and duplicates while separating emission order from content.
    unordered = (json.dumps(sorted(json.dumps(row, sort_keys=True) for row in rows)).encode()
                 if data.get('resultType') in ('vector', 'matrix') else ordered)
    return {'result_type': data.get('resultType'),
            'result_sha256': hashlib.sha256(ordered).hexdigest(),
            'result_unordered_sha256': hashlib.sha256(unordered).hexdigest()}


def semantic_digest(value):
    envelope = {key: item for key, item in value.items() if key != 'stats'}
    if isinstance(envelope.get('data'), dict):
        envelope['data'] = {key: item for key, item in envelope['data'].items() if key != 'stats'}
    return hashlib.sha256(json.dumps(envelope, sort_keys=True, separators=(',', ':')).encode()).hexdigest()


def capture_response(directory, raw):
    try:
        with tempfile.NamedTemporaryFile(
            dir=directory, prefix='response-', suffix='.json.gz', delete=False
        ) as destination:
            with gzip.GzipFile(fileobj=destination, mode='wb', compresslevel=1, mtime=0) as compressed:
                compressed.write(raw)
            path = Path(destination.name)
        compressed_hash = hashlib.sha256()
        with path.open('rb') as saved:
            for chunk in iter(lambda: saved.read(65536), b''):
                compressed_hash.update(chunk)
        return {'file': path.name, 'sha256': compressed_hash.hexdigest(),
                'uncompressed_sha256': hashlib.sha256(raw).hexdigest(),
                'bytes': len(raw), 'compressed_bytes': path.stat().st_size}
    except OSError as error:
        # An incomplete evidence capture must stop the run, not masquerade as an HTTP failure.
        raise RuntimeError('Could not preserve the query response') from error


def request(base, expression, instant, start, end, step, deadline, *, responses=None):
    if responses is not None:
        responses = Path(responses).resolve(strict=True)
        if not responses.is_dir() or len(responses.parts) < 4 or len(str(responses)) < 10:
            raise ValueError('responses must be an existing private directory')
    endpoint = '/api/v1/query' if instant else '/api/v1/query_range'
    params = {'query': expression, 'timeout': f'{deadline}s', 'stats': 'all', 'options': 'absolute'}
    params.update({'time': end} if instant else {'start': start, 'end': end, 'step': step})
    req = urllib.request.Request(
        base.rstrip('/') + endpoint,
        urllib.parse.urlencode(params).encode(),
        headers={'Content-Type': 'application/x-www-form-urlencoded', 'Accept-Encoding': 'gzip'},
    )
    before = time.monotonic()
    try:
        try:
            response = urllib.request.urlopen(req, timeout=deadline + 10)
        except urllib.error.HTTPError as error:
            response = error
        with response:
            raw = response.read()
            size = len(raw)
            if response.headers.get('Content-Encoding') == 'gzip':
                raw = gzip.decompress(raw)
            value = json.loads(raw)
            data = value.get('data', {})
            rows = data.get('result', [])
            if data.get('resultType') in ('scalar', 'string'):
                series, points = 1, 1
            else:
                series = len(rows)
                points = sum(len(row.get('values', [])) + len(row.get('histograms', [])) +
                             int('value' in row) + int('histogram' in row) for row in rows)
            measured = {
                'http_status': response.status,
                'status': value.get('status'),
                'error_type': value.get('errorType'),
                'seconds': time.monotonic() - before,
                'wire_bytes': size,
                'series': series,
                'points': points,
                **result_fingerprints(data),
                'semantic_sha256': semantic_digest(value),
                'stats': data.get('stats', value.get('stats')),
                'warning_count': len(value.get('warnings', [])),
                'info_count': len(value.get('infos', [])),
                'outcome': 'error' if value.get('status') != 'success' else ('nonempty' if series else 'empty'),
            }
            measured['transaction_id'] = response.headers.get('X-Transaction-ID')
            if responses is not None:
                measured['response_capture'] = capture_response(responses, raw)
            return measured
    except (OSError, ValueError, urllib.error.URLError) as error:
        # Exception messages can contain endpoints or returned labels; retain the class only.
        return {'outcome': 'transport-error', 'error_class': type(error).__name__, 'seconds': time.monotonic() - before}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--url', required=True)
    parser.add_argument('--output', type=Path, required=True, help='New .jsonl.gz evidence file; parent must exist')
    parser.add_argument(
        '--responses', type=Path, help='Existing private directory for complete compressed HTTP response bodies'
    )
    parser.add_argument('--host', action='append', default=[], help='Repeat for selected hosts; omitted means fleet')
    parser.add_argument('--scope', choices=['host', 'group', 'fleet'])
    parser.add_argument('--baseline-cohort', help='Named cohort in the frozen baseline manifest')
    parser.add_argument(
        '--select', action='append', default=[], help='Catalogue ID substring; repeat to select a cohort'
    )
    parser.add_argument('--duration', type=int)
    parser.add_argument('--step', type=int)
    parser.add_argument('--deadline', type=int)
    parser.add_argument('--reference-deadline', type=int, metavar='SECONDS',
                        help='Replay a frozen cohort for result comparison under a longer deadline')
    parser.add_argument('--concurrency', type=int, choices=[1, 2, 4, 8])
    parser.add_argument('--repeats', type=int)
    parser.add_argument('--end', type=int)
    parser.add_argument('--instant', action='store_true', help='Evaluate all selected expressions as alert instants')
    parser.add_argument('--plan', action='store_true', help='Describe request counts without querying or writing')
    args = parser.parse_args()
    binding = {}
    if args.reference_deadline is not None and not args.baseline_cohort:
        parser.error('--reference-deadline requires a frozen cohort')
    if args.baseline_cohort:
        from baseline import manifest
        if (
            args.scope
            or args.select
            or args.instant
            or any(
                value is not None for value in (args.duration, args.step, args.deadline, args.concurrency, args.repeats)
            )
        ):
            parser.error('the frozen cohort supplies scope, selectors, mode, grids, deadlines and concurrency')
        frozen = manifest(args.end)
        if args.baseline_cohort not in frozen['cohorts']:
            parser.error('unknown frozen cohort: ' + args.baseline_cohort)
        cohort = frozen['cohorts'][args.baseline_cohort]
        args.scope, args.step, args.deadline = cohort['scope'], cohort['step'], cohort['deadline']
        args.concurrency, args.repeats = cohort['concurrency'], cohort['repeats']
        start, end = cohort['start'], cohort['end']
        args.duration = end - start
        if len(set(args.host)) != cohort['hosts_selected'] or len(args.host) != cohort['hosts_selected']:
            parser.error('frozen cohort requires %d distinct hosts' % cohort['hosts_selected'])
        batches = [[] for _ in range(args.repeats)]
        for row in cohort['requests']:
            case = {'id': row['id'], 'title': row['id']}
            target = {'expr': row['expression'], 'instant': row['instant'],
                      'rate_interval_seconds': cohort['rate_interval_seconds']}
            batches[row['repeat']].append((case, target))
        cases_per_repeat = len(batches[0])
        completed = len(cohort['requests'])
        binding = {'baseline_cohort': args.baseline_cohort, 'clock': frozen['clock'],
                   'manifest_runner_sha256': hashlib.sha256((HERE / 'baseline.py').read_bytes()).hexdigest(),
                   'manifest_sha256': hashlib.sha256(json.dumps(frozen, sort_keys=True).encode()).hexdigest(),
                   'host_selection_sha256': hashlib.sha256(json.dumps(args.host).encode()).hexdigest()}
        if args.reference_deadline is not None:
            if args.reference_deadline <= cohort['deadline']:
                parser.error('the reference deadline must exceed the frozen deadline')
            binding.update(reference_only=True, frozen_deadline=cohort['deadline'])
            args.deadline = args.reference_deadline
    else:
        if not args.scope:
            parser.error('--scope is required for catalogue runs')
        args.duration = 900 if args.duration is None else args.duration
        args.step = 30 if args.step is None else args.step
        args.deadline = 25 if args.deadline is None else args.deadline
        args.concurrency = 1 if args.concurrency is None else args.concurrency
        args.repeats = 1 if args.repeats is None else args.repeats
        if min(args.duration, args.step, args.deadline, args.repeats) <= 0:
            parser.error('durations, step, deadline and repeats must be positive')
        if (args.scope == 'host' and len(args.host) != 1 or args.scope == 'group' and len(args.host) < 2 or
                args.scope == 'fleet' and args.host):
            parser.error('scope must agree with host selection')
        finish = int(time.time()) if args.end is None else args.end
        end = finish // args.step * args.step
        start = (end - args.duration) // args.step * args.step
        cases = workloads(args.select)
        if not cases:
            parser.error('no matching workload')
        cases_per_repeat = len(cases)
        completed = cases_per_repeat * args.repeats
        batches = repeat_cases(cases, args.repeats)
    plan = {'schema': 1, 'scope': args.scope, 'hosts_selected': len(args.host), 'start': start, 'end': end,
            'step': args.step, 'deadline': args.deadline, 'concurrency': args.concurrency,
            'repeats': args.repeats, 'cases': cases_per_repeat,
            'instant_override': args.instant or args.baseline_cohort == 'instant-fleet',
            'rate_scrape_interval_seconds': 1, **binding,
            'response_bodies': args.responses is not None,
            'cache_state': 'uncontrolled live cache; repeated passes are warm candidates, not guaranteed cold/warm',
            'runner_sha256': hashlib.sha256(Path(__file__).read_bytes()).hexdigest(),
            'catalogue_sha256': hashlib.sha256((HERE / 'workload-catalogue.json').read_bytes()).hexdigest()}
    print(json.dumps(plan), flush=True)
    if args.plan:
        return
    parent = args.output.parent.resolve(strict=True)
    if not parent.is_dir() or args.output.suffixes[-2:] != ['.jsonl', '.gz']:
        parser.error('output must be a new .jsonl.gz file under an existing directory')
    cohort_started = time.monotonic()
    unexercised = []
    with args.output.open('xb') as destination, gzip.GzipFile(fileobj=destination, mode='wb', mtime=0) as compressed:
        def emit(value):
            compressed.write((json.dumps(value, allow_nan=False) + '\n').encode())
            compressed.flush()
            destination.flush()
        emit({'plan': plan})
        for repeat, cases in enumerate(batches):
            def run(item, repeat=repeat):
                case, target = item
                template = target['expr']
                if 'rate_interval_seconds' in target:
                    template = template.replace('$__rate_interval', f"{target['rate_interval_seconds']}s")
                expression = interpolate(template, args.host, args.step, args.duration)
                measured = request(args.url, expression, args.instant or target.get('instant', False), start, end,
                                   args.step, args.deadline, responses=args.responses)
                if args.baseline_cohort in ('controls', 'controls-host') and case['id'] != 'cheap-constant':
                    stats = (measured.get('stats') or {}).get('netdata', {})
                    selection = stats.get('selection', {})
                    if case['id'] == 'broad-metadata':
                        measured['control_exercised'] = (measured.get('outcome') == 'empty' and
                                                         selection.get('metricsVisited', 0) > 0)
                    else:
                        measured['control_exercised'] = (measured.get('outcome') == 'nonempty' and
                                                         stats.get('samplesFetched', 0) > 0)
                return {
                    'id': case['id'],
                    'title': case['title'],
                    'expression_template': target['expr'],
                    'repeat': repeat,
                    'template_sha256': hashlib.sha256(target['expr'].encode()).hexdigest(),
                    **measured,
                }
            with ThreadPoolExecutor(max_workers=args.concurrency) as pool:
                futures = [pool.submit(run, case) for case in cases]
                for future in as_completed(futures):
                    record = future.result()
                    if record.get('control_exercised') is False:
                        unexercised.append({'id': record['id'], 'repeat': repeat})
                    emit(record)
                    print(
                        json.dumps({key: record.get(key) for key in ['id', 'repeat', 'outcome', 'seconds', 'series']}),
                        flush=True,
                    )
        elapsed = time.monotonic() - cohort_started
        if args.baseline_cohort and (
            hashlib.sha256((HERE / 'baseline.py').read_bytes()).hexdigest() != binding['manifest_runner_sha256']
            or hashlib.sha256(Path(__file__).read_bytes()).hexdigest() != plan['runner_sha256']
            or frozen != manifest(args.end)
        ):
            raise RuntimeError('runner or frozen capture changed during the cohort')
        summary = {'completed_requests': completed, 'seconds': elapsed,
                   'requests_per_second': completed / elapsed}
        if args.baseline_cohort in ('controls', 'controls-host'):
            summary['unexercised_controls'] = sorted(unexercised, key=lambda row: (row['repeat'], row['id']))
        emit({'summary': summary})
        print(json.dumps({'summary': summary}), flush=True)
    if unexercised:
        parser.exit(1, 'qualification controls missed their declared coverage; see the recorded summary\n')


if __name__ == '__main__':
    main()
