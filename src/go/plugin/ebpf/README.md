# eBPF development plugin

`ebpf-dev.plugin` hosts Linux eBPF collectors in the shared Go Agent framework.
The host currently has an empty collector registry. On startup it reads
`ebpf-dev.conf`, emits the plugins.d `DISABLE` command, and exits.

From a 64-bit Linux source checkout, run the source installer with the development option.

```sh
sudo ./netdata-installer.sh --enable-plugin-ebpf-dev
```

With the default installation prefix, run the installed host as the service user.

```sh
sudo -u netdata /usr/libexec/netdata/plugins.d/ebpf-dev.plugin --version
sudo -u netdata /usr/libexec/netdata/plugins.d/ebpf-dev.plugin -d
```

The stock configuration is installed at `/usr/lib/netdata/conf.d/ebpf-dev.conf`.
A custom installation prefix relocates both paths. The executable runs with the
caller's privileges.

Reinstalling into the same prefix without the option leaves the previously
installed binary and config in place. To keep the Agent from starting that host,
set `ebpf-dev = no` in the `[plugins]` section of `netdata.conf` and restart the Agent.
