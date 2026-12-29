[% if prerequisites %]
## Before you start

Confirm each of these with me. If one needs a change outside Netdata, check it and tell me what to change; do not do it yourself.

[% for prerequisite in prerequisites %]
- [[ strfy(prerequisite.title) ]]
[% if prerequisite.agent_prompt and prerequisite.description %]
  [[ prerequisite.description.strip() | indent(2) ]]
[% endif %]
[% endfor %]

[% endif %]
