// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
)

const javaOption = "\n$(d=/usr/share/netdata/java; [ -r $d/start.env ] && echo -javaagent:$d/netdata-java-start.jar)\n"

func inService(unit, running string) jvm.Process {
	return jvm.Process{
		Unit:        unit,
		RunningUnit: running,
	}
}

func TestLaunchInstructions(t *testing.T) {
	const adds = "netdata-java.conf\" && systemctl daemon-reload' "
	orders := inService("orders.service", "orders.service")
	instance := inService("orders@.service", "orders@8081.service")
	tests := map[string]struct {
		process jvm.Process
		shared  bool
		loaded  bool
		option  option
		want    []string
		not     []string
	}{
		"service": {
			process: orders,
			want: []string{adds + "orders.service\n", "\nsudo systemctl restart orders.service\n",
				"\nsudo rm /etc/systemd/system/orders.service.d/netdata-java.conf && sudo systemctl daemon-reload"},
			not: []string{javaOption},
		},
		"service of a loaded process": {
			process: orders, loaded: true,
			want: []string{"Monitoring ends with the next restart", adds + "orders.service\n", "need not restart now",
				"\nsudo rm /etc/systemd/system/orders.service.d/netdata-java.conf && sudo systemctl daemon-reload"},
			not: []string{javaOption, "systemctl restart"},
		},
		"loaded process outside a service": {
			loaded: true,
			want:   []string{"Monitoring ends with the next restart", javaOption, "need not restart now"},
			not:    []string{"systemctl"},
		},
		"instance": {
			process: instance,
			want:    []string{adds + "orders@.service\n", "one after the other", "\nsudo systemctl restart orders@8081.service\n"},
			not:     []string{javaOption},
		},
		"escaped name": {
			process: inService(`my\x2dorders.service`, `my\x2dorders.service`),
			want: []string{adds + `'my\x2dorders.service'` + "\n", "\nsudo systemctl restart 'my\\x2dorders.service'\n",
				"\nsudo rm '/etc/systemd/system/my\\x2dorders.service.d/netdata-java.conf' && "},
		},
		"other programs in the service": {
			process: orders, shared: true, option: lostOption,
			want: []string{"orders.service also runs other Java programs", javaOption},
			not:  []string{"systemctl"},
		},
		"outside a service": {
			want: []string{javaOption, "This works only in a shell script."},
			not:  []string{"systemctl"},
		},
		"option came later": {
			process: instance, option: laterOption,
			want: []string{"this process started before", "\nsudo systemctl restart orders@8081.service"},
			not:  []string{adds, javaOption, "daemon-reload"},
		},
		"option without effect": {
			process: instance, option: lostOption,
			want: []string{"started without it", "\nsudo systemctl daemon-reload && sudo systemctl restart orders@8081.service\n", javaOption},
			not:  []string{adds},
		},
		"option without effect on a loaded process": {
			process: instance, loaded: true, option: lostOption,
			want: []string{"Monitoring ends with the next restart", "started without it", "\nsudo systemctl daemon-reload\n",
				"need not restart now", javaOption},
			not: []string{adds, "systemctl restart", "and restart it:"},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got := launchInstructions(test.process, test.shared, test.loaded, test.option)
			for _, want := range test.want {
				assert.Contains(t, got, want)
			}
			for _, not := range test.not {
				assert.NotContains(t, got, not)
			}
			assert.NotContains(t, got, "JDK_JAVA_OPTIONS", "other programs would inherit a variable")
		})
	}
}

// Users run the command as root, and it must do the same for every unit.
func TestOptionCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("systemd and its shell do not exist here")
	}
	bin := t.TempDir()
	script := func(name, body string) {
		require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o700))
	}
	script("sudo", `exec "$@"`)
	script("systemctl", `echo "$@" >> "`+bin+`/calls"`)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	for _, unit := range []string{
		"orders.service", "orders@.service", `my\x2dorders.service`, "a:b_c.d.service", "...service", "%s%n.service",
		"$(touch x).service", "`touch x`.service", "a;touch x.service", "a'b.service", `a"b.service`, "a b.service", "a\nb.service",
		"-orders.service", "a/../../x.service", "../x.service", "*.service", "orders", ".service", "",
		strings.Repeat("a", 300) + ".service",
	} {
		t.Run(unit, func(t *testing.T) {
			instructions := launchInstructions(inService(unit, unit), false, false, noOption)
			if !validUnit.MatchString(unit) {
				assert.NotContains(t, instructions, "systemctl")
				if unit != "" {
					assert.NotContains(t, instructions, unit)
				}
				return
			}
			require.Contains(t, instructions, "\n"+optionCommand(unit)+"\n")

			root, dir := t.TempDir(), t.TempDir()
			_ = os.Remove(filepath.Join(bin, "calls"))
			run := func(command string) {
				cmd := exec.Command("sh", "-c", strings.ReplaceAll(command, unitDir, root))
				cmd.Dir = dir
				output, err := cmd.CombinedOutput()
				require.NoError(t, err)
				assert.Empty(t, string(output))
			}
			run(optionCommand(unit))
			var files []string
			require.NoError(t, filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
				if err == nil && !entry.IsDir() {
					files = append(files, strings.TrimPrefix(path, root+"/"))
				}
				return err
			}))
			require.Equal(t, []string{unit + ".d/netdata-java.conf"}, files)
			assert.False(t, optionAdded(filepath.Join(root, files[0])).IsZero(), "Netdata recognizes its option")
			require.True(t, strings.HasSuffix(instructions, "\n"+removeCommand(unit)))
			run(removeCommand(unit))
			assert.NoFileExists(t, filepath.Join(root, files[0]))
			calls, err := os.ReadFile(filepath.Join(bin, "calls"))
			require.NoError(t, err)
			assert.Equal(t, "daemon-reload\ndaemon-reload\n", string(calls))
			left, err := os.ReadDir(dir)
			require.NoError(t, err)
			assert.Empty(t, left)
		})
	}
}
