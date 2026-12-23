// SPDX-License-Identifier: GPL-3.0-or-later

package buildinfo

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/executable"
)

// The following variables are set at build time using linker flags.

// Version is the Netdata Agent version.
var Version = "v0.0.0"

// ReleaseVersion, ReleaseChannel and ReleaseRef identify an official release.
// All three are empty for ordinary developer builds; Version keeps its display format.
var ReleaseVersion, ReleaseChannel, ReleaseRef string

// UserConfigDir is the path to the user configuration directory.
var UserConfigDir = ""

// StockConfigDir is the path to the stock (default) configuration directory.
var StockConfigDir = ""

// StockDataDir is the path to the installed stock data directory.
var StockDataDir = "/usr/share/netdata"

// PluginsDir is the path to the installed plugins directory.
var PluginsDir = "/usr/libexec/netdata/plugins.d"

// NetdataBinDir is the path to the installed executables directory.
var NetdataBinDir = "/usr/sbin"

// CacheDir is the path to the Netdata cache directory.
var CacheDir = "/var/cache/netdata"

// DefaultVarLibDir is the fallback Netdata persistent state directory when
// builds or runtime environment do not provide a configured value.
const DefaultVarLibDir = "/var/lib/netdata"

// VarLibDir is the path to the Netdata persistent state directory.
var VarLibDir = DefaultVarLibDir

// DefaultLogDir is the fallback Netdata log directory when builds or runtime
// environment do not provide a configured value.
const DefaultLogDir = "/var/log/netdata"

// LogDir is the path to the Netdata log directory.
var LogDir = DefaultLogDir

// Info returns all build information as a single line of space-delimited
// key=value pairs using snake_case keys.
//
// This output is intended for external consumption. Callers must not assume a
// fixed set, order, or count of keys. New keys may be added over time as more
// build metadata becomes available, so parsers should ignore unknown keys to
// remain forward-compatible. Official builds include the complete optional
// release_version, release_channel and release_ref tuple.
func Info() string {
	info := fmt.Sprintf(
		"version=%s go_version=%s user_config_dir=%s stock_config_dir=%s stock_data_dir=%s plugins_dir=%s netdata_bin_dir=%s cache_dir=%s var_lib_dir=%s log_dir=%s",
		Version,
		runtime.Version(),
		UserConfigDir,
		StockConfigDir,
		StockDataDir,
		PluginsDir,
		NetdataBinDir,
		CacheDir,
		VarLibDir,
		LogDir,
	)
	if ReleaseVersion != "" && ReleaseChannel != "" && ReleaseRef != "" {
		info += fmt.Sprintf(" release_version=%s release_channel=%s release_ref=%s", ReleaseVersion, ReleaseChannel, ReleaseRef)
	}
	return info
}

func init() {
	if runtime.GOOS != "windows" {
		return
	}

	rewriteWindowsPaths(executable.Directory)
}

func rewriteWindowsPaths(execDir string) {
	if execDir == "" || PluginsDir == "" {
		return
	}

	// ----------------------------------------------------------------------------
	// 1. Detect install prefix on Windows
	//
	// We assume that on Windows the *running binary* lives inside PluginsDir.
	//
	// Example:
	//   execDir    = "C:/Program Files/Netdata/usr/libexec/netdata/plugins.d"
	//   PluginsDir = "/usr/libexec/netdata/plugins.d"
	//
	// By normalizing both paths to forward-slash format, we can test:
	//
	//   strings.HasSuffix(execDir, PluginsDir)  → true
	//
	// From that, we strip the suffix and recover the actual installation prefix:
	//
	//   prefix = "C:/Program Files/Netdata"
	//
	// If execDir does *not* end with PluginsDir, we simply do nothing — this keeps
	// development/testing environments safe where binaries are run outside the
	// expected layout.
	// ----------------------------------------------------------------------------
	normalized := filepath.ToSlash(execDir)
	suffix := filepath.ToSlash(PluginsDir)

	if !strings.HasSuffix(normalized, suffix) {
		return
	}

	// Extract the prefix by removing the suffix.
	//
	// Example:
	//   normalized = "C:/Program Files/Netdata/usr/libexec/netdata/plugins.d"
	//   suffix     = "/usr/libexec/netdata/plugins.d"
	//
	// → prefix = "C:/Program Files/Netdata"
	prefix := strings.TrimSuffix(normalized, suffix)
	prefix = strings.TrimSuffix(prefix, "/")

	installPrefix := filepath.FromSlash(prefix)

	// ----------------------------------------------------------------------------
	// 2. Rewrite all buildinfo paths as:
	//        <installPrefix> + <original buildinfo path as relative suffix>
	//
	// Example:
	//   NetdataBinDir build-time: "/usr/sbin"
	//   After rewrite:
	//       "C:\Program Files\Netdata\usr\sbin"
	//
	// Notes:
	//   • We must remove the *leading slash* from the build-time path, otherwise
	//     filepath.Join would treat it as absolute and ignore the prefix.
	//
	// Example of what we avoid:
	//     filepath.Join("C:\\Program Files\\Netdata", "/usr/sbin") →
	//         "\usr\sbin"   (WRONG — prefix lost!)
	//
	//   • Paths that were empty at build time should remain empty.
	// ----------------------------------------------------------------------------
	rebuild := func(p string) string {
		if p == "" {
			return ""
		}

		// Convert to slash form and trim the leading '/' so it becomes relative.
		//
		// Example:
		//   p  = "/usr/sbin"
		//   → s = "usr/sbin"
		//
		s := filepath.ToSlash(p)
		s = strings.TrimPrefix(s, "/")

		// Now prefix + relative suffix works reliably on Windows.
		//
		// Example:
		//   installPrefix = "C:\\Program Files\\Netdata"
		//   s = "usr/sbin"
		//   → result = "C:\\Program Files\\Netdata\\usr\\sbin"
		return filepath.Join(installPrefix, s)
	}

	UserConfigDir = rebuild(UserConfigDir)
	StockConfigDir = rebuild(StockConfigDir)
	StockDataDir = rebuild(StockDataDir)
	PluginsDir = rebuild(PluginsDir)
	NetdataBinDir = rebuild(NetdataBinDir)
	CacheDir = rebuild(CacheDir)
	VarLibDir = rebuild(VarLibDir)
	LogDir = rebuild(LogDir)
}
