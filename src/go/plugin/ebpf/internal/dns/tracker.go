// SPDX-License-Identifier: GPL-3.0-or-later

package dns

import (
	"cmp"
	"slices"
	"strings"
)

// QueryTimeoutUsec is the maximum time between admitting a question and
// producing its terminal timeout observation.
const QueryTimeoutUsec = 5_000_000

const (
	pendingLimit = 512
	flowLimit    = 1000
	flowTTLUsec  = 20_000_000
)

type questionKey struct {
	connection *tcpConnection
	server     [16]byte
	client     [16]byte
	domain     string
	clientPort uint16
	id         uint16
	queryType  uint16
	protocol   uint8
	ipVersion  uint8
}

type tracker struct {
	tcp        tcpStreams
	stats      Stats
	history    *historyCapture
	pending    map[questionKey]uint64
	nextExpiry uint64
	records    [flowLimit]Flow
	next       int
	count      int
}

func (t *tracker) query(key questionKey, now uint64) {
	if _, exists := t.pending[key]; exists {
		return
	}
	if len(t.pending) == pendingLimit {
		t.stats.PendingSkips++
		return
	}
	if t.pending == nil {
		t.pending = make(map[questionKey]uint64, pendingLimit)
	}
	t.pending[key] = now
	if t.history != nil {
		t.history.starts[key] = t.history.wallUsec
	}
	if key.connection != nil {
		key.connection.refs++
	}
	if t.nextExpiry == 0 {
		t.nextExpiry = now + QueryTimeoutUsec
	}
}

func (t *tracker) respond(key questionKey, now uint64, headerCode uint16, message []byte, questionEnd int) {
	start, exists := t.pending[key]
	if !exists {
		return
	}
	if c := key.connection; c != nil && c.aligned != nil {
		t.tcp.rememberAlignedReply(c, now)
	}
	t.removeQuestion(key)
	elapsed := now - start
	code := responseCode(message, questionEnd, headerCode)
	bucket := t.stats.recordReply(code, elapsed)
	// The live table retains its header-code encoding.
	t.record(key, now, elapsed, headerCode, false)
	if t.history != nil {
		t.history.reply(key, now, elapsed, bucket, code, message)
	}
}

func (t *tracker) removeQuestion(key questionKey) {
	delete(t.pending, key)
	if key.connection != nil {
		t.tcp.releaseConnection(key.connection)
	}
}

func (t *tracker) expire(now uint64) {
	t.tcp.expire(now)
	if t.nextExpiry == 0 || now < t.nextExpiry {
		return
	}
	type expiration struct {
		key      questionKey
		deadline uint64
	}
	var batch [pendingLimit]expiration
	expired := batch[:0]
	t.nextExpiry = 0
	for key, timestamp := range t.pending {
		deadline := timestamp + QueryTimeoutUsec
		if now >= deadline {
			t.removeQuestion(key)
			t.stats.Expirations++
			if t.history != nil || now-deadline <= flowTTLUsec {
				expired = append(expired, expiration{key: key, deadline: deadline})
			}
		} else if t.nextExpiry == 0 || deadline < t.nextExpiry {
			t.nextExpiry = deadline
		}
	}
	// A delayed scan can discover several deadlines in arbitrary map order.
	// Put both live and history expirations in acquisition-clock order.
	slices.SortFunc(expired, func(a, b expiration) int {
		return cmp.Compare(a.deadline, b.deadline)
	})
	for _, query := range expired {
		if now-query.deadline <= flowTTLUsec {
			t.record(query.key, query.deadline, 0, 0, true)
		}
		if t.history != nil {
			t.history.timeout(query.key, query.deadline)
		}
	}
}

func (t *tracker) record(key questionKey, completion, latency uint64, rcode uint16, timedOut bool) {
	t.records[t.next] = Flow{
		TimestampUsec: completion,
		LatencyUsec:   latency,
		ServerIP:      key.server,
		ClientIP:      key.client,
		Domain:        displayDomain(key.domain),
		ClientPort:    key.clientPort,
		QueryType:     key.queryType,
		RCode:         rcode,
		Protocol:      key.protocol,
		IPVersion:     key.ipVersion,
		TimedOut:      timedOut,
	}
	t.next = (t.next + 1) % flowLimit
	if t.count < flowLimit {
		t.count++
	}
}

func (t *tracker) snapshot(now uint64) []Flow {
	t.expire(now)
	start := (t.next - t.count + flowLimit) % flowLimit
	for t.count > 0 && now-t.records[start].TimestampUsec > flowTTLUsec {
		t.records[start] = Flow{}
		t.count--
		start = (start + 1) % flowLimit
	}
	if t.count == 0 {
		return nil
	}
	flows := make([]Flow, t.count)
	n := copy(flows, t.records[start:])
	copy(flows[n:], t.records[:])
	return flows
}

func displayDomain(name string) string {
	if name != "." {
		name = strings.TrimSuffix(name, ".")
	}
	i := 0
	for i < len(name) && displayDomainByte(name[i]) {
		i++
	}
	if i == len(name) {
		return name
	}

	var safe strings.Builder
	safe.Grow(len(name))
	safe.WriteString(name[:i])
	for ; i < len(name); i++ {
		c := name[i]
		switch {
		case c == '\\':
			// The decoder writes an escaped byte as either a quoted
			// character or a backslash followed by three decimal digits.
			safe.WriteByte('_')
			i++
			if i+2 < len(name) && '0' <= name[i] && name[i] <= '9' {
				i += 2
			}
		case displayDomainByte(c):
			safe.WriteByte(c)
		default:
			safe.WriteByte('_')
		}
	}
	return safe.String()
}

func displayDomainByte(c byte) bool {
	return 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '.' || c == '-' || c == '_'
}
