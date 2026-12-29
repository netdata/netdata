#!/usr/bin/env python3
"""Every integration carries an ``agent_prompt``: plain Markdown a user pastes into their own AI agent, hand-written in
the source entry or rendered from a template, always ending with the shared Rules block."""

import contextlib
import copy
import functools
import io
import json
import re
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

INTEGRATIONS_DIR = Path(__file__).resolve().parents[1]
REPO_ROOT = INTEGRATIONS_DIR.parent
sys.path.insert(0, str(INTEGRATIONS_DIR))

import _common  # noqa: E402
import gen_integrations  # noqa: E402
import gen_npm_catalog  # noqa: E402
from agent_prompts import INSTALL_COMMAND, finish_prompt, prompt_context, render_agent_prompt  # noqa: E402
from gen_docs_integrations import read_integrations_js  # noqa: E402
from gen_integrations import (  # noqa: E402
    DEPLOY_VALIDATOR, DISTROS_FILE, get_jinja_env, load_deploy, render_deploy, render_sections,
)

RULES = (INTEGRATIONS_DIR / 'templates/agent_prompt/rules.md').read_text(encoding='utf-8').strip()


@functools.cache
def source_entries():
    """Every entry of every source file, before rendering. Loading takes about 25 seconds, so the result is shared: do
    not modify it."""
    loaders = [value for name, value in vars(gen_integrations).items()
               if name.startswith('load_') and name not in ('load_yaml', 'load_categories', 'load_stock_rules')]

    return tuple(entry for load in loaders for entry in load())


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


class CollectorPromptTest(unittest.TestCase):
    @staticmethod
    def collector_item(plugin_name='go.d.plugin', contexts=('example.requests',), **setup_overrides):
        """A complete minimal go.d entry. Keyword arguments replace whole keys of ``setup``, or, for ``file``,
        ``options`` and ``examples``, of ``setup.configuration``."""
        configuration = {
            'file': {'name': 'go.d/example.conf'},
            'options': {'description': 'Global: update_every.', 'list': [
                {'name': 'url', 'description': 'Server\nURL.', 'default_value': 'http://127.0.0.1/x', 'required': True},
                {'name': 'timeout', 'description': 'Request timeout.', 'default_value': 1, 'required': False},
            ]},
            'examples': {'folding': {'enabled': True, 'title': ''}, 'list': []},
        }
        for key in configuration:
            if key in setup_overrides:
                configuration[key] = setup_overrides.pop(key)

        return {
            'integration_type': 'collector',
            '_src_path': Path('src/go/plugin/go.d/collector/example/metadata.yaml'),
            'meta': {'plugin_name': plugin_name, 'module_name': 'example', 'monitored_instance': {'name': 'Example'}},
            'setup': {
                'prerequisites': {'list': [{'title': 'Enable the status page', 'description': 'Do it.'}]},
                'configuration': configuration,
                **setup_overrides,
            },
            'metrics': {'scopes': [{'name': 'global', 'metrics': [{'name': name} for name in contexts]}]},
        }

    def prompt(self, **kwargs):
        text, problems = render_agent_prompt(get_jinja_env(), self.collector_item(**kwargs))
        self.assertEqual([], problems)
        return text

    @staticmethod
    def example(**fields):
        return {'name': 'Basic', 'description': 'D.', 'config': 'jobs:\n  - name: local\n    address: 0.0.0.0\n', **fields}

    @staticmethod
    def options(description):
        return {'description': description, 'list': []}

    def test_sections_in_order(self):
        for integration_type in ('collector', 'flows', 'device'):
            with self.subTest(integration_type):
                item = {**self.collector_item(), 'integration_type': integration_type}
                text, problems = render_agent_prompt(get_jinja_env(), item)
                self.assertEqual([], problems)
                self.assertEqual(['Goal', 'Before you start', 'Steps', 'Verify', 'Rules'],
                                 re.findall(r'^## (.+)$', text, re.MULTILINE))
                self.assertIn('## Goal\n\nNetdata on this machine collects Example data.\n\n## Before', text)

    def test_steps_are_numbered_without_gaps(self):
        for options in ({}, {'options': self.options('Notes.')}, {'examples': {'list': [self.example(agent_prompt=True)]}}):
            with self.subTest(options):
                self.assertEqual(list('12345'), re.findall(r'^(\d)\. ', self.prompt(**options), re.MULTILINE))

    def test_required_options_are_asked_for_without_defaults(self):
        text = self.prompt()
        self.assertIn('\n   - `url`: Server URL.\n4. Write the values', text)
        self.assertNotIn('http://127.0.0.1/x', text)
        self.assertNotIn('timeout', text)
        self.assertNotIn('update_every', text)

    def test_notes_replace_the_list_when_nothing_is_required(self):
        text = self.prompt(options=self.options('Two sections:\n\n- `[a]`\n\n```ini\n[a]\n  x = y|z\n```\n'))
        self.assertIn('\n3. Two sections:\n\n   - `[a]`\n\n   ```ini\n   [a]\n     x = y|z\n   ```\n\n'
                      '   Ask me for the values this needs, and leave every other setting at its default.\n4. Write', text)

    def test_one_paragraph_of_notes_and_the_question_share_a_line(self):
        text = self.prompt(options=self.options('Configure the\nhostname.\n'))
        self.assertIn('\n3. Configure the\n   hostname. Ask me for the values this needs, and leave every other setting '
                      'at its default.\n4. Write', text)
        self.assertNotIn('which settings I want to change', text)

    def test_blank_notes_leave_no_trailing_space(self):
        self.assertIn('\n3. Ask me which settings I want to change, and leave every other setting at its default.\n4. Write',
                      self.prompt(options=self.options('')))

    def test_edit_config_does_not_promise_a_stock_file(self):
        self.assertIn('If it does not, create it from that directory with `./edit-config --editor true '
                      'go.d/example.conf`, which creates it from the stock file when there is one, without opening an '
                      'editor.\n3. ', self.prompt())

    def test_unmarked_example_never_appears(self):
        text = self.prompt(examples={'list': [self.example(), self.example(agent_prompt=False)]})
        self.assertIn('## Steps', text)
        self.assertNotIn('address: 0.0.0.0', text)
        self.assertNotIn('```yaml', text)

    def test_marked_example_appears(self):
        text = self.prompt(examples={'list': [self.example(config='unmarked: 1'), self.example(agent_prompt=True)]})
        self.assertIn('\n\n```yaml\njobs:\n  - name: local\n    address: 0.0.0.0\n```\n\n5. Ask me', text)
        self.assertNotIn('unmarked', text)

    def test_two_marked_examples_are_a_problem(self):
        item = self.collector_item(examples={'list': [self.example(agent_prompt=True)] * 2})
        _, problems = render_agent_prompt(get_jinja_env(), item)
        self.assertEqual(1, len(problems))
        self.assertIn('2 examples', problems[0])

    def test_unmarked_prerequisite_is_a_title_only(self):
        text = self.prompt(prerequisites={'list': [
            {'title': 'Allow connections', 'description': 'Run systemctl restart beanstalkd.'}]})
        self.assertIn('\n- Allow connections\n\n## Steps', text)
        self.assertNotIn('systemctl restart beanstalkd', text)

    def test_marked_prerequisite_brings_its_text(self):
        text = self.prompt(prerequisites={'list': [
            {'title': 'First', 'description': 'One.\n\n```sh\nid\n```\n', 'agent_prompt': True},
            {'title': 'Second', 'description': 'Two.'}]})
        self.assertIn('\n- First\n  One.\n\n  ```sh\n  id\n  ```\n- Second\n\n## Steps', text)

    def test_blank_prerequisite_titles_leave_no_section(self):
        text = self.prompt(prerequisites={'list': [{'title': '', 'description': ''}, {'title': ' ', 'description': ''}]})
        self.assertIn('Example data.\n\n## Steps', text)
        self.assertNotIn('## Before you start', text)

    def test_no_configuration_file(self):
        text = self.prompt(plugin_name='proc.plugin', file={'name': '', 'description': ''})
        self.assertIn('## Steps\n\nThere is nothing to configure. Check that Netdata is running on this machine.\n\n'
                      '## Verify\n', text)
        self.assertNotIn('edit-config', text)

    def test_section_name_is_named(self):
        text = self.prompt(plugin_name='freebsd.plugin',
                           file={'name': 'netdata.conf', 'section_name': '[plugin:freebsd]'})
        self.assertIn('4. Write the values to `netdata.conf`, in the `[plugin:freebsd]` section. Keep', text)
        self.assertIn('4. Write the values to `go.d/example.conf`. Keep', self.prompt())

    def test_ui_job_check_only_for_go_d_jobs(self):
        check = 'saved from the Netdata UI'
        self.assertIn(check, self.prompt())
        self.assertNotIn(check, self.prompt(single_job=True))
        self.assertNotIn(check, self.prompt(plugin_name='ibm.d.plugin'))

    def test_the_name_of_the_added_go_d_job_is_asked_for(self):
        self.assertIn('Add one job under `jobs:`, and ask me for its `name`. Ask me whether a job with the same name',
                      self.prompt())
        for fields in ({'single_job': True}, {'plugin_name': 'ibm.d.plugin'}):
            with self.subTest(fields):
                self.assertNotIn('ask me for its `name`', self.prompt(**fields))

    def test_verify_checks_the_added_go_d_job(self):
        verify = (
            "## Verify\n\nWait a minute, then run `curl -s 'http://localhost:19999/api/v1/allmetrics?format=json&"
            "filter=netdata.go_d_example*_data_collection_status'` and find the chart of the job you added: "
            '`netdata.go_d_example_<job>_data_collection_status`, where `<job>` is the job name from step 4 with spaces, '
            'dots and colons replaced by `_`, or `netdata.go_d_example_data_collection_status` when the job is named '
            '`example`. Ignore charts of other modules. It must show the job collecting successfully: `success` is 1 and '
            '`failed` is 0. If the chart is missing or failing, '
            'show me the recent Netdata log lines about it and stop.\n\n## Rules')
        for contexts in (('a.1', 'a.2'), ()):
            with self.subTest(contexts):
                text = self.prompt(contexts=contexts)
                self.assertIn(verify, text)
                self.assertNotIn('a.1', text)

    def test_verify_names_up_to_three_contexts(self):
        contexts = ('a.1', 'a.2', 'a.3', 'a.4')
        for fields in ({'plugin_name': 'proc.plugin'}, {'plugin_name': 'python.d.plugin'}, {'single_job': True}):
            with self.subTest(fields):
                self.assertIn('look for the contexts `a.1`, `a.2`, `a.3`. If', self.prompt(contexts=contexts, **fields))

    def test_verify_names_a_single_context_in_the_singular(self):
        for contexts in (('a.1',), ('a.1', 'a.1')):
            with self.subTest(contexts):
                self.assertIn('look for the context `a.1`. If', self.prompt(plugin_name='proc.plugin', contexts=contexts))

    def test_verify_without_contexts_names_what_the_plugin_writes_on_its_charts(self):
        cases = {
            'go.d.plugin': 'charts whose `module` is `example`',
            'ebpf-go.plugin': 'charts whose `module` is `example`',
            'python.d.plugin': 'charts whose `module` is `example`',
            'netflow-plugin': 'charts whose `plugin` is `netflow-plugin`',
            'netdata': 'charts whose `plugin` is `netdata`',
            'otel.plugin': 'charts for Example',
            'network-viewer.plugin': 'charts for Example',
        }
        for plugin_name, expected in cases.items():
            with self.subTest(plugin_name):
                text = self.prompt(plugin_name=plugin_name, contexts=(), single_job=True)
                self.assertIn(f'look for {expected}. If', text)

    def test_verify_without_a_module_name_falls_through(self):
        cases = {
            ('go.d.plugin', ('a.1',)): 'the context `a.1`',
            ('go.d.plugin', ()): 'charts for Example',
            ('python.d.plugin', ()): 'charts for Example',
        }
        for (plugin_name, contexts), expected in cases.items():
            with self.subTest(plugin_name, contexts=contexts):
                item = self.collector_item(plugin_name=plugin_name, contexts=contexts)
                del item['meta']['module_name']
                text, _ = render_agent_prompt(get_jinja_env(), item)
                self.assertIn(f'look for {expected}. If', text)

    def test_context_tolerates_a_missing_setup(self):
        self.assertEqual({'name': 'X', 'prerequisites': [], 'file': {}, 'required_options': [], 'notes': '',
                          'example': None, 'contexts': [], 'adds_go_d_job': False, 'chart_module': None,
                          'chart_plugin': None, 'guide': ''}, prompt_context({'meta': {'name': 'X'}}))


class OtherTypesPromptTest(unittest.TestCase):
    RESTART = ('\n5. Ask me, then restart Netdata: `sudo systemctl restart netdata`, `Restart-Service Netdata` on Windows, '
               'or restart its container.\n\n## Verify\n')

    CONFIGURED = {
        'prerequisites': {'list': [{'title': 'Create a token', 'description': 'Do it.'}]},
        'configuration': {
            'file': {'name': 'example.conf'},
            'options': {'description': '', 'list': [
                {'name': 'target', 'description': 'Where to.', 'default_value': 'localhost', 'required': True},
            ]},
            'examples': {'list': [{'name': 'Basic', 'description': '', 'config': 'target: 0.0.0.0'}]},
        },
    }

    @staticmethod
    def render(integration_type, setup):
        item = {'integration_type': integration_type, 'meta': {'name': 'Example'}, 'setup': setup}
        return render_agent_prompt(get_jinja_env(), item)

    def prompt(self, integration_type, sections, setup):
        """The prompt of a minimal entry, which must have exactly ``sections`` before the Rules."""
        text, problems = self.render(integration_type, setup)
        self.assertEqual([], problems)
        self.assertEqual([*sections, 'Rules'], re.findall(r'^## (.+)$', text, re.MULTILINE))
        return text

    def configured_prompt(self, integration_type):
        text = self.prompt(integration_type, ['Goal', 'Before you start', 'Steps', 'Verify'], self.CONFIGURED)
        self.assertIn('\n- Create a token\n\n## Steps\n', text)
        self.assertEqual(['1', '2', '3', '4'], re.findall(r'^(\d)\. ', text, re.MULTILINE)[:4])
        self.assertIn('\n   - `target`: Where to.\n4. Write the values to `example.conf`. Keep', text)
        for unvetted in ('Do it.', 'localhost', '0.0.0.0'):
            self.assertNotIn(unvetted, text)
        self.assertNotIn('saved from the Netdata UI', text)
        return text

    def test_exporter(self):
        text = self.configured_prompt('exporter')
        self.assertIn('## Goal\n\nNetdata exports its metrics to Example.\n\n## Before', text)
        self.assertIn('one connector section of the file, named `[<connector type>:<instance name>]`', text)
        self.assertIn(self.RESTART, text)
        self.assertRegex(text, r'## Verify\n\n.*Netdata log.*exporting.*error.*confirm that data arrives in Example\.')

    def test_agent_notification(self):
        text = self.configured_prompt('agent_notification')
        self.assertIn('## Goal\n\nThe Netdata Agent on this machine sends alert notifications through Example.\n\n', text)
        self.assertNotIn('restart Netdata', text)
        verify = text.partition('## Verify')[2]
        self.assertRegex(verify, r'real test messages will be sent.* ask me first\. Then.*as the `netdata` user.*'
                                 r'`alarm-notify\.sh test`')
        self.assertIn('`/usr/libexec/netdata/plugins.d/`', verify)
        self.assertIn('`/opt/netdata/usr/libexec/netdata/plugins.d/`', verify)

    def test_cloud_types_print_the_guide_for_a_person(self):
        setup = {'description': '### Prerequisites\n\n- An account, see [docs](/docs/x.md)\n\n'
                                '<details>\n<summary>More</summary>\n\nBody\n\n</details>\n\nGuide text.\n'}
        for integration_type in ('cloud_notification', 'authentication'):
            with self.subTest(integration_type):
                text = self.prompt(integration_type, ['Goal', 'Steps', 'Verify'], setup)
                self.assertIn('## Goal\n\nExample is ready to connect to Netdata Cloud, and I have every value Netdata '
                              'Cloud asks for.\n\n## Steps\n', text)
                self.assertRegex(text, r'(?s)1\. .*do not carry out its steps yourself.*\n2\. .*Example side.*\n3\. .*'
                                       r'list of each value.*Do not ask me to paste a secret.*\n### Guide\n\n'
                                       r'#### Prerequisites\n.*Guide text\.\n\n## Verify\n')
                self.assertIn('[docs](https://github.com/netdata/netdata/blob/master/docs/x.md)', text)
                self.assertRegex(text, r'## Verify\n\n.*confirm that Netdata Cloud accepted the values')

    def test_guide_headings_sit_below_the_guide_heading(self):
        fence = '```sh\n# comment\n## comment\n```'
        cases = {
            f'# A\n\n## B\n\n{fence}\n\n### C\n\n#### D': f'#### A\n\n##### B\n\n{fence}\n\n###### C\n\n###### D',
            f'## B\n\n{fence}\n\n### C': f'#### B\n\n{fence}\n\n##### C',
            '### C\n\nIssue #1\n#tag\n\n### C2 ###': '#### C\n\nIssue #1\n#tag\n\n#### C2 ###',
            '## B\n\n- Step\n\n  ```sh\n  # comment\n  ```': '#### B\n\n- Step\n\n  ```sh\n  # comment\n  ```',
        }
        for guide, expected in cases.items():
            with self.subTest(guide):
                text, problems = self.render('cloud_notification', {'description': guide})
                self.assertEqual([], problems)
                self.assertIn(f'\n### Guide\n\n{expected}\n\n## Verify\n', text)

    def test_nothing_to_say_without_a_guide(self):
        no_guide = ({'prerequisites': {'list': []}}, {'description': ''}, {'description': ' \n'})
        for integration_type in ('cloud_notification', 'authentication'):
            for setup in no_guide:
                with self.subTest(integration_type, setup=setup):
                    self.assertEqual(('', []), self.render(integration_type, setup))

    def test_nothing_to_say_without_a_configuration_file(self):
        options = {'description': '', 'list': []}
        blank = {'prerequisites': {'list': []},
                 'configuration': {'file': {'name': ''}, 'options': options, 'examples': {'list': []}}}
        cases = [(integration_type, blank) for integration_type in
                 ('exporter', 'agent_notification', 'secretstore', 'service_discovery')]
        for integration_type, setup in [*cases, ('agent_notification', {'description': 'A guide.'})]:
            with self.subTest(integration_type, setup=setup):
                self.assertEqual(('', []), self.render(integration_type, setup))

    def test_logs(self):
        text = self.prompt('logs', ['Goal', 'Steps', 'Verify'], {'prerequisites': {'description': '- An account'}})
        self.assertIn("## Goal\n\nI can explore Example in Netdata's Logs tab.\n\n## Steps\n\n"
                      'There is nothing to configure.', text)
        self.assertIn('`netdatacli aclk-state` shows `Claimed: Yes` and `Online: Yes`. Run it with `sudo` on Linux and '
                      'macOS. On Windows, run `& "C:\\Program Files\\Netdata\\usr\\bin\\netdatacli.exe" aclk-state` in '
                      'PowerShell as Administrator.', text)
        self.assertRegex(text, r'## Verify\n\n.*open the Logs tab')
        self.assertNotIn('edit-config', text)

    def test_secretstore(self):
        text = self.configured_prompt('secretstore')
        self.assertIn('## Goal\n\nNetdata can read secrets from Example.\n\n## Before', text)
        self.assertIn('one entry under `jobs:` in the file. Ask me for its name.\n\n1. ', text)
        self.assertIn(self.RESTART, text)
        self.assertRegex(text, r'## Verify\n\n.*Netdata log.*error for this secretstore')

    def test_service_discovery(self):
        text = self.configured_prompt('service_discovery')
        self.assertIn('## Goal\n\nNetdata discovers targets with Example and creates collector jobs for them.\n\n', text)
        self.assertIn('The file has a `discoverer:` block and a `services:` block. Keep the stock `services:` rules unless '
                      'I ask to change them.', text)
        self.assertIn('`disabled: yes`', text)
        self.assertIn(self.RESTART, text)
        self.assertRegex(text, r'## Verify\n\n.*Netdata log.*no discovery error')


class WarningsTestCase(unittest.TestCase):
    def setUp(self):
        self.warnings_before = len(_common.WARNINGS)
        self.addCleanup(self._restore_warnings)
        # warn() would otherwise print a GitHub annotation on a real file in CI.
        patcher = mock.patch.object(_common, 'GITHUB_ACTIONS', False)
        patcher.start()
        self.addCleanup(patcher.stop)

    def _restore_warnings(self):
        del _common.WARNINGS[self.warnings_before:]


class OverrideTest(WarningsTestCase):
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

    def test_empty_override_opts_out(self):
        for item in self.render(agent_prompt=''):
            self.assertEqual('', item['agent_prompt'])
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


class DeployPromptTest(WarningsTestCase):
    NIGHTLY = 'n{% claim_token %}'
    STABLE = 'run \\\n  -x{% if $a %} t{% /if %}\n'
    PLACED = f'## Steps\n\n```\n{INSTALL_COMMAND}\n```\n'

    @staticmethod
    def method(*commands, name='first', **fields):
        return {'method': name, 'commands': [{'channel': channel, 'command': command} for channel, command in commands],
                **fields}

    def entry(self, methods=None, entry_id='deploy-example', **fields):
        return {
            'integration_type': 'deploy',
            'id': entry_id,
            '_src_path': _common.REPO_PATH / 'integrations/deploy.yaml',
            '_repo': 'netdata/netdata',
            '_index': 0,
            'meta': {'name': 'Example'},
            'methods': [self.method(('nightly', self.NIGHTLY), ('stable', self.STABLE))] if methods is None else methods,
            'platform_info': {'group': '', 'distro': ''},
            **fields,
        }

    def render(self, *entries):
        with contextlib.redirect_stdout(io.StringIO()):
            rich, clean, _ = render_deploy({}, [], list(entries), {})
        return rich, clean

    def warnings(self):
        return [message for _, message in _common.WARNINGS[self.warnings_before:]]

    def assert_one_problem(self, entry, *parts):
        before = len(_common.WARNINGS)
        self.render(entry)
        messages = [message for _, message in _common.WARNINGS[before:]]
        self.assertEqual(1, len(messages), messages)
        for part in ('agent_prompt: ', 'deploy-example', *parts):
            self.assertIn(part, messages[0])

    def test_rich_keeps_one_placeholder(self):
        [item], _ = self.render(self.entry())
        self.assertEqual(1, item['agent_prompt'].count(INSTALL_COMMAND))
        self.assertIn(f'\n```\n{INSTALL_COMMAND}\n```\n', item['agent_prompt'])
        self.assertEqual(['Goal', 'Steps', 'Verify', 'Rules'], re.findall(r'^## (.+)$', item['agent_prompt'], re.M))
        self.assertIn('Netdata is installed and running on Example.', item['agent_prompt'])
        self.assertEqual([], self.warnings())

    def test_clean_has_the_first_stable_command(self):
        _, [clean] = self.render(self.entry())
        self.assertIn('\n```\nrun \\\n  -x\n```\n', clean['agent_prompt'])
        self.assertNotIn('{%', clean['agent_prompt'])

    def test_clean_falls_back_to_the_first_command(self):
        _, [clean] = self.render(self.entry([self.method(('nightly', self.NIGHTLY))]))
        self.assertIn('\n```\nn\n```\n', clean['agent_prompt'])

    def test_clean_command_is_not_read_as_markdown(self):
        command = '# comment \\1 \\g<0>\necho "$HOME" `id` [[ x ]] [a](/b.md) [c](d.md)\n<details>\n\n  last'
        _, [clean] = self.render(self.entry([self.method(('stable', command + '\n'))]))
        self.assertIn(f'\n```\n{command}\n```\n', clean['agent_prompt'])

    def test_method_prompt_wins_with_its_own_command(self):
        methods = [self.method(('stable', 'one')),
                   self.method(('nightly', 'no'), ('stable', 'two\n'), name='second', agent_prompt=self.PLACED)]
        [item], [clean] = self.render(self.entry(methods))
        self.assertEqual(f'{self.PLACED}\n{RULES}\n', item['methods'][1]['agent_prompt'])
        self.assertEqual(f'## Steps\n\n```\ntwo\n```\n\n{RULES}\n', clean['methods'][1]['agent_prompt'])
        self.assertIn('\n```\none\n```\n', clean['agent_prompt'])

    def test_method_without_a_prompt_has_no_key(self):
        for fields in ({}, {'agent_prompt': ''}, {'agent_prompt': ' \n'}):
            with self.subTest(fields):
                for [item] in self.render(self.entry([self.method(('stable', 'one'), **fields)])):
                    self.assertNotIn('agent_prompt', item['methods'][0])
                    self.assertTrue(item['agent_prompt'])
        self.assertEqual([], self.warnings())

    def test_empty_entry_prompt_opts_out(self):
        for methods in (None, [], [self.method()]):
            with self.subTest(methods):
                for [item] in self.render(self.entry(methods, agent_prompt='')):
                    self.assertEqual('', item['agent_prompt'])
        self.assertEqual([], self.warnings())

    def test_opted_out_entry_keeps_its_method_prompt(self):
        methods = [self.method(('stable', 'one'), agent_prompt=self.PLACED)]
        _, [clean] = self.render(self.entry(methods, agent_prompt=''))
        self.assertEqual('', clean['agent_prompt'])
        self.assertIn('\n```\none\n```\n', clean['methods'][0]['agent_prompt'])

    def test_shared_methods_get_rules_once(self):
        methods = [self.method(('stable', 'one'), agent_prompt=self.PLACED)]
        for items in self.render(self.entry(methods, 'a'), self.entry(methods, 'b')):
            for item in items:
                self.assertEqual(1, item['methods'][0]['agent_prompt'].count('## Rules'))
        self.assertEqual([], self.warnings())

    def test_misplaced_placeholder_is_a_problem(self):
        fence_rule = 'inside a closed code fence whose opening line also starts at column 0'
        cases = {
            'missing': ('## Steps\n\nInstall it.', 'exactly once, found 0'),
            'repeated': (self.PLACED * 2, 'exactly once, found 2'),
            'no fence': (f'## Steps\n\n{INSTALL_COMMAND}\n', fence_rule),
            'after a fence': (f'```\nx\n```\n\n{INSTALL_COMMAND}\n\n```\ny\n```\n', fence_rule),
            'indented': (f'```\n  {INSTALL_COMMAND}\n```\n', fence_rule),
            'shares its line': (f'```\nsudo {INSTALL_COMMAND}\n```\n', fence_rule),
            'trailing text': (f'```\n{INSTALL_COMMAND} \n```\n', fence_rule),
            'fence in a list item': (f'1. Run:\n\n   ```\n{INSTALL_COMMAND}\n   ```\n', fence_rule),
            'unclosed fence': (f'```\n{INSTALL_COMMAND}\n', fence_rule),
            'another tag': (self.PLACED + '\nUse {% claim_token %}.\n', 'no other `{%` than'),
        }
        for name, (prompt, message) in cases.items():
            with self.subTest(name, level='entry'):
                self.assert_one_problem(self.entry(agent_prompt=prompt), message)
            with self.subTest(name, level='method'):
                method = self.method(('stable', 'one'), name='Helm', agent_prompt=prompt)
                self.assert_one_problem(self.entry([method]), "method 'Helm'", message)

    def test_a_prompt_without_a_command_is_a_problem(self):
        message = 'no command to replace'
        for methods in ([], [self.method(), self.method(('stable', 'two'), name='second')]):
            with self.subTest(methods):
                self.assert_one_problem(self.entry(methods), message)
        methods = [self.method(('stable', 'one')), self.method(name='Helm', agent_prompt=self.PLACED)]
        self.assert_one_problem(self.entry(methods), "method 'Helm'", message)

    def test_commands_are_unchanged(self):
        source = [self.method(('nightly', self.NIGHTLY), ('stable', self.STABLE), agent_prompt=self.PLACED)]
        [item], [clean] = self.render(self.entry(copy.deepcopy(source)))
        self.assertEqual(source[0]['commands'], item['methods'][0]['commands'])
        self.assertEqual(['n', 'run \\\n  -x\n'], [command['command'] for command in clean['methods'][0]['commands']])


class DeployCatalogueTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.source = {item['id']: item for item in load_deploy()}
        warnings_before = len(_common.WARNINGS)
        with contextlib.redirect_stdout(io.StringIO()):
            rich, clean, _ = render_deploy(_common.load_yaml(DISTROS_FILE), [], load_deploy(), {})
        cls.warnings = _common.WARNINGS[warnings_before:]
        cls.rich = {item['id']: item for item in rich}
        cls.clean = {item['id']: item for item in clean}

    @staticmethod
    def prompts(items):
        for item in items.values():
            yield item['id'], item['agent_prompt']
            for method in item['methods']:
                if 'agent_prompt' in method:
                    yield f'{item["id"]}, {method["method"]}', method['agent_prompt']

    def test_every_entry_is_hand_written(self):
        self.assertEqual(20, len(self.source))
        self.assertEqual([], [name for name, item in self.source.items() if not item.get('agent_prompt')])
        self.assertEqual([], self.warnings)

    def test_linux_entries_share_one_prompt(self):
        others = {'deploy-macos', 'deploy-freebsd', 'deploy-windows', 'deploy-docker', 'deploy-kubernetes'}
        linux = [item.get('agent_prompt') for name, item in self.source.items() if name not in others]
        self.assertEqual(15, len(linux))
        self.assertEqual(1, len(set(linux)))
        self.assertIn('on this Linux machine', linux[0] or '')

    def test_kickstart_runs_without_questions(self):
        kickstart = [name for name, item in self.source.items()
                     if 'kickstart.sh' in item['methods'][0]['commands'][0]['command']]
        self.assertEqual(17, len(kickstart))
        for name in kickstart:
            with self.subTest(name):
                self.assertIn('--non-interactive', self.rich[name]['agent_prompt'])
                for method in self.source[name]['methods']:
                    for command in method['commands']:
                        self.assertNotIn('--non-interactive', command['command'])

    def test_sudo_password_is_left_to_a_run_that_can_ask(self):
        prompts = [item['agent_prompt'] for item in self.rich.values() if '--non-interactive' in item['agent_prompt']]
        self.assertEqual(17, len(prompts))
        for prompt in set(prompts):
            self.assertIn('myself in a terminal, without ` --non-interactive`, and wait', prompt)

    @staticmethod
    def steps(prompt):
        """The numbered steps, each with its nested lines."""
        section = prompt.split('\n## Steps\n')[1].split('\n## Verify\n')[0]
        return [step.strip() for step in re.split(r'^\d+\. ', section, flags=re.M)[1:]]

    def approval_step(self, name):
        return next(step for step in self.steps(dict(self.prompts(self.rich))[name]) if 'approval' in step)

    def test_a_missing_claim_token_is_asked_for_before_use(self):
        wording = {
            'deploy-docker, Docker Compose': ('file shows', 'save it', 'Save the content below'),
            'deploy-docker, Docker Swarm': ('file shows', 'save it', 'Save the content below'),
            'deploy-kubernetes, Existing Cluster': ('values show', 'save them', 'Copy the current values'),
        }
        prompts = dict(self.prompts(self.rich))
        self.assertEqual(23, len(prompts))
        for name, prompt in prompts.items():
            with self.subTest(name):
                subject, use, use_step = wording.get(name, ('command shows', 'run the command', '[Rr]un the command'))
                question = (f'If the {subject} `<ask me for the claim token>` instead of a token, ask me for the token and '
                            f'put it in that place before you {use}.')
                steps = self.steps(prompt)
                self.assertEqual(1, steps.count(question))
                asked = steps.index(question)
                used = [index for index, step in enumerate(steps) if step != question and re.search(use_step, step)]
                self.assertTrue(used)
                self.assertLess(asked, used[0])

                if name != 'deploy-kubernetes, Existing Cluster':
                    self.assertIn('approval', steps[asked - 1])

    def test_secrets_are_not_printed(self):
        for name, prompt in self.prompts(self.rich):
            with self.subTest(name):
                self.assertIn('Do not print the claim token.', prompt)
                for command in ('kubectl describe', 'docker container inspect', 'docker inspect',
                                '`kubectl config view --minify`'):
                    self.assertNotIn(command, prompt)

    def test_installer_side_effects_are_approved(self):
        for name, texts in {
            'deploy-linux-generic': ('`netdata` user', '`docker`', 'automatic updates', "Netdata's package repository",
                                     'on CentOS, RHEL, AlmaLinux, Rocky Linux and CloudLinux', 'EPEL',
                                     'from version 9', 'CodeReady Builder (CRB)'),
            'deploy-macos': ('`netdata` user', 'automatic updates'),
            'deploy-freebsd': ('`netdata` user', '`docker`', 'automatic updates'),
            'deploy-windows': ('Windows Firewall',),
            'deploy-kubernetes': ('service account', 'Secrets', 'Ingress', 'network, process and IPC namespaces',
                                  '`SYS_ADMIN` and `SYS_PTRACE`', 'no AppArmor confinement', '`/proc` (read-only)',
                                  '`/sys`', '`/var/log`', '`/var/lib/netdata-k8s-child`'),
        }.items():
            step = self.approval_step(name)
            for text in texts:
                with self.subTest(name, text=text):
                    self.assertIn(text, step)

    def test_long_disclosures_are_nested_lists(self):
        for name in ('deploy-linux-generic', 'deploy-macos', 'deploy-freebsd', 'deploy-kubernetes', 'deploy-docker',
                     'deploy-docker, Docker Compose', 'deploy-docker, Docker Swarm'):
            with self.subTest(name):
                self.assertRegex(self.approval_step(name),
                                 r'\A[^\n]+:\n(?:   - [^\n]+\n){3,}\n'
                                 r'   Wait for my approval\. Do not print the claim token\.\Z')

    def test_the_claim_check_can_be_left_to_the_user(self):
        for name in ('deploy-linux-generic', 'deploy-macos', 'deploy-freebsd', 'deploy-windows'):
            with self.subTest(name):
                self.assertRegex(self.rich[name]['agent_prompt'],
                                 r'(?m)^\d+\. .*aclk-state.*, or ask me to run it and show you the output\. ')

    def test_swarm_goes_on_after_the_ignored_options_it_announced(self):
        prompt = dict(self.prompts(self.rich))['deploy-docker, Docker Swarm']
        self.assertIn('ignores an option other than `network_mode`, `pid` and `security_opt`, or rejects any option, '
                      'show me the message and stop. In that case, if Docker only ignored the option, ', prompt)

    def test_methods_that_are_files_have_their_own_prompt(self):
        expected = ['Docker Compose', 'Docker Swarm', 'Existing Cluster']
        for items in (self.source, self.rich, self.clean):
            self.assertEqual(expected, sorted(method['method'] for item in items.values() for method in item['methods']
                                              if 'agent_prompt' in method))

    def test_clean_prompts_have_no_tags(self):
        prompts = dict(self.prompts(self.clean))
        self.assertEqual(23, len(prompts))
        for name, prompt in prompts.items():
            with self.subTest(name):
                self.assertNotIn('{%', prompt)

    def test_kubernetes_is_verified_in_the_cluster(self):
        for name, prompt in self.prompts(self.rich):
            if name.startswith('deploy-kubernetes'):
                with self.subTest(name):
                    self.assertNotIn('localhost', prompt)
                    self.assertIn('kubectl get pods', prompt)

    def test_freebsd_installs_the_documented_packages(self):
        item = self.source['deploy-freebsd']
        packages = re.search(r'pkg install ([^`]+)```', item['install_description'])[1]
        self.assertIn(f'`pkg install -y {packages}`', self.rich['deploy-freebsd']['agent_prompt'])


class TrapPromptTest(unittest.TestCase):
    # Full sentences: a prompt that keeps the words but weakens the requirement must fail.
    SAFETY = {
        'existing jobs': (
            'tell me for each one its name, address and port, and whether it accepts any sender or any community.',
            'It accepts any sender when `allowlist.source_cidrs` is missing or empty, has `0.0.0.0/0` (every IPv4 '
            'address) or `::/0` (every IPv6 address), or has ranges that together cover every IPv4 or every IPv6 '
            'address.',
            'It accepts any community when `versions` is missing or has `v1` or `v2c`, and `communities` is missing or '
            'empty.',
            'If its `source.trusted_relays` has `0.0.0.0/0` or `::/0`, or ranges that together cover every IPv4 or '
            'every IPv6 address, show me that too: any such sender it accepts can then name another address as the '
            'source of a trap.',
            'In a job I choose to change, keep the settings it has, except as the steps below say, and',
            'Never show me its communities or keys.',
            'Tell me that this prompt does not restrict a job I do not choose to change.',
            'ask me below only for what is missing or open to everyone.',
        ),
        'jobs of the UI': (
            'Ask me whether other trap jobs were saved from the Netdata UI. They are not in this file, so this prompt '
            'neither sees nor restricts them: tell me to check there which senders and communities they accept.',
        ),
        'nothing assumed': (
            'Ask me for each value below, and never assume one. You may suggest a value you find on this machine, but '
            'do not use it until I confirm it.',
            'Use `0.0.0.0` or `::`, which listen on every interface, only if I explicitly choose it.',
        ),
        'senders': (
            'as CIDRs (`/32` or `/128` for a single address). At least one is required. Refuse `0.0.0.0/0` and '
            '`::/0`, or ranges that together cover every IPv4 or every IPv6 address, unless I explicitly confirm that '
            'any sender is allowed.',
        ),
        'communities': (
            '`communities`, for v1 or v2c: at least one is required. An empty list accepts every community, so do not '
            'go on without one.',
        ),
        'unencrypted versions': ('Tell me that v1 and v2c send the community and the trap unencrypted.',),
        'SNMPv3': (
            'Leaving out `auth_proto` or `priv_proto`, or setting it to `none`, turns off authentication or '
            'encryption: do so only if I explicitly say so.',
            'Only if I choose it, set `dynamic_engine_id_discovery: true` instead:',
        ),
        'secrets': (
            'For each community and key, recommend a reference, `"${file:/absolute/path}"`, in place of the value.',
            'I create that file myself, with only that one secret in it, where Netdata runs, and readable only by the '
            '`netdata` user. Do not open it or print it.',
            'If I decline, tell me that the value will be stored in plain text in `go.d/snmp_traps.conf` and in any '
            'backup made of it, which other users of this machine may be able to read. Then wait for my answer before '
            'you write it.',
            'Show me the job without its communities and keys.',
            'Do not send one yourself, because the command would show the community or keys.',
            'with the community or user I gave you, which you do not repeat.',
            'If the chart is missing or failing, show me the recent Netdata log lines about it, without any community '
            'or key, and stop.',
        ),
        'the port': (
            'If anything other than the job I chose to change uses the port, show me and stop.',
            'If it is not, tell me what to change and stop.',
            'If Netdata cannot bind the port, show me the error and stop.',
        ),
        'other jobs and settings': (
            'Write the job to `go.d/snmp_traps.conf`, under `jobs:`. Keep everything else in the file as it is.',
            'Do not uncomment the stock example, because it accepts every sender.',
            'Leave every setting that this prompt does not name at its default.',
            'if so, stop, because it overrides this file.',
        ),
        'relays': (
            'In a new job, keep `reverse_dns.enabled: false` and `source.trusted_relays: []`, which are the defaults, '
            'unless I ask for them.',
            'If the job I choose to change already has trusted relays, show me them and ask me which to keep.',
            'Trust a relay only by an address I give you, never by a subnet, `0.0.0.0/0` or `::/0`.',
        ),
        'devices': ('Do not change any device or firewall.',),
        'the pipeline': (
            '`committed` must now be above 0: the job accepted a trap and passed it to its journal or OTLP output.',
            'If `write_failed` is above 0, the output could not keep a trap: show me and stop.',
            'If `received` is 0, no packet reached the job.',
            'If `dropped` is above 0, the job rejected a packet.',
            'Without it, if `committed` was 0 before the test, check 3 shows that a trap arrived, not that it was '
            'stored; otherwise tell me that my trap is not confirmed.',
        ),
        'a missing trap': (
            'If the trap does not arrive, tell me what check 3 shows and stop.',
            'Do not widen `allowlist.source_cidrs`, `communities` or `versions` to make it arrive.',
        ),
    }

    @classmethod
    def setUpClass(cls):
        # The coverage tables take minutes to read from the trap profiles and are not part of a prompt.
        stats = {'mibs': [], 'categories': {}, 'severities': {}}
        with (tempfile.TemporaryDirectory() as directory,
              mock.patch.object(gen_npm_catalog, 'OUTPUT', Path(directory) / 'metadata.yaml') as output,
              mock.patch.object(gen_npm_catalog, 'trap_profile_stats', return_value=stats),
              contextlib.redirect_stdout(io.StringIO()) as stdout):
            gen_npm_catalog.main()
            cls.text = output.read_text(encoding='utf-8')
            cls.modules = _common.load_yaml(output)['modules']
        cls.entry_count = int(re.search(r'with (\d+) entries', stdout.getvalue())[1])
        cls.traps = {module['meta']['monitored_instance']['name']: module for module in cls.modules
                     if module['meta']['module_name'] == 'snmp_traps'}
        cls.vendors = {name: module for name, module in cls.traps.items() if name.endswith(' SNMP Traps')}
        cls.prompts = {name: module.get('agent_prompt', '') for name, module in cls.traps.items()}
        cls.distinct = sorted(set(cls.prompts.values()))

    @staticmethod
    def job(prompt):
        return _common.YAML(typ='safe').load(re.search(r'```yaml\n(.*?)```', prompt, re.DOTALL)[1])['jobs'][0]

    def test_every_trap_entry_has_a_prompt(self):
        vendors = json.loads(gen_npm_catalog.TRAP_CATALOGUE.read_text(encoding='utf-8'))
        self.assertEqual((len(vendors), len(vendors) + 3), (len(self.vendors), len(self.traps)))
        self.assertEqual([], [name for name, prompt in self.prompts.items() if not prompt])
        self.assertEqual(1, len({self.prompts[name] for name in self.vendors}))
        self.assertEqual(4, len(self.distinct))

    def test_only_trap_entries_have_a_prompt(self):
        others = [module for module in self.modules if module['meta']['module_name'] != 'snmp_traps']
        self.assertEqual([], [module['meta']['monitored_instance']['name'] for module in others
                              if 'agent_prompt' in module])

    def test_shared_text_is_stored_once(self):
        self.assertEqual(self.entry_count, len(self.modules))
        self.assertEqual(1, len(re.findall(r'&snmp_traps_prompt\b', self.text)))
        self.assertEqual(len(self.vendors) - 1, len(re.findall(r'\*snmp_traps_prompt\b', self.text)))
        self.assertEqual(4, self.text.count('Refuse `0.0.0.0/0`'))

    def test_nothing_is_left_to_an_open_default(self):
        self.assertEqual(4, len(self.distinct))
        for prompt in self.distinct:
            with self.subTest(prompt[:120]):
                for key in ('versions', 'communities', 'usm_users', 'engine_id_whitelist', 'allowlist.source_cidrs',
                            'reverse_dns.enabled: false', 'source.trusted_relays: []'):
                    self.assertIn(f'`{key}`', prompt)
                self.assertNotIn('address: 0.0.0.0', prompt)
                self.assertNotIn('public', prompt)

    def test_every_safety_requirement_is_in_every_prompt(self):
        self.assertEqual(4, len(self.distinct))
        for prompt in self.distinct:
            text = ' '.join(prompt.split())
            for requirement, sentences in self.SAFETY.items():
                for sentence in sentences:
                    with self.subTest(requirement, sentence=sentence):
                        self.assertEqual(1, text.count(sentence))

    def test_relay_is_added_by_its_address(self):
        text = ' '.join(self.prompts['SNMP Trap Relay Source Resolution'].split())
        self.assertIn('Ask me for the address of each relay, and add it, as `/32` or `/128`, to '
                      '`source.trusted_relays` and to `allowlist.source_cidrs`', text)

        self.assertIn('Before you do, explain the risk to me: Netdata takes the original source from '
                      '`snmpTrapAddress.0` in the trap, so a trusted relay can name any address as the source.', text)

    def test_node_attribution_leaves_the_devices_alone(self):
        text = ' '.join(self.prompts['SNMP Trap Node Attribution'].split())
        self.assertNotIn('must be the address their traps come from', text)
        self.assertIn('tell me, and do not add or change SNMP jobs. Do not print `go.d/snmp.conf`, because it can hold '
                      'communities and keys.', text)

    def test_journal_command_prints_no_payload(self):
        # TRAP_JSON, TRAP_VAR_* and MESSAGE hold what the device sent.
        for prompt in self.distinct:
            self.assertEqual(
                ["`sudo journalctl --directory=<subdirectory> --since '10 minutes ago' --no-pager --output=json "
                 '--output-fields=TRAP_REPORT_TYPE,TRAP_NAME,TRAP_OID,TRAP_SOURCE_IP,TRAP_SOURCE_UDP_PEER,'
                 'TRAP_REVERSE_DNS,ND_NIDL_NODE`'],
                re.findall(r'`[^`]*journalctl[^`]*`', prompt))

    def test_trap_is_verified_on_the_chart_before_the_journal(self):
        charts = _common.load_yaml(REPO_ROOT / 'src/go/plugin/go.d/collector/snmp_traps/charts.yaml')
        group = charts['groups'][0]
        chart = next(chart for chart in group['charts'] if chart['id'] == 'pipeline')
        context = '.'.join([charts['context_namespace'], group['context_namespace'], chart['context']])
        dimensions = {dimension['name'] for dimension in chart['dimensions']}
        self.assertEqual(['job_name'], chart['instances']['by_labels'])
        self.assertLessEqual({'received', 'committed', 'dropped', 'write_failed'}, dimensions)
        # Without `unaligned`, the query answers for the last whole five minutes and misses a trap that just arrived.
        query = (f"curl -s 'http://localhost:19999/api/v1/data?context={context}&chart_labels_filter=job_name:<job>"
                 "&after=-300&points=1&group=max&options=unaligned&format=json'")
        self.assertEqual(4, len(self.distinct))
        for prompt in self.distinct:
            verify = ' '.join(prompt.split('## Verify')[1].split())
            self.assertIn(query, verify)
            for dimension in ('received', 'committed', 'dropped'):
                self.assertIn(f'`{dimension}`', verify)
            self.assertLess(verify.index(query), verify.index('journalctl'))
            self.assertIn('a signed-in member of the node\'s Netdata Cloud Space with permission to view sensitive '
                          'data, on a paid plan or an active trial', verify)

    def test_port_check_says_what_root_adds(self):
        for prompt in self.distinct:
            self.assertIn('It shows which process uses a port only for your own processes, unless it runs as root.',
                          ' '.join(prompt.split()))

    def test_listener_entry_has_the_shared_prompt(self):
        listener, = _common.load_yaml(REPO_ROOT / 'src/go/plugin/go.d/collector/snmp_traps/metadata.yaml')['modules']
        self.assertEqual(gen_npm_catalog.SNMP_TRAPS_PROMPT, listener.get('agent_prompt'))
        vendor = next(iter(self.vendors.values()))
        rendered = [render_agent_prompt(get_jinja_env(), {**module, 'integration_type': 'collector'})
                    for module in (listener, vendor)]
        self.assertEqual(rendered[0], rendered[1])
        self.assertEqual([], rendered[0][1])

    def test_job_has_the_keys_of_the_collector_and_no_values(self):
        schema = json.loads((REPO_ROOT / 'src/go/plugin/go.d/collector/snmp_traps/config_schema.json')
                            .read_text(encoding='utf-8'))['jsonSchema']

        def check(value, node, path):
            if isinstance(value, dict):
                self.assertEqual(set(), set(value) - set(node['properties']), path)
                for key, child in value.items():
                    check(child, node['properties'][key], f'{path}.{key}')
            elif isinstance(value, list):
                self.assertTrue(value, path)
                for child in value:
                    check(child, node['items'], path)
            elif path != '.listen.endpoints.protocol':
                self.assertRegex(value, r'^<.+>$', path)

        self.assertEqual(4, len(self.distinct))
        for prompt in self.distinct:
            job = self.job(prompt)
            self.assertRegex(job.pop('name'), r'^<.+>$')
            self.assertEqual({'listen', 'versions', 'allowlist', 'communities', 'usm_users', 'engine_id_whitelist'},
                             set(job))
            check(job, schema, '')

    def test_enrichment_changes_only_its_own_setting(self):
        settings = {
            'SNMP Trap Reverse DNS Enrichment': 'Set `reverse_dns.enabled: true`',
            'SNMP Trap Relay Source Resolution': 'to `source.trusted_relays`',
            'SNMP Trap Node Attribution': 'There is nothing to enable',
        }
        for name, setting in settings.items():
            with self.subTest(name):
                self.assertEqual([name], [other for other, prompt in self.prompts.items() if setting in prompt])

    def test_steps_are_numbered_without_gaps(self):
        self.assertEqual(4, len(self.distinct))
        for prompt in self.distinct:
            steps = prompt.split('## Steps')[1].split('## Verify')[0]
            numbers = [int(number) for number in re.findall(r'^(\d+)\. ', steps, re.MULTILINE)]
            self.assertEqual(list(range(1, len(numbers) + 1)), numbers)

    def test_wording_is_the_one_of_the_collector_prompts(self):
        file = {'name': 'go.d/snmp_traps.conf'}
        collector, _ = render_agent_prompt(get_jinja_env(), CollectorPromptTest.collector_item(file=file))
        shared = [re.search(rf'^{number}\. .+$', collector, re.MULTILINE)[0] for number in (1, 2)]
        shared.append(re.search(r'^5\. (.+)$', collector, re.MULTILINE)[1])
        self.assertEqual(4, len(self.distinct))
        for prompt in self.distinct:
            for sentence in shared:
                self.assertIn(sentence, prompt)

    def test_finished_prompt_ends_with_the_rules_once(self):
        self.assertEqual(4, len(self.distinct))
        for prompt in self.distinct:
            text, problems = finish_prompt(get_jinja_env(), prompt)
            self.assertEqual([], problems)
            self.assertEqual(['Goal', 'Steps', 'Verify', 'Rules'], re.findall(r'^## (.+)$', text, re.MULTILINE))
            self.assertTrue(text.endswith(f'\n\n{RULES}\n'))
            self.assertEqual(1, text.count(RULES))


class OtelPromptTest(unittest.TestCase):
    SCOPE = ('In scope for this task: the code and configuration of my own application that I name, only to make it send '
             'telemetry to Netdata.')
    ENTRIES = {'otel', 'logs-opentelemetry'}

    # Full sentences: a prompt that keeps the words but weakens the requirement must fail.
    SAFETY = {
        'bounded scope': (
            'This prompt names two things you may change: that application, although it is not part of Netdata, and '
            "Netdata's `otel.yaml`. Every other application, and any OpenTelemetry Collector, counts as another service "
            'in the rules below: tell me exactly what to change there, and wait for me.',
            'Ask me for each of these, and wait for my answers. You may suggest what you find, but do not use it until I '
            'confirm it. - The application, where its code and configuration are, and how it is started.',
            'If the application already sends telemetry elsewhere, tell me how these settings would affect that, and '
            'wait for my decision.',
            'Change nothing in the application that is not needed to send telemetry.',
            'Install dependencies only inside this application. If something must be installed system-wide, or set in a '
            'file that other applications use, tell me what, and wait for me.',
        ),
        'plugin not running': (
            'If it does not, change nothing, tell me which of these is the reason, and stop.',
        ),
        'loopback only': (
            'By default the plugin receives OTLP/gRPC on `127.0.0.1:4317`, and OTLP/HTTP is off. That needs no change.',
            'If it has an `otel.yaml`, read it, but do not change it yet.',
            "`NETDATA_OTEL_CFG_*` variables in Netdata's environment override the file: ask me whether I set any.",
            'If the file or a variable sets a listener to an address other than `127.0.0.1`, tell me, and change nothing '
            'about that listener.',
            "It can only when both run on this machine and share its network, so not from another machine, and not when one "
            "of them is in a container that does not use the host's network.",
            'Never change the address of a listener: each listener has a single `endpoint`, so changing it also cuts off '
            'everything that already sends to it.',
            'If the address cannot be reached, or if I ask you to expose the receiver, change nothing. Tell me that the '
            'receiver has no authentication by default, so whoever can reach it can send data to Netdata, that exposing '
            "it needs TLS, and that I must set this up by hand with Netdata's guide, [Securing the OTLP Endpoint]"
            '(/docs/opentelemetry/securing-the-otlp-endpoint.md). Then stop and wait for me.',
            'Only if I say that the receiver is already exposed and working, use the address and protocol I give you.',
            'If that address is not loopback and does not use TLS, tell me that the telemetry crosses the network '
            'unencrypted, and wait for me.',
            "Show me what the checks show and the errors of the application's exporter, and stop. Do not change the address "
            'of a listener or a firewall to make data arrive.',
        ),
        'OTLP/HTTP': (
            'Use OTLP/gRPC, which needs no change to Netdata. Turn on OTLP/HTTP only if the application sends directly to '
            'Netdata and its OpenTelemetry SDK cannot send OTLP/gRPC.',
            'If it is already on, leave it as it is and use it, as long as its address is `127.0.0.1`. Before you turn it '
            'on, check both of these:',
            'The address of the OTLP/HTTP listener must be `127.0.0.1`, in `otel.yaml` and in the variables of step 2. If '
            'it is another address, do not turn on OTLP/HTTP: tell me and stop.',
            'Its port, 4318 by default, must be free, because a port in use stops the whole plugin, OTLP/gRPC included.',
            'If the port is in use, tell me and stop.',
            'Do this only if step 5 turns on OTLP/HTTP.',
            'Change only `receivers.otlp.protocols.http.enabled`, to `true`, in the place where the file has it, or '
            'add it if the file does not have it, and keep everything else as it is.',
            'If the chart is missing, show me the error in the Netdata log and offer to restore the backup, or to remove '
            '`otel.yaml` if you created it. Do that only after I agree, and ask me again before you restart Netdata.',
        ),
        'secrets': (
            'Never show me the value of a key, token or password, of `OTEL_EXPORTER_OTLP_HEADERS`, or of '
            '`remote_storage.uri` in `otel.yaml`: say only that it is set.',
            'Ask me for the paths of any certificate files the exporter needs, and never open them or show me what is in '
            'them.',
        ),
        'show before applying': (
            'Prepare the change to the application, without applying it.',
            'If it does not support a signal I need, tell me and stop.',
            'Show me the complete change to the code, the dependencies and the configuration before you apply any of '
            'it, and wait for my approval.',
            'Show me the change to `otel.yaml` before you write it.',
        ),
        'restarts': (
            'Ask me before you restart the application, even if I approved the change.',
            'Ask me, then restart Netdata:',
        ),
        'collector': (
            'If an OpenTelemetry Collector runs on this machine, do not change it or its configuration. Ask me whether '
            'the application must send to it or directly to Netdata. If to the Collector, tell me what to add to it, and '
            'wait until I say it is done:',
            'tell me to set this header in the Collector\'s exporter instead.',
        ),
    }

    @classmethod
    def setUpClass(cls):
        cls.entries = source_entries()
        cls.source = {entry.get('id') or entry['meta'].get('module_name'): entry['agent_prompt']
                      for entry in cls.entries if cls.SCOPE in entry.get('agent_prompt', '')}
        cls.prompts = {name: ' '.join(cls.source.get(name, '').split()) for name in cls.ENTRIES}

    def test_only_these_entries_may_touch_an_application(self):
        env = get_jinja_env()
        scoped = []
        for entry in self.entries:
            method_prompts = [method.get('agent_prompt', '') for method in entry.get('methods', [])]
            text = '\n'.join([render_agent_prompt(env, entry)[0], *method_prompts])
            if self.SCOPE in text:
                scoped.append(entry.get('id') or entry['meta']['module_name'])
        self.assertGreater(len(self.entries), 1000)
        self.assertEqual(sorted(self.ENTRIES), sorted(scoped))

    def test_scope_line_stands_alone_under_the_goal(self):
        self.assertEqual(self.ENTRIES, set(self.source))
        for name, prompt in self.source.items():
            with self.subTest(name):
                goal = prompt.split('## Goal\n')[1].split('\n## ')[0]
                self.assertEqual(1, goal.count(f'\n\n{self.SCOPE}\n\n'))
                self.assertEqual(1, prompt.count(self.SCOPE))

    def test_every_safety_requirement_is_in_both_prompts(self):
        for name, prompt in self.prompts.items():
            for requirement, sentences in self.SAFETY.items():
                for sentence in sentences:
                    with self.subTest(name, requirement=requirement, sentence=sentence):
                        self.assertEqual(1, prompt.count(sentence))

    def test_the_two_prompts_differ_only_in_their_signals(self):
        self.assertEqual(self.ENTRIES, set(self.source))
        all_signals, logs = (self.source[name].splitlines() for name in ('otel', 'logs-opentelemetry'))
        expected = (
            (logs, all_signals, ['My application sends its logs', '3. If an OpenTelemetry Collector runs',
                                 '   - This prompt covers logs only', '10. Ask me', '1. Run `curl', '2. The chart',
                                 "3. Ask me to open the node's Logs tab", 'If check 1 or 2 finds nothing']),
            (all_signals, logs, ['My application sends the OpenTelemetry signals', '- The signals to send',
                                 '3. If an OpenTelemetry Collector runs', '   - Set `OTEL_METRICS_EXPORTER`',
                                 '   - For metrics, do not use exponential histograms', '10. For metrics, first',
                                 '1. Run `curl', '   - Traces: a chart', '   - Metrics: charts', '2. For logs and traces',
                                 '3. For logs, ask me', 'If check 1 or 2 finds nothing']),
        )
        for lines, others, starts in expected:
            own = [line for line in lines if line not in others]
            self.assertEqual(starts, [line[:len(start)] for line, start in zip(own, starts)])
            self.assertEqual(len(starts), len(own), own)

    def test_collector_gets_only_the_signals_of_the_prompt(self):
        exporter = ('an OTLP/gRPC exporter with `endpoint: "127.0.0.1:4317"` and `tls.insecure: true`, which is right '
                    'only for this loopback address, in {}. It must keep')
        self.assertIn(exporter.format('the pipeline of each signal I chose'), self.prompts['otel'])
        self.assertIn(exporter.format('its logs pipeline only'), self.prompts['logs-opentelemetry'])

    def test_no_prompt_configures_tls_or_another_address(self):
        for name, prompt in self.prompts.items():
            with self.subTest(name):
                self.assertTrue(prompt)
                rest = prompt.replace('that exposing it needs TLS, and that I must set this up by hand', '')
                rest = rest.replace('If that address is not loopback and does not use TLS, tell me that the telemetry '
                                    'crosses the network unencrypted, and wait for me.', '')
                # The exporter of a Collector uses TLS unless told not to; the receiver on loopback has none.
                rest = rest.replace('`tls.insecure: true`, which is right only for this loopback address', '')
                self.assertNotRegex(rest, r'(?i)tls|cert_file|key_file|client_ca|https://|0\.0\.0\.0|\[?::\]?')
                self.assertEqual({'127.0.0.1'}, set(re.findall(r'\b\d+\.\d+\.\d+\.\d+\b', rest)))
                self.assertNotIn('journalctl', prompt)

    def test_guide_link_works_outside_the_repository(self):
        path = 'docs/opentelemetry/securing-the-otlp-endpoint.md'
        self.assertTrue((REPO_ROOT / path).is_file())
        self.assertEqual(self.ENTRIES, set(self.source))
        for prompt in self.source.values():
            text, _ = finish_prompt(get_jinja_env(), prompt)
            self.assertIn(f'[Securing the OTLP Endpoint](https://github.com/netdata/netdata/blob/master/{path})', text)

    def test_settings_are_those_of_the_stock_file(self):
        stock = (REPO_ROOT / 'src/crates/otel-plugin/configs/otel.yaml.in').read_text(encoding='utf-8')
        protocols = _common.YAML(typ='safe').load(re.sub(r'@\w+@', '', stock))['receivers']['otlp']['protocols']
        self.assertEqual((True, '127.0.0.1:4317'), (protocols['grpc']['enabled'], protocols['grpc']['endpoint']))
        self.assertEqual((False, '127.0.0.1:4318'), (protocols['http']['enabled'], protocols['http']['endpoint']))

    def test_arrival_is_checked_on_the_charts_of_my_service(self):
        module, = _common.load_yaml(REPO_ROOT / 'src/crates/otel-plugin/metadata.yaml')['modules']
        scopes = {scope['name']: scope for scope in module['metrics']['scopes']}
        label = 'resource.attributes.service.name'
        self.assertIn(label, [item['name'] for item in scopes['service']['labels']])
        derived = {metric['name']: {dimension['name'] for dimension in metric['dimensions']}
                   for metric in scopes['service']['metrics']}
        self.assertEqual({'success', 'error'}, derived['otel.derived_metrics.requests'])
        totals = {metric['name']: {dimension['name'] for dimension in metric['dimensions']}
                  for scope in module['metrics']['scopes'] for metric in scope['metrics']}
        expected = {'otel': ({'log_records', 'requests'}, {'log_records', 'spans', 'metric_data_points'}),
                    'logs-opentelemetry': ({'log_records'}, {'log_records'})}
        for name, prompt in self.prompts.items():
            with self.subTest(name):
                verify = prompt.partition('## Verify')[2]
                per_service, plugin = expected[name]
                self.assertIn(f'whose label `{label}`, in `chart_labels`, is my service name', verify)
                self.assertEqual(per_service, set(re.findall(r'`otel\.derived_metrics\.(\w+)`', verify)))
                self.assertLessEqual({f'otel.derived_metrics.{chart}' for chart in per_service}, set(derived))
                self.assertEqual(plugin, set(re.findall(r'`netdata\.otel\.(\w+)`', verify)))
                for chart in plugin:
                    self.assertLessEqual({'accepted', 'rejected'}, totals[f'netdata.otel.{chart}'])
                self.assertIn("curl -s 'http://localhost:19999/api/v1/data?chart=<chart id>&after=-90&points=1&group=max"
                              "&options=unaligned&format=json'", verify)
                self.assertIn("a signed-in member of the node's Netdata Cloud Space with permission to view sensitive "
                              'data, on a paid plan or an active trial', verify)

    def test_rejected_data_has_more_causes_than_the_clock(self):
        times = 'more than 24 hours in the past or more than 10 minutes in the future'
        for name, prompt in self.prompts.items():
            with self.subTest(name):
                self.assertIn(times, prompt)
        self.assertIn('For metrics, `rejected` also counts exponential histograms, names longer than 255 bytes, new charts '
                      'over the limit of 100 for each request, and times more than 15 minutes from now.',
                      self.prompts['otel'])

    def test_derived_charts_are_not_taken_for_metrics_and_say_what_they_miss(self):
        verify = self.prompts['otel']
        self.assertIn('Ignore contexts that start with `otel.derived_metrics.`: Netdata makes those from logs and '
                      'traces, so they do not show that a metric arrived. A chart that was not there in step 10 shows that '
                      'metrics of my service arrived. If all of them were there, tell me that this check cannot show it: '
                      'Netdata can repeat the last value of a metric for 15 minutes after its data stopped.', verify)
        self.assertIn('It counts only spans that start a trace and spans of kind server or consumer, as `success` or '
                      '`error`. If the application makes only other spans, this chart does not exist although its spans '
                      'arrive: tell me so, and use check 3.', verify)

    def test_wording_is_the_one_of_the_collector_prompts(self):
        collector, _ = render_agent_prompt(
            get_jinja_env(), CollectorPromptTest.collector_item(file={'name': 'otel.yaml'}))
        create = re.search(r'^2\. (.+)$', collector, re.MULTILINE)[1]
        for name, prompt in self.prompts.items():
            with self.subTest(name):
                self.assertIn(create, prompt)
                self.assertIn('Find the Netdata configuration directory: `/etc/netdata`, `/opt/netdata/etc/netdata` '
                              '(static install)', prompt)
                self.assertNotIn('Restart-Service', prompt)

    def test_finished_prompts_have_the_sections_and_numbered_steps(self):
        self.assertEqual(self.ENTRIES, set(self.source))
        for name, prompt in self.source.items():
            with self.subTest(name):
                text, problems = finish_prompt(get_jinja_env(), prompt)
                self.assertEqual([], problems)
                self.assertEqual(['Goal', 'Before you start', 'Steps', 'Verify', 'Rules'],
                                 re.findall(r'^## (.+)$', text, re.MULTILINE))
                self.assertTrue(text.endswith(f'\n\n{RULES}\n'))
                self.assertEqual(1, text.count(RULES))
                for section in ('Steps', 'Verify'):
                    body = prompt.split(f'## {section}\n')[1].split('\n## ')[0]
                    numbers = [int(number) for number in re.findall(r'^(\d+)\. ', body, re.MULTILINE)]
                    self.assertEqual(list(range(1, len(numbers) + 1)), numbers)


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

    def test_empty_override_is_accepted(self):
        data = copy.deepcopy(self.source)
        data['modules'][0]['agent_prompt'] = ''
        self.assertTrue(_common.COLLECTOR_VALIDATOR.is_valid(data))

    def test_deploy_prompts_are_typed(self):
        source = _common.load_yaml(INTEGRATIONS_DIR / 'deploy.yaml')[:1]
        for name, target in {'entry': lambda entry: entry, 'method': lambda entry: entry['methods'][0]}.items():
            for value, valid in (('text', True), ('', True), (True, False), (['text'], False)):
                with self.subTest(name, value=value):
                    data = copy.deepcopy(source)
                    target(data[0])['agent_prompt'] = value
                    self.assertEqual(valid, DEPLOY_VALIDATOR.is_valid(data))


class CatalogueTest(unittest.TestCase):
    """The generated integrations.js (rich) and integrations.json (clean): run gen_integrations.py first."""

    # Integrations that opt out of a prompt. Add an id only together with an explicit `agent_prompt: ''` in its source.
    WITHOUT_PROMPT = {'service-discovery-k8s'}

    SECTIONS = ['Goal', 'Before you start', 'Steps', 'Verify', 'Rules']
    # Template syntax, folding HTML, and links that only work in this repository or on the integration's page.
    LEFTOVER_RE = re.compile(r'\[%|%\]|\[\[ |\[# |</?(?:details|summary)|\]\(/|\]\(#')
    PLACED_COMMAND_RE = re.compile(
        rf'^(?P<fence>`{{3,}}|~{{3,}})[^\n]*\n(?:(?!(?P=fence)).*\n)*?{re.escape(INSTALL_COMMAND)}\n'
        r'(?:(?!(?P=fence)).*\n)*?(?P=fence)$', re.MULTILINE)

    @classmethod
    def setUpClass(cls):
        _, rich = read_integrations_js(INTEGRATIONS_DIR / 'integrations.js')
        clean = json.loads((INTEGRATIONS_DIR / 'integrations.json').read_text(encoding='utf-8'))['integrations']
        cls.artifacts = {'integrations.js': rich, 'integrations.json': clean}

    @staticmethod
    def methods_with_prompt(item):
        return [method for method in item.get('methods', []) if 'agent_prompt' in method]

    def prompts(self, artifact):
        """(name, item, prompt) of every integration that has a prompt, and of every deploy method that has the key."""
        for item in self.artifacts[artifact]:
            if item['agent_prompt']:
                yield item['id'], item, item['agent_prompt']
            for method in self.methods_with_prompt(item):
                yield f'{item["id"]}, method {method["method"]}', item, method['agent_prompt']

    def assert_no_failures(self, failures, message):
        if failures:
            shown = '\n'.join(map(str, failures[:10]))
            self.fail(f'{message}: {len(failures)} found, the first are\n{shown}')

    def test_every_integration_has_the_field(self):
        for artifact, items in self.artifacts.items():
            with self.subTest(artifact):
                self.assertGreater(len(items), 1000)
                self.assert_no_failures([item['id'] for item in items if not isinstance(item.get('agent_prompt'), str)],
                                        '`agent_prompt` is not a string')

    def test_only_opted_out_integrations_have_an_empty_prompt(self):
        hint = ('An integration has an empty agent_prompt, or no longer has one. Add an id to WITHOUT_PROMPT only together '
                "with an explicit `agent_prompt: ''` in its source; otherwise fix the template or the metadata.")
        for artifact, items in self.artifacts.items():
            with self.subTest(artifact):
                self.assertEqual(self.WITHOUT_PROMPT, {item['id'] for item in items if not item['agent_prompt']}, hint)
        self.assertEqual(self.WITHOUT_PROMPT, {entry.get('id') or _common.make_id(entry['meta'])
                                               for entry in source_entries() if entry.get('agent_prompt') == ''}, hint)

    def test_a_method_has_a_prompt_or_no_key(self):
        methods = {}
        for artifact, items in self.artifacts.items():
            found = [(item['id'], method) for item in items for method in self.methods_with_prompt(item)]
            self.assert_no_failures([(name, method['method']) for name, method in found
                                     if not isinstance(method['agent_prompt'], str) or not method['agent_prompt']],
                                    f'{artifact}: method `agent_prompt` is not a non-empty string')
            methods[artifact] = [(name, method['method']) for name, method in found]
        self.assertTrue(methods['integrations.js'])
        self.assertEqual(methods['integrations.js'], methods['integrations.json'])

    def test_every_prompt_ends_with_the_rules_once(self):
        for artifact in self.artifacts:
            with self.subTest(artifact):
                self.assert_no_failures(
                    [name for name, _, prompt in self.prompts(artifact)
                     if not prompt.endswith(f'\n\n{RULES}\n') or prompt.count(RULES) != 1],
                    'the Rules block is not exactly once at the end')

    def test_sections_follow_the_contract_order(self):
        for artifact in self.artifacts:
            failures = []
            for name, _, prompt in self.prompts(artifact):
                headings = re.findall(r'^##[ \t]+(.+?)[ \t]*$', prompt, re.MULTILINE)
                if headings != [section for section in self.SECTIONS if section in headings] or headings[:1] != ['Goal']:
                    failures.append((name, headings))
            with self.subTest(artifact):
                self.assert_no_failures(failures, f'the sections are not some of {self.SECTIONS}, in order')

    def test_only_deploy_prompts_have_the_placeholder(self):
        deploy, others = [], []
        for name, item, prompt in self.prompts('integrations.js'):
            if item['integration_type'] != 'deploy':
                others += [name] if '{%' in prompt else []
            elif prompt.count('{%') != 1 or not self.PLACED_COMMAND_RE.search(prompt):
                deploy.append(name)
        self.assert_no_failures(others, 'a prompt that is not for deployment has a `{%` tag')
        self.assert_no_failures(deploy, f'`{INSTALL_COMMAND}` is not once, alone on its line, inside a code fence')
        self.assert_no_failures([name for name, _, prompt in self.prompts('integrations.json') if '{%' in prompt],
                                'a prompt of integrations.json has a `{%` tag')

    def test_prompts_are_plain_markdown(self):
        for artifact in self.artifacts:
            failures = []
            for name, _, prompt in self.prompts(artifact):
                match = self.LEFTOVER_RE.search(prompt)
                if match:
                    failures.append((name, prompt[max(match.start() - 40, 0):match.end() + 40]))
            with self.subTest(artifact):
                self.assert_no_failures(failures, 'template syntax, folding HTML or a relative link is left')

    def test_both_files_have_the_same_prompts(self):
        rich, clean = (list(self.prompts(artifact)) for artifact in self.artifacts)
        self.assertEqual([name for name, _, _ in rich], [name for name, _, _ in clean])
        failures = []
        for (name, item, prompt), (_, _, clean_prompt) in zip(rich, clean):
            # Only the install command differs, and only in a deploy prompt.
            before, _, after = prompt.partition(INSTALL_COMMAND)
            same = clean_prompt.startswith(before) and clean_prompt.endswith(after)
            if not (same if item['integration_type'] == 'deploy' else prompt == clean_prompt):
                failures.append(name)
        self.assert_no_failures(failures, 'the prompts of integrations.js and integrations.json differ')

    def test_no_page_generator_reads_the_field(self):
        generators = sorted(INTEGRATIONS_DIR.glob('gen_doc*.py'))
        self.assertIn('gen_docs_integrations.py', [path.name for path in generators])
        self.assertEqual([], [path.name for path in generators if 'agent_prompt' in path.read_text(encoding='utf-8')])


if __name__ == '__main__':
    unittest.main()
