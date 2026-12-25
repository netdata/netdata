// SPDX-License-Identifier: GPL-3.0-or-later

package spigotmc

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

const (
	tpsReply = "§6TPS from last 1m, 5m, 15m: §a*20.0, §a19.5, §e17.25\n" +
		"§6Current Memory Usage: §a332/392 mb (Max: 6008 mb)\n"
	listReply = "There are 2 of a max of 50 players online: player1, player2\n"
)

func TestParseServerStats(t *testing.T) {
	stats, err := parseServerStats(tpsReply, listReply)
	require.NoError(t, err)
	assert.Equal(t, &serverStats{
		players:         2,
		tps1min:         20,
		tps5min:         19.5,
		tps15min:        17.25,
		memoryUsed:      332 * 1024 * 1024,
		memoryAllocated: 392 * 1024 * 1024,
	}, stats)
}

func TestParseServerStats_TPS(t *testing.T) {
	const memoryLine = "§6Current Memory Usage: §a332/392 mb (Max: 6008 mb)\n"

	for name, tc := range map[string]struct {
		tpsReply string
		want     [3]float64
	}{
		"Spigot": {
			tpsReply: "§6TPS from last 1m, 5m, 15m: §a*20.0, §a19.98, §e17.5\n" + memoryLine,
			want:     [3]float64{20, 19.98, 17.5},
		},
		"Paper 1.16": {
			tpsReply: "§6TPS from last 1m, 5m, 15m: §a*20.0, §a19.98, §e17.5\n" + memoryLine +
				"§cWarning: §6 Memory usage on modern garbage collectors is not a stable value and it is perfectly " +
				"normal to see it reach max. Please do not pay it much attention.\n",
			want: [3]float64{20, 19.98, 17.5},
		},
		"Paper 1.19, the mark is after the number": {
			tpsReply: "§6TPS from last 1m, 5m, 15m: §a20.0*, §a19.98, §a20.0*\n" + memoryLine,
			want:     [3]float64{20, 19.98, 20},
		},
		"Paper 26, one decimal and no limit": {
			tpsReply: "§6TPS from last 1m, 5m, 15m: §a20.1, §a20.0, §e17.5\n" + memoryLine,
			want:     [3]float64{20.1, 20, 17.5},
		},
		"Purpur, 5 second average": {
			tpsReply: "§6TPS from last 5s, 1m, 5m, 15m: §c9.87, §a18.76, §a19.98, §a20.0\n" + memoryLine,
			want:     [3]float64{18.76, 19.98, 20},
		},
		"Purpur, 5 second average and marks": {
			tpsReply: "§6TPS from last 5s, 1m, 5m, 15m: §c9.87*, §a18.76*, §a19.98*, §a20.0*\n" + memoryLine,
			want:     [3]float64{18.76, 19.98, 20},
		},
	} {
		t.Run(name, func(t *testing.T) {
			stats, err := parseServerStats(tc.tpsReply, listReply)
			require.NoError(t, err)
			assert.Equal(t, tc.want, [3]float64{stats.tps1min, stats.tps5min, stats.tps15min})
			assert.EqualValues(t, 332*1024*1024, stats.memoryUsed)
			assert.EqualValues(t, 392*1024*1024, stats.memoryAllocated)
		})
	}
}

func TestParseServerStats_Players(t *testing.T) {
	for name, tc := range map[string]struct {
		listReply string
		want      float64
	}{
		"no players": {
			listReply: "There are 0 of a max of 50 players online: \n",
			want:      0,
		},
		"player name with digits": {
			listReply: "There are 1 of a max of 50 players online: 77player99\n",
			want:      1,
		},
		"EssentialsX": {
			listReply: "§6There are §c13§6 out of maximum §c50§6 players online.\n§6default§r: player1\n",
			want:      13,
		},
		"EssentialsX, hidden players": {
			listReply: "§6There are §c3§6/§c1§6 out of maximum §c50§6 players online.\n",
			want:      4,
		},
		"EssentialsX, Chinese": {
			listReply: "§6当前有 §c8§6 个玩家在线,最大在线人数为 §c50§6 个玩家.\n",
			want:      8,
		},
		"EssentialsX, Estonian, the second number is the maximum": {
			listReply: "§6Võrgus on §c12§6/§c50§6 mängijat.\n",
			want:      12,
		},
	} {
		t.Run(name, func(t *testing.T) {
			stats, err := parseServerStats(tpsReply, tc.listReply)
			require.NoError(t, err)
			assert.Equal(t, tc.want, stats.players)
		})
	}
}

func TestParseServerStats_UnexpectedReply(t *testing.T) {
	const unknownCommand = "Unknown or incomplete command, see below for error\n"

	for name, tc := range map[string]struct {
		tpsReply  string
		listReply string
		wantErr   string
	}{
		"tps, empty": {
			listReply: listReply,
			wantErr:   "the reply to 'tps mem' has no averages",
		},
		"tps, unknown command": {
			tpsReply:  unknownCommand,
			listReply: listReply,
			wantErr:   "the reply to 'tps mem' has no averages",
		},
		"tps, no memory usage": {
			tpsReply:  "§6TPS from last 1m, 5m, 15m: §a20.0, §a20.0, §a20.0\n",
			listReply: listReply,
			wantErr:   "the reply to 'tps mem' has no memory usage",
		},
		"list, empty": {
			tpsReply: tpsReply,
			wantErr:  "the reply to 'list' has no number of players",
		},
		"list, unknown command": {
			tpsReply:  tpsReply,
			listReply: unknownCommand,
			wantErr:   "the reply to 'list' has no number of players",
		},
	} {
		t.Run(name, func(t *testing.T) {
			stats, err := parseServerStats(tc.tpsReply, tc.listReply)
			require.EqualError(t, err, tc.wantErr)
			assert.Nil(t, stats)
			public, _ := dyncfg.PublicMessage(err)
			assert.Equal(t, tc.wantErr, public)
		})
	}
}
