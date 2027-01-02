"""The ``agent_prompt`` of an integration: plain Markdown that a user pastes into their own AI agent.

The body is the entry's hand-written ``agent_prompt`` (an empty one means no prompt), or else the template of its
integration type. The shared Rules block always follows it. The prompt is read outside our pages, so it carries no
folding tags and no links that only resolve in this repository or on the integration's own page.
"""

import re
from pathlib import PurePosixPath

from _common import AGENT_REPO

# Netdata Cloud replaces this line of a deploy prompt with the install command it builds for the signed-in user.
INSTALL_COMMAND = '{% install_command %}'

# Integration type to template path, relative to the templates directory.
TEMPLATES = {
    'collector': 'agent_prompt/collector.md',
    'flows': 'agent_prompt/collector.md',
    'device': 'agent_prompt/collector.md',
    'exporter': 'agent_prompt/exporter.md',
    'agent_notification': 'agent_prompt/agent_notification.md',
    'cloud_notification': 'agent_prompt/cloud.md',
    'authentication': 'agent_prompt/cloud.md',
    'logs': 'agent_prompt/logs.md',
    'secretstore': 'agent_prompt/secretstore.md',
    'service_discovery': 'agent_prompt/service_discovery.md',
    'deploy': 'agent_prompt/deploy.md',
}

# Plugins that write the metadata's module_name in the `module` field of their charts, and those that write no module
# but the metadata's plugin_name in the `plugin` field. A plugin belongs here only once its source shows that it does.
_CHART_MODULE_PLUGINS = {'go.d.plugin', 'ebpf-go.plugin', 'python.d.plugin'}
_CHART_PLUGIN_PLUGINS = {'netflow-plugin', 'netdata'}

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
# The level right below the `### Guide` heading of the cloud template.
_GUIDE_TOP_LEVEL = 4
_HEADING_RE = re.compile(r'^( {0,3})(#{1,6})(?=[ \t]|$)', re.MULTILINE)
_PLACEHOLDER_RE = re.compile('\0([0-9]+)\0')
_INSTALL_COMMAND_LINE_RE = re.compile(rf'^{re.escape(INSTALL_COMMAND)}$', re.MULTILINE)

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
    problems = []

    if body is None:
        body, problems = _render_template(env, item)

    if variables is not None:
        body = env.from_string(body).render(variables=variables)

    text, finish_problems = finish_prompt(env, body)

    return text, problems + finish_problems


def render_deploy_prompts(env, item, clean_item):
    """Set the ``agent_prompt`` of a deploy entry, and of each of its methods that declares one, on both variants.
    Returns the problems.

    The rich text keeps ``INSTALL_COMMAND``. The clean text has the command of ``clean_item`` in its place, put there
    after the cleaning so that the command stays as written.
    """
    methods, clean_methods = item['methods'], clean_item['methods']
    text, problems = render_agent_prompt(env, item)
    item['agent_prompt'] = text
    clean_item['agent_prompt'], command_problems = _insert_command(text, clean_methods[0] if clean_methods else None)
    problems = [f'{item["id"]}: {problem}' for problem in problems + command_problems]

    for method, clean_method in zip(methods, clean_methods):
        clean_method.pop('agent_prompt', None)
        text, method_problems = finish_prompt(env, method.pop('agent_prompt', ''))

        if not text:
            continue

        method['agent_prompt'] = text
        clean_method['agent_prompt'], command_problems = _insert_command(text, clean_method)
        problems += [f'{item["id"]}, method {method["method"]!r}: {problem}'
                     for problem in method_problems + command_problems]

    return problems


def _insert_command(text, method):
    """The finished deploy prompt ``text`` with the command of ``method`` in place of the placeholder, and the problems
    of both."""
    if not text:
        return '', []

    problems = _install_command_problems(text)
    commands = method['commands'] if method else []

    if not commands:
        return text, [*problems, f'there is no command to replace `{INSTALL_COMMAND}` with']

    command = next((command for command in commands if command['channel'] == 'stable'), commands[0])

    return text.replace(INSTALL_COMMAND, command['command'].rstrip('\n')), problems


def _install_command_problems(text):
    count = text.count(INSTALL_COMMAND)

    if count != 1:
        return [f'must contain `{INSTALL_COMMAND}` exactly once, found {count}']

    problems = []
    line = _INSTALL_COMMAND_LINE_RE.search(text)
    # An unclosed fence runs to the end of the text, over the Rules block.
    fenced = line and any(match['fence'] and match[0].startswith(match['fence'])
                          and match.start() < line.start() < match.end() < len(text)
                          for match in _OPAQUE_RE.finditer(text))

    if not fenced:
        problems.append(f'`{INSTALL_COMMAND}` must be alone on its line at column 0, inside a closed code fence whose '
                        'opening line also starts at column 0 (not indented under a list item)')

    if '{%' in text.replace(INSTALL_COMMAND, ''):
        problems.append(f'must contain no other `{{%` than `{INSTALL_COMMAND}`')

    return problems


def _render_template(env, item):
    template = TEMPLATES.get(item['integration_type'])

    if template is None:
        return '', []

    marked = len(_vetted_examples(item))
    problems = [f'{marked} examples are marked, at most one can be'] if marked > 1 else []

    return env.get_template(template).render(entry=item, **prompt_context(item)), problems


def prompt_context(item):
    """The template variables of ``item``. Only content its author marked with ``agent_prompt: true`` is vetted for a
    prompt; an option's default never is."""
    meta = item['meta']
    plugin_name = meta.get('plugin_name')
    setup = item.get('setup') or {}
    configuration = setup.get('configuration') or {}
    file = configuration.get('file') or {}
    options = configuration.get('options') or {}
    required_options = [option for option in options.get('list') or [] if option.get('required')]
    scopes = (item.get('metrics') or {}).get('scopes') or []
    file_name = (file.get('name') or '').strip()
    adds_go_d_job = bool(file_name) and plugin_name == 'go.d.plugin' and not setup.get('single_job')
    chart_module = meta.get('module_name') if plugin_name in _CHART_MODULE_PLUGINS else None
    contexts = dict.fromkeys(metric['name'] for scope in scopes for metric in scope.get('metrics') or [])

    return {
        'name': (meta.get('monitored_instance') or {}).get('name') or meta['name'],
        'prerequisites': [prerequisite for prerequisite in (setup.get('prerequisites') or {}).get('list') or []
                          if prerequisite['title'].strip()],
        'file': file if file_name else {},
        'required_options': required_options,
        'notes': '' if required_options else (options.get('description') or '').strip(),
        'example': next(iter(_vetted_examples(item)), None),
        'contexts': list(contexts)[:3],
        'adds_go_d_job': adds_go_d_job,
        'long_interval': _long_interval(options) if file_name and plugin_name == 'go.d.plugin' else None,
        # go.d.plugin takes the module of a job from the name of its file, which module_name need not match.
        'chart_module': PurePosixPath(file_name).stem if adds_go_d_job else chart_module,
        'chart_plugin': plugin_name if plugin_name in _CHART_PLUGIN_PLUGINS else None,
        'guide': _nest_headings((setup.get('description') or '').strip()),
    }


def _long_interval(options):
    """The documented default `update_every`, when two such intervals are longer than the minute a prompt waits."""
    default = next((option.get('default_value') for option in options.get('list') or []
                    if option['name'] == 'update_every'), None)

    return int(default) if str(default).isdigit() and int(default) > 30 else None


def _nest_headings(guide):
    """Shift the headings of ``guide`` so that the shallowest one sits right below the heading the guide is under."""
    guide, restore = _hide_code(guide)
    shift = _GUIDE_TOP_LEVEL - min((len(match[2]) for match in _HEADING_RE.finditer(guide)), default=_GUIDE_TOP_LEVEL)

    return restore(_HEADING_RE.sub(lambda match: match[1] + '#' * min(len(match[2]) + shift, 6), guide))


def _vetted_examples(item):
    configuration = (item.get('setup') or {}).get('configuration') or {}
    examples = (configuration.get('examples') or {}).get('list') or []

    return [example for example in examples if example.get('agent_prompt')]


def finish_prompt(env, body):
    """Clean ``body`` and append the Rules block. Returns ``(text, problems)``; a blank body gives ``('', [])``."""
    body, problems = _clean(body)

    if not body:
        return '', []

    if _RULES_HEADING_RE.search(body):
        problems.append('must not contain a Rules section, the generator appends it')

    rules = env.get_template(_RULES_TEMPLATE).render().strip()

    return f'{body}\n\n{rules}\n', problems


def _hide_code(text):
    """Replace what must not be read as Markdown with placeholders.

    Returns the text and the function that restores it.
    """
    opaque = []

    def hide(match):
        opaque.append(match[0])
        return f'\0{len(opaque) - 1}\0'

    def restore(hidden):
        return _PLACEHOLDER_RE.sub(lambda match: opaque[int(match[1])], hidden)

    return _OPAQUE_RE.sub(hide, text), restore


def _clean(body):
    """Remove folding tags and links that only resolve in the repository or on the integration's page. Code is kept as
    written. Each relative link that could not be reduced to its text is a problem."""
    body, restore = _hide_code(body)
    body = _FOLDING_TAG_RE.sub('', body)
    body = _REPOSITORY_TARGET_RE.sub(rf'](\1https://github.com/{AGENT_REPO}/blob/master/', body)

    replaced = 1
    while replaced:
        body, replaced = _RELATIVE_LINK_RE.subn(r'\g<text>', body)

    problems = [f'relative link target {restore(target)!r} does not work outside the repository'
                for target in _RELATIVE_TARGET_RE.findall(body)]

    return restore(body).strip(), problems
