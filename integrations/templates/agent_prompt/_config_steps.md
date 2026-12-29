1. Find the Netdata configuration directory: `/etc/netdata`, `/opt/netdata/etc/netdata` (static install) or `C:\Program Files\Netdata\etc\netdata` (Windows). If Netdata runs in a container, the directory is inside it. If there is none, stop and tell me.
2. If `[[ file.name ]]` exists there, back it up. If it does not, create it from that directory with `./edit-config --editor true [[ file.name ]]`, which creates it from the stock file when there is one, without opening an editor.
[% if required_options %]
3. Ask me for each value below. Skip one that does not apply to the setup I choose. You may suggest a value you find on this machine, but do not use it until I confirm it.
[% for option in required_options %]
   - `[[ option.name ]]`: [[ strfy(option.description) ]]
[% endfor %]
[% elif notes %]
3. [[ notes | indent(3) ]][[ '\n\n   ' if '\n\n' in notes else ' ' ]]Ask me for the values this needs, and leave every other setting at its default.
[% else %]
3. Ask me which settings I want to change, and leave every other setting at its default.
[% endif %]
[% set new_job = entry.meta.plugin_name == 'go.d.plugin' and not entry.setup.single_job %]
4. Write the values to `[[ file.name ]]`[[ ', in the `' ~ file.section_name ~ '` section' if file.section_name ]]. Keep everything else in the file as it is.[[ ' Add one job under `jobs:`. Ask me whether a job with the same name was saved from the Netdata UI: if so, stop, because it overrides this file.' if new_job ]]
[% if example %]

```yaml
[[ example.config.strip('\n') ]]
```

[% endif %]
