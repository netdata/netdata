// SPDX-License-Identifier: GPL-3.0-or-later

package protocol

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

const sampleSNMP = `Ip: Forwarding DefaultTTL
Ip: 2 64
Tcp: CurrEstab OutSegs MaxConn InErrs RetransSegs InSegs PassiveOpens EstabResets ActiveOpens
Tcp: 8 100 -1 1 4 9007199254740992 7 3 2
Udp: NoPorts InErrors OutDatagrams InDatagrams
Udp: 25 6 80 50
UdpLite: NoPorts InErrors OutDatagrams InDatagrams
UdpLite: 400 400 400 400
`

const nextSNMP = `Tcp: ActiveOpens PassiveOpens EstabResets InSegs OutSegs RetransSegs InErrs CurrEstab
Tcp: 4 8 8 9007199254740993 117 9 1 0
Udp: InDatagrams OutDatagrams InErrors NoPorts
Udp: 53 89 8 28
`

const sampleSNMP6 = `Ip6InReceives 30
Udp6InDatagrams 65
Udp6OutDatagrams 54
Udp6InErrors 8
Udp6NoPorts 15
UdpLite6NoPorts 500
`

const nextSNMP6 = `Udp6InDatagrams 80
Udp6OutDatagrams 56
Udp6InErrors 8
Udp6NoPorts 20
`

func TestSampleUsesNamedFieldsAndActualInterval(t *testing.T) {
	f := newFixture(t)
	f.write("proc/net/snmp", "Tcp: CurrEstab\nTcp: 100\n")
	f.write("proc/1/net/snmp", sampleSNMP)
	f.write("proc/1/net/snmp6", sampleSNMP6)

	first := f.sampleAfter(0)
	if !first.Available || first.Family != familyDual || first.TCPEstablished == nil || *first.TCPEstablished != 8 {
		t.Fatalf("wrong first sample: %+v", first)
	}
	for name, value := range first.rates() {
		if value != nil {
			t.Errorf("%s = %v on first sample, want nil", name, *value)
		}
	}

	f.write("proc/1/net/snmp", nextSNMP)
	f.write("proc/1/net/snmp6", nextSNMP6)
	second := f.sampleAfter(10 * time.Second)
	if second.TCPEstablished == nil || *second.TCPEstablished != 0 {
		t.Fatalf("established gauge failed to fall to zero: %v", second.TCPEstablished)
	}
	for name, want := range map[string]float64{
		"TCPReceived": 0.1, "TCPSent": 1.7, "TCPErrors": 0,
		"TCPActive": 0.2, "TCPPassive": 0.1, "TCPReset": 0.5,
		"TCPSegments": 1.8, "TCPRetransmitted": 0.5,
		"UDPReceived": 1.8, "UDPSent": 1.1, "UDPErrors": 0.2, "UDPNoPort": 0.8,
	} {
		checkRate(t, name, second.rates()[name], want)
	}
}

func TestSampleClearsOnlyInvalidMeasurements(t *testing.T) {
	f := newFixture(t)
	f.write("proc/1/net/snmp", sampleSNMP)
	f.write("proc/1/net/snmp6", sampleSNMP6)
	f.sampleAfter(0)

	f.write("proc/1/net/snmp", `Tcp: InSegs OutSegs InErrs CurrEstab
Tcp: invalid 101 2 18446744073709551615
Udp: InDatagrams OutDatagrams InErrors NoPorts
Udp: 151 82 8 29
`)
	f.write("proc/1/net/snmp6", `Udp6InDatagrams 64
Udp6OutDatagrams 55
Udp6NoPorts malformed
`)
	got := f.sampleAfter(time.Second)
	if got.TCPEstablished != nil {
		t.Fatalf("unrepresentable endpoint count: %d", *got.TCPEstablished)
	}
	if !got.Available || got.Family != familyDual {
		t.Fatalf("partial sample flags: %+v", got)
	}
	for name, rate := range map[string]*float64{
		"TCPReceived": got.TCPReceived, "TCPSegments": got.TCPSegments,
		"UDPReceived": got.UDPReceived, "UDPErrors": got.UDPErrors, "UDPNoPort": got.UDPNoPort,
	} {
		if rate != nil {
			t.Errorf("%s = %v, want nil", name, *rate)
		}
	}
	checkRate(t, "TCPSent", got.TCPSent, 1)
	checkRate(t, "UDPSent", got.UDPSent, 3)

	f.write("proc/1/net/snmp", nextSNMP)
	f.write("proc/1/net/snmp6", nextSNMP6)
	got = f.sampleAfter(time.Second)
	if got.TCPReceived != nil || got.UDPNoPort != nil {
		t.Fatalf("recovering fields must establish a new baseline: %+v", got)
	}
	if got.UDPReceived != nil {
		t.Fatalf("IPv4 reset must invalidate the combined UDP rate: %v", *got.UDPReceived)
	}
}

func TestMissingIPv6NeedsIndependentProof(t *testing.T) {
	f := newFixture(t)
	f.write("proc/1/net/snmp", sampleSNMP)
	f.write("proc/1/net/snmp6", sampleSNMP6)
	f.sampleAfter(0)
	f.remove("proc/1/net/snmp6")
	f.write("proc/sys/net/ipv6/conf/all/disable_ipv6", "1\n")

	first := f.sampleAfter(time.Second)
	if first.Family != familyUnknown || first.UDPReceived != nil {
		t.Fatalf("missing snmp6 must leave coverage unknown: %+v", first)
	}
	checkRate(t, "TCPReceived", first.TCPReceived, 0)

	f.write("sys/module/ipv6/parameters/disable", "1\n")
	known := f.sampleAfter(time.Second)
	if known.Family != familyIPv4 || known.UDPReceived != nil {
		t.Fatalf("IPv4-only coverage must establish a new baseline: %+v", known)
	}
	f.write("proc/1/net/snmp", nextSNMP)
	known = f.sampleAfter(2 * time.Second)
	checkRate(t, "UDPReceived", known.UDPReceived, 1.5)

	f.write("proc/1/net/snmp6", nextSNMP6)
	dual := f.sampleAfter(time.Second)
	if dual.Family != familyDual || dual.UDPReceived != nil {
		t.Fatalf("recovered IPv6 requires a new baseline: %+v", dual)
	}
	checkRate(t, "UDPReceived", f.sampleAfter(time.Second).UDPReceived, 0)
}

func TestSampleClearsBaselineWhenSourceVanishesOrChanges(t *testing.T) {
	f := newFixture(t)
	f.write("proc/1/net/snmp", sampleSNMP)
	f.write("proc/1/net/snmp6", sampleSNMP6)
	f.sampleAfter(0)
	f.sampleAfter(time.Second)

	f.rename("proc/1/net/snmp", "old-snmp")
	missing := f.sampleAfter(time.Second)
	if missing.Available || missing.TCPEstablished != nil || missing.TCPReceived != nil {
		t.Fatalf("missing snmp returned stale values: %+v", missing)
	}
	f.rename("old-snmp", "proc/1/net/snmp")
	recovered := f.sampleAfter(time.Second)
	if !recovered.Available || recovered.TCPReceived != nil {
		t.Fatalf("same-source recovery requires a fresh baseline: %+v", recovered)
	}

	// Replacing the source inode models a different PID 1 namespace even
	// when the namespace symlink cannot be read.
	f.rename("proc/1/net/snmp", "old-snmp")
	f.write("proc/1/net/snmp", nextSNMP)
	changed := f.sampleAfter(time.Second)
	if !changed.Available || changed.TCPReceived != nil || changed.UDPReceived != nil {
		t.Fatalf("changed source must start a new baseline: %+v", changed)
	}
	checkRate(t, "TCPReceived", f.sampleAfter(time.Second).TCPReceived, 0)
}

func TestNamespaceIdentityIsOptionalAndChangesResetRates(t *testing.T) {
	f := newFixture(t)
	f.write("proc/1/net/snmp", sampleSNMP)
	f.sampleAfter(0)
	checkRate(t, "TCPReceived", f.sampleAfter(time.Second).TCPReceived, 0)

	f.link("proc/1/ns/net", "net:[123]")
	identified := f.sampleAfter(time.Second)
	if identified.Namespace != "net:[123]" {
		t.Fatalf("namespace = %q, want net:[123]", identified.Namespace)
	}
	f.remove("proc/1/ns/net")
	f.link("proc/1/ns/net", "net:[456]")
	changed := f.sampleAfter(time.Second)
	if changed.Namespace != "net:[456]" || changed.TCPReceived != nil || changed.TCPEstablished == nil {
		t.Fatalf("wrong sample after namespace identity change: %+v", changed)
	}
}

func TestMalformedIPv4RowsAreIsolated(t *testing.T) {
	f := newFixture(t)
	f.write("proc/1/net/snmp", `Tcp: CurrEstab OutSegs
Tcp: 10
Udp: InDatagrams InDatagrams OutDatagrams
Udp: 50 51 20
`)
	f.write("proc/1/net/snmp6", sampleSNMP6)
	start := f.sampleAfter(0)
	if !start.Available || start.TCPEstablished != nil {
		t.Fatalf("truncated TCP row must not hide valid UDP fields or yield a gauge: %+v", start)
	}
	result := f.sampleAfter(time.Second)
	if result.UDPReceived != nil {
		t.Errorf("duplicate UDP field yielded a rate: %v", *result.UDPReceived)
	}
	checkRate(t, "UDPSent", result.UDPSent, 0)
}

func TestUDPAvailabilityNeedsTheSameFieldInBothFamilies(t *testing.T) {
	f := newFixture(t)
	f.write("proc/1/net/snmp", "Udp: NoPorts\nUdp: 1\n")
	f.write("proc/1/net/snmp6", "Udp6InErrors 1\n")
	if got := f.sampleAfter(0); got.Available {
		t.Fatal("neither row has an observable field")
	}
	f.write("proc/1/net/snmp6", "Udp6NoPorts 0\n")
	if got := f.sampleAfter(time.Second); !got.Available || got.UDPNoPort != nil {
		t.Fatal("the first observable UDP counter needs a baseline")
	}
	checkRate(t, "UDPNoPort", f.sampleAfter(time.Second).UDPNoPort, 0)
}

type fixture struct {
	t      *testing.T
	root   string
	clock  time.Time
	source *Sampler
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()
	f := &fixture{t: t, root: root, clock: time.Unix(100, 0), source: NewSampler(root)}
	f.source.now = func() time.Time { return f.clock }
	return f
}

func (f *fixture) sampleAfter(elapsed time.Duration) Sample {
	f.clock = f.clock.Add(elapsed)
	return f.source.Sample()
}

func (f *fixture) write(name, contents string) {
	f.t.Helper()
	path := f.pathWithParent(name)
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) link(name, target string) {
	f.t.Helper()
	if err := os.Symlink(target, f.pathWithParent(name)); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) pathWithParent(name string) string {
	f.t.Helper()
	path := filepath.Join(f.root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		f.t.Fatal(err)
	}
	return path
}

func (f *fixture) remove(name string) {
	f.t.Helper()
	if err := os.Remove(filepath.Join(f.root, name)); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) rename(old, new string) {
	f.t.Helper()
	if err := os.Rename(filepath.Join(f.root, old), filepath.Join(f.root, new)); err != nil {
		f.t.Fatal(err)
	}
}

func checkRate(t *testing.T, name string, got *float64, want float64) {
	t.Helper()
	if got == nil {
		t.Errorf("%s = nil, want %v", name, want)
	} else if *got != want {
		t.Errorf("%s = %v, want %v", name, *got, want)
	}
}

func (s Sample) rates() map[string]*float64 {
	return map[string]*float64{
		"TCPReceived": s.TCPReceived, "TCPSent": s.TCPSent, "TCPErrors": s.TCPErrors,
		"TCPActive": s.TCPActive, "TCPPassive": s.TCPPassive, "TCPReset": s.TCPReset,
		"TCPSegments": s.TCPSegments, "TCPRetransmitted": s.TCPRetransmitted,
		"UDPReceived": s.UDPReceived, "UDPSent": s.UDPSent, "UDPErrors": s.UDPErrors, "UDPNoPort": s.UDPNoPort,
	}
}
