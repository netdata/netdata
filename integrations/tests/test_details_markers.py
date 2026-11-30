#!/usr/bin/env python3
"""Collapsible blocks: raw ``<details>`` in metadata field text becomes the dashboard's Markdoc ``details`` marker in
the rich variant (``integrations.js``), and the page generator turns markers back into HTML for Learn."""

import contextlib
import copy
import io
import sys
import unittest
from pathlib import Path
from unittest import mock

INTEGRATIONS_DIR = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(INTEGRATIONS_DIR))

import _common  # noqa: E402
from details_markers import escape_attribute, html_to_markers, markers_to_html  # noqa: E402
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


class MarkersToHtmlTest(unittest.TestCase):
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
                self.assertEqual(expected, markers_to_html(source))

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
                self.assertEqual(learn_ingest(source), learn_ingest(markers_to_html(converted)))

    def test_escape_attribute_round_trips(self):
        for value in ['plain', 'a "quoted" word', 'back\\slash', '\\"', '']:
            with self.subTest(value):
                marker = f'{{% details summary="{escape_attribute(value)}" %}}'
                self.assertEqual(f'<details><summary>{value}</summary>\n', markers_to_html(marker))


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
        self.assertIn(f'<details open><summary>{title}</summary>', markers_to_html(rendered))


if __name__ == '__main__':
    unittest.main()
