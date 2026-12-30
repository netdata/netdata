// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/netdata/netdata/go/plugins/pkg/buildinfo"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// Installed files, relative to the bundle directory.
const (
	attachClientDir   = "attach"
	attachClientClass = "NetdataAttach"
	agentJar          = "opentelemetry-javaagent.jar"
	agentExtension    = "netdata-javaagent-extension.jar"
	agentProperties   = "opentelemetry-javaagent.properties"
	launcherJar       = "netdata-java-start.jar"
	startFile         = "start.env"
	versionsFile      = "VERSIONS"
)

// sharedClasses have the checks that the Attach client shares with the launcher.
var sharedClasses = []string{"org/netdata/start/Eligibility", "org/netdata/start/Memory"}

// expectedVersions matches the file that packaging/java/build-bundle.cmake writes.
var expectedVersions = fmt.Sprintf(`Temurin JDK 21.0.12.1+1
OpenTelemetry Java agent 2.34.0
Netdata Java agent extension 2.0
Netdata Java protocol %d
`, protocol.Version)

const maxVersionsSize = 1024

// reinstall is the next step after a problem with the bundle.
const reinstall = ". Install Netdata again and restart it."

func bundleDir() string { return filepath.Join(buildinfo.StockDataDir, "java") }

func bundlePath(name string) string { return filepath.Join(bundleDir(), name) }

func checkBundle() error {
	if !filepath.IsAbs(bundleDir()) {
		return errors.New("Missing Java bundle path" + reinstall)
	}
	paths := []string{
		jvm.BundledJava(),
		bundlePath(versionsFile),
		bundlePath(agentJar),
		bundlePath(agentExtension),
		bundlePath(agentProperties),
		bundlePath(launcherJar),
		bundlePath(startFile),
	}
	for _, class := range append([]string{attachClientClass}, sharedClasses...) {
		paths = append(paths, bundlePath(filepath.Join(attachClientDir, class+".class")))
	}
	for _, path := range paths {
		if err := checkTrusted(path); err != nil {
			return err
		}
	}
	versions, err := procfs.ReadBounded(bundlePath(versionsFile), maxVersionsSize)
	if err != nil || string(versions) != expectedVersions {
		return errors.New("Incompatible Java monitoring bundle" + reinstall)
	}
	return nil
}

// checkTrusted requires that only root can replace the path or any of its parents.
func checkTrusted(path string) error {
	for {
		info, err := os.Lstat(path)
		if err != nil {
			return errors.New("A file of the Java monitoring bundle is missing" + reinstall)
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || st.Uid != 0 || info.Mode()&0022 != 0 || info.Mode()&os.ModeSymlink != 0 {
			return errors.New(path + " must belong to root, without write access for other users, and must not be a link")
		}
		parent := filepath.Dir(path)
		if parent == path {
			return nil
		}
		path = parent
	}
}
