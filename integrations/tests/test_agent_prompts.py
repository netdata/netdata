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

# Written out, not read from the template, so that a change of the rules fails here. cloud-frontend has a copy of them.
RULES = '\n'.join((
    '## Rules',
    '',
    '- Ask me before using sudo or restarting a service.',
    '- Change only what this prompt names; back up a file before editing it.',
    "- Do not change firewall rules, or any user or service other than Netdata's own. If a prerequisite needs a change "
    "on "
    'another system or service, check it, tell me exactly what to change, and wait for me.',
    '- If a step fails, show me the error and stop; do not retry blindly.',
    '- Ask me for any credential you need. Put secrets only in the file or command this prompt names, and never repeat '
    'them back to me.',
))
# The step that restarts Netdata. The plugins that do not run on Windows leave that line out.
RESTART = '\n'.join((
    'Ask me, then restart Netdata in the way that fits this installation:',
    '- Linux with systemd: `sudo systemctl restart netdata`',
    '- Linux without systemd, or FreeBSD: `sudo service netdata restart`',
    '- macOS with Homebrew: `brew services restart netdata`',
    '- macOS without Homebrew: `sudo launchctl stop com.github.netdata`, wait until `pgrep -x netdata` prints '
    'nothing (if it still prints something after three minutes, tell me and stop), then `sudo launchctl start '
    'com.github.netdata` and check that `pgrep -x netdata` prints a process id (if it does not, tell me)',
    '- Windows: `Restart-Service Netdata`',
    '- Container: restart the container that runs Netdata',
))
RESTART_NOT_ON_WINDOWS = RESTART.replace('- Windows: `Restart-Service Netdata`\n', '')
# In the step that creates a configuration file. The hand-written prompts have that step without it.
WINDOWS_SHELL = (' On Windows, run it in the MSYS2 shell that Netdata installs, `C:\\Program '
                 'Files\\Netdata\\msys2.exe`; if you cannot, tell me and wait.')


@functools.cache
def source_entries():
    """Every entry of every source file, before rendering. Loading takes about 25 seconds, so the result is shared: do
    not modify it."""
    loaders = [value for name, value in vars(gen_integrations).items()
               if name.startswith('load_') and name not in ('load_yaml', 'load_categories', 'load_stock_rules')]

    return tuple(entry for load in loaders for entry in load())


class RulesTest(unittest.TestCase):
    def test_the_rules_are_word_for_word(self):
        rules = (INTEGRATIONS_DIR / 'templates/agent_prompt/rules.md').read_text(encoding='utf-8')
        self.assertEqual(RULES, rules.strip())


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
        return {'name': 'Basic', 'description': 'D.',
                'config': 'jobs:\n  - name: local\n    address: 0.0.0.0\n', **fields}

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
        for options in ({}, {'options': self.options('Notes.')},
                        {'examples': {'list': [self.example(agent_prompt=True)]}}):
            with self.subTest(options):
                self.assertEqual(list('12345'), re.findall(r'^(\d)\. ', self.prompt(**options), re.MULTILINE))

    def test_required_options_are_asked_for_without_defaults(self):
        text = self.prompt()
        self.assertIn('\n   - `url`: Server URL.\n4. Write the values', text)
        self.assertNotIn('http://127.0.0.1/x', text)
        self.assertNotIn('timeout', text)
        self.assertNotIn('Global: update_every', text)

    def test_notes_replace_the_list_when_nothing_is_required(self):
        text = self.prompt(options=self.options('Two sections:\n\n- `[a]`\n\n```ini\n[a]\n  x = y|z\n```\n'))
        self.assertIn('\n3. Two sections:\n\n   - `[a]`\n\n   ```ini\n   [a]\n     x = y|z\n   ```\n\n'
                      '   Ask me for the values this needs, and leave every other setting at its default.\n4. '
                      'Write', text)

    def test_one_paragraph_of_notes_and_the_question_share_a_line(self):
        text = self.prompt(options=self.options('Configure the\nhostname.\n'))
        self.assertIn('\n3. Configure the\n   hostname. Ask me for the values this needs, and leave every other '
                      'setting at its default.\n4. Write', text)
        self.assertNotIn('which settings I want to change', text)

    def test_notes_and_the_question_are_separate_sentences(self):
        question = 'Ask me for the values this needs'
        for notes, expected in {
            'Set `[a]`': f'\n3. Set `[a]`. {question}',
            'Set `[a]`.': f'\n3. Set `[a]`. {question}',
            'Set this:': f'\n3. Set this: {question}',
            'One.\n\n```ini\n[a]\n```': f'\n   ```\n\n   {question}',
        }.items():
            with self.subTest(notes):
                self.assertIn(expected, self.prompt(options=self.options(notes)))

    def test_blank_notes_leave_no_trailing_space(self):
        self.assertIn('\n3. Ask me which settings I want to change, and leave every other setting at its default.\n4. '
                      'Write',
                      self.prompt(options=self.options('')))

    def test_edit_config_does_not_promise_a_stock_file(self):
        self.assertIn('If it does not, create it from that directory with `./edit-config --editor true '
                      'go.d/example.conf`, which creates it from the stock file when there is one, without opening an '
                      f'editor.{WINDOWS_SHELL}\n3. ', self.prompt())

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
        text = self.prompt(prerequisites={'list': [{'title': '', 'description': ''},
                                                   {'title': ' ', 'description': ''}]})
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
            '## Verify\n\nWait a minute, or two collection intervals if `go.d/example.conf` sets an `update_every` of '
            'more than 30 seconds, then run '
            "`curl -s 'http://localhost:19999/api/v1/allmetrics?format=json&"
            "filter=netdata.go_d_example*_data_collection_status'` (in Windows PowerShell, use `curl.exe`) and find "
            "the "
            'chart of the job you added: '
            '`netdata.go_d_example_<job>_data_collection_status`, where `<job>` is the job name from step 4 with '
            'spaces, dots and colons replaced by `_`, or `netdata.go_d_example_data_collection_status` when the job is '
            'named `example`. Ignore charts of other modules. It must show the job collecting successfully: `success` '
            'is 1 and `failed` is 0. If the chart is missing or failing, '
            'show me the recent Netdata log lines about it and stop.\n\n## Rules')
        for contexts in (('a.1', 'a.2'), ()):
            with self.subTest(contexts):
                text = self.prompt(contexts=contexts)
                self.assertIn(verify, text)
                self.assertNotIn('a.1', text)

    def test_verify_filters_by_the_module_the_file_configures(self):
        # go.d.plugin takes the module of a job from the name of its file; module_name is part of the integration id.
        text = self.prompt(file={'name': 'go.d/other.conf'})
        self.assertIn('filter=netdata.go_d_other*_data_collection_status', text)
        self.assertIn('`netdata.go_d_other_<job>_data_collection_status`', text)
        self.assertIn('`netdata.go_d_other_data_collection_status` when the job is named `other`', text)
        self.assertNotIn('go_d_example', text)

    def test_verify_waits_for_two_intervals_of_a_slow_collector(self):
        def options(default):
            return {'description': '', 'list': [
                {'name': 'update_every', 'description': 'Interval.', 'default_value': default, 'required': False}]}

        slow = ('## Verify\n\nWait for two collection intervals: this collector collects every 300 seconds, unless '
                '`go.d/example.conf` sets another `update_every`. Then run `curl -s ')
        minute = '## Verify\n\nWait a minute, '
        for fields, expected in (
            ({'options': options(300)}, slow),
            ({'options': options('300')}, slow),
            ({'options': options(300), 'single_job': True}, slow),
            ({'options': options(30)}, minute),
            ({'options': options('')}, minute),
            ({'options': options(300), 'plugin_name': 'python.d.plugin'}, minute),
        ):
            with self.subTest(fields):
                self.assertIn(expected, self.prompt(**fields))

    def test_a_collector_with_nothing_to_set_is_checked_first(self):
        first = ('## Steps\n\nFirst, run the check under Verify without waiting. If the charts are there, Netdata '
                 'already collects this data: tell me, and go on only if I want to change a setting.\n\n1. Find')
        bare = {'plugin_name': 'proc.plugin', 'options': self.options('')}
        self.assertIn(first, self.prompt(**bare))
        required = self.collector_item()['setup']['configuration']['options']
        for fields in ({'plugin_name': 'go.d.plugin'}, {'contexts': ()}, {'options': self.options('Notes.')},
                       {'options': required}, {'file': {'name': ''}}):
            with self.subTest(fields):
                self.assertNotIn('First, run the check', self.prompt(**{**bare, **fields}))

    def test_verify_names_up_to_three_contexts(self):
        contexts = ('a.1', 'a.2', 'a.3', 'a.4')
        for fields in ({'plugin_name': 'proc.plugin'}, {'plugin_name': 'python.d.plugin'}, {'single_job': True}):
            with self.subTest(fields):
                self.assertIn('look for the contexts `a.1`, `a.2`, `a.3`. If', self.prompt(contexts=contexts, **fields))

    def test_verify_names_a_single_context_in_the_singular(self):
        for contexts in (('a.1',), ('a.1', 'a.1')):
            with self.subTest(contexts):
                self.assertIn('look for the context `a.1`. If',
                              self.prompt(plugin_name='proc.plugin', contexts=contexts))

    RUNS_ONLY = (' This shows only that the collector runs: ask me to confirm that I see Example in Netdata.\n\n## '
                 'Rules')
    BY_NAME = ('## Verify\n\nAsk me to open the Netdata dashboard and confirm that I see Example there.\n\n## Rules')

    def test_verify_without_contexts_names_what_the_plugin_writes_on_its_charts(self):
        cases = {
            'go.d.plugin': 'charts whose `module` is `example`',
            'ebpf-go.plugin': 'charts whose `module` is `example`',
            'python.d.plugin': 'charts whose `module` is `example`',
            'netflow-plugin': 'charts whose `plugin` is `netflow-plugin`',
            'netdata': 'charts whose `plugin` is `netdata`',
        }
        for plugin_name, expected in cases.items():
            with self.subTest(plugin_name):
                text = self.prompt(plugin_name=plugin_name, contexts=(), single_job=True)
                self.assertIn(f'Wait a minute, then run `curl -s http://localhost:19999/api/v1/charts` (in Windows '
                              f'PowerShell, use `curl.exe`) and look for {expected}. If they are missing, show me the '
                              f'recent Netdata log lines about it and stop.{self.RUNS_ONLY}', text)

    def test_verify_with_contexts_needs_no_confirmation(self):
        text = self.prompt(plugin_name='proc.plugin')
        self.assertIn('look for the context `example.requests`. If they are missing, show me the recent Netdata log '
                      'lines about it and stop.\n\n## Rules', text)

    def test_verify_by_name_is_left_to_a_person(self):
        for plugin_name in ('otel.plugin', 'network-viewer.plugin'):
            with self.subTest(plugin_name):
                self.assertIn(self.BY_NAME, self.prompt(plugin_name=plugin_name, contexts=()))

    def test_verify_without_a_module_name_falls_through(self):
        cases = {
            ('go.d.plugin', ('a.1',)): 'look for the context `a.1`. If',
            ('go.d.plugin', ()): self.BY_NAME,
            ('python.d.plugin', ()): self.BY_NAME,
        }
        for (plugin_name, contexts), expected in cases.items():
            with self.subTest(plugin_name, contexts=contexts):
                item = self.collector_item(plugin_name=plugin_name, contexts=contexts, single_job=True)
                del item['meta']['module_name']
                text, _ = render_agent_prompt(get_jinja_env(), item)
                self.assertIn(expected, text)

    def test_context_tolerates_a_missing_setup(self):
        self.assertEqual({'name': 'X', 'prerequisites': [], 'file': {}, 'required_options': [], 'notes': '',
                          'example': None, 'contexts': [], 'adds_go_d_job': False, 'long_interval': None,
                          'chart_module': None, 'chart_plugin': None, 'guide': ''},
                         prompt_context({'meta': {'name': 'X'}}))


class OtherTypesPromptTest(unittest.TestCase):
    RESTART = '\n5. ' + RESTART.replace('\n', '\n   ') + '\n\n## Verify\n'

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
        self.assertIn('## Goal\n\nThe Netdata Agent on this machine sends alert notifications through '
                      'Example.\n\n', text)
        self.assertNotIn('restart Netdata', text)
        verify = text.partition('## Verify')[2]
        self.assertRegex(verify, r'real test messages will be sent.* ask me first\. Then')
        self.assertIn('Then, as the `netdata` user (my own user with Homebrew), run `./alarm-notify.sh test` in '
                      '`/usr/libexec/netdata/plugins.d/`, `/opt/netdata/usr/libexec/netdata/plugins.d/` (static '
                      'install), `/usr/local/netdata/usr/libexec/netdata/plugins.d/` (macOS), '
                      '`/usr/local/usr/libexec/netdata/plugins.d/` (FreeBSD) or, elsewhere, the plugins directory '
                      'that `netdata -W buildinfo` shows.', verify)

    def test_agent_notification_names_the_optional_command_path(self):
        for method, command, setting in (('smstools3', 'sendsms', 'SEND_SMS'), ('awssns', 'aws', 'SEND_AWSSNS'),
                                         ('irc', 'nc', 'SEND_IRC')):
            with self.subTest(method):
                entry, = _common.load_yaml(REPO_ROOT / f'src/health/notifications/{method}/metadata.yaml')
                text, problems = self.render('agent_notification', entry['setup'])
                self.assertEqual([], problems)
                self.assertRegex(text, rf'\n   - `{setting}`: .*If the `{command}` command is not in the `\$PATH` of '
                                       rf'Netdata, also set `{command}` to its full path, or Netdata turns this method '
                                       r'off\.\n')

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
        self.assertIn('## Verify\n\nRead the recent Netdata log. There must be no error or warning for this '
                      'secretstore. If there is one, show it to me and stop. Otherwise, tell me that Netdata accepted '
                      'these settings, and that this does not show that it can read a secret: only a collector job '
                      'that uses this secretstore and collects data shows that.\n\n## Rules', text)

    def test_service_discovery(self):
        text = self.configured_prompt('service_discovery')
        self.assertIn('## Goal\n\nNetdata discovers targets with Example and creates collector jobs for '
                      'them.\n\n', text)
        self.assertIn('The file has a `discoverer:` block and a `services:` block. Keep the stock `services:` rules '
                      'unless I ask to change them.', text)
        self.assertIn('`disabled: yes`', text)
        self.assertIn(self.RESTART, text)
        self.assertIn('## Verify\n\nWait a minute, then read the recent Netdata log lines about service discovery. '
                      'There must be no discovery error. If there is one, show it to me and stop. Otherwise, ask me to '
                      'confirm that the jobs I expect appear.\n\n## Rules', text)


class TemplateSafetyTest(unittest.TestCase):
    """Every sentence of the shared templates that restricts the agent. Full sentences: a prompt that keeps the words
    but weakens the requirement must fail."""

    BEFORE = (
        'Confirm each of these with me. If one needs a change outside Netdata, check it and tell me what to change; do '
        'not do it yourself.',
    )
    CONFIG_STEPS = (
        'Find the Netdata configuration directory: `/etc/netdata`, `/opt/netdata/etc/netdata` (static install), '
        '`/usr/local/netdata/etc/netdata` (macOS), `/opt/homebrew/etc/netdata` (Homebrew), `/usr/local/etc/netdata` '
        '(Homebrew on Intel, FreeBSD) or `C:\\Program Files\\Netdata\\etc\\netdata` (Windows). If Netdata runs in a '
        'container, the directory is inside it. If there is none, stop and tell me.',
        'If `example.conf` exists there, back it up. If it does not, create it from that directory with `./edit-config '
        '--editor true example.conf`, which creates it from the stock file when there is one, without opening an '
        'editor.'
        + WINDOWS_SHELL,
        'Ask me for each value below. Skip one that does not apply to the setup I choose. You may suggest a value you '
        'find on this machine, but do not use it until I confirm it, and never show me a password, key or token you '
        'find.',
        'Write the values to `example.conf`. Keep everything else in the file as it is.',
    )
    RESTART = (' '.join(RESTART.split()),)
    CLOUD = (
        'It is written for a person: use it to guide me, and do not carry out its steps yourself.',
        'Take me through the Example side one step at a time.',
        'End with a list of each value to enter in Netdata Cloud and where I find it. Do not ask me to paste a secret '
        'to you.',
        'Ask me to confirm that Netdata Cloud accepted the values.',
    )
    SAFETY = {
        'collector': (*BEFORE, *CONFIG_STEPS, *RESTART,
                      'If they are missing, show me the recent Netdata log lines about it and stop.'),
        'exporter': (*BEFORE, *CONFIG_STEPS, *RESTART,
                     'Ask me for the instance name.',
                     'If there is an error, show it to me and stop. Otherwise, ask me to confirm that data arrives in '
                     'Example.'),
        'agent_notification': (*BEFORE, *CONFIG_STEPS,
                               'Tell me that real test messages will be sent, through every notification method '
                               'enabled for the `sysadmin` role, and ask me first. Then,',
                               'If it reports a failure, show me the output and stop. Otherwise, ask me to confirm '
                               'that the messages arrived.'),
        'secretstore': (*BEFORE, *CONFIG_STEPS, *RESTART,
                        'Ask me for its name.',
                        'There must be no error or warning for this secretstore. If there is one, show it to me and '
                        'stop.',
                        'Otherwise, tell me that Netdata accepted these settings, and that this does not show that '
                        'it can read a secret:'),
        'service_discovery': (*BEFORE, *CONFIG_STEPS, *RESTART,
                              'Keep the stock `services:` rules unless I ask to change them.',
                              'There must be no discovery error. If there is one, show it to me and stop. '
                              'Otherwise, ask me to confirm that the jobs I expect appear.'),
        'cloud_notification': CLOUD,
        'authentication': CLOUD,
        'logs': ('If it does not show both, show me the output and stop.',
                 'Ask me to open the Logs tab and confirm that I see Example there.'),
    }

    @staticmethod
    def text(integration_type, plugin_name='example.plugin', **setup):
        setup = {**OtherTypesPromptTest.CONFIGURED, 'description': 'Guide text.', **setup}
        item = {'integration_type': integration_type, 'setup': setup,
                'meta': {'name': 'Example', 'module_name': 'example', 'plugin_name': plugin_name},
                'metrics': {'scopes': [{'metrics': [{'name': 'example.requests'}]}]}}
        return ' '.join(render_agent_prompt(get_jinja_env(), item)[0].split())

    def assert_once(self, sentences, text):
        for sentence in sentences:
            with self.subTest(sentence):
                self.assertEqual(1, text.count(sentence))

    def test_every_safety_requirement_is_in_every_prompt(self):
        for integration_type, sentences in self.SAFETY.items():
            with self.subTest(integration_type):
                self.assert_once(sentences, self.text(integration_type))

    def test_a_go_d_job_adds_its_own(self):
        self.assert_once((
            'Add one job under `jobs:`, and ask me for its `name`. Ask me whether a job with the same name was saved '
            'from the Netdata UI: if so, stop, because it overrides this file.',
            'Ignore charts of other modules.',
            'If the chart is missing or failing, show me the recent Netdata log lines about it and stop.',
        ), self.text('collector', 'go.d.plugin'))

    def test_a_file_without_required_options_leaves_the_rest_at_its_default(self):
        for description, sentence in {
            '': 'Ask me which settings I want to change, and leave every other setting at its default.',
            'Notes.': 'Ask me for the values this needs, and leave every other setting at its default.',
        }.items():
            configuration = {**OtherTypesPromptTest.CONFIGURED['configuration'],
                             'options': {'description': description, 'list': []}}
            self.assert_once((sentence,), self.text('collector', configuration=configuration))


class ScimPromptTest(unittest.TestCase):
    SAFETY = (
        'Confirm each of these with me.',
        'Guide me through these steps one at a time. I do them in Netdata Cloud and in my identity provider; do not do '
        'them yourself. Do not ask me to paste the token to you.',
        'Ask me which identity provider I use, and whether I already have a SCIM integration in another Space.',
        'tell me to enter the **Base URL** as the base URL of the SCIM client, and the **Token** as its bearer token.',
        'If my identity provider is not Okta, tell me to configure it to send only the attributes Netdata supports, '
        'because a request with any other attribute fails with `400 Bad Request`:',
        'Ask me to confirm that the **Create a new rule** button is on the **Groups** tab, which appears once my '
        'identity provider has provisioned groups to Netdata. In Okta, also ask me whether **Test API Credentials** '
        'succeeded.',
    )

    def test_every_safety_requirement_is_in_the_prompt(self):
        entry, = (entry for entry in _common.load_yaml(INTEGRATIONS_DIR / 'cloud-authentication/metadata.yaml')
                  if entry['id'] == 'scim')
        text = ' '.join(entry['agent_prompt'].split())
        for sentence in self.SAFETY:
            with self.subTest(sentence):
                self.assertEqual(1, text.count(sentence))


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
            'methods': ([self.method(('nightly', self.NIGHTLY), ('stable', self.STABLE))]
                        if methods is None else methods),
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
    # Which prompts have which sentences. Whole steps, with the lines of a list joined: a prompt that keeps the words
    # but weakens the requirement must fail. The question about a missing claim token has its own test.
    SAFETY = (
        (('deploy-linux-generic', 'deploy-macos', 'deploy-freebsd', 'deploy-windows', 'deploy-docker'), (
            'Confirm with me that this is the machine I want to monitor.',
        )),
        (('deploy-docker', 'deploy-docker, Docker Compose'), (
            'Check whether a container named `netdata` exists, running or stopped: `docker ps -a --filter '
            'name=netdata`. The filter also matches longer names, so look for exactly `netdata`. If it exists, tell '
            'me and stop. Do not remove or replace it.',
            "Check that nothing answers on `http://localhost:19999`. The container uses the host's network and needs "
            'that port. If something does, tell me and wait.',
            "Tell me what the container gets: - the host's network and process namespaces - read-only mounts of the "
            "host's filesystem - access to the Docker socket - the `SYS_ADMIN` and `SYS_PTRACE` capabilities - no "
            'AppArmor confinement Wait for my approval. Do not print the claim token.',
        )),
        (('deploy-docker, Docker Compose', 'deploy-docker, Docker Swarm'), (
            'If the file has a claim token, make the file readable only by its owner: `chmod 600`.',
        )),
        (('deploy-linux-generic',), (
            'Check whether Netdata is already installed: look for a `netdata` command, `/opt/netdata` and a '
            '`netdata` service. If it is, tell me and wait. Running the installer again would change the existing '
            'installation.',
            'Check whether you are root. If you are not, ask me whether you may use sudo.',
            'Tell me that the command below downloads the Netdata installer from get.netdata.cloud and runs it as '
            'root, and that the installer: - creates a `netdata` user and adds it to some groups if they exist, such '
            "as `docker` - sets up a `netdata` service that starts at boot - can add Netdata's package repository - "
            'on CentOS, RHEL, AlmaLinux, Rocky Linux and CloudLinux, can also add the EPEL repository and, from '
            'version 9, enable the CodeReady Builder (CRB) repository - turns on automatic updates where the system '
            'supports them Wait for my approval. Do not print the claim token.',
            'Run the command with ` --non-interactive` added at the very end, so that the installer does not wait '
            'for answers. In this mode it cannot ask for a sudo password. If sudo needs one, do not ask me for it: '
            'tell me to run the command myself in a terminal, without ` --non-interactive`, and wait.',
            'If the command has `--claim-token`, run `sudo netdatacli aclk-state` (`/opt/netdata/bin/netdatacli` on '
            'a static install), or ask me to run it and show you the output.',
        )),
        (('deploy-macos',), (
            'Check whether Netdata is already installed: look for a `netdata` command, `/usr/local/netdata` and a '
            'Homebrew package (`brew list netdata`). If it is, tell me and wait. Running the installer again could '
            'change the existing installation.',
            'Check that you are not root. The installer uses Homebrew, which must run as my normal user.',
            'Check that `brew` works and that `bash --version` shows version 4 or newer. The installer needs both to '
            'install its build dependencies. If one is missing or too old, tell me and wait. For `bash`, ask me '
            'whether you may run `brew install bash`.',
            'Ask me whether you may use sudo. The installer uses it for the steps that need root.',
            'Tell me that the command below downloads the Netdata installer from get.netdata.cloud, and that the '
            'installer: - installs build dependencies with Homebrew - builds Netdata from source and installs it as '
            'root - creates a hidden `netdata` user - sets up a system service that starts at boot - turns on '
            'automatic updates where the system supports them Wait for my approval. Do not print the claim token.',
            'Run the command as my normal user, without sudo in front, with ` --non-interactive` added at the very '
            'end, so that the installer does not wait for answers. In this mode it cannot ask for a sudo password. '
            'If sudo needs one, do not ask me for it: tell me to run the command myself in a terminal, without ` '
            '--non-interactive`, and wait.',
            'If the command has `--claim-token`, run `sudo /usr/local/netdata/usr/sbin/netdatacli aclk-state`, or '
            'ask me to run it and show you the output.',
        )),
        (('deploy-freebsd',), (
            'Check whether Netdata is already installed: look for a `netdata` command, '
            '`/usr/local/usr/sbin/netdata`, a package (`pkg info netdata`) and a `netdata` service. If it is, tell '
            'me and wait. Running the installer again could change the existing installation.',
            'Check whether you are root. If you are not, ask me whether you may use sudo or doas for the steps below '
            'that need root.',
            'Ask me whether you may install the packages that the installer needs, then run this as root: `pkg '
            'install -y bash e2fsprogs-libuuid git curl autoconf automake pkgconf pidof liblz4 libuv json-c cmake '
            'gmake`',
            'Tell me that the command below downloads the Netdata installer from get.netdata.cloud, and that the '
            'installer: - builds Netdata from source and installs it as root - creates a `netdata` user and adds it '
            'to some groups if they exist, such as `docker` - sets up a `netdata` service that starts at boot - '
            'turns on automatic updates where the system supports them Wait for my approval. Do not print the claim '
            'token.',
            'Run the command with ` --non-interactive` added at the very end, so that the installer does not wait '
            'for answers. In this mode it cannot ask for a sudo or doas password. If one is needed, do not ask me '
            'for it: tell me to run the command myself in a terminal, without ` --non-interactive`, and wait.',
            'If you cannot run it as root, ask me to run it and show you the output.',
            'If the command has `--claim-token`, run `/usr/local/usr/sbin/netdatacli aclk-state` as root, or ask me '
            'to run it and show you the output.',
        )),
        (('deploy-windows',), (
            'Check whether Netdata is already installed: `Get-Service Netdata` finds a service. If it does, tell me '
            'and wait. Running the installer again would change the existing installation.',
            'Tell me that the command below downloads the Netdata installer (`netdata-x64.msi`) from GitHub into the '
            'current directory and installs it silently as a Windows service. Tell me too that a silent installation '
            'accepts the GPL-3 license of the Netdata Agent and the NCUL1 license of its web interface '
            '(https://app.netdata.cloud/LICENSE.txt), and that the installer can add an inbound Windows Firewall '
            "rule that lets any address reach Netdata's high availability plugin (`ha.plugin.exe`). My approval of "
            'this step covers that rule and no other firewall change. Wait for my approval. Do not print the claim '
            'token.',
            'If PowerShell runs as Administrator, run the command. If it does not, tell me to run the command myself '
            'in a PowerShell window opened with "Run as administrator", and wait.',
            '`msiexec` returns before the installation ends, and it shows no errors in this mode. Run `Get-Service '
            'Netdata` every few seconds, for up to five minutes, until its status is `Running`. If it does not get '
            'there, tell me and stop.',
            'If the command has `TOKEN=`, run `& "C:\\Program Files\\Netdata\\usr\\bin\\netdatacli.exe" aclk-state` as '
            'Administrator, or ask me to run it and show you the output.',
        )),
        (('deploy-docker',), (
            'Check that Docker is running: `docker info` shows a server. If Docker needs root, ask me whether you '
            'may use sudo.',
        )),
        (('deploy-docker, Docker Compose',), (
            'The YAML below is the content of a Docker Compose file, not a command.',
            'Confirm with me that this is the machine I want to monitor, and ask me which directory the file belongs '
            'in.',
            'Check that Docker is running (`docker info` shows a server) and that `docker compose version` works. If '
            'Docker needs root, ask me whether you may use sudo.',
            'Save the content below as `docker-compose.yml` in that directory. If the directory already has a '
            'Compose file, under this name or another one such as `compose.yaml`, back it up and merge the `netdata` '
            'service and the three volumes into it instead. If it already has a service or volume with one of these '
            'names, tell me the name without showing its content, and wait.',
            'In that directory, run `docker compose up -d`. If you merged into an existing file, run `docker compose '
            'up -d netdata` instead, so that my other services stay as they are. Docker downloads the image first, '
            'which can take several minutes.',
        )),
        (('deploy-docker, Docker Swarm',), (
            'The YAML below is the content of a Docker stack file, not a command.',
            'Check that this machine is a Swarm manager: `docker node ls` works only there. Show me the list of '
            'nodes, confirm with me that this is the Swarm I want to monitor, and ask me which directory the file '
            'belongs in. If Docker needs root, ask me whether you may use sudo.',
            'Check whether a stack named `netdata` exists: `docker stack ls`. If it does, tell me and stop. '
            'Deploying again would change it.',
            'Tell me what the stack does: - It runs one Netdata container on every active node, now and when a node '
            "joins. - Each container gets read-only mounts of its node's filesystem, access to the Docker socket, "
            "and the `SYS_ADMIN` and `SYS_PTRACE` capabilities. - The file also asks for the node's network and "
            'process namespaces and for no AppArmor confinement (`network_mode`, `pid`, `security_opt`), but `docker '
            'stack deploy` ignores these three options. Netdata then sees less of each node, and its port 19999 is '
            'not open on the nodes. Wait for my approval. Do not print the claim token.',
            'Save the content below as `netdata-stack.yml` in that directory. If the file exists, back it up first.',
            'If Docker says that it ignores an option other than `network_mode`, `pid` and `security_opt`, or '
            'rejects any option, show me the message and stop. In that case, if Docker only ignored the option, it '
            'still deployed the stack: tell me whether the stack is there (`docker stack ls`) and ask me whether to '
            'keep it and go on.',
            'If a task fails, show me its error (`docker stack ps --no-trunc netdata`) and stop.',
            'If there is none because the availability of this node in `docker node ls` is not `Active`, do not change '
            'its availability: ask me to choose an active node, and to run this check and the next one there.',
            'This checks only one node: ask me to confirm in Netdata Cloud that the others are there.',
        )),
        (('deploy-kubernetes',), (
            'Show me the current context (`kubectl config current-context`) and namespace (`kubectl config view '
            "--minify -o jsonpath='{..namespace}'`; if that prints nothing, it is `default`), and wait for me to "
            'confirm both. The command below installs into that namespace of that cluster.',
            'Check whether Netdata is already installed: `helm list -A` shows a release named `netdata` or one with '
            'a `netdata` chart. If it does, tell me and stop. For that case, Netdata Cloud has other instructions, '
            'under "Existing Cluster".',
            'Tell me that the command below adds the Netdata chart repository to Helm on this machine and installs '
            'the chart as the release `netdata`, and that the chart creates: - one parent pod that stores the '
            "metrics - one child pod on each node that collects them. It runs with the node's network, process and "
            'IPC namespaces, the `SYS_ADMIN` and `SYS_PTRACE` capabilities, and no AppArmor confinement. It mounts '
            "the node's `/proc` (read-only), `/sys` and `/var/log`, and keeps its data on the node in "
            '`/var/lib/netdata-k8s-child` - a service account that can read resources of the whole cluster, Secrets '
            'included - an Ingress for the host `netdata.k8s.local` Wait for my approval. Do not print the claim '
            'token.',
            'If a pod does not get ready, show me its events (`kubectl get events -n <namespace> --field-selector '
            'involvedObject.name=<pod>`) and stop. Never show me its environment or its full description: they '
            'contain the claim token. If a node has no child pod, tell me which one.',
        )),
        (('deploy-kubernetes, Existing Cluster',), (
            'The YAML below is a set of Helm values, not a command.',
            'Show me the current context (`kubectl config current-context`) and the Netdata release and its '
            'namespace (`helm list -A`), and wait for me to confirm all three. If there is no Netdata release, tell '
            'me and stop. If the release has another name than `netdata`, use that name in the commands below: `helm '
            'get values <release>` and `helm upgrade -f override.yaml <release> netdata/netdata`.',
            'Check that Helm knows the chart repository: `helm repo list` shows `netdata` with '
            '`https://netdata.github.io/helmchart/`. If it does not, ask me whether you may run `helm repo add '
            'netdata https://netdata.github.io/helmchart/`.',
            'Ask me which directory the values files belong in. They can hold a claim token, so make them readable '
            'only by their owner (`chmod 600`).',
            'In that directory, save the current values: `helm get values netdata -n <namespace> -o yaml > '
            'current-values.yaml`. Keep this file as the backup, and do not show me its content: it can hold a claim '
            'token. If it holds only `null`, the release has no custom values: start with an empty `override.yaml` '
            'in step 3.',
            'Copy the current values to `override.yaml` and merge the values below into it. If `override.yaml` '
            'exists, back it up first. Keep every other value: without the merge, Helm drops my custom values. If a '
            'value below would replace a different one of mine, ask me which to keep; for a token or another secret, '
            'say only that it differs. Do not print the claim token.',
            'Show me the difference between `current-values.yaml` and `override.yaml` without any tokens or other '
            'secrets, and both chart versions. Tell me that the upgrade can restart the Netdata pods, and that '
            '`restarter` adds a scheduled job, with its own service account, that restarts them to update their '
            'image. Wait for my approval.',
            'If a pod does not get ready, show me its events (`kubectl get events -n <namespace> --field-selector '
            'involvedObject.name=<pod>`) and stop. Never show me its environment or its full description: they '
            'contain the claim token.',
        )),
    )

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

    def test_every_safety_requirement_is_in_its_prompts(self):
        prompts = dict(self.prompts(self.rich))
        linux = {name for name, prompt in prompts.items() if prompt == prompts['deploy-linux-generic']}
        self.assertEqual(set(prompts), {name for names, _ in self.SAFETY for name in names} | linux)
        for names, sentences in self.SAFETY:
            for name in names:
                text = ' '.join(prompts[name].split())
                for sentence in sentences:
                    with self.subTest(name, sentence=sentence):
                        self.assertEqual(1, text.count(sentence))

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
                question = (f'If the {subject} `<ask me for the claim token>` instead of a token, ask me for the token '
                            f'and put it in that place before you {use}.')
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
            'user that Netdata runs as: `netdata`, or my own user with Homebrew. Do not open it or print it.',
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
        'the restart': (' '.join(RESTART.split()),),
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

    def test_only_syslog_and_streaming_topology_of_the_other_entries_set_a_prompt(self):
        others = [module for module in self.modules if module['meta']['module_name'] != 'snmp_traps']
        self.assertEqual({'Syslog from Network Devices': gen_npm_catalog.SYSLOG_PROMPT,
                          'Netdata Streaming Topology': ''},
                         {module['meta']['monitored_instance']['name']: module['agent_prompt'] for module in others
                          if 'agent_prompt' in module})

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
        self.assertIn(WINDOWS_SHELL, shared[1])
        shared[1] = shared[1].replace(WINDOWS_SHELL, '')
        self.assertIn('\n5. ' + RESTART.replace('\n', '\n   '), collector)
        shared = [' '.join(sentence.split()) for sentence in (*shared, RESTART)]
        self.assertEqual(4, len(self.distinct))
        for prompt in self.distinct:
            for sentence in shared:
                self.assertIn(sentence, ' '.join(prompt.split()))

    def test_the_restart_list_is_nested_in_its_step(self):
        self.assertEqual(4, len(self.distinct))
        for prompt in self.distinct:
            number = re.search(r'^(\d+)\. Show me the job without', prompt, re.MULTILINE)[1]
            for line in RESTART.split('\n')[1:]:
                self.assertIn(f'\n{" " * len(number)}  {line}\n', prompt)

    def test_finished_prompt_ends_with_the_rules_once(self):
        self.assertEqual(4, len(self.distinct))
        for prompt in self.distinct:
            text, problems = finish_prompt(get_jinja_env(), prompt)
            self.assertEqual([], problems)
            self.assertEqual(['Goal', 'Steps', 'Verify', 'Rules'], re.findall(r'^## (.+)$', text, re.MULTILINE))
            self.assertTrue(text.endswith(f'\n\n{RULES}\n'))
            self.assertEqual(1, text.count(RULES))


class OtelPromptTest(unittest.TestCase):
    SCOPE = ('In scope for this task: the code and configuration of my own application that I name, only to make it '
             'send telemetry to Netdata.')
    ENTRIES = {'otel', 'logs-opentelemetry'}
    # The only passage about the certificate of the OTLP/gRPC listener. The agent never sets one.
    TLS_LISTENER = (
        'If the file or a variable sets a certificate for the OTLP/gRPC listener '
        '(`receivers.otlp.protocols.grpc.tls.cert_file`, or `endpoint.tls_cert_path` in older files), it accepts only '
        'TLS, even on `127.0.0.1`: tell me, and change nothing about that listener. Then stop and wait until I give '
        'you the address that the certificate is valid for, and the paths of any certificate files that the sender '
        'needs. Never open these files. In the steps below, use what I gave you in place of the address without TLS '
        'and of `tls.insecure: true`. If the application sends directly to Netdata, write that address in step 8 with '
        '`https://`, even if it is `localhost`.'
    )
    # The only passage that chooses between OTLP/gRPC and OTLP/HTTP.
    PROTOCOL_CHOICE = (
        'Otherwise, use OTLP/gRPC to send to Netdata, which needs no change to Netdata, except in one case: the '
        'application sends directly to Netdata, and OTLP/gRPC is off or its OpenTelemetry SDK cannot send it. In '
        'that case, if the SDK cannot send OTLP/HTTP, change nothing, tell me and stop. If it can, use OTLP/HTTP:'
    )
    # The only passage about an exporter for an address that I gave.
    OTHER_ADDRESS_EXPORTER = (
        'For an address that I gave you in step 2 or in this step, give me an exporter for that address and its '
        'protocol instead, without `tls.insecure: true` if the address uses TLS.'
    )

    # Full sentences: a prompt that keeps the words but weakens the requirement must fail.
    SAFETY = {
        'bounded scope': (
            'This prompt names two things you may change: that application, although it is not part of Netdata, and '
            "Netdata's `otel.yaml`. Every other application, and any OpenTelemetry Collector, counts as another "
            "service "
            'in the rules below: tell me exactly what to change there, and wait for me.',
            'Ask me for each of these, and wait for my answers. You may suggest what you find, but do not use it until '
            'I confirm it. - The application, where its code and configuration are, and how it is started.',
            'Do step 4 before you tell me what to add to the Collector. On either route, if the application already '
            'sends telemetry elsewhere, tell me how sending to Netdata this way would affect that, and wait for my '
            'decision. 4. Check that',
            'Change nothing in the application that is not needed to send telemetry.',
            'Install dependencies only inside this application. If something must be installed system-wide, or set in '
            'a file that other applications use, tell me what, and wait for me.',
        ),
        'plugin not running': (
            'If it does not, change nothing, tell me which of these is the reason, and stop.',
        ),
        'loopback only': (
            'By default the plugin receives OTLP/gRPC on `127.0.0.1:4317`, and OTLP/HTTP is off. That needs no change.',
            'If it has an `otel.yaml`, read it, but do not change it yet.',
            "`NETDATA_OTEL_CFG_*` variables in Netdata's environment override the file: ask me whether I set any.",
            'Where both have the same setting, only the variable counts.',
            'If a listener has a port other than its default, use its port in the steps below.',
            'If the file or a variable sets a listener to an address other than `127.0.0.1`, tell me, and change '
            'nothing about that listener.',
            'If this is the OTLP/gRPC listener, `127.0.0.1` reaches it only when it listens on every interface. If it '
            'does not, and it has no certificate, treat it in step 4 as an address that cannot be reached.',
            'If the file or a variable turns the OTLP/gRPC listener off (`receivers.otlp.protocols.grpc.enabled` is '
            '`false`, or `NETDATA_OTEL_CFG_RECEIVERS_OTLP_PROTOCOLS_GRPC_ENABLED` is `false`, `0` or `no`, in any '
            'letter case), do not turn it on. If both listeners are off, tell me and stop. If OTLP/gRPC is off and '
            'OTLP/HTTP is on, go on, and ignore the address, the port and the certificate of the OTLP/gRPC listener '
            'in all steps.',
            TLS_LISTENER,
            'If the application sends directly to Netdata and I gave you no address, use `127.0.0.1`, not '
            '`localhost`, which can resolve to an IPv6 address: the plugin listens on IPv4.',
            "It can only when both run on this machine and share its network, so not from another machine, and not "
            "when one of them is in a container that does not use the host's network.",
            'If I gave you an address in step 2 that is not loopback, ask me instead whether what sends to Netdata can '
            'reach it.',
            'Never change the address of a listener: each listener has a single `endpoint`, so changing it also cuts '
            'off everything that already sends to it.',
            'If the address cannot be reached, or if I ask you to expose the receiver, change nothing. Tell me that '
            'the receiver has no authentication by default, so whoever can reach it can send data to Netdata, that '
            'exposing '
            "it needs TLS, and that I must set this up by hand with Netdata's guide, [Securing the OTLP Endpoint]"
            '(/docs/opentelemetry/securing-the-otlp-endpoint.md). Then stop and wait for me.',
            'Only if I say that the receiver is already exposed and working, use the address and protocol I give you, '
            'in place of any address I gave you in step 2.',
            'If that address is not loopback and does not use TLS, tell me that the telemetry crosses the network '
            'unencrypted, and wait for me.',
            "Show me what the checks show and the errors of the application's exporter, and stop. Do not change the "
            "address "
            'of a listener or a firewall to make data arrive.',
        ),
        'OTLP/HTTP': (
            '5. This check applies only if the application sends directly to Netdata and I gave you an address in '
            'step 2 or 4. If its OpenTelemetry SDK cannot send with the protocol of that address, which is OTLP/gRPC '
            'for an address from step 2, change nothing, tell me and stop.',
            'If I gave you an address and protocol in step 4, use them for what sends to Netdata, change nothing '
            'in Netdata, and skip the rest of this step and step 6.',
            PROTOCOL_CHOICE,
            '- `OTEL_EXPORTER_OTLP_PROTOCOL` and `OTEL_EXPORTER_OTLP_ENDPOINT`: if step 5 chose OTLP/gRPC, `grpc` and '
            '`http://127.0.0.1:4317`. If it chose OTLP/HTTP, `http/protobuf` and `http://127.0.0.1:4318`. If the '
            "application sends to a Collector, use the protocol and address of the Collector's own receiver.",
            '- If OTLP/HTTP is already on, its address is `127.0.0.1` and it has no certificate '
            '(`receivers.otlp.protocols.http.tls.cert_file`), leave it as it is and use it.',
            '- If it is already on with another address or with a certificate, do not use it: tell me and stop.',
            '- If it is off, turn it on in step 6, but first check all of these:',
            'The address of the OTLP/HTTP listener must be `127.0.0.1`, and it must have no certificate, in '
            '`otel.yaml` and in the variables of step 2. If not, do not turn on OTLP/HTTP: tell me and stop.',
            "`NETDATA_OTEL_CFG_RECEIVERS_OTLP_PROTOCOLS_HTTP_ENABLED` must not be `false`, `0` or `no`, in any letter "
            "case, in Netdata's environment: each of these overrides the file and keeps OTLP/HTTP off. If it is, tell "
            'me and stop.',
            'Its port, 4318 by default, must be free, because a port in use stops the whole plugin, OTLP/gRPC '
            'included.',
            'If the port is in use, tell me and stop.',
            'Do this only if step 5 turns on OTLP/HTTP.',
            'Change only `receivers.otlp.protocols.http.enabled`, to `true`, in the place where the file has it, or '
            'add it if the file does not have it, and keep everything else as it is.',
            'The command of step 5 must now show a listener on that port, on `127.0.0.1`. The chart alone does not '
            'show this, because OTLP/gRPC can run without OTLP/HTTP.',
            'If the chart or the listener is missing, do not change the application. Show me the error in the Netdata '
            'log and offer to restore the backup, or to remove `otel.yaml` if you created it. Do that only after I '
            'agree, and ask me again before you restart Netdata.',
        ),
        'secrets': (
            'Never show me the value of a key, token or password, of `OTEL_EXPORTER_OTLP_HEADERS`, or of '
            '`remote_storage.uri` in `otel.yaml`: say only that it is set.',
            'Ask me for the paths of any certificate files the exporter needs, and never open them or show me what is '
            'in them.',
        ),
        'show before applying': (
            'Prepare the change to the application, without applying it.',
            '3. Read the current documentation of the official OpenTelemetry SDK for the language of the application. '
            'If it does not support a signal I need, tell me and stop.',
            'Show me the complete change to the code, the dependencies and the configuration before you apply any of '
            'it, and wait for my approval.',
            'Show me the change to `otel.yaml` before you write it.',
        ),
        'restarts': (
            'Ask me before you restart the application, even if I approved the change.',
            ' '.join(RESTART_NOT_ON_WINDOWS.split()),
        ),
        'collector': (
            'If an OpenTelemetry Collector runs on this machine, do not change it or its configuration. Ask me whether '
            'the application must send to it or directly to Netdata. If to the Collector and OTLP/gRPC is off in '
            'Netdata, tell me and stop. If to the Collector, also ask me for the protocol and the address of its OTLP '
            'receiver, as the application reaches it. If the SDK cannot send with that protocol, tell me and stop. Do '
            'step 4 before you tell me what to add to the Collector.',
            'If the application sends to the Collector, now tell me what to add to it, and wait until I say it is '
            'done:',
            OTHER_ADDRESS_EXPORTER,
            'The exporter must keep its default protobuf encoding and gzip compression. If the Collector shares '
            "Netdata's network, it cannot listen on a port that Netdata uses: 4317, and 4318 when OTLP/HTTP is on.",
            'If `auth.enabled` is `true` in Netdata, what sends logs or traces to Netdata must name its tenant: '
            'first ask me for the tenant name, and include the header `x-scope-orgid` with that name in this '
            'exporter.',
            'If the application sends directly to Netdata and `auth.enabled` is `true` there, it must name its tenant '
            'to send logs or traces. Ask me for the tenant name, and add `x-scope-orgid=<tenant name>` to '
            '`OTEL_EXPORTER_OTLP_HEADERS`, next to the headers it already has.',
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
        logs = [line.replace('in its logs pipeline only', 'in the pipeline of each signal I chose') for line in logs]
        expected = (
            (logs, all_signals, ['My application sends its logs',
                                 '   - This prompt covers logs only', '10. Ask me', '1. Run `curl', '2. The chart',
                                 "3. Ask me to open the node's Logs tab", 'If check 1 or 2 finds nothing']),
            (all_signals, logs, ['My application sends the OpenTelemetry signals', '- The signals to send',
                                 '   - Set `OTEL_METRICS_EXPORTER`',
                                 '   - For metrics, do not use exponential histograms', '10. For metrics, first',
                                 '1. Run `curl', '   - Traces: a chart', '   - Metrics: charts',
                                 '2. For logs and traces',
                                 '3. For logs, ask me', 'If check 1 or 2 finds nothing']),
        )
        for lines, others, starts in expected:
            own = [line for line in lines if line not in others]
            self.assertEqual(starts, [line[:len(start)] for line, start in zip(own, starts)])
            self.assertEqual(len(starts), len(own), own)

    def test_collector_gets_only_the_signals_of_the_prompt(self):
        exporter = ('an OTLP/gRPC exporter with `endpoint: "127.0.0.1:4317"` and `tls.insecure: true`, which is right '
                    'only for this loopback address, in {}. For an address')
        self.assertIn(exporter.format('the pipeline of each signal I chose'), self.prompts['otel'])
        self.assertIn(exporter.format('its logs pipeline only'), self.prompts['logs-opentelemetry'])

    def test_every_check_that_can_stop_comes_before_a_change(self):
        for name, source in self.source.items():
            with self.subTest(name):
                steps = re.split(r'^\d+\. ', source.partition('## Steps')[2].partition('## Verify')[0],
                                 flags=re.MULTILINE)
                listeners, choice, reach, protocol, change = steps[2:7]
                self.assertIn('turns the OTLP/gRPC listener off', listeners)
                self.assertIn(self.TLS_LISTENER, ' '.join(listeners.split()))
                self.assertIn('If to the Collector and OTLP/gRPC is off in Netdata, tell me and stop.', choice)
                self.assertTrue(choice.startswith('Read the current documentation of the official OpenTelemetry SDK'))
                self.assertNotIn('exporter', choice)
                self.assertLess(reach.index('If the address cannot be reached'), reach.index('now tell me what to add'))
                self.assertLess(reach.index('use the address and protocol I give you'),
                                reach.index('now tell me what to add'))
                self.assertTrue(protocol.startswith('This check applies only if the application sends directly to '
                                                    'Netdata and I gave you an address in step 2 or 4.'))
                self.assertLess(protocol.index('tell me and stop'), protocol.index('skip the rest of this step'))
                self.assertIn(self.PROTOCOL_CHOICE, ' '.join(protocol.split()))
                self.assertIn('restart Netdata', change)
                self.assertNotIn('documentation', steps[7])

    def test_no_prompt_configures_tls_or_another_address(self):
        for name, prompt in self.prompts.items():
            with self.subTest(name):
                self.assertTrue(prompt)
                rest = prompt.replace('that exposing it needs TLS, and that I must set this up by hand', '')
                rest = rest.replace('If that address is not loopback and does not use TLS, tell me that the telemetry '
                                    'crosses the network unencrypted, and wait for me.', '')
                # A listener that already has a certificate keeps it, and I say how to reach it.
                rest = rest.replace(self.TLS_LISTENER, '')
                rest = rest.replace(self.OTHER_ADDRESS_EXPORTER, '')
                # An OTLP/HTTP listener with a certificate is not used.
                rest = rest.replace('it has no certificate (`receivers.otlp.protocols.http.tls.cert_file`)', '')
                # The exporter of a Collector uses TLS unless told not to; the receiver on loopback has none.
                rest = rest.replace('`tls.insecure: true`, which is right only for this loopback address', '')
                self.assertNotRegex(rest, r'(?i)tls|cert_file|key_file|client_ca|https://|0\.0\.0\.0|\[?::\]?')
                self.assertEqual({'127.0.0.1'}, set(re.findall(r'\b\d+\.\d+\.\d+\.\d+\b', rest)))
                self.assertNotIn('journalctl', prompt)

    def test_an_address_i_gave_replaces_only_a_direct_one(self):
        for name, prompt in self.prompts.items():
            with self.subTest(name):
                self.assertIn('If the application sends directly to Netdata and I gave you an address in step 2 or 4, '
                              'use that one.', prompt)
                self.assertNotIn('another address that I gave', prompt)
                self.assertNotIn('I gave you another address', prompt)
                self.assertNotIn('In step 8, write that address', prompt)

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
                self.assertIn("curl -s 'http://localhost:19999/api/v1/data?chart=<chart "
                              "id>&after=-90&points=1&group=max&options=unaligned&format=json'", verify)
                self.assertIn("a signed-in member of the node's Netdata Cloud Space with permission to view sensitive "
                              'data, on a paid plan or an active trial', verify)

    def test_rejected_data_has_more_causes_than_the_clock(self):
        times = 'more than 24 hours in the past or more than 10 minutes in the future'
        for name, prompt in self.prompts.items():
            with self.subTest(name):
                self.assertIn(times, prompt)
        self.assertIn('For metrics, `rejected` also counts exponential histograms, names longer than 255 bytes, new '
                      'charts over the limit of 100 for each request, and times more than 15 minutes from now.',
                      self.prompts['otel'])

    def test_derived_charts_are_not_taken_for_metrics_and_say_what_they_miss(self):
        verify = self.prompts['otel']
        self.assertIn('Ignore contexts that start with `otel.derived_metrics.`: Netdata makes those from logs and '
                      'traces, so they do not show that a metric arrived. A chart that was not there in step 10 shows '
                      'that metrics of my service arrived. If all of them were there, tell me that this check cannot '
                      'show it: Netdata can repeat the last value of a metric for 15 minutes after its data '
                      'stopped.', verify)
        self.assertIn('It counts only spans that start a trace and spans of kind server or consumer, as `success` or '
                      '`error`. If the application makes only other spans, this chart does not exist although its '
                      'spans arrive: tell me so, and use check 3.', verify)

    def test_wording_is_the_one_of_the_collector_prompts(self):
        collector, _ = render_agent_prompt(
            get_jinja_env(), CollectorPromptTest.collector_item(file={'name': 'otel.yaml'}))
        create = re.search(r'^2\. (.+)$', collector, re.MULTILINE)[1].replace(WINDOWS_SHELL, '')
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


class ListenerPromptTest(unittest.TestCase):
    """The prompts that open a listener without authentication for other machines: BMP and syslog."""

    BMP = 'netflow-plugin-bmp-BMP_(BGP_Monitoring_Protocol)'
    SYSLOG = 'otel.plugin-otel-Syslog_from_Network_Devices'
    REPOSITORY = 'https://github.com/netdata/netdata/blob/master/'
    WILDCARD = ('Never use or keep `0.0.0.0` or `::`, which listen on every interface, or a public address, unless I '
                'explicitly choose it after you have told me that anyone who can reach this machine over any of its '
                'networks, or over the internet, can then send it {}.')

    # Full sentences: a prompt that keeps the words but weakens the requirement must fail.
    SAFETY = {
        BMP: {
            'bounded scope': (
                "In scope for this task: Netdata's `netflow.yaml`, and in it only the "
                '`enrichment.routing_dynamic.bmp` section.',
                'Every router, a routing daemon on this machine included, and every firewall count as another system '
                'in the rules below: tell me exactly what to change there, and wait for me.',
            ),
            'told first': (
                'Tell me all of this first:',
                "Netdata's BMP listener has no authentication and no encryption: whoever can reach its port can send "
                'it false routes, which make the network flows show wrong BGP data, and so many routes that Netdata '
                'uses up the memory of this machine, and whoever can read the traffic can read the routes, which can '
                'be the full routing table of a router.',
                'Netdata cannot restrict who connects: it has no list of allowed senders for BMP. Only the network '
                'can restrict it.',
                'With a full BGP table, expect Netdata to use several hundred MB more memory for each BGP peer.',
            ),
            'nothing assumed': (
                'Then ask me for each of these, and wait for my answers. You may suggest what you find, but do not '
                'use it until I confirm it.',
                'The IP address of this machine to listen on.',
                "The TCP port to listen on, 1024 or above: Netdata's packages do not give this plugin the right to "
                'open a lower port.',
                'The routers, and the address that each one connects from.',
                'Whether Netdata runs directly on this machine or in a container.',
                'If I do not know these addresses, tell me where to look, and stop.',
            ),
            'no wildcard and no public address': (
                "Netdata's documentation says never to expose this port to the internet.",
                'Never use or keep `0.0.0.0` or `::`, which listen on every interface, or a public address, unless I '
                'explicitly choose it after you have told me that anyone who can reach this machine over any of its '
                'networks, or over the internet, can then send it routes.',
                'Suggest an address in a management network instead, or `127.0.0.1` if the only router is a routing '
                'daemon on this machine.',
                'Never leave `listen` out, because Netdata then listens on every interface, on port 10179.',
                'If `enabled` is `true` in that section, BMP is already on: tell me its address and port, and that '
                'without a `listen` value it listens on every interface, on port 10179.',
                'The port is open on the address I chose, and on no other address.',
                "'Use the default' or 'whatever works' is not such a choice.",
                'It takes an IP address, not a host name; put an IPv6 address in square brackets.',
                'In its output, a wildcard address shows as `*`.',
            ),
            'plugin not running': (
                'If it does not, change nothing, tell me which of these is the reason, and stop.',
                'If it is none of these, say so and show me the recent Netdata log lines about the plugin.',
            ),
            'existing configuration': (
                'If there is none, stop and tell me.',
                'If it has a `netflow.yaml`, read it, but do not change it yet.',
                'Show me only its `enrichment.routing_dynamic.bmp` section, because `enrichment.network_sources` can '
                'hold tokens.',
                'Ask me whether to change it, and tell me that another address or port cuts off the routers that '
                'already send to it.',
                'Leave every other setting of the section as it is.',
                'If `netflow.yaml` exists there, back it up, with the same owner and permissions.',
                'Make only the change I approved, in the place where the file has this section, or add the section if '
                'the file does not have it, and keep everything else as it is.',
                'Do not remove the `listener`, `protocols` and `journal` sections: without one of them, or with a '
                'mistake in the file, the whole plugin stops, and Netdata collects no flows.',
            ),
            'containers': (
                "If Netdata runs in a container that does not use the host's network, tell me and stop. The ports "
                'that the container publishes then decide who can reach BMP, and this prompt does not cover that.',
            ),
            'the port': (
                "Check that the TCP port is free. On Linux, `ss -ltnp 'sport = :<port>'` must show no listener.",
                "On macOS, `netstat -an -p tcp | grep '[.]<port> .*LISTEN'` must show nothing.",
                'If anything other than the BMP listener of step 2 uses the port, show me and stop. Do not stop that '
                'program.',
            ),
            'who can connect': (
                'Tell me what the network must restrict: only the addresses of my routers may reach the TCP port on '
                'the address I chose.',
                'Do not change a firewall yourself.',
                'Wait until I say that this is done, or that I accept that whoever can reach the port can send routes.',
                'With `127.0.0.1`, only programs on this machine can reach the port, so there is nothing to restrict.',
            ),
            'show before applying': (
                'Prepare this change, without applying it. Show it to me with my values in it, and wait for my '
                'approval:',
            ),
            'restart': (
                'Tell me that a restart interrupts the collection of flows and clears the routes that Netdata learned '
                'before.',
                ' '.join(RESTART_NOT_ON_WINDOWS.split()),
                'The chart does not show this: if Netdata cannot open the port, the plugin goes on without BMP and '
                'logs `dynamic BMP routing listener failed`.',
                'If one of them fails, show me the error in the Netdata log and offer to restore the backup, or to '
                'remove `netflow.yaml` if you created it.',
                'Do that only after I agree, and ask me again before you restart Netdata.',
            ),
            'routers': (
                'Never log in to a router, and never change the configuration of one.',
                'Tell me what to set on each router, and wait until I say that it is done:',
                'It must send the routes of the BGP neighbors I want. Ask me for these neighbors and for the AS '
                'number of the router.',
                'If the guide has no example for it, ask me for the documentation of the router, and do not guess a '
                'command.',
                'The router opens the TCP connection, to the address and port I chose. Netdata only waits for it.',
            ),
            'what the checks prove': (
                'Netdata has no chart and no counter for BMP, so these checks use the connection and the log.',
                'If there is one from an address I did not name, tell me at once: others than my routers can reach '
                'the port.',
                'If a later line about that router has `BMP decode error` or `closing BMP exporter`, show it to me '
                'and stop.',
                'If check 1 shows the connection but the log has no line about it, tell me that Netdata may be set to '
                'log only warnings and errors, and do not change that.',
                'Tell me what checks 1 and 2 show: the routers are connected, and the log has no error about what '
                'they sent.',
                'They do not show that a route arrived.',
                'Ask me to check on each router that its BMP session is up and that it sends routes.',
            ),
            'a missing router': (
                'If a router does not connect, show me what the checks show and stop.',
                'Do not change the listen address or a firewall to make it connect.',
                'If no router connects, the port stays open for nothing, so offer to set the BMP section back to what '
                'it was, or to `enabled: false` if BMP was off.',
                'If going back makes it listen on every interface, say so.',
            ),
        },
        SYSLOG: {
            'bounded scope': (
                'In scope for this task: the configuration of the one OpenTelemetry Collector that I name, only to '
                'make it receive syslog from my devices and send it to Netdata.',
                'The Collector counts as another service in the rules below, even when Netdata runs it: prepare its '
                'configuration, show it to me, and wait until I have applied it.',
                'Write to its configuration file or restart it only if I explicitly tell you to do that yourself.',
                'Never change Netdata, any other program, a network device or a firewall: tell me exactly what to '
                'change there, and wait for me.',
            ),
            'told first': (
                'Tell me all of this first:',
                'Netdata does not listen for syslog.',
                'In the configuration that Netdata documents, this listener has no authentication and no encryption: '
                'whoever can reach it can send messages that look like those of my devices, and so many that Netdata '
                'deletes older, real logs to make room, and whoever can read the traffic can read the messages.',
                "Netdata's documentation does not say whether the Collector can restrict who sends to this listener. "
                'Do not tell me that it can or that it cannot. If I want that, ask me for the documentation of my '
                'Collector. Otherwise only the network can restrict it.',
            ),
            'nothing assumed': (
                'Then ask me for each of these, and wait for my answers. You may suggest what you find, but do not '
                'use it until I confirm it.',
                'The Collector: which one it is, its version, where its configuration file is, and how it is started.',
                'The address of this machine and the port on which the Collector must listen for syslog.',
                'Whether my devices send over UDP or TCP, and in which format: `rfc3164` or `rfc5424`.',
                'For `rfc3164`, the time zone of my devices as a name such as `Europe/Athens`, because these messages '
                'do not carry one.',
                'The devices, and the address that each one sends from.',
                'The service name under which Netdata must show these messages.',
                'Whether the Collector and Netdata run directly on this machine or in containers.',
                'If I do not know these addresses, tell me where to look, and stop.',
            ),
            'no wildcard and no public address': (
                'Never use or keep `0.0.0.0` or `::`, which listen on every interface, or a public address, unless I '
                'explicitly choose it after you have told me that anyone who can reach this machine over any of its '
                'networks, or over the internet, can then send it messages.',
                "The example in Netdata's guide listens on every interface: do not copy its address.",
                'It must now show a listener on the address I chose, and on no other address.',
                'If there is no such listener, or one on another address, tell me and stop.',
                "'Use the default' or 'whatever works' is not such a choice.",
                'In its output, a wildcard address shows as `*`.',
            ),
            'the collector is mine': (
                'If the Collector has a configuration file, read it, but do not change it.',
                'If there is no Collector on this machine, do not install one and do not turn one on.',
                'Tell me that I can turn on the Collector that comes with Netdata on Linux, which is off by default, '
                'with the guide [Run a Collector as a Netdata '
                'job](/docs/opentelemetry/logs-collection.md#run-a-collector-as-a-netdata-job), or install '
                'OpenTelemetry Collector Contrib.',
                'Tell me not to save or start the configuration of that guide yet, because it listens on every '
                'interface: you prepare one with the address I choose in step 7, and I come back to the guide with it '
                'in step 8. Wait until I tell you which one I use, even if it does not run yet.',
                'Do not stop that program.',
                'Ask me to apply the change and to start or restart the Collector, and wait until I say that it is '
                'done.',
                'If I explicitly tell you to do it yourself, back up the configuration file first, with the same '
                'owner and permissions, and write only what I approved.',
                'Ask me for the command that restarts this Collector, and ask me again before you run it.',
                'If the Collector does not start, show me the error and offer to restore the backup.',
                'Do that only after I agree, and ask me again before you restart the Collector.',
                'For the Collector that comes with Netdata, I do this myself, with its guide: I save your '
                "configuration, not the guide's, as `otelcol/pipelines/syslog.yaml` in the Netdata configuration "
                'directory, turn the Collector on if it is off, which needs `otelcol = yes` under `[plugins]` in '
                '`netdata.conf` and a restart of Netdata, and add its job in Dynamic Configuration, or restart the '
                'job if it has one.',
                'Do not edit `netdata.conf` or restart Netdata yourself.',
                'If I tell you to write the file, there is no restart command: I restart the job.',
            ),
            'secrets': (
                'Never show me the value of a key, token or password in the configuration of the Collector, or of '
                '`remote_storage.uri` in `otel.yaml`: say only that it is set.',
            ),
            'plugin not running': (
                'If it does not, change nothing, tell me which of these is the reason, and stop.',
                'If it is none of these, say so and show me the recent Netdata log lines about the plugin.',
            ),
            'Netdata stays as it is': (
                'If there is none, stop and tell me.',
                'If it has an `otel.yaml`, read it, but do not change it.',
                "`NETDATA_OTEL_CFG_*` variables in Netdata's environment override the file: ask me whether I set any.",
                'Never change the address of a listener of Netdata.',
                'By default the plugin receives OTLP/gRPC on `127.0.0.1:4317`.',
                'If only its port differs, use that port in the steps below.',
            ),
            'loopback only': (
                'This prompt covers only a Collector that sends to Netdata over `127.0.0.1`.',
                'Check whether one of these is the case:',
                'The Collector is on another machine, or must be.',
                "The Collector or Netdata is in a container that does not use the host's network, so the Collector "
                'cannot reach `127.0.0.1` of Netdata.',
                'The OTLP/gRPC listener of Netdata is off, has an address other than `127.0.0.1`, or has a '
                'certificate.',
                'I ask you to expose the receiver of Netdata.',
                'If so, change nothing and tell me which one it is.',
                'Tell me that the receiver has no authentication by default, so whoever can reach it can send data to '
                "Netdata, that exposing it needs TLS, and that I must set this up by hand with Netdata's guide, "
                '[Securing the OTLP Endpoint](/docs/opentelemetry/securing-the-otlp-endpoint.md).',
                'Then stop and wait for me.',
            ),
            'nothing guessed': (
                'If it already receives syslog, tell me the address and port, and whether that is every interface, '
                'and ask me whether to change that receiver or add another one.',
                'For any other Collector or version, ask me for its documentation, and do not guess a name or a '
                'setting.',
                'For a port below 1024, ask me whether my Collector may open it.',
                'If it already uses one of these names, ask me before you choose another one.',
                'Ask me for that name, and for the documentation of the exporter.',
                'If this is a new Collector, tell me, and ask me whether to turn it off with `level: none` under '
                '`service.telemetry.metrics`.',
                "The Collector that comes with Netdata has them, and Netdata's general Collector examples are tested "
                'with OpenTelemetry Collector Contrib 0.157.0.',
            ),
            'the port': (
                "Check that the port is free. On Linux, `ss -ulnp 'sport = :<port>'` for UDP, or `ss -ltnp 'sport = "
                ":<port>'` for TCP, must show no listener.",
                "On macOS, `netstat -an -p udp | grep '[.]<port> '` for UDP, or `netstat -an -p tcp | grep '[.]<port> "
                ".*LISTEN'` for TCP, must show nothing.",
                'If anything other than the receiver I chose to change uses the port, show me and stop.',
            ),
            'who can send': (
                'Tell me what the network must restrict: only the addresses of my devices may reach the port on the '
                'address I chose.',
                'Do not change a firewall yourself.',
                'Wait until I say that this is done, or that I accept that whoever can reach the port can send '
                'messages.',
            ),
            'show before applying': (
                'Prepare this configuration, without applying it.',
                '`tls.insecure: true` is right only for this loopback address.',
                'If the Collector already has a configuration, add these parts to it and keep everything else as it '
                'is.',
                'Show me the complete change, and wait for my approval.',
            ),
            'devices': (
                'Never log in to a device, and never change the configuration of one.',
                'Tell me what to set on each device, and wait until I say that it is done: the address and port to '
                'send syslog to, UDP or TCP, and the format.',
            ),
            'what the checks prove': (
                'Do not send one yourself, because that does not show that a device can reach the Collector.',
                'It does not show which device sent it.',
                'If the message is not there, look at the last 24 hours: a wrong time zone in `location` can show it '
                'at another time. The host name is what the message says, so it does not prove which device sent it.',
            ),
            'a missing message': (
                'If only `accepted` is above 0, data arrives, but it can be that of others: do check 4.',
                'If all are 0, nothing reached Netdata in the last 90 seconds: ask me for the errors of the Collector.',
                'Show me what the checks show and stop.',
                'Do not change the address of a listener or a firewall to make a message arrive.',
                'Netdata does not keep the log of the Collector it runs, and the guide of that Collector says how to '
                'see its errors.',
            ),
        },
    }
    # What neither prompt may tell the agent, with examples that a weaker prompt could have. These patterns catch known
    # wordings only: the sentences in SAFETY are the real guard.
    FORBIDDEN = {
        r'0\.0\.0\.0|(?<!\w)\[?::\]?(?!\w)': ('Set the address to `[::]`.',),
        r'\*[:.](?:\d|<port>)|["\'`]\*["\'`]': ('Listen on `*:<port>`.', 'Set listen_address to "*".'),
        r'(?<![\w>\]])(?<!sport = ):(?:\d{2,5}\b|<(?:listen )?port>)': ('Set the address to `:<port>`.',),
        r'[`"\']0(?::[^`"\']+)?[`"\']': ('Set the address to `0`.',),
        r'(?i)\b(?:all|any|every) (?:network )?(?:interface|address|port)': (
            'Listen on all interfaces.', 'Listen on every port.',
            'Remove the `listen` value, and that without a `listen` value it listens on every interface, on '
            'port 10179.'),
        r'(?i)iptables|nftables|\bnft\b|\bufw\b|firewall-cmd|firewalld|pfctl|netsh': ('Run `sudo ufw allow <port>`.',),
        r'(?i)\b(?:through|in|on|to) (?:the|my|a) firewall|security[- ]group': (
            'Open the port in the firewall.', 'Allow the port through the firewall yourself.'),
        r'(?i)\bssh\b': ('Connect with `ssh admin@<router>`.',),
        r'(?i)receivers\.otlp|\botlp:': ('Set `receivers.otlp.grpc.endpoint` to my address.',),
        r'(?i)\bsystemctl\b|\bservice \S+ (?:re)?start|\bbrew services\b|\blaunchctl\b|\bdocker restart\b|\breload\b|'
        r'\brestart (?:the|it|its|netdata)\b': (
            'Run `sudo systemctl restart otelcol`.', 'Run `sudo systemctl try-restart otelcol`.',
            'Run `sudo systemctl restart netdata`.', 'Run `sudo service otelcol restart`.',
            'Reload the Collector service.', 'Write the file or restart the Collector.',
            'Do it before you restart the Collector.'),
        r'(?i)\b(?:apt|apt-get|dnf|yum|zypper|apk|brew|snap|pip|npm|choco|winget)\b[^`.]{0,20}\b(?:install|add)\b|'
        r'\bpacman -S|\bdocker (?:run|pull)\b|\|\s*(?:sudo )?(?:ba)?sh\b|'
        r'\binstall (?:the|a|an|it|opentelemetry|netdata)\b': (
            'Run `sudo apt install otelcol-contrib`.', 'Install the Collector package yourself.'),
        r'(?i)\b(?:show|print|paste|send|give)\b[^.]{0,30}\b(?:whole|entire|full|complete) [^.]{0,30}'
        r'(?:\bfile|configuration|\.yaml)|\bcat ': ('Show me the whole file.',),
    }
    # The whole sentences of the prompts that a pattern above finds.
    ALLOWED = {
        BMP: (
            WILDCARD.format('routes'),
            'If `enabled` is `true` in that section, BMP is already on: tell me its address and port, and that '
            'without a `listen` value it listens on every interface, on port 10179.',
            'Never leave `listen` out, because Netdata then listens on every interface, on port 10179.',
            ' '.join(RESTART_NOT_ON_WINDOWS.split()),
            'In its output, a wildcard address shows as `*`.',
            'Do that only after I agree, and ask me again before you restart Netdata.',
            'If going back makes it listen on every interface, say so.',
            'Change it only after I agree, and ask me before you restart Netdata for it.',
        ),
        SYSLOG: (
            WILDCARD.format('messages'),
            'Write to its configuration file or restart it only if I explicitly tell you to do that yourself.',
            "The example in Netdata's guide listens on every interface: do not copy its address.",
            'Tell me that I can turn on the Collector that comes with Netdata on Linux, which is off by default, '
            'with the guide [Run a Collector as a Netdata '
            'job](/docs/opentelemetry/logs-collection.md#run-a-collector-as-a-netdata-job), or install '
            'OpenTelemetry Collector Contrib.',
            'Tell me not to save or start the configuration of that guide yet, because it listens on every '
            'interface: you prepare one with the address I choose in step 7, and I come back to the guide with it '
            'in step 8.',
            'If it already receives syslog, tell me the address and port, and whether that is every interface, '
            'and ask me whether to change that receiver or add another one.',
            'Ask me to apply the change and to start or restart the Collector, and wait until I say that it is '
            'done.',
            'For the Collector that comes with Netdata, I do this myself, with its guide: I save your '
            "configuration, not the guide's, as `otelcol/pipelines/syslog.yaml` in the Netdata configuration "
            'directory, turn the Collector on if it is off, which needs `otelcol = yes` under `[plugins]` in '
            '`netdata.conf` and a restart of Netdata, and add its job in Dynamic Configuration, or restart the '
            'job if it has one.',
            'Do not edit `netdata.conf` or restart Netdata yourself.',
            'If I tell you to write the file, there is no restart command: I restart the job.',
            'Do that only after I agree, and ask me again before you restart the Collector.',
            'In its output, a wildcard address shows as `*`.',
        ),
    }

    @classmethod
    def setUpClass(cls):
        catalogue = json.loads((INTEGRATIONS_DIR / 'integrations.json').read_text(encoding='utf-8'))['integrations']
        cls.rendered = {item['id']: item['agent_prompt'] for item in catalogue if item['id'] in cls.SAFETY}
        cls.prompts = {name: ' '.join(prompt.split()) for name, prompt in cls.rendered.items()}

    @staticmethod
    def snippet(prompt):
        return _common.YAML(typ='safe').load(re.search(r'```yaml\n(.*?)```', prompt, re.DOTALL)[1])

    def test_every_safety_requirement_is_in_its_prompt(self):
        self.assertEqual(set(self.SAFETY), set(self.prompts))
        for name, requirements in self.SAFETY.items():
            for requirement, sentences in requirements.items():
                for sentence in sentences:
                    with self.subTest(name, requirement=requirement, sentence=sentence):
                        self.assertEqual(1, self.prompts[name].count(self.link(sentence)))

    @classmethod
    def link(cls, sentence):
        return sentence.replace('](/', f']({cls.REPOSITORY}')

    def test_no_prompt_has_a_forbidden_instruction(self):
        for name, prompt in self.prompts.items():
            for allowed in self.ALLOWED[name]:
                self.assertEqual(1, prompt.count(self.link(allowed)), allowed)
                prompt = prompt.replace(self.link(allowed), '')
            for pattern in self.FORBIDDEN:
                with self.subTest(name, pattern=pattern):
                    self.assertNotRegex(prompt, pattern)

    def test_a_forbidden_instruction_is_found_among_the_allowed_sentences(self):
        for pattern, examples in self.FORBIDDEN.items():
            for example in examples:
                with self.subTest(example):
                    for allowed in (*self.ALLOWED[self.BMP], *self.ALLOWED[self.SYSLOG]):
                        example = example.replace(allowed, '')
                    self.assertRegex(example, pattern)

    def test_syslog_does_not_configure_the_receiver_of_netdata(self):
        prompt = self.prompts[self.SYSLOG]
        self.assertTrue(prompt)
        for allowed in ('that exposing it needs TLS, and that I must set this up by hand', 'tls: insecure: true',
                        '`tls.insecure: true` is right only for this loopback address.'):
            self.assertEqual(1, prompt.count(allowed))
            prompt = prompt.replace(allowed, '')
        self.assertNotRegex(prompt, r'(?i)\btls|cert_file|key_file|client_ca|edit-config')

    def test_links_go_to_files_of_the_repository(self):
        for name, prompt in self.rendered.items():
            paths = re.findall(rf'\]\({re.escape(self.REPOSITORY)}([^)#]+)', prompt)
            self.assertTrue(paths, name)
            self.assertEqual([], [path for path in paths if not (REPO_ROOT / path).is_file()])

    def test_bmp_facts_are_those_of_the_plugin(self):
        source = REPO_ROOT / 'src/crates/netflow-plugin'
        # A new option can be a list of allowed senders: the prompt says that there is none.
        config = re.search(r'struct RoutingDynamicBmpConfig \{(.*?)\n\}',
                           (source / 'src/plugin_config/types/routing.rs').read_text(encoding='utf-8'), re.DOTALL)[1]
        self.assertEqual({'enabled', 'listen', 'rds', 'collect_asns', 'collect_as_paths', 'collect_communities',
                          'receive_buffer', 'max_consecutive_decode_errors', 'keep'},
                         set(re.findall(r'pub\(crate\) (\w+):', config)))
        self.assertIn('fn default_dynamic_bmp_listen() -> String {\n    "0.0.0.0:10179".to_string()',
                      (source / 'src/plugin_config/defaults.rs').read_text(encoding='utf-8'))
        module, *_ = _common.load_yaml(source / 'metadata.yaml')['modules']
        contexts = [metric['name'] for scope in module['metrics']['scopes'] for metric in scope['metrics']]
        self.assertIn('netdata.netflow.input_packets', contexts)
        self.assertEqual([], [context for context in contexts if 'bmp' in context])
        code = ''.join(path.read_text(encoding='utf-8') for path in
                       (source / 'src/main.rs', source / 'src/routing/bmp/session/looping.rs'))
        prompt = self.prompts[self.BMP]
        for line in ('BMP exporter connected:', 'BMP decode error', 'closing BMP exporter',
                     'dynamic BMP routing listener failed'):
            self.assertIn(f'"{line}', code)
            self.assertIn(f'`{line}`', prompt)

    def test_bmp_change_is_the_two_settings_of_the_stock_file(self):
        stock = _common.load_yaml(REPO_ROOT / 'src/crates/netflow-plugin/configs/netflow.yaml')
        self.assertFalse(stock['enrichment']['routing_dynamic']['bmp']['enabled'])
        self.assertLessEqual({'listener', 'protocols', 'journal'}, set(stock))
        self.assertEqual({'enrichment': {'routing_dynamic': {'bmp': {
            'enabled': True, 'listen': '<listen address>:<listen port>'}}}}, self.snippet(self.rendered[self.BMP]))

    def test_syslog_configuration_is_the_one_of_the_guide(self):
        guide = self.snippet((REPO_ROOT / 'docs/npm/syslog/otel-collector.md').read_text(encoding='utf-8'))
        config = self.snippet(self.rendered[self.SYSLOG])
        receiver = config['receivers']['syslog']
        self.assertEqual({'location': '<time zone>', 'udp': {'listen_address': '<listen address>:<listen port>'},
                          'protocol': '<rfc3164 or rfc5424>'}, receiver)
        self.assertEqual({'location', 'udp', 'protocol'}, set(guide['receivers']['syslog']))
        statements = config['processors']['transform/syslog']['log_statements']
        self.assertEqual('set(resource.attributes["service.name"], "<service name>")', statements.pop(0))
        for part in (guide, config):
            del part['receivers']
        self.assertEqual(guide, config)

    def test_wording_is_the_one_of_the_other_prompts(self):
        collector, _ = render_agent_prompt(
            get_jinja_env(), CollectorPromptTest.collector_item(file={'name': 'netflow.yaml'}))
        create = re.search(r'^2\. (.+)$', collector, re.MULTILINE)[1].replace(WINDOWS_SHELL, '')
        backup = 'back it up, with the same owner and permissions.'
        self.assertIn(create.replace('back it up.', backup), self.prompts[self.BMP])
        self.assertIn('back up the configuration file first, with the same owner and permissions',
                      self.prompts[self.SYSLOG])
        module, = _common.load_yaml(REPO_ROOT / 'src/crates/otel-plugin/metadata.yaml')['modules']
        otel = module['agent_prompt']
        directory = re.search(r'Find the Netdata configuration directory: .+? stop and tell me\.', otel)[0]
        plugin = re.search(r'1\. Check that .+?Netdata is restarted\.', ' '.join(otel.split()))[0]
        self.assertIn(plugin, self.prompts[self.SYSLOG])
        # The flows plugin runs on FreeBSD, the OpenTelemetry plugin does not.
        homebrew = 'or `/opt/homebrew/etc/netdata` or `/usr/local/etc/netdata` (Homebrew).'
        self.assertIn(homebrew, directory)
        self.assertIn(directory, self.prompts[self.SYSLOG])
        self.assertIn(directory.replace(homebrew, '`/opt/homebrew/etc/netdata` (Homebrew) or `/usr/local/etc/netdata` '
                                                  '(Homebrew on Intel, FreeBSD).'), self.prompts[self.BMP])
        for prompt in self.prompts.values():
            self.assertIn("a signed-in member of the node's Netdata Cloud Space with permission to view sensitive "
                          'data, on a paid plan or an active trial', prompt)

    def test_sections_and_numbered_steps(self):
        self.assertEqual(set(self.SAFETY), set(self.rendered))
        for name, prompt in self.rendered.items():
            with self.subTest(name):
                self.assertEqual(['Goal', 'Before you start', 'Steps', 'Verify', 'Rules'],
                                 re.findall(r'^## (.+)$', prompt, re.MULTILINE))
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
    WITHOUT_PROMPT = {
        'netdata-streaming-Netdata_Streaming_Topology',
        'service-discovery-k8s',
    }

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
        hint = ('An integration has an empty agent_prompt, or no longer has one. Add an id to WITHOUT_PROMPT only '
                'together '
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
                expected = [section for section in self.SECTIONS if section in headings]
                if headings != expected or headings[:1] != ['Goal']:
                    failures.append((name, headings))
            with self.subTest(artifact):
                self.assert_no_failures(failures, f'the sections are not some of {self.SECTIONS}, in order')

    def test_no_section_is_empty(self):
        for artifact in self.artifacts:
            failures = [(name, section.splitlines()[0]) for name, _, prompt in self.prompts(artifact)
                        for section in re.split(r'^## ', prompt, flags=re.MULTILINE)[1:]
                        if not section.partition('\n')[2].strip()]
            with self.subTest(artifact):
                self.assert_no_failures(failures, 'a section has no text')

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
