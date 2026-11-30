package panel

// Replays go/testdata/golden.json, generated from the Python implementation by
// go/testdata/gen_golden.py, and requires identical results.

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/anxiaoyang666/mihomo/go/internal/envfile"
	"github.com/anxiaoyang666/mihomo/go/internal/notify"
)

type goldenCase struct {
	Fn   string `json:"fn"`
	Args []any  `json:"args"`
	Out  any    `json:"out"`
	Name string `json:"name"`
}

func loadGolden(t *testing.T) []goldenCase {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "golden.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases []goldenCase
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	return cases
}

func roundTrip(v any) any {
	var out any
	if err := json.Unmarshal(jsonMarshal(v), &out); err != nil {
		panic(err)
	}
	return out
}

func sortedInts(m map[int]bool) []int {
	out := []int{}
	for k := range m {
		out = append(out, k)
	}
	sort.Ints(out)
	return out
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func asStrings(v any) []string {
	var out []string
	for _, x := range v.([]any) {
		out = append(out, x.(string))
	}
	return out
}

func num(v any) int { return int(v.(float64)) }

func (c goldenCase) s(i int) string {
	if c.Args[i] == nil {
		return ""
	}
	return c.Args[i].(string)
}

func runGolden(t *testing.T, c goldenCase) any {
	a := c.Args
	switch c.Fn {
	case "parse_env_line":
		k, v, ok := envfile.ParseLine(c.s(0))
		if !ok {
			return nil
		}
		return []any{k, v}
	case "env_line":
		line, err := envfile.Line(c.s(0), c.s(1))
		if err != nil {
			t.Fatal(err)
		}
		return line
	case "nf.build_title":
		return notify.BuildTitle(c.s(0), c.s(1), c.s(2))
	case "nf.build_body":
		return notify.BuildBody(asStrings(a[0]))
	case "nf.validate_site_name":
		ok, text, msg := notify.ValidateSiteName(c.s(0))
		if ok {
			return []any{true, text, ""}
		}
		return []any{false, text, msg}
	case "nf.prepare_sequence":
		path := filepath.Join(t.TempDir(), "notify_state.json")
		seq := []struct {
			level string
			now   float64
		}{{"fail", 1000}, {"fail", 2000}, {"fail", 1000 + 3*86400}, {"fail", 1000 + 3*86400 + 10},
			{"ok", 1000 + 4*86400}, {"ok", 1000 + 4*86400 + 5}, {"warn", 1000 + 5*86400}}
		var out []any
		for _, s := range seq {
			title, body, ok := notify.Prepare(s.level, "订阅更新失败", []string{"line1", "line2", "line3", "line4", "line5"}, "站", "sub", path, s.now)
			if ok {
				out = append(out, []any{title, body})
			} else {
				out = append(out, nil)
			}
		}
		return out
	case "parse_daily_time":
		h, m := ParseDailyTime(c.s(0), num(a[1]), num(a[2]))
		return []any{h, m}
	case "is_safe_cron":
		return IsSafeCron(c.s(0))
	case "cron_to_mode":
		return CronToMode(c.s(0), c.s(1))
	case "build_schedule":
		return BuildSchedule(c.s(0), c.s(1), c.s(2), c.s(3))
	case "is_valid_web_username":
		return IsValidWebUsername(c.s(0))
	case "password_is_strong":
		return PasswordIsStrong(c.s(0))
	case "password_is_hashed":
		return PasswordIsHashed(c.s(0))
	case "check_password_value":
		return CheckPasswordValue(c.s(0), c.s(1))
	case "parse_peers":
		return ParsePeers(a[0])
	case "validate_ikuai_url":
		ok, v := ValidateIkuaiURL(c.s(0))
		return []any{ok, v}
	case "traffic_day":
		return TrafficDay(a[0].(float64))
	case "panel_version_tuple":
		v, ok := VersionTuple(c.s(0))
		if !ok {
			return nil
		}
		return v[:]
	case "parse_panel_version":
		return nilIfEmptyKeep(ParsePanelVersion(c.s(0)), c.Out)
	case "github_archive_url":
		return GithubArchiveURL(c.s(0), c.s(1))
	case "normalize_rule_domains":
		return orEmpty(NormalizeRuleDomains(c.s(0)))
	case "rule_content_problem":
		e, h := RuleContentProblem(c.s(0))
		return []any{e, h}
	case "normalize_local_networks":
		nets, msg := NormalizeLocalNetworks(c.s(0))
		return []any{orEmpty(nets), nilIfEmpty(msg)}
	case "render_sync_blocks":
		return RenderSyncBlocks(c.s(0))
	case "render_sync_blocks_twice":
		return RenderSyncBlocks(RenderSyncBlocks(c.s(0)))
	case "sync_blocks_mode":
		return SyncBlocksMode(c.s(0))
	case "proxy_policy_name":
		return ProxyPolicyName(c.s(0))
	case "home_policy_name":
		return HomePolicyName(c.s(0))
	case "proxy_group_names":
		return orEmpty(ProxyGroupNames(c.s(0)))
	case "config_needs_restart":
		need, reasons := ConfigNeedsRestart(c.s(0), c.s(1))
		return []any{need, orEmpty(reasons)}
	case "flask_session":
		s, err := DecodeSession(c.s(0), c.s(1), time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return s
	case "proxy_group_summary":
		return orEmptyM(ProxyGroupSummary(a[0].(map[string]any)))
	case "parse_neighbours":
		out := M{}
		for ip, n := range ParseNeighbours(c.s(0)) {
			out[ip] = M{"mac": n.MAC, "state": n.State}
		}
		return out
	case "normalize_source_ip":
		return NormalizeSourceIP(a[0])
	case "au.pick_core_release":
		tag, newest, note := PickCoreRelease(a[0], num(a[1]), a[2].(float64))
		return []any{tag, newest, note}
	case "au.parse_listen":
		h, p := ParseListen(c.s(0))
		return []any{h, p}
	case "au.fallback_health_targets":
		en, listen, ports := fallbackHealthTargets(c.s(0))
		return []any{en, listen, sortedInts(ports)}
	case "au.parse_proc_net_tcp":
		return sortedInts(ParseProcNetTCP(c.s(0)))
	case "au.build_dns_query":
		return hex.EncodeToString(BuildDNSQuery(c.s(0), uint16(num(a[1]))))
	case "au.parse_dns_answer_count":
		data, _ := hex.DecodeString(c.s(0))
		n, msg := ParseDNSAnswerCount(data, uint16(num(a[1])))
		return []any{n, msg}
	case "au.core_asset":
		n, u := CoreAsset(c.s(0), c.s(1))
		return []any{n, u}
	case "au.notice_for":
		level, subject, lines, ok := NoticeFor(a[0].(map[string]any))
		if !ok {
			return nil
		}
		return []any{level, subject, lines}
	case "devices_sequence":
		pn := testPanel(t)
		t0 := int64(num(a[1]))
		var counts []int
		for i, sample := range a[0].([]any) {
			counts = append(counts, pn.ApplyConnectionsSample(sample.([]any), t0+int64(5*i), map[string]bool{}))
		}
		return M{"counts": counts, "snapshot": pn.DevicesSnapshot(t0 + 10), "summary": pn.devicesSummary(t0 + 10)}
	case "ikuai_sequence":
		return ikuaiSequence(t, a[0].([]any))
	case "traffic_sequence":
		pn := testPanel(t)
		t0 := a[1].(float64)
		for i, sample := range a[0].([]any) {
			pn.RecordTrafficSample(sample.(map[string]any), t0+float64(5*i))
		}
		return M{"summary": pn.trafficDailySummary(t0 + 20), "series": pn.trafficSeries()}
	case "au.subject_of":
		return subjectOf(c.s(0), c.s(1))
	case "au.short_text":
		return shortText(c.s(0), num(a[1]))
	}
	t.Fatalf("no Go mapping for %s", c.Fn)
	return nil
}

// testPanel is a panel on a temp MIHOMO_DIR whose commands all fail
// (no ip / systemctl / crontab side effects).
func testPanel(t *testing.T) *Panel {
	t.Helper()
	dir := t.TempDir()
	pn := New(NewPaths(dir, filepath.Join(dir, "log")))
	pn.Run = func(args []string, stdin string, timeout time.Duration) Result {
		return Result{Code: 127, Err: "disabled in tests"}
	}
	pn.Log.SetOutput(io.Discard)
	return pn
}

func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func orEmptyM(s []M) []M {
	if s == nil {
		return []M{}
	}
	return s
}

// nilIfEmptyKeep: Python returns None or "" depending on the function.
func nilIfEmptyKeep(s string, want any) any {
	if s == "" && want == nil {
		return nil
	}
	return s
}

func TestGoldenAgainstPython(t *testing.T) {
	for i, c := range loadGolden(t) {
		got := roundTrip(runGolden(t, c))
		if !reflect.DeepEqual(got, c.Out) {
			label := c.Fn
			if c.Name != "" {
				label += "/" + c.Name
			}
			args := string(jsonMarshal(c.Args))
			if len(args) > 300 {
				args = args[:300] + "…"
			}
			if s, ok := c.Out.(string); ok && strings.Count(s, "\n") > 5 {
				t.Errorf("#%d %s args=%s\n--- python\n%s\n--- go\n%v", i, label, args, s, got)
				continue
			}
			t.Errorf("#%d %s args=%s\n python: %s\n     go: %s", i, label, args, jsonMarshal(c.Out), jsonMarshal(got))
		}
	}
}

func toClientList(v any) []any {
	if v == nil {
		return []any{}
	}
	return v.([]any)
}

// ikuaiSequence replays gen_golden.py's scripted iKuai router (online -> offline -> online)
// through pollIkuai + DevicesSnapshot.
func ikuaiSequence(t *testing.T, steps []any) []M {
	pn := testPanel(t)
	if err := pn.WriteEnv(map[string]string{"IKUAI_URL": "https://10.10.30.1", "IKUAI_TOKEN": "tok-golden"}); err != nil {
		t.Fatal(err)
	}
	var online, offline, static []any
	var fail []string
	pn.IkuaiGet = func(baseURL, token, path string, params [][2]string) (any, error) {
		for _, f := range fail {
			if strings.HasSuffix(path, f) {
				return nil, errors.New("HTTP 500")
			}
		}
		res := map[string]any{}
		switch {
		case strings.HasSuffix(path, "/clients-online"):
			res = map[string]any{"data": online, "total": float64(len(online))}
		case strings.HasSuffix(path, "/clients-offline"):
			res = map[string]any{"offline_data": offline, "offline_total": float64(len(offline))}
		case strings.HasSuffix(path, "/dhcp/static"):
			res = map[string]any{"static_data": static, "static_total": float64(len(static))}
		default:
			t.Fatalf("unexpected path %s", path)
		}
		return map[string]any{"code": float64(0), "results": res}, nil
	}
	var out []M
	for _, raw := range steps {
		s := raw.([]any)
		online, offline, static = toClientList(s[2]), toClientList(s[3]), toClientList(s[4])
		fail = nil
		for _, f := range toClientList(s[5]) {
			fail = append(fail, f.(string))
		}
		now := int64(num(s[0]))
		if err := pn.pollIkuai(now, s[1].(bool), nil); err != nil {
			t.Fatal(err)
		}
		out = append(out, pn.DevicesSnapshot(now))
	}
	return out
}
