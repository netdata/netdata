// SPDX-License-Identifier: GPL-3.0-or-later

package filecheck

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

// discoverPaths returns the files and directories to monitor, sorted and without duplicates.
func (c *Collector) discoverPaths() (files, dirs []string) {
	files = c.expandPaths("files.include", c.Files.Include, func(path string, fi fs.FileInfo) bool {
		return fi.Mode().IsRegular() && !c.filesExclude.MatchString(path)
	})
	dirs = c.expandPaths("dirs.include", c.Dirs.Include, func(path string, fi fs.FileInfo) bool {
		return fi.IsDir() && !c.dirsExclude.MatchString(path)
	})
	return files, dirs
}

// expandPaths keeps a path without wildcards as it is, even when it does not exist, and replaces a pattern with the
// matches that keep accepts. Matches are checked with Lstat, so a pattern never selects a symbolic link.
func (c *Collector) expandPaths(
	option string,
	includes []string,
	keep func(path string, fi fs.FileInfo) bool,
) []string {
	var paths []string
	for _, include := range includes {
		if !hasGlobMeta(include) {
			paths = append(paths, include)
			continue
		}
		matches, err := filepath.Glob(include)
		if err != nil {
			c.Limit("filecheck:pattern:"+option+":"+include, 1, time.Hour).
				Warningf("%s: invalid pattern %q: %v", option, include, err)
			continue
		}
		for _, match := range matches {
			if fi, err := os.Lstat(match); err == nil && keep(match, fi) {
				paths = append(paths, match)
			}
		}
	}
	slices.Sort(paths)
	return slices.Compact(paths)
}

// hasGlobMeta reports whether path contains the wildcards of filepath.Match. On Windows the backslash is the path
// separator, not an escape.
func hasGlobMeta(path string) bool {
	magicChars := `*?[`
	if runtime.GOOS != "windows" {
		magicChars = `*?[\`
	}
	return strings.ContainsAny(path, magicChars)
}

// setMonitoredPaths makes files and dirs, both sorted and unique, the monitored paths. The template set and the
// instruments are kept while the paths stay the same, so only a change in the selection recompiles the charts.
func (c *Collector) setMonitoredPaths(files, dirs []string) error {
	samePath := func(m pathMetrics, path string) bool { return m.path == path }
	if c.templates != nil && slices.EqualFunc(c.files, files, samePath) && slices.EqualFunc(c.dirs, dirs, samePath) {
		return nil
	}

	entries := make([]chartengine.TemplateEntry, 0, len(files)+len(dirs))
	bind := func(kind string, group charttpl.Group, paths []string) []pathMetrics {
		metrics := make([]pathMetrics, 0, len(paths))
		for _, path := range paths {
			digest := pathDigest(path)
			metricPrefix := kind + "_" + digest
			entries = append(entries, pathTemplate(c.charts.namespace, group, metricPrefix, digest))
			metrics = append(metrics, c.newPathMetrics(kind, path, metricPrefix))
		}
		return metrics
	}
	fileMetrics := bind(fileKind, c.charts.file, files)
	dirMetrics := bind(dirKind, c.charts.dir, dirs)

	set, err := chartengine.NewTemplateSet(chartengine.TemplateSetSpec{
		Entries: entries,
	})
	if err != nil {
		return fmt.Errorf("compile chart templates: %w", err)
	}
	c.files, c.dirs, c.templates = fileMetrics, dirMetrics, set
	return nil
}
