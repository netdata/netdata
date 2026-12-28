// SPDX-License-Identifier: GPL-3.0-or-later

package spigotmc

import (
	"errors"
	"regexp"
	"strconv"

	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

const (
	// cmdTPS returns the averages of the ticks per second and the memory of the Java heap:
	//
	//	TPS from last 1m, 5m, 15m: *20.0, 19.98, 19.5
	//	Current Memory Usage: 332/392 mb (Max: 6008 mb)
	//
	// Paper reports the memory only with the argument, and Spigot ignores it. Some versions of Paper write the mark
	// after the number: "20.0*". Purpur, which is based on Paper, puts an average of 5 seconds before the others.
	cmdTPS = "tps mem"

	// cmdList returns the number of players and their names:
	//
	//	There are 2 of a max of 50 players online: player1, player2
	//
	// The EssentialsX plugin replaces the command. It translates the reply and adds the number of hidden players:
	//
	//	There are 3/1 out of maximum 50 players online.
	cmdList = "list"
)

var (
	reDecoration = regexp.MustCompile(`§.|\*`) // color codes, and the mark of averages above 20

	reTPS     = regexp.MustCompile(`(?m)(\d+\.\d+), (\d+\.\d+), (\d+\.\d+)$`) // the last three averages of the line
	reMemory  = regexp.MustCompile(`(\d+)/(\d+) mb`)
	rePlayers = regexp.MustCompile(`(\d+)(?:/(\d+))?[^\d\n]+\d`) // ends in the maximum: "12/50" has no hidden players
)

type serverStats struct {
	players         float64 // visible and hidden
	tps1min         float64
	tps5min         float64
	tps15min        float64
	memoryUsed      float64 // bytes
	memoryAllocated float64 // bytes
}

// parseServerStats reads the replies to cmdTPS and cmdList. Its errors leave out the replies, because the one to
// cmdList has the names of the players.
func parseServerStats(tpsReply, listReply string) (*serverStats, error) {
	const mib = 1024 * 1024

	tpsReply = reDecoration.ReplaceAllString(tpsReply, "")
	listReply = reDecoration.ReplaceAllString(listReply, "")

	tps, ok := matchNumbers(reTPS, tpsReply)
	if !ok {
		return nil, publicError("the reply to 'tps mem' has no averages")
	}
	memory, ok := matchNumbers(reMemory, tpsReply)
	if !ok {
		return nil, publicError("the reply to 'tps mem' has no memory usage")
	}
	players, ok := matchNumbers(rePlayers, listReply)
	if !ok {
		return nil, publicError("the reply to 'list' has no number of players")
	}

	return &serverStats{
		players:         players[0] + players[1],
		tps1min:         tps[0],
		tps5min:         tps[1],
		tps15min:        tps[2],
		memoryUsed:      memory[0] * mib,
		memoryAllocated: memory[1] * mib,
	}, nil
}

// matchNumbers returns the numbers that the groups of the pattern match. An absent optional number is 0.
func matchNumbers(re *regexp.Regexp, reply string) ([]float64, bool) {
	match := re.FindStringSubmatch(reply)
	if match == nil {
		return nil, false
	}

	numbers := make([]float64, len(match)-1)
	for i, s := range match[1:] {
		if s == "" {
			continue
		}
		v, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return nil, false
		}
		numbers[i] = v
	}
	return numbers, true
}

// publicError returns an error whose message stays visible for jobs that use secret references.
func publicError(message string) error { return dyncfg.NewPublicError(message, errors.New(message)) }
