// SPDX-License-Identifier: GPL-3.0-or-later

package protocol

import (
	"bufio"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	familyDual    = "IPv4+IPv6"
	familyIPv4    = "IPv4"
	familyUnknown = "Unknown"
)

// Sample is one observation of the transport stack in the monitored PID 1's
// network namespace. A nil measurement has no valid current value.
type Sample struct {
	Available bool
	Family    string
	Namespace string

	TCPReceived      *float64
	TCPSent          *float64
	TCPErrors        *float64
	TCPActive        *float64
	TCPEstablished   *uint64
	TCPPassive       *float64
	TCPReset         *float64
	TCPSegments      *float64
	TCPRetransmitted *float64

	UDPReceived *float64
	UDPSent     *float64
	UDPErrors   *float64
	UDPNoPort   *float64
}

type counters map[string]uint64

type observation struct {
	source    os.FileInfo
	taken     time.Time
	family    string
	namespace string
	tcp       counters
	udp4      counters
	udp6      counters
}

// Sampler tracks consecutive observations for a single socket job.
type Sampler struct {
	hostPrefix string
	now        func() time.Time
	previous   observation
}

func NewSampler(hostPrefix string) *Sampler {
	return &Sampler{hostPrefix: hostPrefix, now: time.Now}
}

// Sample observes the monitored host's current counters and advances the baseline.
func (s *Sampler) Sample() Sample {
	prev := s.previous
	curr := s.observe()
	s.previous = curr

	result := Sample{
		Available: curr.hasCounters(),
		Family:    curr.family,
		Namespace: curr.namespace,
	}
	if established, ok := curr.tcp["CurrEstab"]; ok {
		result.TCPEstablished = &established
	}

	elapsed := curr.taken.Sub(prev.taken).Seconds()
	if elapsed <= 0 || !sameSource(prev, curr) {
		return result
	}

	// The TCP MIB is shared across families. A missing snmp6 observation
	// only limits UDP coverage unless the confirmed IPv4-only state changes.
	if (prev.family == familyIPv4) == (curr.family == familyIPv4) {
		tcp := counterDeltas(prev.tcp, curr.tcp)
		result.TCPReceived = rate(elapsed, "InSegs", tcp)
		result.TCPSent = rate(elapsed, "OutSegs", tcp)
		result.TCPErrors = rate(elapsed, "InErrs", tcp)
		result.TCPActive = rate(elapsed, "ActiveOpens", tcp)
		result.TCPPassive = rate(elapsed, "PassiveOpens", tcp)
		result.TCPReset = rate(elapsed, "EstabResets", tcp)
		result.TCPRetransmitted = rate(elapsed, "RetransSegs", tcp)
		in, inOK := tcp["InSegs"]
		out, outOK := tcp["OutSegs"]
		if inOK && outOK {
			total := (float64(in) + float64(out)) / elapsed
			result.TCPSegments = &total
		}
	}

	if curr.family == prev.family && curr.family != familyUnknown {
		udp := []counters{counterDeltas(prev.udp4, curr.udp4)}
		if curr.family == familyDual {
			udp = append(udp, counterDeltas(prev.udp6, curr.udp6))
		}
		result.UDPReceived = rate(elapsed, "InDatagrams", udp...)
		result.UDPSent = rate(elapsed, "OutDatagrams", udp...)
		result.UDPErrors = rate(elapsed, "InErrors", udp...)
		result.UDPNoPort = rate(elapsed, "NoPorts", udp...)
	}
	return result
}

// A combined UDP field needs a reading from every supported family.
func (o observation) hasCounters() bool {
	if len(o.tcp) > 0 || (o.family == familyIPv4 && len(o.udp4) > 0) {
		return true
	}
	for field := range o.udp4 {
		if _, ok := o.udp6[field]; ok {
			return true
		}
	}
	return false
}

func sameSource(prev, curr observation) bool {
	return prev.source != nil && curr.source != nil && os.SameFile(prev.source, curr.source) &&
		(prev.namespace == "" || curr.namespace == "" || prev.namespace == curr.namespace)
}

func (s *Sampler) observe() observation {
	missing := observation{family: familyUnknown}
	pid := filepath.Join(s.hostPrefix, "/proc/1")
	net := filepath.Join(pid, "net")
	snmpPath := filepath.Join(net, "snmp")

	// The snmp inode represents a per-network-namespace proc entry, unlike
	// the PID's synthetic net directory inode. It remains readable when
	// ptrace access checks deny readlink of the namespace itself.
	file, err := os.Open(snmpPath)
	if err != nil {
		return missing
	}
	defer file.Close()
	source, err := file.Stat()
	if err != nil {
		return missing
	}
	tcp, udp4 := readSNMP(file)
	udp6, family := s.readIPv6(net)
	namespace, _ := os.Readlink(filepath.Join(pid, "ns/net"))

	// Discard the pair if PID 1 changed namespaces while it was read.
	current, err := os.Stat(snmpPath)
	if err != nil || !os.SameFile(source, current) {
		return missing
	}
	return observation{
		source:    source,
		taken:     s.now(),
		family:    family,
		namespace: namespace,
		tcp:       tcp,
		udp4:      udp4,
		udp6:      udp6,
	}
}

func (s *Sampler) readIPv6(net string) (counters, string) {
	file, err := os.Open(filepath.Join(net, "snmp6"))
	if err == nil {
		defer file.Close()
		if udp, observed := readSNMP6(file); observed {
			return udp, familyDual
		}
	}
	// The global module parameter prevents the IPv6 stack from starting.
	// An interface-level disable_ipv6 sysctl does not establish this.
	if errors.Is(err, os.ErrNotExist) {
		data, err := os.ReadFile(filepath.Join(s.hostPrefix, "/sys/module/ipv6/parameters/disable"))
		if err == nil {
			if disabled, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && disabled != 0 {
				return nil, familyIPv4
			}
		}
	}
	return nil, familyUnknown
}

func counterDeltas(prev, curr counters) counters {
	result := make(counters, len(curr))
	for key, current := range curr {
		if previous, ok := prev[key]; ok && current >= previous {
			result[key] = current - previous
		}
	}
	return result
}

func rate(elapsed float64, key string, sources ...counters) *float64 {
	var total float64
	for _, source := range sources {
		delta, ok := source[key]
		if !ok {
			return nil
		}
		total += float64(delta)
	}
	value := total / elapsed
	return &value
}

func readSNMP(r io.Reader) (tcp, udp counters) {
	var tcpRows, udpRows [][]string
	scan := bufio.NewScanner(r)
	for scan.Scan() {
		fields := strings.Fields(scan.Text())
		if len(fields) == 0 {
			continue
		}
		switch fields[0] {
		case "Tcp:":
			tcpRows = append(tcpRows, fields[1:])
		case "Udp:":
			udpRows = append(udpRows, fields[1:])
		}
	}
	if scan.Err() != nil {
		return nil, nil
	}
	return parseRows(tcpRows, tcpField), parseRows(udpRows, udpField)
}

func parseRows(rows [][]string, recognized func(string) bool) counters {
	if len(rows) != 2 || len(rows[0]) != len(rows[1]) {
		return nil
	}
	values := make(counters)
	seen := make(map[string]bool)
	for i, key := range rows[0] {
		if recognized(key) {
			addField(values, seen, key, rows[1][i])
		}
	}
	return values
}

func readSNMP6(r io.Reader) (udp counters, observed bool) {
	udp = make(counters)
	seen := make(map[string]bool)
	scan := bufio.NewScanner(r)
	for scan.Scan() {
		fields := strings.Fields(scan.Text())
		if len(fields) == 0 {
			continue
		}
		key, udp6 := strings.CutPrefix(fields[0], "Udp6")
		if udp6 && udpField(key) {
			value := ""
			if len(fields) == 2 {
				value = fields[1]
			}
			addField(udp, seen, key, value)
		}
		if fields[0] == "Ip6InReceives" && len(fields) == 2 {
			_, err := strconv.ParseUint(fields[1], 10, 64)
			observed = observed || err == nil
		}
	}
	if scan.Err() != nil {
		return nil, false
	}
	return udp, observed || len(udp) > 0
}

func addField(values counters, seen map[string]bool, key, raw string) {
	if seen[key] {
		delete(values, key)
		return
	}
	seen[key] = true
	bits := 64
	if key == "CurrEstab" {
		// A negative per-CPU sum can appear as an unsigned value in procfs.
		bits = 63
	}
	if value, err := strconv.ParseUint(raw, 10, bits); err == nil {
		values[key] = value
	}
}

func tcpField(key string) bool {
	switch key {
	case "InSegs", "OutSegs", "InErrs", "ActiveOpens", "CurrEstab", "PassiveOpens", "EstabResets", "RetransSegs":
		return true
	}
	return false
}

func udpField(key string) bool {
	switch key {
	case "InDatagrams", "OutDatagrams", "InErrors", "NoPorts":
		return true
	}
	return false
}
