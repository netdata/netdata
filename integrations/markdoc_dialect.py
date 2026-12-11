"""The two Markdown dialects the generators write: Markdoc for the dashboard, HTML-capable Markdown for Learn.

The dashboard renders the rich section strings of ``integrations.js`` with Markdoc, which renders no raw HTML: every
tag shows as literal text. The rich variant therefore carries Markdoc forms where the pages use HTML:

- a collapsible is ``{% details [open=true ]summary="TEXT" %}`` ... ``{% /details %}``. The templates emit it for their
  own folding; metadata field text uses raw ``<details>``, which ``html_to_markers`` converts. ``summary`` is a Markdoc
  string: ``\\`` and ``"`` are backslash-escaped (``escape_attribute``);
- an anchored heading is ``##### NAME {% #ID %}`` (the templates' option headings) where a page has
  ``<a id="ID"></a>`` on the line before the heading;
- a code cell of a Prometheus profile metric table is a backtick code span (``table_code_cell``) where a page has
  ``<code>`` with entity-escaped text (``markdown_table_cell``).

The tracked pages are written from the rich variant, and ``markdoc_to_page`` turns these forms back into HTML for
Learn. ``integrations.json`` (the clean variant) keeps the HTML forms.
"""

import html
import re

_OPEN_LINE_RE = re.compile(r'(?P<indent>[ \t]*)<details(?P<open>\s+open)?\s*>[ \t]*(?P<rest>.*)')
_SUMMARY_LINE_RE = re.compile(r'[ \t]*<summary>(?P<text>.*?)</summary>[ \t]*')
_CLOSE_LINE_RE = re.compile(r'(?P<indent>[ \t]*)</details>[ \t]*')
# CommonMark: the info string of a backtick fence holds no backtick, so "```x``` text" is inline code, not a fence.
_FENCE_RE = re.compile(r'[ \t]*(?P<fence>`{3,}(?![^`]*`)|~{3,})')
_CODE_SPAN_RE = re.compile(r'`[^`\n]*`')
_TAG_RE = re.compile(r'</?(?:details|summary)\b', re.IGNORECASE)
# The dashboard shows the summary verbatim while Learn renders it, so markup of either dialect is refused.
_SUMMARY_MARKUP_RE = re.compile(r'[<>`]|\*\*|\]\(|&(?:#[0-9]+|#[xX][0-9a-fA-F]+|[A-Za-z][A-Za-z0-9]*);')

_OPEN_MARKER_RE = re.compile(
    r'(?P<indent>^[ \t]+)?\{% details (?P<open>open=true )?summary="(?P<summary>(?:[^"\\]|\\.)*)" %\}',
    re.MULTILINE,
)
_CLOSE_MARKER = '{% /details %}'
_ESCAPED_RE = re.compile(r'\\(.)')

# The id annotation ends the heading line after one space; anchorfy() ids hold [a-z0-9-] only. The heading keeps
# everything before that space, so the page gets the heading text exactly as the clean variant writes it.
_HEADING_ID_RE = re.compile(
    r'^(?P<indent>[ \t]*)(?P<heading>#{1,6}[ \t].*?) \{% #(?P<id>[A-Za-z0-9_-]+) %\}$',
    re.MULTILINE,
)

# The header row templates/metrics.md writes for a Prometheus profile metric table, and the columns it fills with
# table_code_cell().
PROFILE_TABLE_HEADER = '| Prometheus metric | Netdata chart | Dimension | Unit | Scope |'
_PROFILE_CODE_COLUMNS = (0, 2, 3)
# Markdoc (markdown-it) and GitHub end a table cell at every pipe not directly preceded by a backslash.
_CELL_SEPARATOR_RE = re.compile(r'(?<!\\)\|')
_CODE_SPAN_CELL_RE = re.compile(r'(?P<fence>`+)(?P<body>.*)(?P=fence)')


def escape_attribute(value):
    """Quote-safe content for a Markdoc string attribute (the text between the double quotes)."""
    return str(value).replace('\\', '\\\\').replace('"', '\\"')


def markdown_table_cell(value):
    """Table cell text in the page dialect: HTML-escaped, with backslashes and braces as entities (MDX reads a bare
    brace as an expression) and pipes escaped. Markdoc decodes the entities, so the text is valid in both dialects."""
    escaped = html.escape(str(value), quote=False)
    return (escaped
            .replace('\\', '&#92;')
            .replace('|', '\\|')
            .replace('{', '&#123;')
            .replace('}', '&#125;'))


def table_code_cell(value, clean):
    """A code-formatted table cell: ``<code>`` around ``markdown_table_cell`` text in the clean variant and on the
    pages, a Markdoc code span in the rich variant."""
    if clean:
        return f'<code>{markdown_table_cell(value)}</code>'
    return _table_code_span(value)


def _table_code_span(value):
    # A code span takes no entities or backslash escapes; the table rule alone drops the one backslash directly before
    # a pipe, so every pipe gets one.
    text = str(value).replace('|', '\\|')
    if not text:
        return ''
    fence = '`' * (max(map(len, re.findall('`+', text)), default=0) + 1)
    # CommonMark strips one space from both ends of a span holding more than spaces, and a span cannot start or end
    # with its fence character.
    if text[0] == '`' or text[-1] == '`' or (text[0] == ' ' and text[-1] == ' ' and text.strip(' ')):
        text = f' {text} '
    return f'{fence}{text}{fence}'


def _table_code_span_value(cell):
    """The value ``_table_code_span`` encoded in ``cell``, or None when the cell is not a code span."""
    if not cell:
        return ''
    match = _CODE_SPAN_CELL_RE.fullmatch(cell)
    if not match:
        return None
    body = match['body']
    if body.startswith(' ') and body.endswith(' ') and body.strip(' '):
        body = body[1:-1]
    return body.replace('\\|', '|')


def html_to_markers(text):
    """Convert raw ``<details>`` blocks into Markdoc details markers.

    Accepted form: ``<details>`` or ``<details open>`` starting a line, followed on the same line or on the next one by
    ``<summary>TEXT</summary>`` ending that line, and ``</details>`` alone on a later line with the same indentation as
    its ``<details>``. TEXT is plain text. Blocks may nest; fenced code is left alone. One blank line after each tag is
    absorbed into the marker so that ``markdoc_to_page``, which ends each tag with a newline, reproduces the original
    spacing.

    Returns ``(text, problems)``. Any problem leaves the text unchanged; each problem names the offending line.
    """
    if not _TAG_RE.search(text):
        return text, []

    lines = text.split('\n')
    out = []
    problems = []
    open_indents = []
    fence = None
    i = 0

    def after_tag(index):
        if index < len(lines) and not lines[index].strip():
            return index + 1
        return index

    while i < len(lines):
        line = lines[i]

        if fence:
            if re.fullmatch(r'[ \t]*' + re.escape(fence[0]) + '{' + str(len(fence)) + r',}[ \t]*', line):
                fence = None
            out.append(line)
            i += 1
            continue

        fence_match = _FENCE_RE.match(line)
        if fence_match:
            fence = fence_match['fence']
            out.append(line)
            i += 1
            continue

        if not _TAG_RE.search(_CODE_SPAN_RE.sub('', line)):
            out.append(line)
            i += 1
            continue

        opening = _OPEN_LINE_RE.fullmatch(line)
        if opening:
            # Pushed even when unconvertible, so its </details> is not reported as well.
            open_indents.append(opening['indent'])
            if opening['rest']:
                summary_line, consumed = opening['rest'], 1
            else:
                summary_line, consumed = (lines[i + 1] if i + 1 < len(lines) else ''), 2

            summary = _SUMMARY_LINE_RE.fullmatch(summary_line)
            if not summary:
                problems.append('<details> is not followed by <summary>TEXT</summary> ending its line: '
                                f'{line.strip()!r}')
                i += 1
                continue

            summary_text = ' '.join(summary['text'].split())
            if not summary_text or _SUMMARY_MARKUP_RE.search(summary_text):
                problems.append('<summary> must hold non-empty plain text (no HTML, code spans, bold, links or '
                                f'entities): {summary_line.strip()!r}')
                i += 1
                continue

            open_attr = 'open=true ' if opening['open'] else ''
            out.append(f'{opening["indent"]}{{% details {open_attr}summary="{escape_attribute(summary_text)}" %}}')
            i = after_tag(i + consumed)
            continue

        closing = _CLOSE_LINE_RE.fullmatch(line)
        if closing and open_indents:
            # A different indentation puts the two tags in different list items or blocks, which Markdoc cannot nest.
            if closing['indent'] != open_indents.pop():
                problems.append(f'</details> is not indented like its <details>: {line!r}')
            out.append(f'{closing["indent"]}{_CLOSE_MARKER}')
            i = after_tag(i + 1)
            continue

        if closing:
            problems.append('</details> without an open <details>')
        else:
            problems.append('unsupported <details> markup (write <details> and <summary>TEXT</summary> at the start '
                            f'of a line, </details> alone on its line): {line.strip()!r}')
        i += 1

    if open_indents:
        problems.append(f'{len(open_indents)} <details> block(s) without </details>')

    if problems:
        return text, problems
    return '\n'.join(out), []


def _open_marker_to_html(match):
    tag = '<details open>' if match['open'] else '<details>'
    summary_text = _ESCAPED_RE.sub(r'\1', match['summary'])
    summary = f'<summary>{summary_text}</summary>\n'
    indent = match['indent']
    # Learn ingest moves the <summary> of `<details><summary>` to column 0, which ends an enclosing list item, so an
    # indented block keeps <summary> on its own, equally indented line.
    if indent:
        return f'{indent}{tag}\n{indent}{summary}'
    return f'{tag}{summary}'


def _profile_row_to_html(row):
    segments = _CELL_SEPARATOR_RE.split(row)
    cells = segments[1:-1]
    # metrics.md writes '| a | b | c | d | e |'; the separator row and anything else is left alone.
    if segments[0] or segments[-1] or len(cells) != 5:
        return row
    converted = list(cells)
    for column in _PROFILE_CODE_COLUMNS:
        cell = cells[column]
        value = _table_code_span_value(cell[1:-1]) if len(cell) >= 2 and cell[0] == cell[-1] == ' ' else None
        if value is None:
            return row
        converted[column] = f' <code>{markdown_table_cell(value)}</code> '
    return '|' + '|'.join(converted) + '|'


def _profile_code_cells_to_html(text):
    if PROFILE_TABLE_HEADER not in text:
        return text
    lines = text.split('\n')
    in_table = False
    for index, line in enumerate(lines):
        if line == PROFILE_TABLE_HEADER:
            in_table = True
        elif in_table and line.startswith('|'):
            lines[index] = _profile_row_to_html(line)
        else:
            in_table = False
    return '\n'.join(lines)


def markdoc_to_page(text):
    """Convert the rich variant's Markdoc forms into the HTML forms of the Learn pages."""
    text = _profile_code_cells_to_html(text)
    text = _HEADING_ID_RE.sub(r'\g<indent><a id="\g<id>"></a>\n\g<indent>\g<heading>', text)
    text = _OPEN_MARKER_RE.sub(_open_marker_to_html, text)
    return text.replace(_CLOSE_MARKER, '</details>\n')
