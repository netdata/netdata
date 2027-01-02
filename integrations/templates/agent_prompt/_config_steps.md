1. Find the Netdata configuration directory: `/etc/netdata`, `/opt/netdata/etc/netdata` (static install), `/usr/local/netdata/etc/netdata` (macOS), `/opt/homebrew/etc/netdata` (Homebrew), `/usr/local/etc/netdata` (Homebrew on Intel, FreeBSD) or `C:\Program Files\Netdata\etc\netdata` (Windows). If Netdata runs in a container, the directory is inside it. If there is none, stop and tell me.
2. If `[[ file.name ]]` exists there, back it up. If it does not, create it from that directory with `./edit-config --editor true [[ file.name ]]`, which creates it from the stock file when there is one, without opening an editor. On Windows, run it in the MSYS2 shell that Netdata installs, `C:\Program Files\Netdata\msys2.exe`; if you cannot, tell me and wait.
[% if required_options %]
3. Ask me for each value below. Skip one that does not apply to the setup I choose. You may suggest a value you find on this machine, but do not use it until I confirm it, and never show me a password, key or token you find.
[% for option in required_options %]
   - `[[ option.name ]]`: [[ strfy(option.description) ]]
[% endfor %]
[% elif notes %]
3. [[ notes | indent(3) ]][[ '\n\n   ' if '\n\n' in notes else ' ' if notes[-1] in '.:' else '. ' ]]Ask me for the values this needs, and leave every other setting at its default.
[% else %]
3. Ask me which settings I want to change, and leave every other setting at its default.
[% endif %]
4. Write the values to `[[ file.name ]]`[[ ', in the `' ~ file.section_name ~ '` section' if file.section_name ]]. Keep everything else in the file as it is.[[ ' Add one job under `jobs:`, and ask me for its `name`. Ask me whether a job with the same name was saved from the Netdata UI: if so, stop, because it overrides this file.' if adds_go_d_job ]]
[% if example %]

```yaml
[[ example.config.strip('\n') ]]
```

[% endif %]
