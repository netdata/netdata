// SPDX-License-Identifier: GPL-3.0-or-later

package filecheck

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

// Discovery returns sorted, unique paths. Keep the compiled set and bound
// instruments across scans as long as membership is unchanged.
func (c *Collector) setPaths(files, dirs []string) error {
	samePath := func(m pathMetrics, path string) bool { return m.path == path }
	if c.templates != nil && slices.EqualFunc(c.files, files, samePath) && slices.EqualFunc(c.dirs, dirs, samePath) {
		return nil
	}

	entries := make([]chartengine.TemplateEntry, 0, len(files)+len(dirs))
	bind := func(kind string, group charttpl.Group, paths []string) []pathMetrics {
		metrics := make([]pathMetrics, 0, len(paths))
		for _, path := range paths {
			sum := sha256.Sum256([]byte(path))
			digest := hex.EncodeToString(sum[:16])
			prefix := kind + "_" + digest
			entries = append(entries, pathTemplate(c.spec.ContextNamespace, group, prefix, digest))
			metrics = append(metrics, c.newPathMetrics(kind, path, prefix))
		}
		return metrics
	}

	fileMetrics := bind("file", c.spec.Groups[0], files)
	dirMetrics := bind("dir", c.spec.Groups[1], dirs)
	set, err := chartengine.NewTemplateSet(chartengine.TemplateSetSpec{Entries: entries})
	if err != nil {
		return fmt.Errorf("compile filecheck charts: %w", err)
	}
	c.files, c.dirs, c.templates = fileMetrics, dirMetrics, set
	return nil
}
