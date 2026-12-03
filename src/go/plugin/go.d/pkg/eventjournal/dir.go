// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/buildinfo"
)

const (
	logDirEnv     = "NETDATA_LOG_DIR"
	defaultLogDir = "/var/log/netdata"
)

// LogDir returns the Netdata log directory: NETDATA_LOG_DIR, then the build-time log directory, then
// /var/log/netdata.
func LogDir() string {
	if dir := strings.TrimSpace(os.Getenv(logDirEnv)); dir != "" {
		return filepath.Clean(dir)
	}
	if dir := strings.TrimSpace(buildinfo.LogDir); dir != "" {
		return filepath.Clean(dir)
	}
	return defaultLogDir
}

// NamespaceDir returns the directory that holds every stream of one consumer.
func NamespaceDir(namespace string) string {
	return filepath.Join(LogDir(), namespace)
}

// StreamDir returns the directory of one owner's stream. The caller MUST validate owner as a single path segment
// (a job name); it becomes a filesystem path component.
func StreamDir(namespace, owner string) string {
	return filepath.Join(NamespaceDir(namespace), owner)
}

// ValidateLogDir checks that the log directory exists and is a directory. It never creates it: a missing log
// directory means the Agent's logging layout is unusable. A missing directory error matches fs.ErrNotExist.
func ValidateLogDir() error {
	logDir := LogDir()
	info, err := os.Stat(logDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return &missingLogDirError{
				dir: logDir,
			}
		}
		return fmt.Errorf("stat Netdata log directory %s: %w", logDir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("Netdata log path %s is not a directory", logDir)
	}
	return nil
}

type missingLogDirError struct {
	dir string
}

func (e *missingLogDirError) Error() string {
	return fmt.Sprintf("Netdata log directory %s does not exist", e.dir)
}

func (e *missingLogDirError) Unwrap() error { return fs.ErrNotExist }
