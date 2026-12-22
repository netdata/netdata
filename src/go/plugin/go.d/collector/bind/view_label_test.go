// SPDX-License-Identifier: GPL-3.0-or-later

package bind

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestViewLabel_AgentLengthLimit(t *testing.T) {
	// BIND accepts view names longer than the Agent's 799-byte label value limit.
	for _, prefix := range []string{strings.Repeat("a", 800), strings.Repeat(".", 300)} {
		a := viewLabel(prefix + "1")
		b := viewLabel(prefix + "2")
		assert.LessOrEqual(t, len(a), 799)
		assert.LessOrEqual(t, len(b), 799)
		assert.NotEqual(t, a, b)
	}
}
