// SPDX-License-Identifier: GPL-3.0-or-later

package group

import (
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

// publicLine returns a log line the job's log keeps as written when the job's configuration holds a secret
// reference, which otherwise replaces every line the group logs. The caller ensures the line holds no configured value
// but the group name, which is the job name and cannot hold a reference: a reference needs ':', which job names
// reject.
func publicLine(format string, args ...any) error {
	line := fmt.Sprintf(format, args...)
	return dyncfg.NewPublicError(line, errors.New(line))
}
