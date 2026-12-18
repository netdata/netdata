// SPDX-License-Identifier: GPL-3.0-or-later

package ntpd

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"
)

// ntpdClient reads ntpd variables with NTP control messages (mode 6), the protocol of ntpq.
type ntpdClient interface {
	// systemVariables returns the variables of the daemon itself, which `ntpq -c readvar` shows.
	systemVariables() (map[string]string, error)
	// associations returns the IDs of the daemon's associations, its servers, peers and reference clocks, in
	// ascending order.
	associations() ([]uint16, error)
	// peerVariables returns the variables of one association.
	peerVariables(assocID uint16) (map[string]string, error)
	close()
}

// NTP control message layout (RFC 1305 appendix B), as ntpd and NTPsec implement it.
const (
	controlHeaderLen = 12
	controlMode      = 6
	modeMask         = 0x07
	// controlVersion is the NTP version of the requests, ntpq's default.
	controlVersion = 2

	opReadStatus    = 1
	opReadVariables = 2

	flagResponse = 0x80
	flagError    = 0x40
	flagMore     = 0x20
	opcodeMask   = 0x1f

	// readBufferSize is the receive buffer of NTPsec's ntpq. A reply datagram holds at most 468 data bytes after the
	// header, plus an optional MAC, so it never needs more.
	readBufferSize = 4096
)

func newControlClient(cfg Config) (ntpdClient, error) {
	conn, err := net.DialTimeout("udp", cfg.Address, cfg.Timeout.Duration())
	if err != nil {
		return nil, err
	}

	client := &controlClient{
		conn:    conn,
		timeout: cfg.Timeout.Duration(),
		buf:     make([]byte, readBufferSize),
	}

	return client, nil
}

type controlClient struct {
	conn     net.Conn
	timeout  time.Duration
	sequence uint16
	buf      []byte
}

func (c *controlClient) systemVariables() (map[string]string, error) {
	// Association ID 0 addresses the system variables.
	return c.peerVariables(0)
}

func (c *controlClient) associations() ([]uint16, error) {
	data, err := c.query(opReadStatus, 0)
	if err != nil {
		return nil, err
	}

	// Each association is its ID and its status word.
	if len(data)%4 != 0 {
		return nil, fmt.Errorf("association list has %d bytes, not a multiple of 4", len(data))
	}
	ids := make([]uint16, 0, len(data)/4)
	for entry := range slices.Chunk(data, 4) {
		ids = append(ids, binary.BigEndian.Uint16(entry))
	}
	slices.Sort(ids)

	return slices.Compact(ids), nil
}

func (c *controlClient) peerVariables(assocID uint16) (map[string]string, error) {
	data, err := c.query(opReadVariables, assocID)
	if err != nil {
		return nil, err
	}

	vars := parseVariables(data)
	if len(vars) == 0 {
		return nil, errors.New("reply has no variables")
	}

	return vars, nil
}

// query sends one request and returns the data of its reply, which ntpd can split into several datagrams. Datagrams
// that do not answer this request are skipped, such as a late reply to an earlier query that timed out.
func (c *controlClient) query(op uint8, assocID uint16) ([]byte, error) {
	if err := c.conn.SetDeadline(time.Now().Add(c.timeout)); err != nil {
		return nil, err
	}

	c.sequence++
	if _, err := c.conn.Write(controlRequest(op, c.sequence, assocID)); err != nil {
		return nil, err
	}

	var reply replyAssembly
	for {
		n, err := c.conn.Read(c.buf)
		if err != nil {
			return nil, err
		}

		frag, ok := parseFragment(c.buf[:n])
		if !ok || frag.opcode() != op || frag.sequence != c.sequence {
			continue
		}
		if frag.flags&flagError != 0 {
			return nil, daemonError(frag.status >> 8)
		}
		if int(frag.count) > len(frag.payload) {
			return nil, fmt.Errorf("reply fragment at offset %d claims %d data bytes but carries %d",
				frag.offset, frag.count, len(frag.payload))
		}

		if data, done := reply.add(frag); done {
			return data, nil
		}
	}
}

func (c *controlClient) close() {
	_ = c.conn.Close()
}

func controlRequest(op uint8, sequence, assocID uint16) []byte {
	req := make([]byte, controlHeaderLen)
	req[0] = controlVersion<<3 | controlMode
	req[1] = op
	binary.BigEndian.PutUint16(req[2:], sequence)
	binary.BigEndian.PutUint16(req[6:], assocID)
	return req
}

// fragment is one reply datagram. Its data starts at offset in the whole reply.
type fragment struct {
	flags    uint8
	sequence uint16
	status   uint16
	offset   uint16
	count    uint16
	payload  []byte // after the header: count data bytes, then padding and an optional MAC; add keeps the data only
}

// parseFragment decodes a reply datagram. It rejects datagrams too short for the header, of another mode, and
// requests.
func parseFragment(b []byte) (fragment, bool) {
	if len(b) < controlHeaderLen || b[0]&modeMask != controlMode || b[1]&flagResponse == 0 {
		return fragment{}, false
	}
	return fragment{
		flags:    b[1],
		sequence: binary.BigEndian.Uint16(b[2:]),
		status:   binary.BigEndian.Uint16(b[4:]),
		offset:   binary.BigEndian.Uint16(b[8:]),
		count:    binary.BigEndian.Uint16(b[10:]),
		payload:  b[controlHeaderLen:],
	}, true
}

func (f fragment) opcode() uint8 { return f.flags & opcodeMask }
func (f fragment) more() bool    { return f.flags&flagMore != 0 }
func (f fragment) end() int      { return int(f.offset) + int(f.count) }

// The error codes of NTP control replies, from ntp_control.h.
var daemonErrors = []string{
	"unspecified error",
	"permission denied",
	"bad request format",
	"unknown operation",
	"unknown association",
	"unknown variable",
	"bad variable value",
	"access restricted",
}

func daemonError(code uint16) error {
	desc := "unknown error"
	if int(code) < len(daemonErrors) {
		desc = daemonErrors[code]
	}
	return fmt.Errorf("ntpd replied with error %d (%s)", code, desc)
}

// replyAssembly joins the fragments of one reply by their offsets. They can arrive in any order, and a fragment that
// overlaps one already received is ignored, as ntpq does. The fragment without the more flag ends the reply, which
// is complete when the fragments cover it without gaps.
type replyAssembly struct {
	fragments []fragment
	size      int // the data bytes of all fragments
	end       int
	endSeen   bool
}

// add records a fragment and returns the reply data once the reply is complete.
func (r *replyAssembly) add(f fragment) ([]byte, bool) {
	// An empty fragment carries no data, but it can end the reply.
	if f.count > 0 {
		for _, prev := range r.fragments {
			if int(f.offset) < prev.end() && int(prev.offset) < f.end() {
				return nil, false
			}
		}
		// The read buffer is reused for the next datagram.
		f.payload = slices.Clone(f.payload[:f.count])
		r.fragments = append(r.fragments, f)
		r.size += int(f.count)
	}
	if !f.more() {
		r.end, r.endSeen = f.end(), true
	}

	if !r.endSeen || r.size != r.end {
		return nil, false
	}
	return r.join()
}

// join returns the reply data when the fragments cover it from the start to its end.
func (r *replyAssembly) join() ([]byte, bool) {
	slices.SortFunc(r.fragments, func(a, b fragment) int { return cmp.Compare(a.offset, b.offset) })

	data := make([]byte, 0, r.end)
	for _, f := range r.fragments {
		if int(f.offset) != len(data) {
			return nil, false
		}
		data = append(data, f.payload...)
	}

	return data, true
}

// parseVariables decodes the variable list of a read variables reply: name=value items separated by commas, with
// line breaks between some items. An item without a value has an empty one, and quotes around a value are removed,
// as ntpq shows them.
func parseVariables(data []byte) map[string]string {
	vars := make(map[string]string)
	text, closable := string(data), true
	for text != "" {
		var item string
		item, text, closable = nextItem(text, closable)
		addVariable(vars, item)
	}
	return vars
}

// nextItem splits the first item off text. A value that starts with a quote runs to its closing quote, the next one
// followed by a comma or the end, so it can contain commas, such as NTPsec's sys_var_list. Without a closing quote,
// it ends at the next comma like other values, which can hold stray quotes: a refid is copied from a server's packet.
// closable reports whether text can still hold a closing quote; once a search fails, later ones are skipped.
func nextItem(text string, closable bool) (item, rest string, stillClosable bool) {
	end := strings.IndexByte(text, ',')
	if end < 0 {
		end = len(text)
	}

	if eq := strings.IndexByte(text[:end], '='); eq >= 0 && closable {
		valueStart := len(text) - len(strings.TrimLeftFunc(text[eq+1:], isBlank))
		if valueStart < len(text) && text[valueStart] == '"' {
			if closing := closingQuote(text, valueStart+1); closing >= 0 {
				end = len(text)
				if i := strings.IndexByte(text[closing:], ','); i >= 0 {
					end = closing + i
				}
			} else {
				closable = false
			}
		}
	}

	if end == len(text) {
		return text, "", closable
	}
	return text[:end], text[end+1:], closable
}

// closingQuote returns the index of the first quote at or after from that only blanks separate from a comma or the
// end of text, or -1.
func closingQuote(text string, from int) int {
	for from < len(text) {
		n := strings.IndexByte(text[from:], '"')
		if n < 0 {
			return -1
		}
		quote := from + n
		after := strings.TrimLeftFunc(text[quote+1:], isBlank)
		if after == "" || after[0] == ',' {
			return quote
		}
		from = quote + 1
	}
	return -1
}

func addVariable(vars map[string]string, item string) {
	name, value, _ := strings.Cut(item, "=")
	name = strings.TrimFunc(name, isBlank)
	if name == "" {
		return
	}

	value = strings.TrimFunc(value, isBlank)
	if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
		value = value[1 : len(value)-1]
	}
	vars[name] = value
}

// isBlank matches spaces, line breaks and other control characters, which ntpd can leave between items.
func isBlank(r rune) bool {
	return r <= ' ' || r == 0x7f
}
