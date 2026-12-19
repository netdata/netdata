# SPDX-License-Identifier: GPL-3.0-or-later
"""Check catalogue binding and interpolation before making live requests."""

import json
import copy
import struct
import subprocess
import sys
import unittest

import pytest

from baseline import manifest
from measure import interpolate, result_fingerprints, semantic_digest, workloads
import places
from workloads import EXISTING_DASHBOARDS, HERE, build, catalogue

# The two numerical tests send queries to the engine's query helper and build them with the conformance harness's
# modules, which its layout module puts on sys.path. No module of this directory shares a name with one of them.
if str(places.HARNESS) not in sys.path:
    sys.path.insert(0, str(places.HARNESS))
import layout  # noqa: E402  the harness's layout module, found through the line above

layout.importable()
from info_cases import series  # noqa: E402
from query import dataset_hex, request_hex, result_base64  # noqa: E402

# The longest one run of a tool or of the query helper may take.
SECONDS = 300


class WorkloadTests(unittest.TestCase):
    @pytest.fixture(autouse=True)
    def _toolbox(self, toolbox):
        self.toolbox = toolbox

    def query_helper(self):
        """The engine's query helper program; skips the test, or fails it when required, when it is missing."""
        self.toolbox.need('helpers')
        return self.toolbox.find('helpers')['query']

    def test_frozen_replay_and_clock(self):
        workload = manifest()
        frozen = workload['cohorts']
        self.assertEqual(
            [row['historical_peak_bytes'] for row in workload['memory_controls']], [18637800, 36656948, 160990]
        )
        catalogue = json.loads((HERE / 'workload-catalogue.json').read_text())
        order = {case['id']: i for i, case in enumerate(catalogue['workloads'])}
        counts = {'fleet4': 136, 'instant-fleet': 136, 'focus-host': 16, 'focus-group': 16,
                  'focus-fleet': 16, 'focus-fleet8': 16, 'focus-6h': 8, 'focus-24h': 8, 'focus-7d': 8}
        self.assertEqual({name: len(frozen[name]['requests']) for name in counts}, counts)
        self.assertEqual(sum(case['instant'] for case in frozen['fleet4']['requests']), 16)
        self.assertTrue(all(case['instant'] for case in frozen['instant-fleet']['requests']))
        self.assertEqual(frozen['focus-fleet8']['concurrency'], 8)
        self.assertEqual(frozen['focus-group']['hosts_selected'], 2)
        for name in counts:
            cases = frozen[name]['requests']
            sequence = [(case['repeat'], order[case['id']]) for case in cases]
            self.assertEqual(sequence, sorted(sequence), name)
            self.assertEqual(len({(case['id'], case['repeat']) for case in cases}), len(cases))
            self.assertEqual(frozen[name]['deadline'], 25)
        shifted = manifest(1800000123)['cohorts']
        self.assertEqual(shifted['focus-7d']['end'], 1800000000)
        self.assertEqual(shifted['focus-7d']['start'], 1800000000 - 7 * 86400)
        for name in counts:
            self.assertEqual(frozen[name]['requests'], shifted[name]['requests'])

    def test_frozen_leaf_sites_and_controls(self):
        cohorts = manifest(1800000000)['cohorts']
        for source, seconds in [('fleet4', 31), ('focus-6h', 61), ('focus-24h', 301), ('focus-7d', 1801)]:
            grid = cohorts['leaves-' + source]
            average = next(row for row in grid['requests'] if row['id'] == 'service-average')
            self.assertEqual(average['origin'], 'constructed')
            self.assertEqual(average['range_window_seconds'], seconds)
            self.assertIn(f'[{seconds}s]', interpolate(average['expression'], [], grid['step'], 0))
        outer = cohorts['focus-7d']
        for window, step in [(300, 30), (300, 60), (1800, 60)]:
            child = cohorts[f'leaves-focus-7d-child-{window}s-{step}s']
            self.assertEqual((child['start'], child['end'], child['step']),
                             (outer['start'] - window + step, outer['end'], step))
        witness = cohorts['tier-count']['requests'][0]
        self.assertEqual(witness['origin'], 'constructed')
        self.assertEqual(len(witness['parents']), 2)
        self.assertIn('[5m]', witness['expression'])
        self.assertEqual(witness['range_window_seconds'], 300)
        self.assertEqual(cohorts['controls-host']['hosts_selected'], 1)

    def test_extended_reference_keeps_the_frozen_workload(self):
        command = [sys.executable, str(HERE / 'measure.py'), '--baseline-cohort', 'focus-7d',
                   '--plan', '--url', 'http://127.0.0.1', '--output', 'unused.jsonl.gz']
        timed = json.loads(subprocess.check_output(command, timeout=SECONDS))
        reference = json.loads(subprocess.check_output(command + ['--reference-deadline', '90'], timeout=SECONDS))
        self.assertEqual(timed['deadline'], 25)
        self.assertEqual(reference, timed | {'deadline': 90, 'reference_only': True, 'frozen_deadline': 25})
        invalid = subprocess.run(command + ['--reference-deadline', '25'], capture_output=True, timeout=SECONDS)
        self.assertNotEqual(invalid.returncode, 0)

    def test_semantic_digest_covers_diagnostics(self):
        result = {'status': 'success', 'data': {'resultType': 'matrix', 'result': []}, 'infos': ['one']}
        self.assertEqual(semantic_digest(result),
                         semantic_digest(result | {'data': result['data'] | {'stats': {'timings': 53}}}))
        self.assertNotEqual(semantic_digest(result), semantic_digest(result | {'infos': ['two']}))
        error = {'status': 'error', 'errorType': 'timeout', 'error': 'query timed out'}
        self.assertEqual(semantic_digest(error), semantic_digest(error | {'stats': {'available': True}}))
        self.assertNotEqual(semantic_digest(error), semantic_digest(error | {'error': 'other cause'}))

    def test_complete_result_fingerprints_preserve_content_and_duplicates(self):
        for kind, field, sample in [('vector', 'value', [1, '2']), ('matrix', 'values', [[1, '2'], [2, '3']])]:
            histogram_field = 'histogram' if kind == 'vector' else 'histograms'
            histogram = [1, {'count': '2', 'sum': '3', 'buckets': [[0, '0', '1', '2']]}]
            rows = [{'metric': {'id': 'a'}, field: sample},
                    {'metric': {'id': 'b'}, histogram_field: histogram if kind == 'vector' else [histogram]}]
            baseline = result_fingerprints({'resultType': kind, 'result': rows})
            reordered = result_fingerprints({'resultType': kind, 'result': rows[::-1]})
            self.assertNotEqual(baseline['result_sha256'], reordered['result_sha256'])
            self.assertEqual(baseline['result_unordered_sha256'], reordered['result_unordered_sha256'])
            changes = [rows + [rows[0]], rows[:1]]
            changed = copy.deepcopy(rows)
            changed[0]['metric']['id'] = 'changed'
            changes.append(changed)
            for position, value in [(0, 9), (1, 'NaN'), (1, '+Inf'), (1, '2.0000000000000004')]:
                changed = copy.deepcopy(rows)
                point = changed[0][field] if kind == 'vector' else changed[0][field][0]
                point[position] = value
                changes.append(changed)
            changed = copy.deepcopy(rows)
            point = changed[1][histogram_field] if kind == 'vector' else changed[1][histogram_field][0]
            point[1]['buckets'][0][-1] = '3'
            changes.append(changed)
            for changed in changes:
                self.assertNotEqual(
                    baseline['result_unordered_sha256'],
                    result_fingerprints({'resultType': kind, 'result': changed})['result_unordered_sha256'],
                )
        for kind in ['scalar', 'string']:
            result = result_fingerprints({'resultType': kind, 'result': [1, '2']})
            self.assertEqual(result['result_sha256'], result['result_unordered_sha256'])
            self.assertEqual(result['result_type'], kind)

    def test_every_target_resolves(self):
        cases = workloads([])
        self.assertEqual(len(cases), 136)
        self.assertEqual(len({case['id'] for case, _ in cases}), len(cases))
        for _, target in cases:
            expression = interpolate(target['expr'], [], 30, 900)
            self.assertNotIn('${', expression)
            self.assertNotIn('rate(app_', expression)

    def test_host_regex_and_promql_string_escaping(self):
        expression = interpolate('m{host=~"${host}"}', ['a.example', 'node"x'], 30, 900)
        raw = expression[len('m{host=~'): -1]
        self.assertEqual(json.loads(raw), 'a\\.example|node"x')

    def test_unknown_variable_is_an_error(self):
        with self.assertRaises(ValueError):
            interpolate('m{x="${missing}"}', [], 30, 900)

    def test_packet_ratio_does_not_count_multicast_twice(self):
        binary = self.query_helper()
        _, target = next(row for row in workloads([]) if row[0]['title'] == 'Network drops per observed packet')
        rows = []
        for name, dimension, value in [('net_packets', 'received', 100), ('net_packets', 'sent', 50),
                                       ('net_packets', 'multicast', 25), ('net_drops', 'inbound', 15)]:
            rows.append(series({'__name__': name, 'netdata_host_name': 'fixture', 'netdata_dimension_id': dimension},
                               [(t, value * t / 1000, 'float') for t in [0, 15000, 30000, 45000, 60000]]))
        query = {'id': 'packet-ratio', 'query': interpolate(target['expr'], [], 30, 900), 'profile': 'server-default',
                 'mode': 'instant', 'time_ms': 60000, 'start_ms': 60000, 'end_ms': 60000,
                 'step_ms': 30000, 'lookback_ms': 300000, 'subquery_step_ms': 60000}
        messages = [{'op': 'dataset', 'dataset_id': 'm', 'dataset': dataset_hex({'schema_version': 1, 'series': rows}),
                     'page_size': 17}, request_hex(query, 'm')]
        result = subprocess.run([str(binary)], input=('\n'.join(map(json.dumps, messages)) + '\n').encode(),
                                capture_output=True, check=True, timeout=SECONDS)
        packets = [json.loads(line) for line in result.stdout.splitlines()]
        value = result_base64(next(packet['result'] for packet in packets if packet.get('id') == 'packet-ratio'))
        actual = struct.unpack('>d', bytes.fromhex(value['rows'][0]['points'][0]['float']))[0]
        self.assertAlmostEqual(actual, 0.1, places=14)

    def test_historical_comparison_preserves_host_matcher(self):
        binary = self.query_helper()
        rows = [series({'__name__': 'system_cpu', 'netdata_host_name': 'fixture', 'netdata_host_id': 'fixture-id',
                        'netdata_dimension_id': 'idle'}, [(0, 80, 'float'), (3600000, 50, 'float')])]
        cases = [row for row in workloads([]) if row[0]['title'] in
                 ('CPU busy change versus one hour ago', 'CPU increase from one hour ago above 20 points')]
        messages = [{'op': 'dataset', 'dataset_id': 'm', 'dataset': dataset_hex({'schema_version': 1, 'series': rows}),
                     'page_size': 17}]
        for case, target in cases:
            query = {'id': case['id'], 'query': interpolate(target['expr'], ['fixture'], 30, 900),
                     'profile': 'server-default', 'mode': 'instant', 'time_ms': 3600000, 'start_ms': 3600000,
                     'end_ms': 3600000, 'step_ms': 30000, 'lookback_ms': 300000, 'subquery_step_ms': 60000}
            messages.append(request_hex(query, 'm'))
        result = subprocess.run([str(binary)], input=('\n'.join(map(json.dumps, messages)) + '\n').encode(),
                                capture_output=True, check=True, timeout=SECONDS)
        packets = [json.loads(line) for line in result.stdout.splitlines()]
        actual = [result_base64(packet['result']) for packet in packets if 'id' in packet]
        self.assertEqual(len(actual), 2)
        for value in actual:
            self.assertEqual(len(value['rows']), 1, value)
            self.assertEqual(struct.unpack('>d', bytes.fromhex(value['rows'][0]['points'][0]['float']))[0], 30)

    def test_generator_check_passes(self):
        # The generator's own byte comparison of every generated file, as `workloads.py --check` runs it.
        done = subprocess.run([sys.executable, str(HERE / 'workloads.py'), '--check'], capture_output=True, text=True,
                              timeout=SECONDS)
        self.assertEqual((done.returncode, done.stderr), (0, ''))
        self.assertEqual(json.loads(done.stdout), {'dashboards': 12, 'workloads': 136})

    def test_generated_files_and_catalogue_match(self):
        generated = build()
        for name, value in generated.items():
            self.assertEqual(json.loads((HERE / name).read_text()), value)
        all_dashboards = {name: json.loads((HERE / name).read_text()) for name in EXISTING_DASHBOARDS}
        all_dashboards.update(generated)
        self.assertEqual(json.loads((HERE / 'workload-catalogue.json').read_text()), catalogue(all_dashboards))

