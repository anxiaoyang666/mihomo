package panel

import (
	"fmt"
	"net/netip"
	"regexp"
	"strings"
	"time"
)

// LOCAL_CIDR: networks that must go DIRECT on this site (see app.py).

const (
	LocalNetworksMax       = 8
	localNetworksDetectTTL = 30
)

var (
	localAllowedV4 = []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"), netip.MustParsePrefix("100.64.0.0/10"),
	}
	localAllowedV6 = []netip.Prefix{netip.MustParsePrefix("fc00::/7")}
	tunV4          = netip.MustParsePrefix("198.18.0.0/15")
	threeOctetRE   = regexp.MustCompile(`^\d{1,3}\.\d{1,3}\.\d{1,3}$`)
	localSplitRE   = regexp.MustCompile(`[\s,，、;；]+`)
	ipAddrLineRE   = regexp.MustCompile(`^\s*\d+:\s+(\S+)\s+inet\s+(\d+\.\d+\.\d+\.\d+/\d+)`)
)

func subnetOf(a, b netip.Prefix) bool {
	return a.Addr().BitLen() == b.Addr().BitLen() && a.Bits() >= b.Bits() && b.Contains(a.Addr())
}

func parsePrefixLoose(raw string) (netip.Prefix, error) {
	p, err := netip.ParsePrefix(raw)
	if err != nil {
		return netip.Prefix{}, err
	}
	return p.Masked(), nil
}

// parseLocalNetwork returns the masked network or an error message.
func parseLocalNetwork(raw string) (netip.Prefix, string) {
	shown := raw
	if runeLen(raw) > 40 {
		shown = truncRunes(raw, 40) + "…"
	}
	bad := fmt.Sprintf("无法识别「%s」，请填写形如 10.10.20.0 或 10.10.20.0/24 的网段", shown)
	var net netip.Prefix
	var err error
	switch {
	case strings.Contains(raw, "/"):
		net, err = parsePrefixLoose(raw)
	case threeOctetRE.MatchString(raw):
		net, err = netip.ParsePrefix(raw + ".0/24")
	default:
		var addr netip.Addr
		addr, err = netip.ParseAddr(raw)
		if err == nil {
			if addr.Zone() != "" {
				err = fmt.Errorf("zone")
				break
			}
			bits := 64
			if addr.Is4() {
				bits = 24
			}
			net, err = addr.Prefix(bits)
		}
	}
	if err != nil {
		return netip.Prefix{}, bad
	}
	allowed := localAllowedV6
	if net.Addr().Is4() {
		if net.Bits() < 8 {
			return netip.Prefix{}, fmt.Sprintf("「%s」范围太大，IPv4 网段至少要 /8", net)
		}
		allowed = localAllowedV4
	} else if net.Bits() < 32 {
		return netip.Prefix{}, fmt.Sprintf("「%s」范围太大，IPv6 网段至少要 /32", net)
	}
	for _, a := range allowed {
		if subnetOf(net, a) {
			return net, ""
		}
	}
	return netip.Prefix{}, fmt.Sprintf("「%s」不是局域网地址，只能填写局域网网段（10.x、172.16-31.x、192.168.x、100.64-127.x 或 IPv6 fd00::/8）", net)
}

// NormalizeLocalNetworks splits and validates LOCAL_CIDR text.
func NormalizeLocalNetworks(text string) ([]string, string) {
	var networks []string
	for _, raw := range localSplitRE.Split(text, -1) {
		if raw == "" {
			continue
		}
		net, errMsg := parseLocalNetwork(raw)
		if errMsg != "" {
			return []string{}, errMsg
		}
		s := net.String()
		if !contains(networks, s) {
			networks = append(networks, s)
		}
	}
	if len(networks) > LocalNetworksMax {
		return []string{}, fmt.Sprintf("最多填写 %d 个网段（现在有 %d 个）", LocalNetworksMax, len(networks))
	}
	if networks == nil {
		networks = []string{}
	}
	return networks, ""
}

// normalizeLocalNetworksAny accepts the JSON value (string or list).
func normalizeLocalNetworksAny(v any) ([]string, string) {
	switch x := v.(type) {
	case nil:
		return []string{}, ""
	case []any:
		parts := make([]string, len(x))
		for i, it := range x {
			parts[i] = str(it)
		}
		return NormalizeLocalNetworks(strings.Join(parts, ","))
	case string:
		return NormalizeLocalNetworks(x)
	}
	return NormalizeLocalNetworks(str(v))
}

func contains(list []string, s string) bool {
	for _, it := range list {
		if it == s {
			return true
		}
	}
	return false
}

// ParseIPAddrNetworks reads `ip -4 -o addr show scope global` output.
func ParseIPAddrNetworks(output string) []string {
	networks := []string{}
	for _, line := range splitLines(output) {
		m := ipAddrLineRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		ifname := strings.ToLower(strings.SplitN(m[1], "@", 2)[0])
		if strings.Contains(ifname, "meta") || strings.HasPrefix(ifname, "tun") || strings.HasPrefix(ifname, "utun") {
			continue
		}
		pfx, err := netip.ParsePrefix(m[2])
		if err != nil {
			continue
		}
		if tunV4.Contains(pfx.Addr()) {
			continue
		}
		net, errMsg := parseLocalNetwork(pfx.Masked().String())
		if errMsg != "" || contains(networks, net.String()) {
			continue
		}
		networks = append(networks, net.String())
	}
	if len(networks) > LocalNetworksMax {
		networks = networks[:LocalNetworksMax]
	}
	return networks
}

func (pn *Panel) detectLocalNetworks(useCache bool) []string {
	now := pn.Now()
	pn.localNetMu.Lock()
	if useCache && pn.localNetSet && now-pn.localNetAt < localNetworksDetectTTL {
		v := append([]string(nil), pn.localNetValue...)
		pn.localNetMu.Unlock()
		return v
	}
	pn.localNetMu.Unlock()
	res := pn.Run([]string{"ip", "-4", "-o", "addr", "show", "scope", "global"}, "", 5*time.Second)
	networks := []string{}
	if res.OK {
		networks = ParseIPAddrNetworks(res.Stdout)
	}
	pn.localNetMu.Lock()
	pn.localNetAt, pn.localNetValue, pn.localNetSet = now, append([]string(nil), networks...), true
	pn.localNetMu.Unlock()
	return networks
}

// effectiveLocalNetworks returns (networks, auto-detected, error).
func (pn *Panel) effectiveLocalNetworks(stored string) ([]string, bool, string) {
	networks, errMsg := NormalizeLocalNetworks(stored)
	if len(networks) > 0 && errMsg == "" {
		return networks, false, ""
	}
	return pn.detectLocalNetworks(true), true, errMsg
}
