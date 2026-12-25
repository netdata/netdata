// SPDX-License-Identifier: GPL-3.0-or-later

package unbound

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

// threadStatNames are the statistics of a thread, after the "threadN." prefix. Those with the "total." prefix combine
// all threads.
var threadStatNames = []string{
	"num.queries",
	"num.queries_ip_ratelimited",
	"num.cachehits",
	"num.cachemiss",
	"num.prefetch",
	"num.expired",
	"num.zero_ttl", // the name of num.expired in old versions
	"num.recursivereplies",
	"num.dnscrypt.crypted",
	"num.dnscrypt.cert",
	"num.dnscrypt.cleartext",
	"num.dnscrypt.malformed",
	"requestlist.avg",
	"requestlist.max",
	"requestlist.overwritten",
	"requestlist.exceeded",
	"requestlist.current.all",
	"requestlist.current.user",
	"recursion.time.avg",
	"recursion.time.median",
	"tcpusage",
}

// serverStatNames are the statistics of the whole server. All but the uptime need "extended-statistics: yes".
var serverStatNames = []string{
	"time.up",
	"mem.cache.message",
	"mem.cache.rrset",
	"mem.cache.dnscrypt_nonce",
	"mem.cache.dnscrypt_shared_secret",
	"mem.mod.iterator",
	"mem.mod.respip",
	"mem.mod.validator",
	"mem.mod.subnet",
	"mem.mod.ipsecmod",
	"mem.streamwait",
	"infra.cache.count",
	"key.cache.count",
	"msg.cache.count",
	"rrset.cache.count",
	"dnscrypt_nonce.cache.count",
	"dnscrypt_shared_secret.cache.count",
	"num.query.flags.QR",
	"num.query.flags.AA",
	"num.query.flags.TC",
	"num.query.flags.RD",
	"num.query.flags.RA",
	"num.query.flags.Z",
	"num.query.flags.AD",
	"num.query.flags.CD",
}

// dnsStatNames are the statistics with a count for each DNS type, class, opcode or response code. They need
// "extended-statistics: yes".
var dnsStatNames = []string{
	"num.query.type",
	"num.query.class",
	"num.query.opcode",
	"num.answer.rcode",
}

// dnsStat is one count of num.query.type and the like. Unbound reports it as "num.query.type.AAAA".
type dnsStat struct {
	name  string // num.query.type
	value string // AAAA
}

// serverStats holds the charted statistics of one reply.
type serverStats struct {
	server  map[string]float64
	total   map[string]float64
	threads map[string]map[string]float64 // by thread, such as "thread0"
	dns     map[dnsStat]float64
}

func newServerStats() *serverStats {
	return &serverStats{
		server:  make(map[string]float64),
		total:   make(map[string]float64),
		threads: make(map[string]map[string]float64),
		dns:     make(map[dnsStat]float64),
	}
}

// addLine adds a "name=value" line of the reply. Unbound sends a line without a value when it rejects the command, such
// as "error version mismatch".
func (s *serverStats) addLine(line string) error {
	name, text, ok := strings.Cut(line, "=")
	if !ok {
		return fmt.Errorf("unexpected reply: %q", line)
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return fmt.Errorf("unexpected value: %q", line)
	}
	// Charts keep whole numbers: recursion times in milliseconds, the average request list in thousandths of a query.
	if strings.HasSuffix(name, ".avg") || strings.HasSuffix(name, ".median") {
		value *= 1000
	}
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return fmt.Errorf("unexpected value: %q", line)
	}

	s.add(name, value)

	return nil
}

func (s *serverStats) add(name string, value float64) {
	if slices.Contains(serverStatNames, name) {
		s.server[name] = value
		return
	}
	if stat, ok := parseDNSStat(name); ok {
		s.dns[stat] = value
		return
	}

	owner, name, _ := strings.Cut(name, ".")
	if !slices.Contains(threadStatNames, name) {
		return
	}
	switch {
	case owner == "total":
		s.total[name] = value
	case isThread(owner):
		if s.threads[owner] == nil {
			s.threads[owner] = make(map[string]float64)
		}
		s.threads[owner][name] = value
	}
}

func parseDNSStat(name string) (dnsStat, bool) {
	for _, statName := range dnsStatNames {
		if value, ok := strings.CutPrefix(name, statName+"."); ok && value != "" {
			return dnsStat{
				name:  statName,
				value: value,
			}, true
		}
	}
	return dnsStat{}, false
}

func isThread(owner string) bool {
	number, ok := strings.CutPrefix(owner, "thread")
	if !ok {
		return false
	}
	_, err := strconv.ParseUint(number, 10, 32)
	return err == nil
}

// zeroAverages is for polls without new recursive queries.
func (s *serverStats) zeroAverages() {
	zero := func(stats map[string]float64) {
		for _, name := range []string{"requestlist.avg", "recursion.time.avg", "recursion.time.median"} {
			if _, ok := stats[name]; ok {
				stats[name] = 0
			}
		}
	}

	zero(s.total)
	for _, stats := range s.threads {
		zero(stats)
	}
}
