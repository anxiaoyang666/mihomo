package panel

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	DeviceSampleInterval = 5
	DeviceOnlineSeconds  = 90
	devicePersistEvery   = 30
	deviceNeighEvery     = 30
	deviceMaxDomains     = 200
	deviceMaxChains      = 50
	deviceMaxDevices     = 500
	DeviceNoteMaxLen     = 80
	GatewayDeviceKey     = "本机/网关"
	RemoteDeviceKey      = "远程客户端"
	deviceRemoteIPsKeep  = 100
	deviceRemoteIPsShow  = 10
)

var neighbourVisible = map[string]bool{"REACHABLE": true, "STALE": true, "DELAY": true, "PROBE": true, "PERMANENT": true}

type domainEntry struct {
	Count int64 `json:"count"`
	Bytes int64 `json:"bytes"`
	Last  int64 `json:"last"`
}

type device struct {
	IP                string                  `json:"ip"`
	Kind              string                  `json:"kind"`
	IsGateway         bool                    `json:"is_gateway"`
	MAC               string                  `json:"mac"`
	Inbounds          map[string]int64        `json:"inbounds"`
	RemoteIPs         map[string]int64        `json:"remote_ips"`
	FirstSeen         int64                   `json:"first_seen"`
	LastSeen          int64                   `json:"last_seen"`
	UploadTotal       int64                   `json:"upload_total"`
	DownloadTotal     int64                   `json:"download_total"`
	Domains           map[string]*domainEntry `json:"domains"`
	Chains            map[string]int64        `json:"chains"`
	ActiveConnections int64                   `json:"active_connections"`
	RateUp            int64                   `json:"rate_up"`
	RateDown          int64                   `json:"rate_down"`
	LastHost          string                  `json:"last_host"`
	LastStart         string                  `json:"last_start"`
}

type neighbour struct {
	MAC   string
	State string
}

type deviceState struct {
	devices           map[string]*device
	notes             map[string]string
	prev              map[string][2]int64
	sampledAt         int64
	controllerError   string
	controllerErrorAt int64
	localIPs          map[string]bool
	macs              map[string]string
	neighbours        map[string]neighbour
	upstream          string
	dirty             bool
}

func loopbackSet() map[string]bool { return map[string]bool{"127.0.0.1": true, "::1": true} }

func newDeviceState() deviceState {
	return deviceState{
		devices: map[string]*device{}, notes: map[string]string{}, prev: map[string][2]int64{},
		localIPs: loopbackSet(), macs: map[string]string{}, neighbours: map[string]neighbour{},
	}
}

func NormalizeSourceIP(v any) string {
	ip := strings.TrimSpace(strOr(v))
	if strings.HasPrefix(ip, "[") && strings.HasSuffix(ip, "]") {
		ip = ip[1 : len(ip)-1]
	}
	if strings.HasPrefix(strings.ToLower(ip), "::ffff:") && strings.Count(ip, ".") == 3 {
		ip = ip[7:]
	}
	return ip
}

var inetAnyRE = regexp.MustCompile(`\binet\s+(\d+\.\d+\.\d+\.\d+)/`)

func (pn *Panel) detectLocalIPs() map[string]bool {
	ips := loopbackSet()
	if ok, out := pn.runArgs(5*time.Second, "ip", "-4", "-o", "addr"); ok {
		for _, m := range inetAnyRE.FindAllStringSubmatch(out, -1) {
			ips[m[1]] = true
		}
	}
	return ips
}

var neighLineRE = regexp.MustCompile(`^(\S+)\s+dev\s+\S+(?:\s+lladdr\s+([0-9a-fA-F]{2}(?::[0-9a-fA-F]{2}){5}))?.*?\s([A-Z]+)\s*$`)

func ParseNeighbours(output string) map[string]neighbour {
	out := map[string]neighbour{}
	for _, line := range splitLines(output) {
		if m := neighLineRE.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			out[m[1]] = neighbour{MAC: strings.ToLower(m[2]), State: m[3]}
		}
	}
	return out
}

func (pn *Panel) detectNeighbours() map[string]neighbour {
	if ok, out := pn.runArgs(5*time.Second, "ip", "-4", "neigh"); ok {
		return ParseNeighbours(out)
	}
	return map[string]neighbour{}
}

var defaultViaRE = regexp.MustCompile(`(?m)^default\s+via\s+(\S+)`)

func (pn *Panel) detectUpstreamRouter() string {
	ok, out := pn.runArgs(5*time.Second, "ip", "route")
	if !ok {
		return ""
	}
	if m := defaultViaRE.FindStringSubmatch(out); m != nil {
		return m[1]
	}
	return ""
}

// SourceKind: gateway / lan / remote.
func SourceKind(ip string, localIPs map[string]bool) string {
	if localIPs[ip] {
		return "gateway"
	}
	a, ok := parseIP(ip)
	if !ok {
		return "lan"
	}
	if ipIsLoopback(a) {
		return "gateway"
	}
	if ipIsPrivate(a) || ipIsLinkLocal(a) || (a.Is4() && cgnat.Contains(a)) {
		return "lan"
	}
	return "remote"
}

// ipLess orders like ip_sort_key: v4 < v6 < unparsable.
func ipLess(a, b string) bool {
	pa, oka := parseIP(a)
	pb, okb := parseIP(b)
	switch {
	case oka && okb:
		va, vb := 4, 4
		if pa.Is6() {
			va = 6
		}
		if pb.Is6() {
			vb = 6
		}
		if va != vb {
			return va < vb
		}
		return pa.Less(pb)
	case oka:
		return true
	case okb:
		return false
	}
	return false
}

func newDevice(key string, now int64, kind string) *device {
	return &device{
		IP: key, Kind: kind, IsGateway: kind == "gateway",
		Inbounds: map[string]int64{}, RemoteIPs: map[string]int64{},
		FirstSeen: now, LastSeen: now,
		Domains: map[string]*domainEntry{}, Chains: map[string]int64{},
	}
}

func connectionChainLabel(conn map[string]any) string {
	var names []string
	for _, it := range asList(conn["chains"]) {
		if s := strings.TrimSpace(strOr(it)); s != "" {
			names = append(names, s)
		}
	}
	if len(names) == 0 {
		return "DIRECT"
	}
	if len(names) == 1 {
		return names[0]
	}
	rev := make([]string, len(names))
	for i, n := range names {
		rev[len(names)-1-i] = n
	}
	return strings.Join(rev, " → ")
}

type kv struct {
	k string
	v int64
}

// sortedByValue sorts ascending by value, ties by key.
func sortedByValue(m map[string]int64) []kv {
	out := make([]kv, 0, len(m))
	for k, v := range m {
		out = append(out, kv{k, v})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].v != out[j].v {
			return out[i].v < out[j].v
		}
		return out[i].k < out[j].k
	})
	return out
}

func trimDevice(d *device) {
	if len(d.Domains) > deviceMaxDomains {
		lasts := map[string]int64{}
		for h, e := range d.Domains {
			lasts[h] = e.Last
		}
		for _, it := range sortedByValue(lasts)[:len(d.Domains)-deviceMaxDomains] {
			delete(d.Domains, it.k)
		}
	}
	if len(d.Chains) > deviceMaxChains {
		for _, it := range sortedByValue(d.Chains)[:len(d.Chains)-deviceMaxChains] {
			delete(d.Chains, it.k)
		}
	}
	if len(d.RemoteIPs) > deviceRemoteIPsKeep {
		for _, it := range sortedByValue(d.RemoteIPs)[:len(d.RemoteIPs)-deviceRemoteIPsKeep] {
			delete(d.RemoteIPs, it.k)
		}
	}
}

func trimDeviceTable(devices map[string]*device) {
	if len(devices) <= deviceMaxDevices {
		return
	}
	lasts := map[string]int64{}
	for k, d := range devices {
		if d.Kind == "lan" || d.Kind == "" {
			lasts[k] = d.LastSeen
		}
	}
	cands := sortedByValue(lasts)
	n := len(devices) - deviceMaxDevices
	if n > len(cands) {
		n = len(cands)
	}
	for _, it := range cands[:n] {
		delete(devices, it.k)
	}
}

// ApplyConnectionsSample adds one /connections snapshot; returns devices with traffic.
func (pn *Panel) ApplyConnectionsSample(connections []any, now int64, localIPs map[string]bool) int {
	pn.devMu.Lock()
	defer pn.devMu.Unlock()
	st := &pn.dev
	if localIPs == nil {
		localIPs = st.localIPs
	}
	elapsed := now - st.sampledAt
	interval := int64(DeviceSampleInterval)
	if st.sampledAt != 0 && elapsed > 0 && elapsed <= DeviceSampleInterval*12 {
		interval = elapsed
	}
	seen := map[string][2]int64{}
	deltas := map[string]*[3]int64{}
	for _, raw := range connections {
		conn, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		meta := asMap(conn["metadata"])
		src := NormalizeSourceIP(meta["sourceIP"])
		if src == "" {
			continue
		}
		cid := strOr(conn["id"])
		up, down := firstNumber(conn["upload"]), firstNumber(conn["download"])
		prev, had := st.prev[cid]
		isNew := cid == "" || !had
		var du, dd int64
		if isNew {
			du, dd = up, down
		} else {
			du, dd = up-prev[0], down-prev[1]
			if du < 0 || dd < 0 {
				du, dd, isNew = up, down, true
			}
		}
		if cid != "" {
			seen[cid] = [2]int64{up, down}
		}
		kind := SourceKind(src, localIPs)
		key := src
		switch kind {
		case "gateway":
			key = GatewayDeviceKey
		case "remote":
			key = RemoteDeviceKey
		}
		d := st.devices[key]
		if d == nil {
			d = newDevice(key, now, kind)
			st.devices[key] = d
		}
		if kind == "remote" {
			d.RemoteIPs[src] = now
		}
		inbound := strings.TrimSpace(strOr(meta["type"]))
		if inbound == "" {
			inbound = "Unknown"
		}
		if isNew {
			d.Inbounds[inbound]++
		}
		d.UploadTotal += du
		d.DownloadTotal += dd
		d.LastSeen = now
		delta := deltas[key]
		if delta == nil {
			delta = &[3]int64{}
			deltas[key] = delta
		}
		delta[0] += du
		delta[1] += dd
		delta[2]++
		host := strOr(meta["host"])
		if host == "" {
			host = strOr(meta["destinationIP"])
		}
		host = truncRunes(strings.TrimSpace(host), 253)
		if host != "" {
			e := d.Domains[host]
			if e == nil {
				e = &domainEntry{Last: now}
				d.Domains[host] = e
			}
			e.Bytes += du + dd
			e.Last = now
			if isNew {
				e.Count++
			}
			start := strOr(conn["start"])
			if d.LastHost == "" || start >= d.LastStart {
				d.LastHost, d.LastStart = host, start
			}
		}
		label := connectionChainLabel(conn)
		d.Chains[label] += du + dd
	}
	for key, d := range st.devices {
		if delta := deltas[key]; delta != nil {
			d.ActiveConnections = delta[2]
			d.RateUp = delta[0] / interval
			d.RateDown = delta[1] / interval
			trimDevice(d)
		} else {
			d.ActiveConnections, d.RateUp, d.RateDown = 0, 0, 0
		}
	}
	trimDeviceTable(st.devices)
	st.prev = seen
	st.sampledAt = now
	st.controllerError = ""
	st.dirty = true
	return len(deltas)
}

func coerceDevice(key string, raw map[string]any) *device {
	if raw == nil {
		return nil
	}
	kind := strOr(raw["kind"])
	if kind != "lan" && kind != "remote" && kind != "gateway" {
		switch {
		case pyTruthy(raw["is_gateway"]):
			kind = "gateway"
		case key == RemoteDeviceKey:
			kind = "remote"
		default:
			// app.py calls source_kind(key) with one argument here, which raises
			// TypeError and falls back to "lan". Keep that effective behaviour.
			kind = "lan"
		}
	}
	d := newDevice(key, firstNumber(raw["first_seen"]), kind)
	d.LastSeen = firstNumber(raw["last_seen"])
	d.UploadTotal = maxI(0, firstNumber(raw["upload_total"]))
	d.DownloadTotal = maxI(0, firstNumber(raw["download_total"]))
	d.MAC = truncRunes(strOr(raw["mac"]), 32)
	d.LastHost = truncRunes(strOr(raw["last_host"]), 253)
	d.LastStart = truncRunes(strOr(raw["last_start"]), 64)
	for host, e := range asMap(raw["domains"]) {
		em, ok := e.(map[string]any)
		if ok && host != "" {
			d.Domains[truncRunes(host, 253)] = &domainEntry{
				Count: maxI(0, firstNumber(em["count"])), Bytes: maxI(0, firstNumber(em["bytes"])), Last: firstNumber(em["last"]),
			}
		}
	}
	for label, total := range asMap(raw["chains"]) {
		if label != "" {
			d.Chains[truncRunes(label, 200)] = maxI(0, firstNumber(total))
		}
	}
	for name, count := range asMap(raw["inbounds"]) {
		if name != "" {
			d.Inbounds[truncRunes(name, 40)] = maxI(0, firstNumber(count))
		}
	}
	for ip, last := range asMap(raw["remote_ips"]) {
		if ip != "" {
			d.RemoteIPs[truncRunes(ip, 64)] = firstNumber(last)
		}
	}
	trimDevice(d)
	return d
}

// LoadDeviceState reads devices.json; missing / broken → empty.
func (pn *Panel) LoadDeviceState(path string) bool {
	if path == "" {
		path = pn.P.DevicesFile
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var top map[string]any
	if json.Unmarshal(data, &top) != nil || top == nil {
		return false
	}
	devices := map[string]*device{}
	for key, raw := range asMap(top["devices"]) {
		rm, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		// app.py means to drop old per-IP public records here, but its
		// source_kind(str(key)) call is missing an argument and the TypeError is
		// swallowed, so nothing is dropped. Keep the effective behaviour.
		if d := coerceDevice(key, rm); d != nil {
			devices[key] = d
		}
	}
	trimDeviceTable(devices)
	notes := map[string]string{}
	for k, v := range asMap(top["notes"]) {
		if s, ok := v.(string); ok && s != "" {
			notes[k] = truncRunes(s, DeviceNoteMaxLen)
		}
	}
	pn.devMu.Lock()
	pn.dev.devices, pn.dev.notes, pn.dev.prev, pn.dev.dirty = devices, notes, map[string][2]int64{}, false
	pn.devMu.Unlock()
	return true
}

func atomicWriteBytes(path, prefix string, data []byte, mode os.FileMode, sync bool) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(dir, fmt.Sprintf(".%s.%d.%s.tmp", prefix, os.Getpid(), randHex(4)))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil && sync {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp, mode)
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

func (pn *Panel) SaveDeviceState(path string) error {
	if path == "" {
		path = pn.P.DevicesFile
	}
	pn.devMu.Lock()
	data := jsonMarshal(M{"version": 1, "saved_at": unixNow(), "devices": pn.dev.devices, "notes": pn.dev.notes})
	pn.dev.dirty = false
	pn.devMu.Unlock()
	return atomicWriteBytes(path, "devices", data, 0o644, true)
}

func (pn *Panel) refreshDeviceNeighbours() {
	local := pn.detectLocalIPs()
	neigh := pn.detectNeighbours()
	upstream := pn.detectUpstreamRouter()
	macs := map[string]string{}
	for ip, n := range neigh {
		if n.MAC != "" {
			macs[ip] = n.MAC
		}
	}
	pn.devMu.Lock()
	defer pn.devMu.Unlock()
	pn.dev.localIPs, pn.dev.neighbours, pn.dev.upstream, pn.dev.macs = local, neigh, upstream, macs
	for key, d := range pn.dev.devices {
		if mac, ok := macs[key]; ok {
			d.MAC = mac
		}
	}
}

// ---------------------------------------------------------------- payloads

func deviceKind(d *device) string {
	if d.Kind != "" {
		return d.Kind
	}
	if d.IsGateway {
		return "gateway"
	}
	return "lan"
}

func devicePayload(key string, d *device, notes map[string]string, now int64, neighbours map[string]neighbour, upstream string) M {
	type dom struct {
		host string
		e    *domainEntry
	}
	doms := make([]dom, 0, len(d.Domains))
	for h, e := range d.Domains {
		doms = append(doms, dom{h, e})
	}
	sort.Slice(doms, func(i, j int) bool {
		if doms[i].e.Bytes != doms[j].e.Bytes {
			return doms[i].e.Bytes > doms[j].e.Bytes
		}
		return doms[i].host < doms[j].host
	})
	if len(doms) > 12 {
		doms = doms[:12]
	}
	top := make([]M, 0, len(doms))
	for _, it := range doms {
		top = append(top, M{"host": it.host, "bytes": it.e.Bytes, "count": it.e.Count})
	}
	chainsSorted := sortedByValue(d.Chains)
	chains := []M{}
	for i := len(chainsSorted) - 1; i >= 0 && len(chains) < 5; i-- {
		chains = append(chains, M{"label": chainsSorted[i].k, "bytes": chainsSorted[i].v})
	}
	inbounds := map[string]int64{}
	for k, v := range d.Inbounds {
		inbounds[k] = v
	}
	inSorted := sortedByValue(inbounds)
	inboundTypes := []string{}
	for i := len(inSorted) - 1; i >= 0; i-- {
		inboundTypes = append(inboundTypes, inSorted[i].k)
	}
	remoteSorted := sortedByValue(d.RemoteIPs)
	remote := []string{}
	for i := len(remoteSorted) - 1; i >= 0 && len(remote) < deviceRemoteIPsShow; i-- {
		remote = append(remote, remoteSorted[i].k)
	}
	kind := deviceKind(d)
	nb := neighbours[key]
	mac := d.MAC
	if mac == "" {
		mac = nb.MAC
	}
	return M{
		"ip": key, "kind": kind, "mac": mac, "note": notes[key],
		"online":             now-d.LastSeen <= DeviceOnlineSeconds,
		"is_gateway":         kind == "gateway",
		"is_upstream_router": upstream != "" && key == upstream,
		"seen_via":           "traffic",
		"neighbour_state":    nb.State,
		"inbounds":           inbounds,
		"inbound_types":      inboundTypes,
		"remote_ips":         remote,
		"remote_ip_count":    len(d.RemoteIPs),
		"last_seen":          d.LastSeen,
		"first_seen":         d.FirstSeen,
		"active_connections": d.ActiveConnections,
		"rate_up":            d.RateUp,
		"rate_down":          d.RateDown,
		"upload_total":       d.UploadTotal,
		"download_total":     d.DownloadTotal,
		"top_domains":        top,
		"chains":             chains,
		"last_host":          d.LastHost,
	}
}

func neighbourPayload(ip string, n neighbour, notes map[string]string, upstream string) M {
	return M{
		"ip": ip, "kind": "lan", "mac": n.MAC, "note": notes[ip], "online": false, "is_gateway": false,
		"is_upstream_router": upstream != "" && ip == upstream, "seen_via": "neighbour", "neighbour_state": n.State,
		"inbounds": M{}, "inbound_types": []string{}, "remote_ips": []string{}, "remote_ip_count": 0,
		"last_seen": 0, "first_seen": 0, "active_connections": 0, "rate_up": 0, "rate_down": 0,
		"upload_total": 0, "download_total": 0, "top_domains": []M{}, "chains": []M{}, "last_host": "",
	}
}

func neighbourOnlyIPs(devices map[string]*device, neighbours map[string]neighbour, local map[string]bool) []string {
	var out []string
	for ip, n := range neighbours {
		if _, ok := devices[ip]; ok || !neighbourVisible[n.State] {
			continue
		}
		if SourceKind(ip, local) != "lan" {
			continue
		}
		a, ok := parseIP(ip)
		if !ok || ipIsLinkLocal(a) {
			continue
		}
		out = append(out, ip)
	}
	sort.Slice(out, func(i, j int) bool { return ipLess(out[i], out[j]) })
	return out
}

func pseudoDeviceActive(item M) bool {
	k := item["kind"]
	if k != "gateway" && k != "remote" {
		return true
	}
	return firstNumber(item["active_connections"]) != 0 || firstNumber(item["rate_up"]) != 0 || firstNumber(item["rate_down"]) != 0
}

// sortedDeviceKeys gives a stable base order (by IP) before the payload sort.
func sortedDeviceKeys(devices map[string]*device) []string {
	keys := make([]string, 0, len(devices))
	for k := range devices {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		return ipLess(keys[i], keys[j]) || (!ipLess(keys[j], keys[i]) && keys[i] < keys[j])
	})
	return keys
}

func (pn *Panel) DevicesSnapshot(now int64) M {
	ik := pn.ikuaiSettings()
	if ikuaiConfigured(ik) {
		if snap := pn.ikuaiDevicesSnapshot(now, ik); snap != nil {
			return snap
		}
	}
	controller := pn.controllerSettings()
	pn.devMu.Lock()
	st := &pn.dev
	traffic := []M{}
	for _, key := range sortedDeviceKeys(st.devices) {
		item := devicePayload(key, st.devices[key], st.notes, now, st.neighbours, st.upstream)
		if pseudoDeviceActive(item) {
			traffic = append(traffic, item)
		}
	}
	var neighbourRows []M
	for _, ip := range neighbourOnlyIPs(st.devices, st.neighbours, st.localIPs) {
		neighbourRows = append(neighbourRows, neighbourPayload(ip, st.neighbours[ip], st.notes, st.upstream))
	}
	sampledAt, errMsg, errAt, upstream := st.sampledAt, st.controllerError, st.controllerErrorAt, st.upstream
	pn.devMu.Unlock()
	sort.SliceStable(traffic, func(i, j int) bool {
		a, b := traffic[i], traffic[j]
		ao, bo := a["online"].(bool), b["online"].(bool)
		if ao != bo {
			return ao
		}
		ar := a["rate_up"].(int64) + a["rate_down"].(int64)
		br := b["rate_up"].(int64) + b["rate_down"].(int64)
		if ar != br {
			return ar > br
		}
		return a["last_seen"].(int64) > b["last_seen"].(int64)
	})
	items := append(append([]M{}, traffic...), neighbourRows...)
	lanTotal, lanOnline := 0, 0
	for _, it := range items {
		if it["kind"] == "lan" {
			lanTotal++
			if it["online"] == true {
				lanOnline++
			}
		}
	}
	var online int
	var upload, download, rateUp, rateDown int64
	for _, it := range traffic {
		if it["online"] == true {
			online++
		}
		upload += it["upload_total"].(int64)
		download += it["download_total"].(int64)
		rateUp += it["rate_up"].(int64)
		rateDown += it["rate_down"].(int64)
	}
	pn.devMu.Lock()
	running := pn.samplerStarted
	pn.devMu.Unlock()
	return M{
		"devices":          items,
		"data_source":      "mihomo",
		"ikuai":            pn.ikuaiStatus(ik),
		"proxy_via_router": nil,
		"controller": M{
			"reachable": sampledAt != 0 && errMsg == "", "error": errMsg, "error_at": errAt, "base_url": controller.BaseURL,
		},
		"sampled_at":      sampledAt,
		"sample_interval": DeviceSampleInterval,
		"online_seconds":  DeviceOnlineSeconds,
		"sampler_running": running,
		"upstream_router": upstream,
		"totals": M{
			"devices": len(traffic), "online": online, "lan_total": lanTotal, "lan_online": lanOnline,
			"neighbour_only": len(neighbourRows), "upload": upload, "download": download,
			"rate_up": rateUp, "rate_down": rateDown,
		},
	}
}

func (pn *Panel) devicesSummary(now int64) M {
	ik := pn.ikuaiSettings()
	if ikuaiConfigured(ik) {
		if snap := pn.ikuaiDevicesSnapshot(now, ik); snap != nil {
			t := snap["totals"].(M)
			return M{"online": t["online"], "total": t["devices"], "lan_online": t["lan_online"], "lan_total": t["lan_total"]}
		}
	}
	pn.devMu.Lock()
	defer pn.devMu.Unlock()
	st := &pn.dev
	neighbourCount := len(neighbourOnlyIPs(st.devices, st.neighbours, st.localIPs))
	online, lan, lanOnline := 0, 0, 0
	for _, d := range st.devices {
		isOnline := now-d.LastSeen <= DeviceOnlineSeconds
		if isOnline {
			online++
		}
		if deviceKind(d) == "lan" {
			lan++
			if isOnline {
				lanOnline++
			}
		}
	}
	return M{"online": online, "total": len(st.devices), "lan_online": lanOnline, "lan_total": lan + neighbourCount}
}

func (pn *Panel) resetDeviceTotals() error {
	pn.devMu.Lock()
	for _, d := range pn.dev.devices {
		d.UploadTotal, d.DownloadTotal = 0, 0
		d.Domains, d.Chains = map[string]*domainEntry{}, map[string]int64{}
		d.LastHost, d.LastStart = "", ""
		d.RateUp, d.RateDown = 0, 0
	}
	pn.dev.dirty = true
	pn.devMu.Unlock()
	return pn.SaveDeviceState("")
}

func (pn *Panel) setDeviceNote(ip, note string) (bool, string, error) {
	ip = NormalizeSourceIP(ip)
	if _, ok := parseIP(ip); !ok {
		return false, "IP 地址不合法", nil
	}
	if strings.ContainsAny(note, "\n\r") || !isSafeText(note, DeviceNoteMaxLen*4) || runeLen(note) > DeviceNoteMaxLen {
		return false, fmt.Sprintf("备注最多 %d 个字符，且不能包含换行", DeviceNoteMaxLen), nil
	}
	note = strings.TrimSpace(note)
	pn.devMu.Lock()
	if note != "" {
		pn.dev.notes[ip] = note
	} else {
		delete(pn.dev.notes, ip)
	}
	pn.dev.dirty = true
	pn.devMu.Unlock()
	if err := pn.SaveDeviceState(""); err != nil {
		return false, "", err
	}
	if note != "" {
		return true, "备注已保存", nil
	}
	return true, "备注已清除", nil
}

// ---------------------------------------------------------------- sampler

func (pn *Panel) sampleDevicesOnce() bool {
	ok, data := pn.MihomoAPIGet("/connections", 3*time.Second)
	if ok {
		pn.RecordTrafficSample(data, pn.Now())
		pn.ApplyConnectionsSample(asList(data["connections"]), pn.nowInt(), nil)
		return true
	}
	pn.devMu.Lock()
	msg := strOr(data["error"])
	if msg == "" {
		msg = "controller unreachable"
	}
	pn.dev.controllerError = msg
	pn.dev.controllerErrorAt = unixNow()
	for _, d := range pn.dev.devices {
		d.ActiveConnections, d.RateUp, d.RateDown = 0, 0, 0
	}
	pn.devMu.Unlock()
	return false
}

func (pn *Panel) samplerLoop() {
	defer close(pn.samplerDone)
	lastPersist := pn.Now()
	lastNeigh := 0.0
	for {
		func() {
			defer func() {
				if r := recover(); r != nil {
					pn.logf("WARNING", "设备采样失败：%v", r)
				}
			}()
			now := pn.Now()
			if now-lastNeigh >= deviceNeighEvery {
				pn.refreshDeviceNeighbours()
				lastNeigh = now
			}
			pn.sampleDevicesOnce()
			if err := pn.pollIkuai(0, false, nil); err != nil {
				pn.logf("WARNING", "拉取爱快终端失败：%v", err)
			}
			if now-lastPersist >= devicePersistEvery {
				pn.devMu.Lock()
				dirty := pn.dev.dirty
				pn.devMu.Unlock()
				if dirty {
					if err := pn.SaveDeviceState(""); err != nil {
						pn.logf("WARNING", "设备采样失败：%v", err)
					}
				}
				pn.trafficMu.Lock()
				tdirty := pn.traffic.Dirty
				pn.trafficMu.Unlock()
				if tdirty {
					if _, err := pn.SaveTrafficDaily(""); err != nil {
						pn.logf("WARNING", "设备采样失败：%v", err)
					}
				}
				lastPersist = now
			}
		}()
		select {
		case <-pn.stopSampler:
			return
		case <-time.After(DeviceSampleInterval * time.Second):
		}
	}
}

// StartDeviceSampler loads persisted state and starts the background loop.
func (pn *Panel) StartDeviceSampler() bool {
	pn.devMu.Lock()
	if pn.samplerStarted {
		pn.devMu.Unlock()
		return false
	}
	pn.samplerStarted = true
	pn.stopSampler = make(chan struct{})
	pn.samplerDone = make(chan struct{})
	pn.devMu.Unlock()
	pn.LoadDeviceState("")
	pn.LoadTrafficDaily("")
	go pn.samplerLoop()
	return true
}

// StopDeviceSampler stops the loop and persists state (SIGTERM / atexit).
func (pn *Panel) StopDeviceSampler() {
	pn.devMu.Lock()
	started := pn.samplerStarted
	pn.devMu.Unlock()
	if started {
		close(pn.stopSampler)
		select {
		case <-pn.samplerDone:
		case <-time.After(10 * time.Second):
		}
	}
	if err := pn.SaveDeviceState(""); err != nil {
		pn.logf("WARNING", "退出时保存设备统计失败：%v", err)
	}
	if _, err := pn.SaveTrafficDaily(""); err != nil {
		pn.logf("WARNING", "退出时保存今日流量失败：%v", err)
	}
}
