package panel

import "net/netip"

// Python ipaddress is_private / is_link_local / is_loopback (3.12 tables).
var privateV4 = mustPrefixes(
	"0.0.0.0/8", "10.0.0.0/8", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
	"192.0.0.0/29", "192.0.0.170/31", "192.0.2.0/24", "192.168.0.0/16", "198.18.0.0/15",
	"198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "255.255.255.255/32",
)

var privateV6 = mustPrefixes(
	"::1/128", "::/128", "::ffff:0:0/96", "64:ff9b:1::/48", "100::/64", "2001::/23",
	"2001:db8::/32", "2002::/16", "fc00::/7", "fe80::/10",
)

// Python 3.12 carves these out of 2001::/23.
var privateV6Exceptions = mustPrefixes("2001:1::1/128", "2001:1::2/128", "2001:3::/32", "2001:4:112::/48", "2001:20::/28", "2001:30::/28")

var cgnat = netip.MustParsePrefix("100.64.0.0/10")
var fakeIPNetwork = netip.MustParsePrefix("198.18.0.0/15")

func mustPrefixes(list ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(list))
	for i, s := range list {
		out[i] = netip.MustParsePrefix(s)
	}
	return out
}

func inAny(a netip.Addr, list []netip.Prefix) bool {
	for _, p := range list {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// parseIP parses a plain IP (no zone) like ipaddress.ip_address.
func parseIP(s string) (netip.Addr, bool) {
	a, err := netip.ParseAddr(s)
	if err != nil || a.Zone() != "" {
		return netip.Addr{}, false
	}
	return a, true
}

func ipIsPrivate(a netip.Addr) bool {
	if a.Is4() {
		return inAny(a, privateV4)
	}
	if a.Is4In6() {
		// Python 3.13: an IPv4-mapped address follows its IPv4 address.
		return inAny(a.Unmap(), privateV4)
	}
	return inAny(a, privateV6) && !inAny(a, privateV6Exceptions)
}

func ipIsLinkLocal(a netip.Addr) bool { return a.IsLinkLocalUnicast() }

func ipIsLoopback(a netip.Addr) bool { return a.IsLoopback() }
