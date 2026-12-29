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
_RULES_HEADING_RE = re.compile(r'^##[ \t]+Rules[ \t]*$', re.IGNORECASE | re.MULTILINE)
_FOLDING_TAG = r'</?(?:details|summary)\b[^>]*>'
# A tag alone on its line goes with the line.
_FOLDING_TAG_RE = re.compile(rf'^[ \t]*{_FOLDING_TAG}[ \t]*\n|{_FOLDING_TAG}', re.IGNORECASE | re.MULTILINE)
_ANCHOR_LINK_RE = re.compile(r'\[([^\[\]]*)\]\(#[^)]*\)')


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
    body = _FOLDING_TAG_RE.sub('', body)
    body = _ANCHOR_LINK_RE.sub(r'\1', body)
    body = body.replace('](/', f'](https://github.com/{AGENT_REPO}/blob/master/').strip()

    if not body:
        return '', []

    problems = []
    if _RULES_HEADING_RE.search(body):
        problems.append('must not contain a Rules section, the generator appends it')

    rules = env.get_template(_RULES_TEMPLATE).render().strip()

    return f'{body}\n\n{rules}\n', problems
