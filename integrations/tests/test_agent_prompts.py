#!/usr/bin/env python3
"""Every integration carries an ``agent_prompt``: plain Markdown a user pastes into their own AI agent, hand-written in
the source entry or rendered from a template, always ending with the shared Rules block."""

import contextlib
import copy
import io
import sys
import unittest
from pathlib import Path
from unittest import mock

INTEGRATIONS_DIR = Path(__file__).resolve().parents[1]
REPO_ROOT = INTEGRATIONS_DIR.parent
sys.path.insert(0, str(INTEGRATIONS_DIR))

import _common  # noqa: E402
from agent_prompts import finish_prompt  # noqa: E402
from gen_integrations import get_jinja_env, render_sections  # noqa: E402

RULES = (INTEGRATIONS_DIR / 'templates/agent_prompt/rules.md').read_text(encoding='utf-8').strip()


class FinishPromptTest(unittest.TestCase):
    def finish(self, body):
        return finish_prompt(get_jinja_env(), body)

    def test_rules_are_appended_once_at_the_end(self):
        text, problems = self.finish('## Goal\n\nX.\n')
        self.assertEqual(('## Goal\n\nX.\n\n' + RULES + '\n', []), (text, problems))

    def test_blank_body_stays_empty(self):
        self.assertEqual(('', []), self.finish(' \n'))

    def test_a_body_with_its_own_rules_is_a_problem(self):
        for heading in ('## Rules', '## Rules ##', '## Rules ##  '):
            with self.subTest(heading):
                self.assertEqual(1, len(self.finish(f'## Goal\n\nX.\n\n{heading}\n\n- none')[1]))

    def test_links_work_outside_the_repository(self):
        text, _ = self.finish('[a](/docs/x.md) [b](#option-url)')
        self.assertTrue(text.startswith('[a](https://github.com/netdata/netdata/blob/master/docs/x.md) b\n'))

    def test_relative_links_become_their_text(self):
        cases = {
            '[a](../x.md)': 'a',
            '[a](x.md)': 'a',
            '[a](../../R.md#y)': 'a',
            '[a](../x.md "Title")': 'a',
            '[`a[0]`](#option-a)': '`a[0]`',
            '[![i](https://img/x.svg)](../x.md)': '![i](https://img/x.svg)',
            '[![i](../x.svg)](https://example.com)': '[i](https://example.com)',
            "[a](../y 'T')": 'a',
            '[a [b] c](../x.md)': 'a [b] c',
            '[a](<../x y.md>)': 'a',
            '[a](<https://example.com>)': '[a](<https://example.com>)',
            '[a](HTTPS://example.com)': '[a](HTTPS://example.com)',
            '[a](https://example.com/x)': '[a](https://example.com/x)',
            '[a](mailto:x@example.com)': '[a](mailto:x@example.com)',
        }
        for source, expected in cases.items():
            with self.subTest(source):
                self.assertEqual((f'{expected}\n\n{RULES}\n', []), self.finish(source))

    def test_repository_links_become_absolute_whatever_the_link_form(self):
        url = 'https://github.com/netdata/netdata/blob/master/docs/x'
        cases = {
            '[![i](https://img/x.svg)](/docs/x.md)': f'[![i](https://img/x.svg)]({url}.md)',
            '[a [b] c](/docs/x.md)': f'[a [b] c]({url}.md)',
            "[a](/docs/x.md 'T')": f"[a]({url}.md 'T')",
            '[a](/docs/x_((y)).md)': f'[a]({url}_((y)).md)',
            '[a](</docs/x.md>)': f'[a](<{url}.md>)',
        }
        for source, expected in cases.items():
            with self.subTest(source):
                self.assertEqual((f'{expected}\n\n{RULES}\n', []), self.finish(source))

    def test_a_relative_link_that_cannot_be_reduced_is_a_problem(self):
        for source, target in {'[a](../x_((y)).md)': '../x_((y', '[a [b [c]]](../x.md)': '../x.md'}.items():
            with self.subTest(source):
                _, problems = self.finish(source)
                self.assertEqual(1, len(problems))
                self.assertIn(repr(target), problems[0])

    def test_a_stray_backtick_does_not_expose_the_code_after_it(self):
        fence = '```sh\necho `date` [x](/docs/y)\n```'
        for stray in ('Press the ` key', 'Press the \\` key', '- Press the ` key\n- Run `x` and [`y`](https://y)'):
            with self.subTest(stray):
                self.assertEqual((f'{stray}\n{fence}\n\n{RULES}\n', []), self.finish(f'{stray}\n{fence}\n'))

    def test_code_is_left_alone(self):
        code = 're: ^[0-9](#.*)$ [t](../x.md) [d](/docs/x.md) <details>'
        regions = {
            'backtick fence': f'```yaml\n<details>\n{code}\n\n{code}\n```',
            'tilde fence': f'~~~\n{code}\n```\n{code}\n~~~',
            'indented fence': f'1. Step\n\n   ```yaml\n   {code}\n   ```',
            'fence opening a list item': f'- ```yaml\n  {code}\n\n  {code}\n  ```',
            'code span': f'Set `{code}` here',
            'code span with a longer fence': f'Set ``{code} ` `` here',
            'unparseable link in a fence': '```\n[a](../x_((y)).md) ](z\n```',
            'unparseable link in a code span': '`[a](../x_((y)).md) ](z`',
            'install placeholder': '```bash\n{% install_command %}\n```',
        }
        for name, region in regions.items():
            with self.subTest(name):
                text, problems = self.finish(f'<details>\n[a](../x.md)\n\n{region}\n\n[b](#y)\n</details>')
                self.assertEqual((f'a\n\n{region}\n\nb\n\n{RULES}\n', []), (text, problems))

    def test_folding_html_is_removed_but_its_text_stays(self):
        text, _ = self.finish('<details>\n<summary>More</summary>\n\nBody\n\n</details>')
        self.assertNotRegex(text, r'</?(details|summary)')
        self.assertIn('More', text)
        self.assertIn('Body', text)


class OverrideTest(unittest.TestCase):
    def setUp(self):
        self.warnings_before = len(_common.WARNINGS)
        self.addCleanup(self._restore_warnings)
        # warn() would otherwise print a GitHub annotation on a real file in CI.
        patcher = mock.patch.object(_common, 'GITHUB_ACTIONS', False)
        patcher.start()
        self.addCleanup(patcher.stop)

    def _restore_warnings(self):
        del _common.WARNINGS[self.warnings_before:]

    @staticmethod
    def render(meta=None, **fields):
        item = {
            'integration_type': 'logs',
            '_src_path': Path('integrations/logs/metadata.yaml'),
            'meta': {'name': 'Example', **(meta or {})},
            **fields,
        }
        clean_item = copy.deepcopy(item)
        render_sections(item, clean_item, ['overview', 'setup'], item['meta'])
        return item, clean_item

    def test_override_wins_in_both_variants(self):
        for item in self.render(agent_prompt='## Goal\n\nMine.\n'):
            self.assertEqual('## Goal\n\nMine.\n\n' + RULES + '\n', item['agent_prompt'])
        self.assertEqual([], _common.WARNINGS[self.warnings_before:])

    def test_override_gets_the_variable_pass(self):
        for item in self.render(meta={'variables': {'port': 1}}, agent_prompt='P [[ variables.port ]]'):
            self.assertTrue(item['agent_prompt'].startswith('P 1\n'))

    def test_unknown_type_gets_an_empty_string(self):
        for item in self.render(integration_type='unknown'):
            self.assertEqual('', item['agent_prompt'])

    def test_problem_warns_with_the_source_file(self):
        with contextlib.redirect_stdout(io.StringIO()):
            item, _ = self.render(agent_prompt='## Goal\n\nX.\n\n## Rules\n\n- none')

        warnings = _common.WARNINGS[self.warnings_before:]
        self.assertEqual([str(item['_src_path'])], [path for path, _ in warnings])
        self.assertIn('agent_prompt: ', warnings[0][1])


class SchemaTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.source = _common.load_yaml(REPO_ROOT / 'src/go/plugin/go.d/collector/nginx/metadata.yaml')

    def test_marker_and_override_are_typed(self):
        targets = {
            'entry': (lambda module: module, 'text', True),
            'prerequisite': (lambda module: module['setup']['prerequisites']['list'][0], True, 'yes'),
            'example': (lambda module: module['setup']['configuration']['examples']['list'][0], True, 'yes'),
        }
        for name, (target, accepted, rejected) in targets.items():
            for value, valid in ((accepted, True), (rejected, False)):
                with self.subTest(name, value=value):
                    data = copy.deepcopy(self.source)
                    target(data['modules'][0])['agent_prompt'] = value
                    self.assertEqual(valid, _common.COLLECTOR_VALIDATOR.is_valid(data))


if __name__ == '__main__':
    unittest.main()
