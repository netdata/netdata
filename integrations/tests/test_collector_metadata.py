#!/usr/bin/env python3
"""Mechanically checkable content rules for collector metadata.yaml.

The rules themselves live in `.agents/skills/collectors-metadata-yaml/`. Only what a script can decide without
judgment is checked here: claims the page makes by omission, and Markdown that breaks the Learn build.
"""

import re
import string
import sys
import unittest
from pathlib import Path

from markdown_it import MarkdownIt

INTEGRATIONS_DIR = Path(__file__).resolve().parents[1]
REPO_ROOT = INTEGRATIONS_DIR.parent
sys.path.insert(0, str(INTEGRATIONS_DIR))

import _common  # noqa: E402
import gen_integrations  # noqa: E402

GO_D_COLLECTORS = REPO_ROOT / 'src' / 'go' / 'plugin' / 'go.d' / 'collector'
SD_RULES_DIR = REPO_ROOT / 'src' / 'go' / 'plugin' / 'go.d' / 'config' / 'go.d' / 'sd'

# Service-discovery rule ids that create no collector job (filters and pass-through rules).
SD_NON_COLLECTOR_RULE_IDS = frozenset({'skip', 'passthrough'})

# Collectors named by a service-discovery rule that ship no metadata.yaml, so they have no integration page at all.
# Remove an entry when the collector gains its metadata; the test fails if a listed collector no longer needs it.
SD_COLLECTORS_WITHOUT_METADATA = frozenset({'bind'})

# Collectors covered by a service-discovery rule whose `auto_detection` field is still empty. Their pages render the
# placeholder "This integration doesn't support auto-detection.", which is false for them. Filling the field is fleet
# work tracked separately; remove a module here when its field is written. The test fails if a listed module no longer
# needs the exemption, so the list can only shrink.
SD_AUTO_DETECTION_BACKLOG = frozenset({
    'coredns', 'couchbase', 'couchdb', 'dnsdist', 'dnsmasq', 'fluentd', 'hdfs', 'k8s_kubelet', 'k8s_kubeproxy',
    'logstash', 'openvpn', 'pika', 'powerdns', 'powerdns_recursor',
    'proxysql', 'rabbitmq', 'supervisord', 'tengine', 'traefik', 'unbound', 'vernemq',
})

# Fields whose text reaches the page as Markdown or as a heading or table cell that the generator does not escape
# (its table-cell helper joins lines and replaces pipes but leaves `<` alone). Only these are checked for MDX-unsafe
# constructs. `name` is deliberately absent: it is mostly identifiers (options, dimensions, labels) and the vsphere
# label names carry pre-escaped angle brackets; example and scope names are therefore not covered.
PROSE_KEYS = frozenset({
    'metrics_description', 'method_description', 'description', 'detailed_description', 'info', 'title',
    'default_value', 'error', 'when', 'cause', 'fix', 'source',
})

# HTML tags Learn's ingest escapes or renders; any other tag outside code is treated as JSX.
ALLOWED_HTML_TAGS = frozenset({'details', 'summary', 'br', 'code', 'b', 'strong', 'em', 'i', 'sub', 'sup', 'a', 'img',
                               'p', 'ul', 'li', 'kbd'})

# Learn ingest (`sanitize_page`) rewrites the page in this order before MDX parses it: it backslash-escapes the exact
# substrings `<=`, `%<` and `<->`, even after an existing backslash (a source `\<=` reaches MDX as `\\<=` and breaks),
# then turns `<https://...>`, `<http://...>` and `<user@host>` into Markdown links that keep the address as the label.
# Nothing else in front of `<` changes.
LEARN_ESCAPED_OPERATORS = (('<=', r'\<='), ('%<', r'%\<'), ('<->', r'\<->'))
LEARN_AUTOLINKS = ((re.compile(r'<(https://[^>]+)>'), r'[\1](\1)'),
                   (re.compile(r'<(http://[^>]+)>'), r'[\1](\1)'),
                   (re.compile(r'<([\w\.-]+@[\w\.-]+\.\w+)>'), r'[\1](mailto:\1)'))

# The block structure MDX gives a field: CommonMark with GFM tables, but no indented code blocks and no HTML blocks
# (MDX reads indented text as a paragraph and a line starting with a tag as JSX). Each `inline` token's content is the
# raw source of one paragraph, heading or table cell; code spans and backslash escapes never cross these boundaries.
MDX_BLOCKS = MarkdownIt('commonmark', {'html': False}).enable('table').disable('code')
# What a CommonMark backslash escapes; before anything else a backslash is literal.
ASCII_PUNCTUATION = frozenset(string.punctuation)
BACKTICK_RUN = re.compile('`+')

ADMONITION_FENCE = re.compile(r'^\s*:::')
CODE_FENCE = re.compile(r'^\s*```')
TABLE_ROW = re.compile(r'^\s*\|.*\|\s*$')
TABLE_SEPARATOR = re.compile(r'^\s*\|[\s:|-]+\|\s*$')
# `<name>` placeholders and `Vec<u32>`/`HashMap<K,V>` generics alike: an identifier after `<`, anything up to `>`.
ANGLE_TAG = re.compile(r'</?([A-Za-z][A-Za-z0-9_.-]*)[^<>\n]*>')
# Stock templates use literal module names, either in YAML or as job/dict/set arguments.
TEMPLATE_MODULE = re.compile(r'^\s*(?:-\s*)?module:\s*(\w+)|"module"\s+"(\w+)"', re.M)


def sd_covered_modules():
    """Module name -> set of sd rule files naming it. The rule id is the module unless the job template sets one."""
    covered = {}
    for path in sorted(SD_RULES_DIR.glob('*.conf')):
        conf = _common.load_yaml(path)
        for rule in (conf or {}).get('services') or []:
            rule_id = rule.get('id')
            if not rule_id or rule_id in SD_NON_COLLECTOR_RULE_IDS:
                continue
            modules = [yaml_name or dict_name for yaml_name, dict_name in
                       TEMPLATE_MODULE.findall(rule.get('config_template') or '')] or [rule_id]
            # Every sd rule today targets a go.d module; a rule for another plugin would need its own metadata path.
            for module in modules:
                covered.setdefault(module, set()).add(path.name)
    return covered


def auto_detection_text(metadata):
    parts = []
    for module in metadata.get('modules') or []:
        behavior = (module.get('overview') or {}).get('default_behavior') or {}
        parts.append(((behavior.get('auto_detection') or {}).get('description') or '').strip())
    return ' '.join(parts).strip()


def prose_fields(node, path=''):
    """Yield (path, text) for every prose field of a metadata document."""
    if isinstance(node, dict):
        for key, value in node.items():
            child = f'{path}.{key}'
            if key in PROSE_KEYS and isinstance(value, str):
                yield child, value
            else:
                yield from prose_fields(value, child)
    elif isinstance(node, list):
        for index, value in enumerate(node):
            yield from prose_fields(value, f'{path}[{index}]')


def as_ingested_by_learn(text):
    """Apply Learn ingest's rewrites that touch `<`."""
    for operator, escaped in LEARN_ESCAPED_OPERATORS:
        text = text.replace(operator, escaped)
    for autolink, link in LEARN_AUTOLINKS:
        text = autolink.sub(link, text)
    return text


def inline_runs(text):
    """Return the raw source of each paragraph, heading and table cell that MDX parses as inline content."""
    return [token.content for token in MDX_BLOCKS.parse(as_ingested_by_learn(text)) if token.type == 'inline']


# Walks a run as CommonMark does: a backslash escapes the ASCII punctuation after it, only outside code spans; a run of
# N backticks opens a code span only if a later run of exactly N backticks closes it, and nothing inside the span is
# markup (a backslash there is literal).
def scan_inline(run):
    """Return the unescaped `<` positions outside code spans in a run, and whether a backtick run stays open."""
    less_thans = []
    unclosed_backtick = False
    index = 0
    while index < len(run):
        char = run[index]
        if char == '\\' and run[index + 1:index + 2] in ASCII_PUNCTUATION:
            index += 2
        elif char == '`':
            opener = BACKTICK_RUN.match(run, index)
            closer = next((candidate for candidate in BACKTICK_RUN.finditer(run, opener.end())
                           if len(candidate.group()) == len(opener.group())), None)
            unclosed_backtick = unclosed_backtick or not closer
            index = closer.end() if closer else opener.end()
        else:
            if char == '<':
                less_thans.append(index)
            index += 1
    return less_thans, unclosed_backtick


# MDX 3 reads `<` as text only before whitespace followed by more text in the same paragraph, heading or table cell.
# Anywhere else it starts a tag: a name, `/` or `>` must form a closed tag, any other character fails the build with
# "Unexpected character ... before name", and a `<` that ends the run fails with "Unexpected end of file before name".
def tag_start_problem(run, start):
    """Return the problem with the `<` at `start` of a run, or None for text or an allowed HTML tag."""
    after = run[start + 1:]
    if after[:1] in (' ', '\t', '\n') and after.strip():
        return None
    tag = ANGLE_TAG.match(run, start)
    if tag and tag.group(1).lower() in ALLOWED_HTML_TAGS:
        return None
    if tag:
        return f'angle-bracket placeholder outside code: {tag.group(0)}'
    return f'"<" outside code starts an MDX tag: {run[max(0, start - 20):start + 12]!r}'


def inline_problems(text):
    """Return (unclosed backtick problems, `<` tag-start problems) of the inline content MDX parses."""
    backticks, tag_starts = [], []
    for run in inline_runs(text):
        less_thans, unclosed_backtick = scan_inline(run)
        if unclosed_backtick:
            backticks.append(f'unbalanced backtick: {run.strip()[:60]!r}')
        tag_starts.extend(filter(None, (tag_start_problem(run, start) for start in less_thans)))
    return backticks, tag_starts


def mdx_tag_start_problems(text):
    """List each `<` outside code that MDX reads as the start of a JSX tag, other than an allowed HTML tag."""
    return inline_problems(text)[1]


def outside_fences(text):
    """Lines of the text that are not inside a fenced code block (fence lines themselves excluded)."""
    kept = []
    in_fence = False
    for line in text.splitlines():
        if CODE_FENCE.match(line):
            in_fence = not in_fence
        elif not in_fence:
            kept.append(line)
    return kept


def markdown_problems(text):
    lines = text.splitlines()
    problems = []
    if sum(1 for line in lines if CODE_FENCE.match(line)) % 2:
        problems.append('unbalanced ``` code fence')
    prose = outside_fences(text)
    if sum(1 for line in prose if ADMONITION_FENCE.match(line)) % 2:
        problems.append('unbalanced ::: admonition fence')
    index = 0
    while index < len(prose):
        if not TABLE_ROW.match(prose[index]):
            index += 1
            continue
        block = []
        while index < len(prose) and TABLE_ROW.match(prose[index]):
            block.append(prose[index])
            index += 1
        if len(block) < 2 or not TABLE_SEPARATOR.match(block[1]):
            problems.append('table without a header separator row')
        elif len({row.count('|') for row in block}) > 1:
            problems.append('table rows with different cell counts')
    backticks, tag_starts = inline_problems(text)
    return problems + backticks + tag_starts


class ServiceDiscoveryClaimsTest(unittest.TestCase):
    """A collector named by a service-discovery rule is auto-detected; its page must not say otherwise."""

    def test_template_module_names(self):
        for template in ('module: hdfs', '- module: hdfs',
                         '{{ job "module" "hdfs" "url" .Address }}',
                         '{{ dict "module" "hdfs" "url" .Address | toYaml -}}',
                         '{{- $_ := set $job "module" "hdfs" -}}'):
            with self.subTest(template=template):
                matches = TEMPLATE_MODULE.findall(template)
                self.assertEqual([yaml_name or dict_name for yaml_name, dict_name in matches], ['hdfs'])

    def test_sd_covered_collectors_document_auto_detection(self):
        covered = sd_covered_modules()
        self.assertTrue(covered, 'no service-discovery rules found')

        missing_metadata = set()
        empty = set()
        for module in covered:
            metadata_path = GO_D_COLLECTORS / module / 'metadata.yaml'
            if not metadata_path.is_file():
                missing_metadata.add(module)
                continue
            metadata = _common.load_yaml(metadata_path)
            self.assertTrue(metadata, f'{metadata_path} failed to load')
            if not auto_detection_text(metadata):
                empty.add(module)

        self.assertEqual(
            missing_metadata - SD_COLLECTORS_WITHOUT_METADATA, set(),
            'collectors named by a service-discovery rule without a metadata.yaml (no integration page)')
        self.assertEqual(
            SD_COLLECTORS_WITHOUT_METADATA - missing_metadata, set(),
            'SD_COLLECTORS_WITHOUT_METADATA lists a collector that now has metadata.yaml; remove it')

        self.assertEqual(
            empty - SD_AUTO_DETECTION_BACKLOG, set(),
            'service-discovery covers these collectors but their auto_detection is empty, so the page claims they are '
            'not auto-detected; describe the discoverer and the rule file (see '
            '.agents/skills/collectors-metadata-yaml/overview.md, section 6)')
        self.assertEqual(
            SD_AUTO_DETECTION_BACKLOG - empty, set(),
            'SD_AUTO_DETECTION_BACKLOG lists a collector whose auto_detection is now filled; remove it')


class CollectorLimitsRenderingTest(unittest.TestCase):
    def render_overview(self, limits):
        entry = _common.load_yaml(GO_D_COLLECTORS / 'httpcheck' / 'metadata.yaml')['modules'][0]
        entry['overview']['default_behavior']['limits']['description'] = limits
        template = gen_integrations.get_jinja_env().get_template('overview/collector.md')
        return template.render(entry=entry, related=[])

    def test_empty_limits_make_no_unlimited_collection_claim(self):
        for limits in ('', ' \n '):
            with self.subTest(limits=limits):
                overview = self.render_overview(limits)
                self.assertNotIn('#### Limits', overview)
                self.assertNotIn('does not impose any limits', overview)
                self.assertIn('#### Auto-Detection', overview)
                self.assertIn('#### Performance Impact', overview)

    def test_authored_limits_remain_visible(self):
        description = 'An oversized response fails the check; use a smaller health endpoint.'
        overview = self.render_overview(description)
        self.assertIn('#### Limits', overview)
        self.assertIn(description, overview)


class MarkdownSafetyTest(unittest.TestCase):
    """Prose fields travel through the generator into MDX; these constructs break the Learn build silently here."""

    def test_less_than_that_starts_an_mdx_tag_is_flagged(self):
        for text in (
            # A Go JSON decoding error quoted in a troubleshooting heading.
            "error on parsing response from '`url`': invalid character '<' looking for beginning of value",
            'latency <100 ms',
            'Sets region=<aws-region>.',
            'returns Vec<u32> values',
            'a <b and c',
            'old <!-- note --> text',
            'arrow <-- here',
            'just before <`code`',
            'text that ends with <',
            '| a | b |\n|---|---|\n| x < | y |',
            'an empty <> fragment',
            r'escaped \<= gets a second backslash from Learn',
            r'an escaped backslash \\<b',
            # Code spans close only within one heading, table cell or list item.
            '# `\n<100\n# `',
            '| a | b |\n|---|---|\n| `x | <1 |\n| y` | z |',
            '- a `x\n- <1 y` b',
            # A backslash inside a code span is literal, so it does not escape the closing backtick.
            r'`a\` <100 \`b`',
            # Learn keeps the URL as the link label.
            'see <https://example.com/<100>',
            # MDX has no indented code blocks.
            '    indented text <100',
        ):
            with self.subTest(text=text):
                self.assertTrue(mdx_tag_start_problems(text))

    def test_less_than_that_mdx_reads_as_text_passes(self):
        for text in (
            "error on parsing response from '`url`': invalid character `'<'` looking for beginning of value",
            'a < b',
            '| a | b |\n|---|---|\n| x < 5 | y |',
            'x <= 5, 10%<20, a <-> b',
            r'a \<b',
            'see <https://example.com> or <user@example.com>',
            '<details>\n<summary>More</summary>\n\nbody\n\n</details>',
            '```\nVec<u32> <!-- x -->\n```',
            '``a ` <b``',
            'a code span `that wraps\nonto <the next` line',
            r'an escaped \` backtick and a `C:\ProgramData\` path',
            'a line that ends with <\ncontinues the paragraph',
        ):
            with self.subTest(text=text):
                self.assertEqual(markdown_problems(text), [])

    def test_prose_fields_are_mdx_safe(self):
        failures = []
        for _repo, path in _common.get_collector_metadata_entries():
            metadata = _common.load_yaml(path)
            if not metadata:
                continue
            for field_path, text in prose_fields(metadata):
                for problem in markdown_problems(text):
                    failures.append(f'{path.relative_to(REPO_ROOT)}{field_path}: {problem}')
        self.assertEqual(failures, [], '\n'.join(failures))


if __name__ == '__main__':
    unittest.main()
