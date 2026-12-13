// SPDX-License-Identifier: GPL-3.0-or-later

package executable

import (
	"os"
	"path/filepath"
	"strings"
)

var (
	Name      string
	Directory string
)

func init() {
	path, err := os.Executable()
	if err != nil || path == "" {
		return
	}

	_, file := filepath.Split(path)
	Name = pluginName(file)

	fi, err := os.Lstat(path)
	if err != nil {
		return
	}

	if fi.Mode()&os.ModeSymlink != 0 {
		realPath, err := filepath.EvalSymlinks(path)
		if err != nil {
			return
		}
		Directory = filepath.Dir(realPath)
	} else {
		Directory = filepath.Dir(path)
	}
}

// pluginName derives the plugin name from the executable's file name. The
// name is part of identifiers that MUST be equal on every platform, so the
// Windows ".exe" suffix is dropped before ".plugin".
func pluginName(file string) string {
	name := strings.TrimSuffix(file, ".exe")
	name = strings.TrimSuffix(name, ".plugin")

	if strings.HasSuffix(name, ".test") {
		return "test"
	}
	if name == "godplugin" {
		return "go.d"
	}
	return name
}
