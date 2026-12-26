// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/netdata/netdata/go/plugins/pkg/buildinfo"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

const (
	javaAgentJar       = "opentelemetry-javaagent.jar"
	javaAgentExtension = "netdata-javaagent-extension.jar"
	javaAgentConfig    = "opentelemetry-javaagent.properties"
)

func bundle() string { return filepath.Join(buildinfo.StockDataDir, "java") }

func checkBundle() error {
	if !filepath.IsAbs(bundle()) {
		return errors.New("Missing Java bundle path")
	}
	for _, name := range []string{
		"runtime/bin/java", "attach/NetdataAttach.class", "VERSIONS",
		javaAgentJar, javaAgentExtension, javaAgentConfig,
	} {
		if err := trusted(filepath.Join(bundle(), name)); err != nil {
			return err
		}
	}
	versions, err := readBounded(filepath.Join(bundle(), "VERSIONS"), 1024)
	expected := fmt.Sprintf("Temurin JDK 21.0.12.1+1\nOpenTelemetry Java agent 2.34.0\nNetdata Java agent extension 1.0\nNetdata Java protocol %d\n", protocol.Version)
	if err != nil || string(versions) != expected {
		return errors.New("Incompatible Java monitoring bundle")
	}
	return nil
}

func trusted(path string) error {
	for {
		info, err := os.Lstat(path)
		if err != nil {
			return errors.New("bundled runtime is missing")
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || st.Uid != 0 || info.Mode()&0022 != 0 || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("bundled runtime must be root-owned and not writable by other users")
		}
		parent := filepath.Dir(path)
		if parent == path {
			return nil
		}
		path = parent
	}
}
