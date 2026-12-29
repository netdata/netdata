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
# Code comes first, so that nothing inside it matches as a tag or a link. A fence may open a list item, and an
# unclosed one runs to the end. A folding tag alone on its line goes with the line. Link text may hold code spans.
_CLEANUP_RE = re.compile(
    r'(?P<code>'
    r'^[ \t]*(?:(?:[-*+]|\d+[.)])[ \t]+)*(?P<fence>`{3,}(?![^\n]*`)|~{3,}).*?(?:^[ \t]*(?P=fence)[`~]*[ \t]*$|\Z)'
    r'|(?<!`)(?P<ticks>`+)(?!`)(?:(?!\n[ \t]*\n).)+?(?<!`)(?P=ticks)(?!`)'
    r')'
    rf'|^[ \t]*{_FOLDING_TAG}[ \t]*\n|{_FOLDING_TAG}'
    r'|!?\[(?P<text>(?:`[^`\n]*`|[^\[\]`])*)\]'
    r'\((?P<target>(?:[^\s()]|\([^\s()]*\))*)(?:\s+"[^"]*")?\)',
    re.DOTALL | re.IGNORECASE | re.MULTILINE,
)
_ABSOLUTE_TARGETS = ('http://', 'https://', 'mailto:')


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
    body = _CLEANUP_RE.sub(_clean_match, body).strip()

    if not body:
        return '', []

    problems = []
    if _RULES_HEADING_RE.search(body):
        problems.append('must not contain a Rules section, the generator appends it')

    rules = env.get_template(_RULES_TEMPLATE).render().strip()

    return f'{body}\n\n{rules}\n', problems


def _clean_match(match):
    text, target = match['text'], match['target']

    if match['code'] or (target and target.startswith(_ABSOLUTE_TARGETS)):
        return match[0]
    if target and target.startswith('/'):
        return match[0].replace('](/', f'](https://github.com/{AGENT_REPO}/blob/master/')

    return text or ''
