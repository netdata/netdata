"""Collapsible blocks in the two Markdown dialects the generators write.

The dashboard renders the rich section strings of ``integrations.js`` with Markdoc, which does not render raw HTML, so
a collapsible there is the marker ``{% details [open=true ]summary="TEXT" %}`` ... ``{% /details %}``. The templates
emit that marker for their own folding; metadata field text uses raw HTML, which ``html_to_markers`` converts in the
rich variant only. The tracked pages are written from the rich variant, and ``markers_to_html`` turns every marker back
into ``<details>`` for Learn. ``integrations.json`` (the clean variant) keeps the field-text HTML.

The ``summary`` attribute is a Markdoc string: ``\\`` and ``"`` are backslash-escaped (``escape_attribute``).
"""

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


def escape_attribute(value):
    """Quote-safe content for a Markdoc string attribute (the text between the double quotes)."""
    return str(value).replace('\\', '\\\\').replace('"', '\\"')


def html_to_markers(text):
    """Convert raw ``<details>`` blocks into Markdoc details markers.

    Accepted form: ``<details>`` or ``<details open>`` starting a line, followed on the same line or on the next one by
    ``<summary>TEXT</summary>`` ending that line, and ``</details>`` alone on a later line with the same indentation as
    its ``<details>``. TEXT is plain text. Blocks may nest; fenced code is left alone. One blank line after each tag is
    absorbed into the marker so that ``markers_to_html``, which ends each tag with a newline, reproduces the original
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


def markers_to_html(text):
    """Convert Markdoc details markers into HTML ``<details>`` blocks for the Learn pages."""
    text = _OPEN_MARKER_RE.sub(_open_marker_to_html, text)
    return text.replace(_CLOSE_MARKER, '</details>\n')
