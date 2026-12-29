"""The ``agent_prompt`` of an integration: plain Markdown that a user pastes into their own AI agent.

The body is the entry's hand-written ``agent_prompt``, or else the template of its integration type. The shared Rules
block always follows it. The prompt is read outside our pages, so it carries no folding tags and no links that only
resolve in this repository or on the integration's own page.
"""

import re

from _common import AGENT_REPO

INSTALL_COMMAND = '{% install_command %}'

# Integration type to template path, relative to the templates directory.
TEMPLATES = {}

_RULES_TEMPLATE = 'agent_prompt/rules.md'
_RULES_HEADING_RE = re.compile(r'^##[ \t]+Rules(?:[ \t]+#+)?[ \t]*$', re.IGNORECASE | re.MULTILINE)
_FOLDING_TAG = r'</?(?:details|summary)\b[^>]*>'
# A tag alone on its line goes with the line.
_FOLDING_TAG_RE = re.compile(rf'^[ \t]*{_FOLDING_TAG}[ \t]*\n|{_FOLDING_TAG}', re.IGNORECASE | re.MULTILINE)

_LIST_MARKER = r'(?:[-*+]|\d+[.)])[ \t]+'
_FENCE_START = rf'[ \t]*(?:{_LIST_MARKER})*(?:`{{3,}}(?![^\n]*`)|~{{3,}})'
# Text the cleaning must not read: fences (an unclosed one runs to the end), backslash escapes and code spans. A code
# span ends with its paragraph, so a stray backtick does not pair with one in the next block.
_OPAQUE_RE = re.compile(
    rf'^(?={_FENCE_START})[^`~\n]*(?P<fence>`{{3,}}|~{{3,}}).*?(?:^[ \t]*(?P=fence)[`~]*[ \t]*$|\Z)'
    r'|\\[!-/:-@\[-`{-~]'
    rf'|(?<!`)(?P<ticks>`+)(?!`)(?:(?!\n(?:[ \t]*(?:\n|{_LIST_MARKER}|#{{1,6}}[ \t])|{_FENCE_START})).)+?'
    r'(?<!`)(?P=ticks)(?!`)',
    re.DOTALL | re.MULTILINE,
)
_PLACEHOLDER_RE = re.compile('\0([0-9]+)\0')

_REPOSITORY_TARGET_RE = re.compile(r'\]\((\s*<?)/')
_RELATIVE_TARGET = r'\]\((?!\s*<?(?:https?://|mailto:))'
_RELATIVE_TARGET_RE = re.compile(rf'{_RELATIVE_TARGET}([^)\n]*)', re.IGNORECASE)
# Link text may hold one level of brackets, and a target one level of parentheses.
_RELATIVE_LINK_RE = re.compile(
    rf'!?\[(?P<text>(?:[^\[\]]|\[[^\[\]]*\])*){_RELATIVE_TARGET}'
    r'\s*(?:<[^<>\n]*>|(?:[^\s()<>]|\([^\s()]*\))*)'
    r"""(?:\s+(?:"[^"]*"|'[^']*'))?\s*\)""",
    re.IGNORECASE,
)


def render_agent_prompt(env, item, variables=None):
    """The finished prompt of ``item`` and its problems, as ``finish_prompt`` returns them."""
    body = item.get('agent_prompt')

    if body is None:
        template = TEMPLATES.get(item['integration_type'])
        body = env.get_template(template).render(entry=item) if template else ''

    if variables is not None:
        body = env.from_string(body).render(variables=variables)

    return finish_prompt(env, body)


def finish_prompt(env, body):
    """Clean ``body`` and append the Rules block. Returns ``(text, problems)``; a blank body gives ``('', [])``."""
    body, problems = _clean(body)

    if not body:
        return '', []

    if _RULES_HEADING_RE.search(body):
        problems.append('must not contain a Rules section, the generator appends it')

    rules = env.get_template(_RULES_TEMPLATE).render().strip()

    return f'{body}\n\n{rules}\n', problems


def _clean(body):
    """Remove folding tags and links that only resolve in the repository or on the integration's page. Code is kept as
    written. Each relative link that could not be reduced to its text is a problem."""
    opaque = []

    def hide(match):
        opaque.append(match[0])
        return f'\0{len(opaque) - 1}\0'

    def restore(text):
        return _PLACEHOLDER_RE.sub(lambda match: opaque[int(match[1])], text)

    body = _OPAQUE_RE.sub(hide, body)
    body = _FOLDING_TAG_RE.sub('', body)
    body = _REPOSITORY_TARGET_RE.sub(rf'](\1https://github.com/{AGENT_REPO}/blob/master/', body)

    replaced = 1
    while replaced:
        body, replaced = _RELATIVE_LINK_RE.subn(r'\g<text>', body)

    problems = [f'relative link target {restore(target)!r} does not work outside the repository'
                for target in _RELATIVE_TARGET_RE.findall(body)]

    return restore(body).strip(), problems
