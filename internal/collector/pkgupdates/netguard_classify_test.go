package pkgupdates

import (
	"net/netip"
	"testing"
)

// One address per special-purpose range (IANA registries); everything that is
// not ordinary global unicast must not classify as public.
func TestClassifyIP_DenyByDefault(t *testing.T) {
	notPublic := map[string]string{
		"0.1.2.3": "this network 0/8", "10.0.0.1": "RFC1918", "100.64.0.1": "CGNAT",
		"127.0.0.1": "loopback", "169.254.1.1": "link-local", "172.16.0.1": "RFC1918",
		"192.0.0.5": "IETF protocol 192.0.0.0/24", "192.0.2.7": "TEST-NET-1", "192.88.99.1": "6to4 relay anycast",
		"192.168.1.1": "RFC1918", "198.18.0.1": "benchmarking", "198.19.255.1": "benchmarking",
		"198.51.100.9": "TEST-NET-2", "203.0.113.9": "TEST-NET-3", "224.0.0.1": "multicast",
		"239.1.1.1": "multicast", "240.0.0.1": "reserved", "255.255.255.255": "broadcast",
		"::": "unspecified", "::1": "loopback", "fe80::1": "link-local", "fec0::1": "site-local",
		"fc00::1": "ULA", "fd12:3456::1": "ULA", "ff02::1": "multicast", "2001:db8::1": "documentation",
		"3fff::1": "documentation", "100::1": "discard-only", "2001:2::1": "benchmarking",
		"2001:10::1": "ORCHID/IETF", "5f00::1": "SRv6 SIDs", "8000::1": "outside 2000::/3",
		"::ffff:10.0.0.1": "mapped private", "::ffff:127.0.0.1": "mapped loopback",
		// IPv6 forms embedding an IPv4 destination.
		"64:ff9b::a00:1":                       "NAT64 -> 10.0.0.1",
		"64:ff9b::7f00:1":                      "NAT64 -> 127.0.0.1",
		"64:ff9b::a9fe:a9fe":                   "NAT64 -> metadata",
		"64:ff9b:1::a00:1":                     "NAT64 local-use /48 (embedded 10.0.0.1)",
		"2002:0a00:0001::1":                    "6to4 -> 10.0.0.1",
		"2002:7f00:0001::1":                    "6to4 -> 127.0.0.1",
		"2002:a9fe:a9fe::1":                    "6to4 -> metadata",
		"2001:0:0a00:1::1":                     "Teredo server 10.0.0.1",
		"2001:0:4136:e378:8000:63bf:f5ff:fffe": "Teredo client 10.0.0.1",
		// NAT64 local-use prefix: its layout is operator-defined, so the whole
		// /48 is non-public whatever it appears to embed.
		"64:ff9b:1:808:8:800::": "NAT64 local-use, looks like 8.8.8.8 under one layout",
		"64:ff9b:1::808:808":    "NAT64 local-use, looks like 8.8.8.8 under another",
		"64:ff9b:1:ffff::1":     "NAT64 local-use anywhere in the /48",
		"::a00:1":               "IPv4-compatible 10.0.0.1",
		"::7f00:1":              "IPv4-compatible 127.0.0.1",
	}
	for in, why := range notPublic {
		if got := classifyIP(netip.MustParseAddr(in)); got == classPublic {
			t.Errorf("%s (%s) classified as public", in, why)
		}
	}
	public := []string{"8.8.8.8", "1.1.1.1", "93.184.216.34", "2606:4700::1111", "2a00:1450:4001::200e", "64:ff9b::808:808", "2002:0808:0808::1", "::ffff:8.8.8.8"}
	for _, in := range public {
		if got := classifyIP(netip.MustParseAddr(in)); got != classPublic {
			t.Errorf("%s classified as %d, want public", in, got)
		}
	}
	for _, in := range []string{"64:ff9b::a9fe:a9fe", "2002:a9fe:a9fe::1", "::ffff:169.254.169.254"} {
		if got := classifyIP(netip.MustParseAddr(in)); got != classMetadata {
			t.Errorf("%s classified as %d, want metadata", in, got)
		}
	}
}
