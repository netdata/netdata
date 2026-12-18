#!/usr/bin/env python3
# SPDX-License-Identifier: GPL-3.0-or-later
"""Expand the frozen PromQL baseline workload without contacting a server."""

import argparse
import gzip
import hashlib
import json
from pathlib import Path

HERE = Path(__file__).resolve().parent
CATALOGUE_SHA256 = 'd9be7b94b634c701a3e7264fb46b94e41eee71966d5f8b8a03c6071148567e0a'
ORIGINAL = ('practical-measurements.jsonl.gz',
            '2a4c0db1554c69ab037607151b5b92b23f863972d51c278d3557c7c30a7f556c',
            'ec472271e5690cf14d93b26ad21b922b4ffac08e40e107dbef9c2de6dea2dfd4')
REFERENCE = ('journal-order-after-measurements.jsonl.gz',
             '5cc4bd54d2109cd09dc06e0ec0dd38c85ff6a8310b7f905cf6edfd11be16fcd0',
             '7a3d1f3f428d114aef1a0f7f3796ec754dfd47a8f5c151c768e9989a53e21496')

HOST = 'netdata_host_name=~"${host}"'
APP = 'app_cpu_utilization{' + HOST + '}'
SERVICE = 'cgroup_cpu{' + HOST + '}'
CPU = 'system_cpu{' + HOST + ',netdata_dimension_id="idle"}'
RAM = 'system_ram{' + HOST + '}'
USED = 'system_ram{' + HOST + ',netdata_dimension_id="used"}'
NET = 'system_net{' + HOST + ',netdata_dimension_id="InOctets"}'
RATE = 'rate(' + SERVICE + '[$__rate_interval])'
AVG = 'avg_over_time(' + SERVICE + '[$__rate_interval])'

# These five panels account for all nine historical timeouts. Retain each subquery
# site's range and resolution so its standalone selector sees the same child grid.
APP_PANEL = 'nd-pql-fleet-applications/1/A'
SERVICE_PANEL = 'nd-pql-service-instances/7/A'
CAPACITY_PANEL = 'nd-pql-fleet-capacity/1/A'
ALERT_PANEL = 'nd-pql-alert-expressions/6/A'
HISTORY_PANEL = 'nd-pql-history-comparisons/8/A'
LEAVES = {
    APP_PANEL: [('application', APP, 0, 0)],
    SERVICE_PANEL: [('service', SERVICE, 0, 0), ('service-rate', RATE, 0, 0)],
    CAPACITY_PANEL: [('ram-used', USED, 0, 0), ('ram', RAM, 0, 0)],
    ALERT_PANEL: [('idle', CPU, 300, 60), ('idle', CPU, 1800, 60)],
    HISTORY_PANEL: [('idle', CPU, 300, 30)],
}


def capture(binding):
    filename, compressed_digest, raw_digest = binding
    data = (HERE / filename).read_bytes()
    if hashlib.sha256(data).hexdigest() != compressed_digest:
        raise ValueError(f'compressed capture changed: {filename}')
    raw = gzip.decompress(data)
    if hashlib.sha256(raw).hexdigest() != raw_digest:
        raise ValueError(f'uncompressed capture changed: {filename}')
    return [json.loads(line) for line in raw.splitlines()]


def manifest(end=None):
    """Use recorded clocks by default; an explicit end retimes both sides identically."""
    reference = capture(REFERENCE)
    catalogue = (HERE / 'workload-catalogue.json').read_bytes()
    if hashlib.sha256(catalogue).hexdigest() != CATALOGUE_SHA256:
        raise ValueError('historical submission catalogue changed')
    order = {w['id']: i for i, w in enumerate(json.loads(catalogue)['workloads'])}
    actual = {(row['cohort'], row['id'], row['repeat']): row for row in reference if 'id' in row}
    templates = {row['id']: row['expression_template'] for row in actual.values()}
    # Every fleet4 request succeeded in the bound capture. Its actual response
    # distinguishes instant panel targets from ranges independently of today's JSON.
    instant_ids = {row['id'] for row in actual.values()
                   if row['cohort'] == 'fleet4' and row['result_type'] == 'vector'}
    cohorts = {}
    timed_out = []
    for entry in capture(ORIGINAL):
        name, row = entry['cohort'], entry['record']
        if 'plan' in row:
            p = row['plan']
            if p['catalogue_sha256'] != CATALOGUE_SHA256:
                raise ValueError(f'capture used a different submission catalogue: {name}')
            duration = p['end'] - p['start']
            finish = p['end'] if end is None else end // p['step'] * p['step']
            cohorts[name] = {'scope': p['scope'], 'hosts_selected': p['hosts_selected'],
                             'start': finish - duration, 'end': finish, 'step': p['step'],
                             'deadline': p['deadline'], 'concurrency': p['concurrency'],
                             'repeats': p['repeats'], 'requests': []}
        elif 'id' in row:
            key = name, row['id'], row['repeat']
            measured = actual.pop(key)
            if row['expression_template'] != measured['expression_template']:
                raise ValueError(f'captured expressions disagree for {key}')
            instant = name == 'instant-fleet' or row['id'] in instant_ids
            cohorts[name]['requests'].append({'id': row['id'], 'repeat': row['repeat'],
                                             'expression': row['expression_template'], 'instant': instant})
            if measured['error_type'] == 'timeout':
                timed_out.append((name, row['id']))
    if actual or sum(len(c['requests']) for c in cohorts.values()) != 360 or len(timed_out) != 9:
        raise ValueError('frozen request or timeout roster changed')
    # Captures append completed futures. The historical runner submitted in catalogue order.
    for cohort in cohorts.values():
        cohort['requests'].sort(key=lambda row: (row['repeat'], order[row['id']]))

    def add(group, grid, case_id, expr, origin, parents=(), child_range=0, child_step=0):
        if origin == 'extracted' and (not parents or any(expr not in templates[p] for p in parents)):
            raise ValueError(f'extracted expression absent from its captured parent: {case_id}')
        if group not in cohorts:
            parent = cohorts[grid]
            start = parent['start']
            if child_step:
                start = ((start - child_range) // child_step + 1) * child_step
            cohorts[group] = {**parent, 'start': start, 'step': child_step or parent['step'],
                              'concurrency': 1, 'repeats': 1, 'requests': []}
        cases = cohorts[group]['requests']
        case = next((case for case in cases if case['id'] == case_id), None)
        if case is None:
            case = {'id': case_id, 'repeat': 0, 'expression': expr, 'instant': False,
                    'origin': origin, 'parents': []}
            cases.append(case)
        elif (case['expression'], case['origin']) != (expr, origin):
            raise ValueError(f'conflicting definitions for {group}/{case_id}')
        for parent in parents:
            if parent not in case['parents']:
                case['parents'].append(parent)

    for grid in ('fleet4', 'focus-6h', 'focus-24h', 'focus-7d'):
        group = 'leaves-' + grid
        add(group, grid, 'application', APP, 'extracted', [APP_PANEL])
        add(group, grid, 'service-rate', RATE, 'extracted', [SERVICE_PANEL])
        add(group, grid, 'service-average', AVG, 'constructed', [SERVICE_PANEL])
        if grid in ('focus-24h', 'focus-7d'):
            add(group, grid, 'bandwidth-rate', 'rate(' + NET + '[$__rate_interval])', 'extracted',
                ['nd-pql-fleet-bandwidth/1/A'])
    for grid, panel in timed_out:
        for label, leaf, child_range, child_step in LEAVES[panel]:
            group = 'leaves-' + grid
            if child_step:
                group += f'-child-{child_range}s-{child_step}s'
            add(group, grid, label, leaf, 'extracted', [panel], child_range, child_step)
    add('tier-count', 'focus-24h', 'network-count', 'count_over_time(' + NET + '[5m])',
        'constructed', ['nd-pql-fleet-bandwidth/1/A', 'nd-pql-data-availability/7/A'])
    add('controls', 'fleet4', 'cheap-constant', 'vector(1)', 'control')
    add('controls', 'fleet4', 'sparse-name', 'postgres_db_transactions_rate{' + HOST + '}', 'control')
    add('controls', 'fleet4', 'broad-metadata', '{netdata_dimension_id="__baseline_absent__"}', 'control')
    add('controls-host', 'focus-host', 'cheap-storage', USED, 'extracted', [CAPACITY_PANEL])
    # Choose controls whose original response completed. Deadline-censored peaks are partial.
    heavy = [
        ('instant-fleet', 'nd-promql-apps/9/A', 'providerHeld'),
        ('instant-fleet', 'nd-promql-apps/9/A', 'workspace'),
        ('fleet4', 'nd-pql-fleet-applications/12/A', 'result'),
    ]
    controls = []
    for grid, panel, category in heavy:
        row = next(r for r in reference if r.get('cohort') == grid and r.get('id') == panel)
        if row['status'] != 'success' or not row['series']:
            raise ValueError(f'no complete response for memory control {grid}/{panel}')
        controls.append({'cohort': grid, 'id': panel, 'category': category,
                         'historical_peak_bytes': row['stats']['netdata']['memoryBytes'][category]['peak']})
    for cohort in cohorts.values():
        seconds = max(cohort['step'] + 1, 4)
        cohort['rate_interval_seconds'] = seconds
        for case in cohort['requests']:
            if 'origin' in case:
                case['range_window_seconds'] = (seconds if '[$__rate_interval]' in case['expression']
                                                else 300 if case['id'] == 'network-count' else None)
    return {'schema': 2, 'catalogue_sha256': CATALOGUE_SHA256, 'historical_requests': 360, 'historical_timeouts': 9,
            'memory_controls': controls,
            'clock': 'recorded' if end is None else 'retimed',
            'sources': {name: {'sha256': digest, 'uncompressed_sha256': raw}
                        for name, digest, raw in (ORIGINAL, REFERENCE)}, 'cohorts': cohorts}


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--end', type=int, help='Fixed Unix timestamp on the measured dataset')
    print(json.dumps(manifest(parser.parse_args().end), indent=2))
