// SPDX-License-Identifier: GPL-3.0-or-later

package openvpn_status_log

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/matcher"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

var allUsers = matcher.SimpleExpr{
	Includes: []string{"* *"},
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(
		t,
		&Collector{},
		readFile(t, "testdata/config.json"),
		readFile(t, "testdata/config.yaml"),
	)
}

func TestCollector_Init(t *testing.T) {
	for name, tc := range map[string]struct {
		config  Config
		wantErr string
	}{
		"default config": {
			config: New().Config,
		},
		"empty log path": {
			wantErr: "config validation: log_path is not set",
		},
		"invalid user pattern": {
			config: Config{
				LogPath: "/var/log/openvpn/status.log",
				PerUserStats: matcher.SimpleExpr{
					Includes: []string{"~ ["},
				},
			},
			wantErr: `per_user_stats: parse matcher "~ [" error`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Config = tc.config
			err := c.Init(t.Context())
			if tc.wantErr == "" {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, tc.wantErr)
			}
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	// The connection times count from this moment. It is after the recorded files in every time zone.
	now := time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)
	sinceUnix := func(sec int64) float64 {
		return now.Sub(time.Unix(sec, 0)).Seconds()
	}
	sinceLocal := func(value string) float64 {
		start, err := time.ParseInLocation(time.DateTime, value, time.Local)
		require.NoError(t, err)
		return now.Sub(start).Seconds()
	}

	for name, tc := range map[string]struct {
		path     string
		selector matcher.SimpleExpr
		want     map[string]float64
	}{
		"version 1, OpenVPN 2.4": {
			path:     "testdata/v2.4.12/version1.txt",
			selector: allUsers,
			want: map[string]float64{
				"active_clients": 5,
				"bytes_received": 15934,
				"bytes_sent":     23779,
				`user_bytes_received{username="john.doe@example.com"}`:  2788,
				`user_bytes_sent{username="john.doe@example.com"}`:      3465,
				`user_connection_time{username="john.doe@example.com"}`: sinceLocal("2026-12-24 20:58:30"),
				`user_bytes_received{username="Jane Q Public"}`:         2781,
				`user_bytes_sent{username="Jane Q Public"}`:             3321,
				`user_connection_time{username="Jane Q Public"}`:        sinceLocal("2026-12-24 20:58:30"),
				`user_bytes_received{username="Doe, John"}`:             2777,
				`user_bytes_sent{username="Doe, John"}`:                 3465,
				`user_connection_time{username="Doe, John"}`:            sinceLocal("2026-12-24 20:58:30"),
				`user_bytes_received{username="laptop-1"}`:              2776,
				`user_bytes_sent{username="laptop-1"}`:                  3321,
				`user_connection_time{username="laptop-1"}`:             sinceLocal("2026-12-24 20:58:30"),
			},
		},
		"version 1, OpenVPN 2.5": {
			path:     "testdata/v2.5.1/version1.txt",
			selector: allUsers,
			want: map[string]float64{
				"active_clients": 2,
				"bytes_received": 6168,
				"bytes_sent":     6369,
				`user_bytes_received{username="vpnclient"}`:   3084,
				`user_bytes_sent{username="vpnclient"}`:       3185,
				`user_connection_time{username="vpnclient"}`:  sinceLocal("2022-07-08 15:14:42"),
				`user_bytes_received{username="vpnclient2"}`:  3084,
				`user_bytes_sent{username="vpnclient2"}`:      3184,
				`user_connection_time{username="vpnclient2"}`: sinceLocal("2022-07-08 15:14:41"),
			},
		},
		"version 1 without clients": {
			path:     "testdata/v2.5.1/version1-no-clients.txt",
			selector: allUsers,
			want:     totals(0, 0, 0),
		},
		"version 2, OpenVPN 2.5": {
			path:     "testdata/v2.5.1/version2.txt",
			selector: allUsers,
			want: map[string]float64{
				"active_clients": 2,
				"bytes_received": 6241,
				"bytes_sent":     6369,
				`user_bytes_received{username="vpnclient"}`:   3084,
				`user_bytes_sent{username="vpnclient"}`:       3185,
				`user_connection_time{username="vpnclient"}`:  sinceUnix(1657281910),
				`user_bytes_received{username="vpnclient2"}`:  3157,
				`user_bytes_sent{username="vpnclient2"}`:      3184,
				`user_connection_time{username="vpnclient2"}`: sinceUnix(1657281909),
			},
		},
		"version 2, OpenVPN 2.6": {
			path:     "testdata/v2.6.14/version2.txt",
			selector: allUsers,
			want: map[string]float64{
				"active_clients": 5,
				"bytes_received": 24424,
				"bytes_sent":     34807,
				`user_bytes_received{username="john.doe@example.com"}`:  3983,
				`user_bytes_sent{username="john.doe@example.com"}`:      5061,
				`user_connection_time{username="john.doe@example.com"}`: sinceUnix(1798145913),
				`user_bytes_received{username="Jane Q Public"}`:         3972,
				`user_bytes_sent{username="Jane Q Public"}`:             4917,
				`user_connection_time{username="Jane Q Public"}`:        sinceUnix(1798145913),
				`user_bytes_received{username="Doe, John"}`:             3971,
				`user_bytes_sent{username="Doe, John"}`:                 5061,
				`user_connection_time{username="Doe, John"}`:            sinceUnix(1798145913),
				`user_bytes_received{username="laptop-1"}`:              3972,
				`user_bytes_sent{username="laptop-1"}`:                  4877,
				`user_connection_time{username="laptop-1"}`:             sinceUnix(1798145913),
			},
		},
		"version 2 without clients": {
			path:     "testdata/v2.5.1/version2-no-clients.txt",
			selector: allUsers,
			want:     totals(0, 0, 0),
		},
		"version 3, OpenVPN 2.5": {
			path:     "testdata/v2.5.1/version3.txt",
			selector: allUsers,
			want: map[string]float64{
				"active_clients": 2,
				"bytes_received": 7308,
				"bytes_sent":     7235,
				`user_bytes_received{username="vpnclient"}`:   3654,
				`user_bytes_sent{username="vpnclient"}`:       3618,
				`user_connection_time{username="vpnclient"}`:  sinceUnix(1657281058),
				`user_bytes_received{username="vpnclient2"}`:  3654,
				`user_bytes_sent{username="vpnclient2"}`:      3617,
				`user_connection_time{username="vpnclient2"}`: sinceUnix(1657281056),
			},
		},
		"version 3, OpenVPN 2.7": {
			path: "testdata/v2.7.10/version3.txt",
			selector: matcher.SimpleExpr{
				Includes: []string{"* john.*", "* laptop-*"},
				Excludes: []string{"= laptop-1"},
			},
			want: map[string]float64{
				"active_clients": 5,
				"bytes_received": 26061,
				"bytes_sent":     30149,
				`user_bytes_received{username="john.doe@example.com"}`:  4295,
				`user_bytes_sent{username="john.doe@example.com"}`:      4319,
				`user_connection_time{username="john.doe@example.com"}`: sinceUnix(1798145915),
			},
		},
		"version 3 without clients": {
			path:     "testdata/v2.5.1/version3-no-clients.txt",
			selector: allUsers,
			want:     totals(0, 0, 0),
		},
		"client or point-to-point tunnel": {
			path:     "testdata/v2.5.1/static-key.txt",
			selector: allUsers,
			want:     totals(0, 19265, 261631),
		},
		"without a user selector": {
			path: "testdata/v2.6.14/version2.txt",
			want: totals(5, 24424, 34807),
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				time.Sleep(time.Until(now))

				c := newTestCollector(t, tc.path, tc.selector)
				require.NoError(t, c.Check(t.Context()))
				assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

				got, err := collecttest.CollectScalarSeries(c)
				require.NoError(t, err)
				assert.Equal(t, tc.want, got)
				collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
			})
		})
	}
}

const (
	v1Start = "OpenVPN CLIENT LIST\nCommon Name,Real Address,Bytes Received,Bytes Sent,Connected Since\n"
	v1End   = "ROUTING TABLE\nVirtual Address,Common Name,Real Address,Last Ref\nEND\n"

	v2Start23 = "TITLE,OpenVPN 2.3.18\nHEADER,CLIENT_LIST,Common Name,Real Address,Virtual Address," +
		"Bytes Received,Bytes Sent,Connected Since,Connected Since (time_t),Username\n"
	v2Start26 = "TITLE,OpenVPN 2.6.14\nHEADER,CLIENT_LIST,Common Name,Real Address,Virtual Address," +
		"Virtual IPv6 Address,Bytes Received,Bytes Sent,Connected Since,Connected Since (time_t),Username," +
		"Client ID,Peer ID,Data Channel Cipher\n"
)

func TestCollector_CollectCommonNames(t *testing.T) {
	for name, tc := range map[string]struct {
		status   string
		wantName string
	}{
		"version 1, commas in the name": {
			status:   v1Start + "Doe, John, Jr,192.0.2.1:50000,11,22,\n" + v1End,
			wantName: "Doe, John, Jr",
		},
		"version 1, same name as the column": {
			status:   v1Start + "Common Name,192.0.2.1:50000,11,22,\n" + v1End,
			wantName: "Common Name",
		},
		"version 2, OpenVPN 2.3, comma in the name": {
			status:   v2Start23 + "CLIENT_LIST,Doe, John,192.0.2.1:50000,10.8.0.2,11,22,time,0,UNDEF\nEND\n",
			wantName: "Doe, John",
		},
		"version 2, OpenVPN 2.3, comma in the username": {
			status:   v2Start23 + "CLIENT_LIST,john,192.0.2.1:50000,10.8.0.2,11,22,time,0,doe, 1\nEND\n",
			wantName: "john",
		},
		"version 2, comma in the username": {
			status:   v2Start26 + "CLIENT_LIST,john,192.0.2.1:50000,10.8.0.2,,11,22,time,0,doe, 1,3,4,none\nEND\n",
			wantName: "john",
		},
		"version 2, commas in both names": {
			status: v2Start26 +
				"CLIENT_LIST,Doe, John, Jr,192.0.2.1:50000,10.8.0.2,,11,22,time,0,doe, 1,3,4,none\nEND\n",
			wantName: "Doe, John, Jr",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, writeStatusFile(t, tc.status), allUsers)
			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)

			want := totals(1, 11, 22)
			want[`user_bytes_received{username="`+tc.wantName+`"}`] = 11
			want[`user_bytes_sent{username="`+tc.wantName+`"}`] = 22
			assert.Equal(t, want, got)
		})
	}
}

func TestCollector_CollectConnectionTime(t *testing.T) {
	const metric = `user_connection_time{username="john"}`

	v1 := func(connectedSince string) string {
		return v1Start + "john,192.0.2.1:50000,11,22," + connectedSince + "\n" + v1End
	}
	v2 := func(connectedSince time.Time) string {
		return v2Start26 + fmt.Sprintf(
			"CLIENT_LIST,john,192.0.2.1:50000,10.8.0.2,,11,22,time,%d,UNDEF,3,4,none\nEND\n", connectedSince.Unix())
	}

	for name, tc := range map[string]struct {
		status func(now time.Time) string
		want   map[string]float64
	}{
		"version 1, OpenVPN 2.4": {
			status: func(now time.Time) string { return v1(now.Add(-time.Minute).Local().Format(time.ANSIC)) },
			want:   map[string]float64{metric: 60},
		},
		"version 1, OpenVPN 2.5": {
			status: func(now time.Time) string { return v1(now.Add(-time.Minute).Local().Format(time.DateTime)) },
			want:   map[string]float64{metric: 60},
		},
		"version 1, in the future": {
			status: func(now time.Time) string { return v1(now.Add(time.Hour).Local().Format(time.DateTime)) },
		},
		"version 1, unknown time format": {
			status: func(time.Time) string { return v1("yesterday") },
		},
		"version 2": {
			status: func(now time.Time) string { return v2(now.Add(-time.Minute)) },
			want:   map[string]float64{metric: 60},
		},
		"version 2, in the future": {
			status: func(now time.Time) string { return v2(now.Add(time.Hour)) },
		},
		"version 2, no time": {
			status: func(time.Time) string { return v2(time.Unix(0, 0)) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := newTestCollector(t, writeStatusFile(t, tc.status(time.Now())), allUsers)
				got, err := collecttest.CollectScalarSeries(c)
				require.NoError(t, err)

				want := totals(1, 11, 22)
				want[`user_bytes_received{username="john"}`] = 11
				want[`user_bytes_sent{username="john"}`] = 22
				maps.Copy(want, tc.want)
				assert.Equal(t, want, got)
			})
		})
	}
}

func TestCollector_CollectSeveralSessionsOfUser(t *testing.T) {
	for name, tc := range map[string]struct {
		lastConnected time.Duration // before now
		want          map[string]float64
	}{
		"all with a valid start time": {
			lastConnected: time.Minute,
			want:          map[string]float64{`user_connection_time{username="john"}`: 60},
		},
		"last one in the future": {
			lastConnected: -time.Hour,
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				row := func(received, sent int, connected time.Duration) string {
					since := time.Now().Add(-connected).Local().Format(time.DateTime)
					return fmt.Sprintf("john,192.0.2.1:50000,%d,%d,%s\n", received, sent, since)
				}
				status := v1Start + row(11, 22, 2*time.Hour) + row(30, 40, tc.lastConnected) + v1End

				c := newTestCollector(t, writeStatusFile(t, status), allUsers)
				got, err := collecttest.CollectScalarSeries(c)
				require.NoError(t, err)

				want := totals(2, 41, 62)
				want[`user_bytes_received{username="john"}`] = 30
				want[`user_bytes_sent{username="john"}`] = 40
				maps.Copy(want, tc.want)
				assert.Equal(t, want, got)
			})
		})
	}
}

func TestCollector_CollectWhileOpenVPNWrites(t *testing.T) {
	v1List := func(rows ...string) string { return v1Start + strings.Join(rows, "") + v1End }
	v2List := func(rows ...string) string { return v2Start26 + strings.Join(rows, "") + "END\n" }

	// OpenVPN has written the part of the new content up to writtenTo. The rest of the file is the previous content.
	for name, tc := range map[string]struct {
		before, after string
		writtenTo     string
		want          map[string]float64
	}{
		"version 1, longer row": {
			before:    v1List("john,192.0.2.1:50000,99,22,\n", "alice,192.0.2.2:50000,30,40,\n"),
			after:     v1List("john,192.0.2.1:50000,100,22,\n", "alice,192.0.2.2:50000,30,40,\n"),
			writtenTo: "100,22,\n",
			want: map[string]float64{
				"active_clients":                        2,
				"bytes_received":                        130,
				"bytes_sent":                            62,
				`user_bytes_received{username="john"}`:  100,
				`user_bytes_sent{username="john"}`:      22,
				`user_bytes_received{username="alice"}`: 30,
				`user_bytes_sent{username="alice"}`:     40,
			},
		},
		"version 1, shorter list": {
			before:    v1List("john,192.0.2.1:50000,11,22,\n", "alice,192.0.2.2:50000,30,40,\n"),
			after:     v1List("john,192.0.2.1:50000,11,22,\n"),
			writtenTo: "END\n",
			want: map[string]float64{
				"active_clients":                       1,
				"bytes_received":                       11,
				"bytes_sent":                           22,
				`user_bytes_received{username="john"}`: 11,
				`user_bytes_sent{username="john"}`:     22,
			},
		},
		"version 2, longer row": {
			before: v2List(
				"CLIENT_LIST,john,192.0.2.1:50000,10.8.0.2,,99,22,time,0,UNDEF,3,4,none\n",
				"CLIENT_LIST,alice,192.0.2.2:50000,10.8.0.3,,30,40,time,0,UNDEF,5,6,none\n",
			),
			after: v2List(
				"CLIENT_LIST,john,192.0.2.1:50000,10.8.0.2,,100,22,time,0,UNDEF,3,4,none\n",
				"CLIENT_LIST,alice,192.0.2.2:50000,10.8.0.3,,30,40,time,0,UNDEF,5,6,none\n",
			),
			writtenTo: "3,4,none\n",
			want: map[string]float64{
				"active_clients":                        2,
				"bytes_received":                        130,
				"bytes_sent":                            62,
				`user_bytes_received{username="john"}`:  100,
				`user_bytes_sent{username="john"}`:      22,
				`user_bytes_received{username="alice"}`: 30,
				`user_bytes_sent{username="alice"}`:     40,
			},
		},
		"client or point-to-point tunnel, longer row": {
			before:    "OpenVPN STATISTICS\nTCP/UDP read bytes,99\nTCP/UDP write bytes,22\nEND\n",
			after:     "OpenVPN STATISTICS\nTCP/UDP read bytes,100\nTCP/UDP write bytes,22\nEND\n",
			writtenTo: "read bytes,100\n",
			want:      totals(0, 100, 22),
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "status.log")
				write := func(content string) {
					assert.NoError(t, os.WriteFile(path, []byte(content), 0o600))
					assert.NoError(t, os.Chtimes(path, time.Now(), time.Now()))
				}

				written := strings.Index(tc.after, tc.writtenTo) + len(tc.writtenTo)
				write(tc.after[:written] + tc.before[written:])

				var writer sync.WaitGroup
				defer writer.Wait()
				writer.Go(func() {
					time.Sleep(time.Millisecond)
					write(tc.after)
				})

				c := newTestCollector(t, path, allUsers)
				got, err := collecttest.CollectScalarSeries(c)
				assert.NoError(t, err)
				assert.Equal(t, tc.want, got)
			})
		})
	}
}

func TestCollector_CollectDuringLongRewrite(t *testing.T) {
	for name, clockAhead := range map[string]time.Duration{
		"same clock":                        0,
		"clock of the file system is ahead": time.Hour,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "status.log")
				write := func(content string) {
					modTime := time.Now().Add(clockAhead)
					assert.NoError(t, os.WriteFile(path, []byte(content), 0o600))
					assert.NoError(t, os.Chtimes(path, modTime, modTime))
				}

				row := "john,192.0.2.1:50000,11,22,\n"
				write(v1Start + row + v1End)

				// The previous END line stays in the file until the rewrite is complete.
				var writer sync.WaitGroup
				defer writer.Wait()
				writer.Go(func() {
					time.Sleep(time.Millisecond) // do not write at the moment of a read
					for rows := 2; rows <= 100; rows++ {
						time.Sleep(10 * time.Millisecond)
						write(v1Start + strings.Repeat(row, rows) + v1End)
					}
				})

				c := newTestCollector(t, path, matcher.SimpleExpr{})
				got, err := collecttest.CollectScalarSeries(c)
				assert.EqualError(t, err, "read "+path+": the file keeps changing")
				assert.Empty(t, got)

				writer.Wait()
				got, err = collecttest.CollectScalarSeries(c)
				assert.NoError(t, err)
				assert.Equal(t, totals(100, 1100, 2200), got)
			})
		})
	}
}

func TestCollector_CollectFileTimeInFuture(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := writeStatusFile(t, v1Start+"john,192.0.2.1:50000,11,22,\n"+v1End)
		future := time.Now().Add(time.Hour)
		require.NoError(t, os.Chtimes(path, future, future))

		c := newTestCollector(t, path, matcher.SimpleExpr{})
		got, err := collecttest.CollectScalarSeries(c)
		require.NoError(t, err)
		assert.Equal(t, totals(1, 11, 22), got)
	})
}

func TestCollector_CollectLogsNoFileContent(t *testing.T) {
	const marker = "SYNTHETIC_FILE_CONTENT"
	path := writeStatusFile(t, v1Start+marker+","+marker+",11,22,"+marker+"\n"+v1End)

	var logs bytes.Buffer
	c := newTestCollector(t, path, allUsers)
	c.Logger = logger.NewWithWriter(&logs)
	for range 2 {
		_, err := collecttest.CollectScalarSeries(c)
		require.NoError(t, err)
	}
	assert.Equal(t, 1, strings.Count(logs.String(), "skipping the connection time"))
	assert.NotContains(t, logs.String(), marker)
}

func TestCollector_InvalidStatusFile(t *testing.T) {
	const v2Header = "TITLE,OpenVPN 2.6.14\nHEADER,CLIENT_LIST,"

	// Errors must not contain the values of the file, which is any file that the configuration names.
	for name, tc := range map[string]struct {
		status  string
		wantErr string
	}{
		"empty": {
			status:  "",
			wantErr: "the file is empty",
		},
		"another file": {
			status:  "root:secret:20000:0:99999:7:::\n",
			wantErr: "not an OpenVPN status file",
		},
		"line that is too long": {
			status:  v1Start + strings.Repeat("x", bufio.MaxScanTokenSize+1),
			wantErr: "bufio.Scanner: token too long",
		},
		"version 1, no end": {
			status:  v1Start + "john,192.0.2.1:50000,11,22,\n",
			wantErr: "the file is incomplete, it has no END line",
		},
		"version 1, short row": {
			status:  v1Start + "john,11,22,\n" + v1End,
			wantErr: "client list: 4 fields in a row, expected at least 5",
		},
		"version 1, received bytes": {
			status:  v1Start + "john,192.0.2.1:50000,secret,22,\n" + v1End,
			wantErr: `client list: invalid number in "Bytes Received"`,
		},
		"version 1, sent bytes": {
			status:  v1Start + "john,192.0.2.1:50000,11,-22,\n" + v1End,
			wantErr: `client list: invalid number in "Bytes Sent"`,
		},
		"version 2, no end": {
			status:  v2Start26,
			wantErr: "the file is incomplete, it has no END line",
		},
		"version 2, no header": {
			status:  "TITLE,OpenVPN 2.6.14\nCLIENT_LIST,john,11,22,0\nEND\n",
			wantErr: "client list: no header",
		},
		"version 2, missing column": {
			status:  v2Header + "Common Name,Bytes Received,Connected Since (time_t)\nEND\n",
			wantErr: `client list: no column "Bytes Sent"`,
		},
		"version 2, short row": {
			status:  v2Start23 + "CLIENT_LIST,john,11,22\nEND\n",
			wantErr: "client list: 3 fields in a row, expected at least 8",
		},
		"version 2, received bytes": {
			status:  v2Start23 + "CLIENT_LIST,john,192.0.2.1:50000,10.8.0.2,secret,22,time,0,UNDEF\nEND\n",
			wantErr: `client list: invalid number in "Bytes Received"`,
		},
		"version 2, comma in the name and invalid sent bytes": {
			status:  v2Start23 + "CLIENT_LIST,Doe, John,192.0.2.1:50000,10.8.0.2,11,secret,time,0,UNDEF\nEND\n",
			wantErr: `client list: invalid number in "Bytes Sent"`,
		},
		"version 2, connection time": {
			status:  v2Start23 + "CLIENT_LIST,john,192.0.2.1:50000,10.8.0.2,11,22,time,secret,UNDEF\nEND\n",
			wantErr: `client list: invalid number in "Connected Since (time_t)"`,
		},
		"client or point-to-point tunnel, received bytes": {
			status:  "OpenVPN STATISTICS\nTCP/UDP read bytes,secret\nTCP/UDP write bytes,22\nEND\n",
			wantErr: `invalid number in "TCP/UDP read bytes"`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := writeStatusFile(t, tc.status)
			c := newTestCollector(t, path, allUsers)
			wantErr := "parse " + path + ": " + tc.wantErr

			assert.EqualError(t, c.Check(t.Context()), wantErr)
			_, err := collecttest.CollectScalarSeries(c)
			assert.EqualError(t, err, wantErr)
		})
	}
}

func TestCollector_MissingStatusFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.log")
	c := newTestCollector(t, path, allUsers)

	err := c.Check(t.Context())
	assert.ErrorIs(t, err, fs.ErrNotExist)
	assert.ErrorContains(t, err, path)
}

func TestCollector_ContextCanceled(t *testing.T) {
	c := newTestCollector(t, "testdata/v2.5.1/version1.txt", allUsers)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	assert.ErrorIs(t, c.Check(ctx), context.Canceled)
	assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
}

func newTestCollector(t *testing.T, path string, selector matcher.SimpleExpr) *Collector {
	t.Helper()
	c := New()
	c.LogPath = path
	c.PerUserStats = selector
	require.NoError(t, c.Init(t.Context()))
	return c
}

// writeStatusFile creates a file that OpenVPN is not writing to.
func writeStatusFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "status.log")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	written := time.Now().Add(-time.Minute)
	require.NoError(t, os.Chtimes(path, written, written))
	return path
}

func totals(clients, received, sent float64) map[string]float64 {
	return map[string]float64{
		"active_clients": clients,
		"bytes_received": received,
		"bytes_sent":     sent,
	}
}
