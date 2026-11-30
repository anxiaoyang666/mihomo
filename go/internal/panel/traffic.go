package panel

import (
	"encoding/json"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	trafficSeriesPoints   = 120
	trafficDayOffset      = 8 * 3600
	trafficBreakdownKeys  = 300
	trafficBreakdownOther = "其他"
)

type dayTotal struct {
	Date string `json:"date"`
	Down int64  `json:"down"`
	Up   int64  `json:"up"`
}

// breakdown is [down, up] or [down, up, group] in JSON.
type breakdown struct {
	Down, Up int64
	Group    string
	HasGroup bool
}

func (b *breakdown) MarshalJSON() ([]byte, error) {
	if b.HasGroup {
		return json.Marshal([]any{b.Down, b.Up, b.Group})
	}
	return json.Marshal([]any{b.Down, b.Up})
}

type trafficDaily struct {
	Date           string
	Down, Up       int64
	Yesterday      *dayTotal
	Dirty          bool
	ByExit, ByRule map[string]*breakdown
	BreakdownSince int64
	BreakdownBase  int64
}

type trafficPrev struct {
	At       float64
	Down, Up int64
	Inbound  map[string][2]int64
	Conns    map[string][2]int64
}

// TrafficDay is the Beijing-time date (UTC+8) for an epoch.
func TrafficDay(now float64) string {
	return time.Unix(int64(now)+trafficDayOffset, 0).UTC().Format("2006-01-02")
}

// addDailyTraffic: caller holds trafficMu.
func (pn *Panel) addDailyTraffic(now float64, dDown, dUp int64) {
	t := &pn.traffic
	day := TrafficDay(now)
	if t.Date != day {
		if t.Date != "" && t.Date == TrafficDay(now-86400) {
			t.Yesterday = &dayTotal{t.Date, t.Down, t.Up}
		} else if t.Date != "" {
			t.Yesterday = nil
		}
		t.Date, t.Down, t.Up = day, 0, 0
		t.ByExit, t.ByRule = map[string]*breakdown{}, map[string]*breakdown{}
		t.BreakdownSince, t.BreakdownBase = 0, 0
	}
	t.Down += maxI(0, dDown)
	t.Up += maxI(0, dUp)
	t.Dirty = true
}

func isListenerInbound(conn map[string]any) bool {
	name := strOr(asMap(conn["metadata"])["inboundName"])
	return name != "" && !strings.HasPrefix(name, "DEFAULT-")
}

func connectionBreakdownKeys(conn map[string]any) (string, string, string) {
	chains := asList(conn["chains"])
	exit, group := "DIRECT", ""
	if len(chains) > 0 {
		exit = str(chains[0])
		group = str(chains[len(chains)-1])
	}
	rule := strings.TrimSpace(strOr(conn["rule"]))
	if rule == "" {
		rule = "未知规则"
	}
	payload := strings.TrimSpace(strOr(conn["rulePayload"]))
	label := rule
	if payload != "" {
		label = rule + "(" + payload + ")"
	}
	if isListenerInbound(conn) {
		label, group = "其他站点经隧道访问本地", ""
	}
	return truncRunes(exit, 80), truncRunes(label, 120), truncRunes(group, 80)
}

func addBreakdown(bucket map[string]*breakdown, key string, dDown, dUp int64, group *string) {
	if _, ok := bucket[key]; !ok && len(bucket) >= trafficBreakdownKeys {
		key = trafficBreakdownOther
	}
	e := bucket[key]
	if e == nil {
		e = &breakdown{HasGroup: group != nil}
		bucket[key] = e
	}
	e.Down += dDown
	e.Up += dUp
	if group != nil && *group != "" {
		e.Group = *group
	}
}

func breakdownRows(bucket map[string]*breakdown, limit int) []M {
	rows := make([]M, 0, len(bucket))
	for _, k := range sortedKeys(bucket) {
		v := bucket[k]
		row := M{"name": k, "down": v.Down, "up": v.Up, "total": v.Down + v.Up}
		if v.HasGroup {
			row["group"] = v.Group
		}
		rows = append(rows, row)
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i]["total"].(int64) > rows[j]["total"].(int64) })
	if len(rows) > limit {
		rows = rows[:limit]
	}
	return rows
}

func (pn *Panel) trafficBreakdown(limit int) M {
	pn.trafficMu.Lock()
	defer pn.trafficMu.Unlock()
	t := &pn.traffic
	var covered int64
	for _, v := range t.ByExit {
		covered += v.Down + v.Up
	}
	return M{
		"exits": breakdownRows(t.ByExit, limit), "rules": breakdownRows(t.ByRule, limit),
		"covered": covered, "since": t.BreakdownSince,
		"measured": maxI(0, t.Down+t.Up-t.BreakdownBase),
	}
}

func (pn *Panel) trafficDailySummary(now float64) M {
	pn.trafficMu.Lock()
	defer pn.trafficMu.Unlock()
	pn.addDailyTraffic(now, 0, 0)
	t := &pn.traffic
	var y any
	if t.Yesterday != nil {
		cp := *t.Yesterday
		y = cp
	}
	return M{"today": dayTotal{t.Date, t.Down, t.Up}, "yesterday": y}
}

var dateRE = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

func cleanBucket(v any, width int) map[string]*breakdown {
	out := map[string]*breakdown{}
	m := asMap(v)
	for i, key := range sortedKeys(m) {
		if i >= trafficBreakdownKeys {
			break
		}
		item := asList(m[key])
		if len(item) < 2 {
			continue
		}
		b := &breakdown{Down: firstNumber(item[0]), Up: firstNumber(item[1])}
		if width == 3 {
			b.HasGroup = true
			if len(item) > 2 {
				b.Group = truncRunes(str(item[2]), 80)
			}
		}
		out[truncRunes(key, 120)] = b
	}
	return out
}

// LoadTrafficDaily reads traffic_daily.json (also the iKuai today counters).
func (pn *Panel) LoadTrafficDaily(path string) bool {
	if path == "" {
		path = pn.P.TrafficFile
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var data map[string]any
	if json.Unmarshal(raw, &data) != nil || data == nil || !dateRE.MatchString(strOr(data["date"])) {
		return false
	}
	var y *dayTotal
	if ym := asMap(data["yesterday"]); ym != nil && dateRE.MatchString(strOr(ym["date"])) {
		y = &dayTotal{ym["date"].(string), firstNumber(ym["down"]), firstNumber(ym["up"])}
	}
	pn.trafficMu.Lock()
	pn.traffic = trafficDaily{
		Date: data["date"].(string), Down: firstNumber(data["down"]), Up: firstNumber(data["up"]),
		Yesterday: y, ByExit: cleanBucket(data["by_exit"], 2), ByRule: cleanBucket(data["by_rule"], 3),
		BreakdownSince: firstNumber(data["breakdown_since"]), BreakdownBase: firstNumber(data["breakdown_base"]),
	}
	pn.trafficMu.Unlock()
	if dt := asMap(data["device_today"]); dt != nil {
		clean := func(v any) map[string]int64 {
			out := map[string]int64{}
			m := asMap(v)
			for i, k := range sortedKeys(m) {
				if i >= 4096 {
					break
				}
				out[truncRunes(k, 64)] = firstNumber(m[k])
			}
			return out
		}
		pn.ikuaiMu.Lock()
		pn.ikuaiToday = ikuaiTodayState{Date: truncRunes(strOr(dt["date"]), 10), Last: clean(dt["last"]), Today: clean(dt["today"])}
		pn.ikuaiMu.Unlock()
	}
	return true
}

func (pn *Panel) SaveTrafficDaily(path string) (bool, error) {
	if path == "" {
		path = pn.P.TrafficFile
	}
	pn.trafficMu.Lock()
	t := &pn.traffic
	if t.Date == "" {
		pn.trafficMu.Unlock()
		return false, nil
	}
	var y any
	if t.Yesterday != nil {
		y = *t.Yesterday
	}
	payload := M{
		"date": t.Date, "down": t.Down, "up": t.Up, "yesterday": y,
		"by_exit": t.ByExit, "by_rule": t.ByRule,
		"breakdown_since": t.BreakdownSince, "breakdown_base": t.BreakdownBase,
	}
	data := jsonMarshal(payload)
	t.Dirty = false
	pn.trafficMu.Unlock()
	pn.ikuaiMu.Lock()
	if pn.ikuaiToday.Date != "" {
		payload["device_today"] = M{"date": pn.ikuaiToday.Date, "last": copyI64(pn.ikuaiToday.Last), "today": copyI64(pn.ikuaiToday.Today)}
		data = jsonMarshal(payload)
	}
	pn.ikuaiMu.Unlock()
	if err := atomicWriteBytes(path, "traffic_daily", data, 0o644, false); err != nil {
		return false, err
	}
	return true, nil
}

func copyI64(m map[string]int64) map[string]int64 {
	out := make(map[string]int64, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// RecordTrafficSample folds the /connections totals into today's traffic.
func (pn *Panel) RecordTrafficSample(data map[string]any, now float64) {
	down := firstNumber(data["downloadTotal"])
	up := firstNumber(data["uploadTotal"])
	connections := asList(data["connections"])
	inbound := map[string][2]int64{}
	conns := map[string][2]int64{}
	var list []map[string]any
	for _, raw := range connections {
		conn, ok := raw.(map[string]any)
		if !ok || !pyTruthy(conn["id"]) {
			continue
		}
		id := str(conn["id"])
		pair := [2]int64{firstNumber(conn["upload"]), firstNumber(conn["download"])}
		conns[id] = pair
		if isListenerInbound(conn) {
			inbound[id] = pair
		}
		list = append(list, conn)
	}
	pn.trafficMu.Lock()
	defer pn.trafficMu.Unlock()
	p := &pn.prev
	elapsed := 0.0
	if p.At != 0 {
		elapsed = now - p.At
		restarted := down < p.Down || up < p.Up
		baseDown, baseUp := p.Down, p.Up
		prevInbound, prevConns := p.Inbound, p.Conns
		if restarted {
			baseDown, baseUp = 0, 0
			prevInbound, prevConns = nil, nil
		}
		var inUp, inDown int64
		for id, c := range inbound {
			pp := prevInbound[id]
			inUp += maxI(0, c[0]-pp[0])
			inDown += maxI(0, c[1]-pp[1])
		}
		siteDown := maxI(0, down-baseDown-inDown+inUp)
		siteUp := maxI(0, up-baseUp-inUp+inDown)
		pn.addDailyTraffic(now, siteDown, siteUp)
		t := &pn.traffic
		if t.BreakdownSince == 0 {
			t.BreakdownSince = int64(now)
			t.BreakdownBase = t.Down + t.Up - siteDown - siteUp
		}
		for _, conn := range list {
			id := str(conn["id"])
			c := conns[id]
			pp := prevConns[id]
			dUp, dDown := maxI(0, c[0]-pp[0]), maxI(0, c[1]-pp[1])
			if isListenerInbound(conn) {
				dUp, dDown = dDown, dUp
			}
			if dUp == 0 && dDown == 0 {
				continue
			}
			exit, rule, group := connectionBreakdownKeys(conn)
			addBreakdown(t.ByExit, exit, dDown, dUp, nil)
			addBreakdown(t.ByRule, rule, dDown, dUp, &group)
		}
		if !restarted && elapsed > 0 && elapsed <= DeviceSampleInterval*6 {
			pn.series = append(pn.series, M{"t": int64(now), "down": int64(float64(siteDown) / elapsed), "up": int64(float64(siteUp) / elapsed)})
			if len(pn.series) > trafficSeriesPoints {
				pn.series = pn.series[len(pn.series)-trafficSeriesPoints:]
			}
		}
	}
	*p = trafficPrev{At: now, Down: down, Up: up, Inbound: inbound, Conns: conns}
}

func (pn *Panel) trafficSeries() []M {
	pn.trafficMu.Lock()
	defer pn.trafficMu.Unlock()
	out := make([]M, len(pn.series))
	for i, it := range pn.series {
		cp := M{}
		for k, v := range it {
			cp[k] = v
		}
		out[i] = cp
	}
	return out
}
