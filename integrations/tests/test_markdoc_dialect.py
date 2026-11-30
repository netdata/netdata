#!/usr/bin/env python3
"""The rich variant (``integrations.js``) speaks Markdoc for the dashboard, and the page generator turns its forms back
into the HTML the Learn pages use: collapsible blocks, anchored option headings and profile-table code cells."""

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
import gen_integrations  # noqa: E402
from markdoc_dialect import (  # noqa: E402
    PROFILE_TABLE_HEADER,
    escape_attribute,
    html_to_markers,
    markdoc_to_page,
    table_code_cell,
)
from gen_integrations import get_jinja_env, render_sections  # noqa: E402


def learn_ingest(page):
    """The `<details>` rewrite Learn's ingest applies before the MDX build (netdata/learn ingest/ingest.py)."""
    return (page.replace('<details><summary>', '<details>\n<summary>')
            .replace('<details open><summary>', '<details open>\n<summary>'))


class HtmlToMarkersTest(unittest.TestCase):
    def test_conversions(self):
        cases = {
            'summary on the next line, blank line absorbed': (
                'Intro.\n\n<details>\n<summary>More</summary>\n\nBody.\n\n</details>\n\nAfter.',
                'Intro.\n\n{% details summary="More" %}\nBody.\n\n{% /details %}\nAfter.',
            ),
            'summary on the same line, open': (
                '<details open><summary>Format</summary>\n\nBody.\n\n</details>\n',
                '{% details open=true summary="Format" %}\nBody.\n\n{% /details %}',
            ),
            'content right after the summary keeps the marker on its own line': (
                '<details>\n<summary>Statuses</summary>\nText:\n\n| a |\n|---|\n\n</details>',
                '{% details summary="Statuses" %}\nText:\n\n| a |\n|---|\n\n{% /details %}',
            ),
            'indented inside a list item': (
                '- Item:\n\n  <details>\n    <summary>Cert</summary>\n\n    ```text\n    X\n    ```\n\n'
                '  </details>\n\n- Next',
                '- Item:\n\n  {% details summary="Cert" %}\n    ```text\n    X\n    ```\n\n  {% /details %}\n- Next',
            ),
            'nested blocks': (
                '<details>\n<summary>Outer</summary>\n\n<details>\n<summary>Inner</summary>\n\nX\n\n</details>\n\n'
                '</details>',
                '{% details summary="Outer" %}\n{% details summary="Inner" %}\nX\n\n{% /details %}\n{% /details %}',
            ),
            'summary whitespace collapsed, quotes and backslashes escaped': (
                '<details>\n<summary>  Say "hi" to C:\\dir  </summary>\nX\n</details>',
                '{% details summary="Say \\"hi\\" to C:\\\\dir" %}\nX\n{% /details %}',
            ),
            'fenced code and code spans are left alone': (
                'Use `<details>` like this:\n\n```html\n<details>\n<summary>S</summary>\n</details>\n```',
                'Use `<details>` like this:\n\n```html\n<details>\n<summary>S</summary>\n</details>\n```',
            ),
            'a fence closes only on its own character and at least its length': (
                '````md\n```\n<details>\n<summary>S</summary>\n```\n````\n~~~\n```\n</details>\n~~~',
                '````md\n```\n<details>\n<summary>S</summary>\n```\n````\n~~~\n```\n</details>\n~~~',
            ),
            'a line starting with inline triple backticks opens no fence': (
                '```x``` is inline code.\n\n<details>\n<summary>S</summary>\nX\n</details>',
                '```x``` is inline code.\n\n{% details summary="S" %}\nX\n{% /details %}',
            ),
            'template markers and plain text pass through': (
                '{% details open=true summary="Config options" %}\n| a |\n{% /details %}\n',
                '{% details open=true summary="Config options" %}\n| a |\n{% /details %}\n',
            ),
        }
        for name, (source, expected) in cases.items():
            with self.subTest(name):
                self.assertEqual((expected, []), html_to_markers(source))

    def test_unsupported_markup_is_reported_and_left_unchanged(self):
        cases = {
            'HTML in the summary': '<details><summary><strong>S</strong></summary>\nX\n</details>',
            'code span in the summary': '<details><summary>The `x.conf` file</summary>\nX\n</details>',
            'bold in the summary': '<details><summary>**S**</summary>\nX\n</details>',
            'link in the summary': '<details><summary>[S](https://example.com)</summary>\nX\n</details>',
            'entity in the summary': '<details><summary>Q&amp;A</summary>\nX\n</details>',
            'closing tag indented unlike its opener': (
                '- Item\n\n  <details>\n  <summary>S</summary>\n\n  X\n\n</details>'
            ),
            'empty summary': '<details>\n<summary></summary>\nX\n</details>',
            'no summary': '<details>\nX\n</details>',
            'summary followed by text on its line': '<details><summary>S</summary> X\n</details>',
            'details after text on a line': 'Text <details><summary>S</summary>\nX\n</details>',
            'closing tag after text on a line': '<details>\n<summary>S</summary>\nX</details>',
            'unclosed block': '<details>\n<summary>S</summary>\nX',
            'closing tag without a block': 'X\n</details>',
            'stray summary': '<summary>S</summary>',
        }
        for name, source in cases.items():
            with self.subTest(name):
                text, problems = html_to_markers(source)
                self.assertEqual(source, text)
                self.assertTrue(problems)


class DetailsMarkersToPageTest(unittest.TestCase):
    def test_conversions(self):
        cases = {
            'template folding stays on one line': (
                '{% details open=true summary="Config options" %}\n| a |\n{% /details %}\n',
                '<details open><summary>Config options</summary>\n\n| a |\n</details>\n\n',
            ),
            'escaped summary': (
                '{% details summary="Say \\"hi\\" to C:\\\\dir" %}\nX\n{% /details %}',
                '<details><summary>Say "hi" to C:\\dir</summary>\n\nX\n</details>\n',
            ),
            'indented marker keeps <summary> indented on its own line': (
                '  {% details summary="Cert" %}\n    X\n  {% /details %}',
                '  <details>\n  <summary>Cert</summary>\n\n    X\n  </details>\n',
            ),
        }
        for name, (source, expected) in cases.items():
            with self.subTest(name):
                self.assertEqual(expected, markdoc_to_page(source))

    def test_round_trip_reproduces_field_text_on_learn(self):
        cases = {
            'blank lines around the content': '<details>\n<summary>More</summary>\n\nBody.\n\n</details>\n\nAfter.',
            'open, summary on the same line': '<details open><summary>Format</summary>\n\nBody.\n\n</details>\n',
            'nested': (
                '<details>\n<summary>A</summary>\n\n<details>\n<summary>B</summary>\n\nX\n\n</details>\n\n'
                '</details>\n'
            ),
        }
        for name, source in cases.items():
            with self.subTest(name):
                converted, problems = html_to_markers(source)
                self.assertEqual([], problems)
                self.assertEqual(learn_ingest(source), learn_ingest(markdoc_to_page(converted)))

    def test_escape_attribute_round_trips(self):
        for value in ['plain', 'a "quoted" word', 'back\\slash', '\\"', '']:
            with self.subTest(value):
                marker = f'{{% details summary="{escape_attribute(value)}" %}}'
                self.assertEqual(f'<details><summary>{value}</summary>\n', markdoc_to_page(marker))


class HeadingIdToPageTest(unittest.TestCase):
    def test_conversions(self):
        cases = {
            'id annotation becomes an anchor line before the heading': (
                'Intro.\n\n##### update_every {% #option-update-every %}\n\nText.',
                'Intro.\n\n<a id="option-update-every"></a>\n##### update_every\n\nText.',
            ),
            'only the separating space goes, trailing heading text stays': (
                '##### SEND_SYSLOG  {% #option-send-syslog %}\n',
                '<a id="option-send-syslog"></a>\n##### SEND_SYSLOG \n',
            ),
            'indented heading keeps its indentation': (
                '  ### Name {% #id-1 %}\n',
                '  <a id="id-1"></a>\n  ### Name\n',
            ),
            'annotation outside a heading is left alone': (
                'Use {% #option-x %} here.',
                'Use {% #option-x %} here.',
            ),
            'heading with another annotation is left alone': (
                '##### plain {% .wide %}',
                '##### plain {% .wide %}',
            ),
        }
        for name, (source, expected) in cases.items():
            with self.subTest(name):
                self.assertEqual(expected, markdoc_to_page(source))

    def test_setup_templates_annotate_headings_in_the_rich_variant_only(self):
        entries = {
            'setup-generic.md': _common.load_collectors(
                [('netdata/netdata', REPO_ROOT / 'src/go/plugin/go.d/collector/ceph/metadata.yaml', False)]),
            'setup-secretstore.md': [item for item in gen_integrations.load_secretstores()
                                     if item['_src_path'].parent.name == 'vault'],
            'setup-service_discovery.md': [item for item in gen_integrations.load_service_discoveries()
                                           if item['_src_path'].parent.name == 'k8ssd'],
        }
        for template_name, items in entries.items():
            with self.subTest(template_name):
                self.assertEqual(1, len(items))
                entry = copy.deepcopy(items[0])
                # Folding markers are rich-only; without them the two variants differ only in their anchors.
                configuration = entry['setup']['configuration']
                configuration['options']['folding'] = {'enabled': False}
                for example in configuration['examples']['list']:
                    example['folding'] = {'enabled': False}
                template = get_jinja_env().get_template(template_name)
                rich = template.render(entry=entry, clean=False)
                clean = template.render(entry=entry, clean=True)

                self.assertNotIn('<a id=', rich)
                self.assertIn('{% #option-', rich)
                self.assertIn('<a id="option-', clean)
                self.assertEqual(clean, markdoc_to_page(rich))


class TableCodeCellTest(unittest.TestCase):
    # value: (rich Markdoc code span, clean HTML)
    CASES = {
        'plain': ('ceph_osd_up', '`ceph_osd_up`', '<code>ceph_osd_up</code>'),
        'braces and quotes': ('m{a="b"}', '`m{a="b"}`', '<code>m&#123;a="b"&#125;</code>'),
        'pipe': ('a|b', '`a\\|b`', '<code>a\\|b</code>'),
        'backslash before a pipe': ('ok\\|error', '`ok\\\\|error`', '<code>ok&#92;\\|error</code>'),
        'backtick inside': ('a`b', '``a`b``', '<code>a`b</code>'),
        'backtick at an end': ('`a', '`` `a ``', '<code>`a</code>'),
        'spaces at both ends': (' a ', '`  a  `', '<code> a </code>'),
        'only spaces': ('  ', '`  `', '<code>  </code>'),
        'markup characters': ('<b>&amp;', '`<b>&amp;`', '<code>&lt;b&gt;&amp;amp;</code>'),
        'empty': ('', '', '<code></code>'),
    }

    @staticmethod
    def profile_table(cell):
        return (f'{PROFILE_TABLE_HEADER}\n|:--|:--|:--|:--|:--|\n'
                f'| {cell} | Chart | {cell} | {cell} | Scope |\n')

    def test_encodings(self):
        for name, (value, rich, clean) in self.CASES.items():
            with self.subTest(name):
                self.assertEqual((rich, clean), (table_code_cell(value, False), table_code_cell(value, True)))

    def test_profile_table_cells_convert_to_the_clean_form(self):
        for name, (_, rich, clean) in self.CASES.items():
            with self.subTest(name):
                self.assertEqual(self.profile_table(clean), markdoc_to_page(self.profile_table(rich)))

    def test_only_profile_table_rows_convert(self):
        row = '| `m` | Chart | `d` | `u` | Scope |'
        profile = f'{PROFILE_TABLE_HEADER}\n|:--|:--|:--|:--|:--|\n'
        cases = {
            'another table': f'| A | B | C | D | E |\n|:--|:--|:--|:--|:--|\n{row}',
            'after the profile table ends': f'{profile}\n{row}',
            'a row with another cell count': f'{profile}| `m` | Chart | `d` | `u` |',
            'a code column that is not a code span': f'{profile}| m | Chart | `d` | `u` | S |',
        }
        for name, text in cases.items():
            with self.subTest(name):
                self.assertEqual(text, markdoc_to_page(text))


class RenderSectionsTest(unittest.TestCase):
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
    def logs_item(description):
        return {
            'integration_type': 'logs',
            '_src_path': Path('integrations/logs/metadata.yaml'),
            'meta': {'name': 'Example'},
            'overview': {
                'description': description,
                'visualization': {'description': ''},
                'key_features': {'description': ''},
            },
        }

    def test_rich_variant_gets_markers_clean_variant_keeps_html(self):
        description = '<details>\n<summary>More</summary>\n\nBody.\n\n</details>'
        item = self.logs_item(description)
        clean_item = copy.deepcopy(item)

        render_sections(item, clean_item, ['overview', 'setup'], item['meta'])

        self.assertIn('{% details summary="More" %}\nBody.\n\n{% /details %}', item['overview'])
        self.assertNotIn('<details>', item['overview'])
        self.assertIn(description, clean_item['overview'])
        self.assertEqual(('', ''), (item['setup'], clean_item['setup']))
        self.assertEqual([], _common.WARNINGS[self.warnings_before:])

    def test_unsupported_markup_warns_with_the_source_file(self):
        description = '<details><summary><b>More</b></summary>\nBody.\n</details>'
        item = self.logs_item(description)
        clean_item = copy.deepcopy(item)

        with contextlib.redirect_stdout(io.StringIO()):
            render_sections(item, clean_item, ['overview'], item['meta'])

        self.assertIn(description, item['overview'])
        warnings = _common.WARNINGS[self.warnings_before:]
        self.assertEqual(1, len(warnings))
        self.assertEqual('integrations/logs/metadata.yaml', warnings[0][0])
        self.assertIn('overview section: <summary> must hold non-empty plain text', warnings[0][1])

    def test_template_folding_titles_are_escaped(self):
        title = 'Say "hi" to C:\\dir'
        entry = {'metrics': {
            'folding': {'enabled': True, 'title': title},
            'description': '',
            'availability': [],
            'scopes': [{'name': 'global', 'description': '', 'labels': [], 'metrics': []}],
        }}

        rendered = get_jinja_env().get_template('metrics.md').render(entry=entry, clean=False)

        self.assertIn('{% details open=true summary="Say \\"hi\\" to C:\\\\dir" %}', rendered)
        self.assertIn(f'<details open><summary>{title}</summary>', markdoc_to_page(rendered))


if __name__ == '__main__':
    unittest.main()
