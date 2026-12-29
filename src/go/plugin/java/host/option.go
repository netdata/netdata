// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
)

// optionFile adds the launch option to a service. The user creates it with the command
// that the Function shows. Netdata only reads it.
const optionFile = "netdata-java.conf"

const maxOptionFile = 4096

// unitDir has the units of the administrator.
const unitDir = "/etc/systemd/system"

// optionFiles returns the files of all services, each with the time of its last change.
func optionFiles(dir string) []string {
	paths, _ := filepath.Glob(filepath.Join(dir, "*.d", optionFile))
	var files []string
	for _, path := range paths {
		if info, err := os.Stat(path); err == nil {
			files = append(files, path+" "+info.ModTime().String())
		}
	}
	return files
}

// option tells whether the launch option of the service can have reached a JVM.
type option int

const (
	// noOption also stands for a file that Netdata cannot read.
	noOption option = iota
	// laterOption was added after the JVM has started.
	laterOption
	// lostOption was there before, but the JVM has no agent.
	lostOption
)

// optionReader reads each file once per list.
type optionReader struct {
	dir   string
	now   time.Time
	added map[string]time.Time
}

func (r *optionReader) read(p jvm.Process) option {
	if !validUnit.MatchString(p.Unit) {
		return noOption
	}
	added, ok := r.added[p.Unit]
	if !ok {
		added = optionAdded(filepath.Join(r.dir, p.Unit+".d", optionFile))
		if r.added == nil {
			r.added = make(map[string]time.Time)
		}
		r.added[p.Unit] = added
	}
	switch {
	case added.IsZero():
		return noOption
	case added.After(r.now.Add(-p.Age)):
		return laterOption
	default:
		return lostOption
	}
}

// optionAdded returns when the file got the launch option, or the zero time.
func optionAdded(path string) time.Time {
	info, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	content, err := procfs.ReadBounded(path, maxOptionFile)
	if err != nil || !slices.Contains(strings.Split(string(content), "\n"), environmentLine()) {
		return time.Time{}
	}
	return info.ModTime()
}

// environmentLine reads the launch option from a file, so that a removal of java.plugin
// ends the option of every service.
func environmentLine() string { return "EnvironmentFile=-" + jvm.BundledStartFile() }
