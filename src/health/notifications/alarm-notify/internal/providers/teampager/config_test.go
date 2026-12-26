// SPDX-License-Identifier: GPL-3.0-or-later

package teampager

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/netdata/netdata/src/health/notifications/alarm-notify/internal/testutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIncidentConfiguration(t *testing.T) {
	file := "${file:" + filepath.Join(t.TempDir(), "unread") + "}"
	url := "https://example.com/webhooks/org?scheduleId=board"
	for name, test := range map[string]struct {
		dst Config
		err string
	}{
		"TeamPager URL":               {dst: Config{URL: url, WebhookKey: "synthetic-key"}},
		"TeamPager local":             {dst: Config{URL: "http://localhost:8080/webhooks/org", WebhookKey: "synthetic-key"}},
		"TeamPager environment":       {dst: Config{URL: "${env:UNREAD_URL}", WebhookKey: "${env:UNREAD_KEY}"}},
		"TeamPager files":             {dst: Config{URL: file, WebhookKey: file}},
		"TeamPager missing URL":       {dst: Config{WebhookKey: "synthetic-key"}, err: "absolute HTTP(S)"},
		"TeamPager relative URL":      {dst: Config{URL: "/webhooks/org", WebhookKey: "synthetic-key"}, err: "absolute HTTP(S)"},
		"TeamPager user info":         {dst: Config{URL: "https://user:synthetic-key@example.com", WebhookKey: "synthetic-key"}, err: "user information"},
		"TeamPager fragment":          {dst: Config{URL: "https://example.com/#synthetic-key", WebhookKey: "synthetic-key"}, err: "fragment"},
		"TeamPager URL interpolation": {dst: Config{URL: "https://example.com/${env:ORG}", WebhookKey: "synthetic-key"}, err: "secret reference"},
		"TeamPager missing key":       {dst: Config{URL: url}, err: "webhook_key must be nonempty"},
		"TeamPager key spaces":        {dst: Config{URL: url, WebhookKey: "synthetic-key "}, err: "without whitespace"},
		"TeamPager key Unicode":       {dst: Config{URL: url, WebhookKey: "synthetic-key界"}, err: "printable ASCII"},
		"TeamPager key interpolation": {dst: Config{URL: url, WebhookKey: "synthetic-key${env:KEY}"}, err: "secret reference"},
	} {
		t.Run(name, func(t *testing.T) {
			want := testutil.Document[Config]{Version: 1, Destinations: map[string]Config{"incident": test.dst}}
			data, err := marshalConfig(want)
			require.NoError(t, err)
			got, err := readConfig(strings.NewReader(string(data)))
			if test.err != "" {
				require.ErrorContains(t, err, test.err)
				assert.NotContains(t, err.Error(), "synthetic-key")
				assert.Equal(t, testutil.Document[Config]{}, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
}
