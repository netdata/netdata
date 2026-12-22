// SPDX-License-Identifier: GPL-3.0-or-later

package ntpd

import (
	"bytes"
	"encoding/binary"
	"log"
	"maps"
	"net"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestControlClient_PeerVariables(t *testing.T) {
	// The daemon answers with these variables unless a test case replies otherwise.
	const reference = `leap=0, stratum=3, offset=-2.182851,` + "\r\n" +
		`sys_var_list="leap,stratum,offset,sys_var_list,version", version="ntpd ntpsec-1.2.4", tai=0` + "\r\n"
	referenceVars := map[string]string{
		"leap":         "0",
		"stratum":      "3",
		"offset":       "-2.182851",
		"sys_var_list": "leap,stratum,offset,sys_var_list,version",
		"version":      "ntpd ntpsec-1.2.4",
		"tai":          "0",
	}

	tests := map[string]struct {
		reply       func(req fakeRequest) [][]byte
		want        map[string]string
		wantErr     string
		wantTimeout bool
	}{
		"one datagram": {
			reply: func(req fakeRequest) [][]byte { return [][]byte{answer(req, reference)} },
			want:  referenceVars,
		},
		"fragments out of order with a duplicate and an overlap": {
			reply: func(req fakeRequest) [][]byte {
				frags := fragmented(req, reference, 16)
				last := len(frags) - 1
				duplicate := datagram(req, wireFlagMore, 0, 0, 16, strings.Repeat("x=", 8))
				overlap := datagram(req, wireFlagMore, 0, 8, 16, strings.Repeat("y=", 8))
				return append([][]byte{frags[last], frags[1], frags[0], duplicate, overlap}, frags[2:last]...)
			},
			want: referenceVars,
		},
		"empty fragments": {
			// An empty fragment carries nothing, even where another fragment starts or when it ends the reply.
			reply: func(req fakeRequest) [][]byte {
				frags := fragmented(req, reference, 16)
				last := len(frags) - 1
				frags[last][1] |= wireFlagMore
				empty := datagram(req, wireFlagMore, 0, 16, 0, "")
				end := datagram(req, 0, 0, len(reference), 0, "")
				return append(append(frags[:2:2], empty), append(frags[2:], end)...)
			},
			want: referenceVars,
		},
		"datagrams that do not answer the query": {
			reply: func(req fakeRequest) [][]byte {
				staleReq := fakeRequest{
					op:       req.op,
					sequence: req.sequence - 1,
					assocID:  req.assocID,
				}
				stale := answer(staleReq, "offset=1")
				staleError := datagram(staleReq, wireFlagError, 4<<8, 0, 0, "")
				otherOp := answer(fakeRequest{
					op:       wireOpReadStatus,
					sequence: req.sequence,
				}, "\x00\x01\x00\x00")
				request := answer(req, "offset=2")
				request[1] &^= wireFlagResponse
				otherMode := answer(req, "offset=3")
				otherMode[0] = 2<<3 | 3
				short := []byte{wireVersionMode, wireFlagResponse | req.op}
				return [][]byte{stale, staleError, otherOp, request, otherMode, short, answer(req, reference)}
			},
			want: referenceVars,
		},
		"malformed items": {
			reply: func(req fakeRequest) [][]byte {
				// A refid comes from the server's packet and can hold a stray quote; NTPsec sends a quoted srchost
				// after it.
				return [][]byte{answer(req, `refid="GPS, offset=-2.18,, flags ,=3,`+"\r\n"+
					` rootdisp=1=2, refid2=G"PS, srchost="a, b", tc=7`)}
			},
			want: map[string]string{
				"refid":    `"GPS`,
				"offset":   "-2.18",
				"flags":    "",
				"rootdisp": "1=2",
				"refid2":   `G"PS`,
				"srchost":  "a, b",
				"tc":       "7",
			},
		},
		"daemon error": {
			reply: func(req fakeRequest) [][]byte {
				return [][]byte{datagram(req, wireFlagError, 4<<8, 0, 0, "")}
			},
			wantErr: "ntpd replied with error 4 (unknown association)",
		},
		"fragments with a gap": {
			// The data bytes add up to the reply's length only because a fragment lies past its end.
			reply: func(req fakeRequest) [][]byte {
				frags := fragmented(req, reference, 16)
				past := datagram(req, wireFlagMore, 0, len(reference)+16, 16, strings.Repeat("z=", 8))
				return append(slices.Concat(frags[:1], frags[2:]), past)
			},
			wantTimeout: true,
		},
		"count beyond the datagram": {
			reply: func(req fakeRequest) [][]byte {
				return [][]byte{datagram(req, 0, 0, 0, 1500, "offset=1")}
			},
			wantErr: "reply fragment at offset 0 claims 1500 data bytes but carries 8",
		},
		"no variables": {
			reply:   func(req fakeRequest) [][]byte { return [][]byte{answer(req, "\r\n")} },
			wantErr: "reply has no variables",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			logged := captureLog(t)
			timeout := time.Second
			if tc.wantTimeout {
				timeout = 200 * time.Millisecond
			}
			client := newTestControlClient(t, serveControl(t, tc.reply), timeout)

			vars, err := client.peerVariables(5)

			if tc.wantTimeout {
				assert.ErrorIs(t, err, os.ErrDeadlineExceeded)
			} else if tc.wantErr != "" {
				assert.EqualError(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.want, vars)
			}
			assert.Empty(t, logged.String())
		})
	}
}

func TestControlClient_LateReplyToTimedOutQuery(t *testing.T) {
	// The daemon answers the first query only after the client gave up, right before it answers the second.
	var late fakeRequest
	addr := serveControl(t, func(req fakeRequest) [][]byte {
		if req.assocID == 1 {
			late = req
			return nil
		}
		return [][]byte{
			answer(late, "srcadr=203.0.113.1"),
			answer(req, "srcadr=203.0.113.2"),
		}
	})
	client := newTestControlClient(t, addr, 100*time.Millisecond)

	_, err := client.peerVariables(1)
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)

	vars, err := client.peerVariables(2)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"srcadr": "203.0.113.2"}, vars)
}

func TestControlClient_Associations(t *testing.T) {
	ids := func(n int) []uint16 {
		var out []uint16
		for id := range n {
			out = append(out, uint16(id+1))
		}
		return out
	}

	tests := map[string]struct {
		reply   func(req fakeRequest) [][]byte
		want    []uint16
		wantErr string
	}{
		"one datagram": {
			reply: (&fakeNTPD{
				assocs: ids(8),
			}).reply,
			// Ascending IDs make associations that share an address resolve the same way on every discovery.
			want: ids(8),
		},
		"fragments out of order": {
			// 130 associations take 520 bytes, more than the 468 data bytes of one datagram.
			reply: func(req fakeRequest) [][]byte {
				frags := (&fakeNTPD{
					assocs: ids(130),
				}).reply(req)
				slices.Reverse(frags)
				return frags
			},
			want: ids(130),
		},
		"partial entry": {
			reply:   func(req fakeRequest) [][]byte { return [][]byte{answer(req, "\x00\x01\x00\x00\x00\x02")} },
			wantErr: "association list has 6 bytes, not a multiple of 4",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			client := newTestControlClient(t, serveControl(t, tc.reply), time.Second)

			got, err := client.associations()

			if tc.wantErr != "" {
				assert.EqualError(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.want, got)
			}
		})
	}
}

func newTestControlClient(t *testing.T, addr string, timeout time.Duration) ntpdClient {
	t.Helper()
	client, err := newControlClient(Config{
		Address: addr,
		Timeout: confopt.Duration(timeout),
	})
	require.NoError(t, err)
	t.Cleanup(client.close)
	return client
}

// captureLog collects the output of the standard logger, which the plugin writes to its log.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	orig := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(orig) })
	return &buf
}

// NTP control protocol values of the fake daemon, independent of the client's own.
const (
	wireOpReadStatus    = 1
	wireOpReadVariables = 2
	wireFlagResponse    = 0x80
	wireFlagError       = 0x40
	wireFlagMore        = 0x20
	wireVersionMode     = 2<<3 | 6 // NTP version 2, mode 6 (control)
)

// fakeRequest is an NTP control request as the fake daemon sees it.
type fakeRequest struct {
	op       uint8
	sequence uint16
	assocID  uint16
}

// serveControl answers each NTP control request on a local UDP port with the datagrams that reply returns, and
// returns the address. reply runs on the server goroutine.
func serveControl(t *testing.T, reply func(req fakeRequest) [][]byte) string {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	go func() {
		buf := make([]byte, 1024)
		for {
			n, from, err := conn.ReadFrom(buf)
			if err != nil {
				return
			}
			if n < 12 {
				continue
			}
			req := fakeRequest{
				op:       buf[1] & 0x1f,
				sequence: binary.BigEndian.Uint16(buf[2:]),
				assocID:  binary.BigEndian.Uint16(buf[6:]),
			}
			for _, dgram := range reply(req) {
				_, _ = conn.WriteTo(dgram, from)
			}
		}
	}()

	return conn.LocalAddr().String()
}

// serveNTPD answers NTP control requests with the variables of daemon on a local UDP port and returns its address.
// It only reads daemon, which must not change while it serves.
func serveNTPD(t *testing.T, daemon *fakeNTPD) string {
	return serveControl(t, daemon.reply)
}

// reply answers like ntpd: unsorted associations, variables as a comma-separated list, an error for an unknown
// association, and datagrams of at most 468 data bytes.
func (f *fakeNTPD) reply(req fakeRequest) [][]byte {
	const maxData = 468

	switch req.op {
	case wireOpReadStatus:
		var data []byte
		for _, id := range slices.Backward(f.assocs) {
			data = binary.BigEndian.AppendUint16(data, id)
			data = binary.BigEndian.AppendUint16(data, 0)
		}
		return fragmented(req, string(data), maxData)
	case wireOpReadVariables:
		vars := f.system
		if req.assocID != 0 {
			vars = f.peers[req.assocID]
		}
		if vars == nil {
			return [][]byte{datagram(req, wireFlagError, 4<<8, 0, 0, "")}
		}
		var pairs []string
		for _, k := range slices.Sorted(maps.Keys(vars)) {
			pairs = append(pairs, k+"="+vars[k])
		}
		return fragmented(req, strings.Join(pairs, ", "), maxData)
	}
	return nil
}

// answer is a reply to req in one datagram.
func answer(req fakeRequest, data string) []byte {
	return datagram(req, 0, 0, 0, len(data), data)
}

// fragmented splits a reply to req into datagrams of at most size data bytes.
func fragmented(req fakeRequest, data string, size int) [][]byte {
	var out [][]byte
	for offset := 0; ; offset += size {
		end := min(offset+size, len(data))
		var flags uint8
		if end < len(data) {
			flags = wireFlagMore
		}
		out = append(out, datagram(req, flags, 0, offset, end-offset, data[offset:end]))
		if end == len(data) {
			return out
		}
	}
}

// datagram encodes a reply to req. flags adds the more and error bits; count is the data length that the header
// claims. ntpd pads the data to a multiple of 4 bytes.
func datagram(req fakeRequest, flags uint8, status uint16, offset, count int, data string) []byte {
	b := make([]byte, 12, 12+len(data)+3)
	b[0] = wireVersionMode
	b[1] = wireFlagResponse | flags | req.op
	binary.BigEndian.PutUint16(b[2:], req.sequence)
	binary.BigEndian.PutUint16(b[4:], status)
	binary.BigEndian.PutUint16(b[6:], req.assocID)
	binary.BigEndian.PutUint16(b[8:], uint16(offset))
	binary.BigEndian.PutUint16(b[10:], uint16(count))
	b = append(b, data...)
	for len(b)%4 != 0 {
		b = append(b, 0)
	}
	return b
}
