package panel

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Rule ids in match order: 强制直连 > 强制家宽 > 强制代理.
var RuleIDs = []string{"force-cn", "force-home", "force-nocn"}

var (
	RuleProviderNames = map[string]string{"force-cn": "mosctl_force_cn", "force-home": "mosctl_force_home", "force-nocn": "mosctl_force_nocn"}
	RuleLabels        = map[string]string{"force-cn": "强制直连", "force-home": "强制家宽", "force-nocn": "强制代理"}
	HomePolicyNames   = []string{"🏠 家宽", "家宽"}
)

const (
	RuleSyncBegin       = "# MOSCTL_MIHOMO_RULE_SYNC_BEGIN"
	RuleSyncEnd         = "# MOSCTL_MIHOMO_RULE_SYNC_END"
	FakeIPFilterBegin   = "# MOSCTL_MIHOMO_FAKE_IP_FILTER_BEGIN"
	FakeIPFilterEnd     = "# MOSCTL_MIHOMO_FAKE_IP_FILTER_END"
	RuleProvidersBegin  = "# MOSCTL_MIHOMO_RULE_PROVIDERS_BEGIN"
	RuleProvidersEnd    = "# MOSCTL_MIHOMO_RULE_PROVIDERS_END"
	ruleContentMaxBytes = 50000
)

func isSyncableRule(id string) bool {
	_, ok := RuleProviderNames[id]
	return ok
}

var (
	ruleDomainRE      = regexp.MustCompile(`^[A-Za-z0-9*_.-]+\.[A-Za-z0-9_.-]+$`)
	ruleStripPrefixes = []string{"domain-suffix,", "domain,", "domain:", "full:"}
	ruleMosdnsOnly    = []string{"keyword:", "regexp:"}
)

type ruleProblem struct {
	line int
	item string
	kind string // space / url / invalid / mosdns_only
}

// ParseRuleDomains returns (domains, problems).
func ParseRuleDomains(content string) ([]string, []ruleProblem) {
	var domains []string
	var problems []ruleProblem
	text := strings.ReplaceAll(content, "|", "\n")
	for i, line := range splitLines(text) {
		number := i + 1
		item := strings.TrimSpace(strings.SplitN(line, "#", 2)[0])
		if item == "" {
			continue
		}
		if len(strings.Fields(item)) != 1 {
			problems = append(problems, ruleProblem{number, item, "space"})
			continue
		}
		lower := strings.ToLower(item)
		mosdns := false
		for _, p := range ruleMosdnsOnly {
			if strings.HasPrefix(lower, p) {
				mosdns = true
			}
		}
		if mosdns {
			problems = append(problems, ruleProblem{number, item, "mosdns_only"})
			continue
		}
		for _, p := range ruleStripPrefixes {
			if strings.HasPrefix(lower, p) {
				item = item[len(p):]
				break
			}
		}
		if strings.Contains(item, "://") || strings.Contains(item, "/") {
			problems = append(problems, ruleProblem{number, item, "url"})
			continue
		}
		item = strings.TrimLeft(item, ".")
		if ruleDomainRE.MatchString(item) {
			domains = append(domains, strings.ToLower(item))
		} else {
			problems = append(problems, ruleProblem{number, item, "invalid"})
		}
	}
	return dedupe(domains), problems
}

func NormalizeRuleDomains(content string) []string {
	d, _ := ParseRuleDomains(content)
	return d
}

// RuleContentProblem returns (error, note) for a local save.
func RuleContentProblem(content string) (string, string) {
	_, problems := ParseRuleDomains(content)
	for _, p := range problems {
		shown := p.item
		if runeLen(shown) > 60 {
			shown = truncRunes(shown, 60) + "…"
		}
		switch p.kind {
		case "space":
			return fmt.Sprintf("第 %d 行只能写一个域名，不能有空格（注释请用 # 开头）", p.line), ""
		case "url":
			raw := p.item
			if !strings.Contains(raw, "://") {
				raw = "http://" + raw
			}
			host := ""
			if u, err := url.Parse(raw); err == nil {
				host = strings.ToLower(u.Hostname())
			}
			msg := fmt.Sprintf("第 %d 行是网址，请只写域名", p.line)
			if host != "" {
				msg += "，例如 " + host
			}
			return msg + "：" + shown, ""
		case "invalid":
			return fmt.Sprintf("第 %d 行不是合法域名：%s", p.line, shown), ""
		}
	}
	var only []string
	for _, p := range problems {
		if p.kind == "mosdns_only" {
			only = append(only, fmt.Sprint(p.line))
		}
	}
	if len(only) > 0 {
		return "", fmt.Sprintf("第 %s 行是 keyword:/regexp: 规则，mihomo 不支持，只在 mosdns 生效", strings.Join(only, "、"))
	}
	return "", ""
}

func RuleContentText(domains []string) string {
	if len(domains) == 0 {
		return ""
	}
	return strings.Join(domains, "\n") + "\n"
}

func ruleDomainSet(content string) map[string]bool {
	out := map[string]bool{}
	for _, d := range NormalizeRuleDomains(content) {
		out[d] = true
	}
	return out
}

func setsEqual(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

func syncRulesUnchanged(current, next map[string]string) bool {
	for _, id := range RuleIDs {
		if !setsEqual(ruleDomainSet(current[id]), ruleDomainSet(next[id])) {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------- YAML lines

func findYAMLTopLevelKey(lines []string, key string) int {
	pat := regexp.MustCompile(`^` + regexp.QuoteMeta(key) + `\s*:\s*(?:#.*)?$`)
	for i, l := range lines {
		if pat.MatchString(strings.TrimRight(l, "\n")) {
			return i
		}
	}
	return -1
}

var leadingWSRE = regexp.MustCompile(`^\s*`)

func lineIndent(line string) string { return leadingWSRE.FindString(line) }

var sectionKeyRE = regexp.MustCompile(`^[^#:\s][^#]*:\s*(?:#.*)?$`)

func isYAMLSectionAtOrAbove(line string, indentLen int) bool {
	stripped := strings.TrimSpace(line)
	if stripped == "" || strings.HasPrefix(stripped, "#") {
		return false
	}
	if len(lineIndent(line)) > indentLen {
		return false
	}
	// Python slices by code point: line[indent_len:].
	rest := ""
	if r := []rune(line); indentLen <= len(r) {
		rest = string(r[indentLen:])
	}
	// Python's re.match with $ also matches before a trailing \n.
	rest = strings.TrimSuffix(rest, "\n")
	return sectionKeyRE.MatchString(rest)
}

var proxyGroupNameRE = regexp.MustCompile(`^\s*-\s*\{?\s*name\s*:\s*(?:"([^"]*)"|'([^']*)'|([^,}#\n]+))`)

// ProxyGroupNames lists proxy-groups names (flow and block style).
func ProxyGroupNames(text string) []string {
	lines := splitLines(text)
	start := findYAMLTopLevelKey(lines, "proxy-groups")
	if start < 0 {
		return nil
	}
	var names []string
	end := sectionEndIndex(lines, start)
	for _, line := range lines[start+1 : end] {
		m := proxyGroupNameRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		name := ""
		for _, g := range m[1:] {
			if g != "" {
				name = g
				break
			}
		}
		// Python takes the first non-None group, which may be "" for "".
		name = strings.TrimSpace(name)
		if name != "" {
			names = append(names, name)
		}
	}
	return names
}

func ProxyPolicyName(text string) string {
	names := ProxyGroupNames(text)
	for _, p := range []string{"♻️ 自动选择", "🚀 默认代理", "Final", "GLOBAL"} {
		if contains(names, p) {
			return p
		}
	}
	if len(names) > 0 {
		return names[0]
	}
	return "PROXY"
}

func HomePolicyName(text string) string {
	names := ProxyGroupNames(text)
	for _, p := range HomePolicyNames {
		if contains(names, p) {
			return p
		}
	}
	return ""
}

func ruleConflictProblem(next map[string]string) string {
	home := ruleDomainSet(next["force-home"])
	if len(home) == 0 {
		return ""
	}
	for _, other := range []string{"force-cn", "force-nocn"} {
		os := ruleDomainSet(next[other])
		var both []string
		for d := range home {
			if os[d] {
				both = append(both, d)
			}
		}
		sort.Strings(both)
		if len(both) > 0 {
			shown := both
			if len(shown) > 5 {
				shown = shown[:5]
			}
			s := strings.Join(shown, "、")
			if len(both) > 5 {
				s += "等"
			}
			return fmt.Sprintf("%s 同时写在强制家宽和%s里，请只留一处，未保存", s, RuleLabels[other])
		}
	}
	return ""
}

// SyncBlocksMode: provider / legacy / none.
func SyncBlocksMode(text string) string {
	if strings.Contains(text, RuleProvidersBegin) && strings.Contains(text, "RULE-SET,"+RuleProviderNames["force-cn"]+",") {
		return "provider"
	}
	if strings.Contains(text, RuleSyncBegin) {
		return "legacy"
	}
	return "none"
}

// ReadLegacyInlineSyncRules reads the old inline DOMAIN-SUFFIX block.
func ReadLegacyInlineSyncRules(text string) map[string]string {
	rules := map[string][]string{"force-cn": nil, "force-home": nil, "force-nocn": nil}
	inBlock := false
	for _, line := range splitLines(text) {
		stripped := strings.TrimSpace(line)
		if stripped == RuleSyncBegin {
			inBlock = true
			continue
		}
		if stripped == RuleSyncEnd {
			inBlock = false
			continue
		}
		if !inBlock {
			continue
		}
		if strings.HasPrefix(stripped, "- DOMAIN-SUFFIX,") {
			parts := strings.SplitN(stripped[2:], ",", 3)
			if len(parts) == 3 {
				target := "force-nocn"
				if parts[2] == "DIRECT" {
					target = "force-cn"
				}
				rules[target] = append(rules[target], parts[1])
			}
		}
	}
	out := map[string]string{}
	for k, v := range rules {
		out[k] = RuleContentText(v)
	}
	return out
}

var payloadItemRE = regexp.MustCompile(`^\s*-\s*(.+?)\s*$`)

func readRuleProviderFile(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var domains []string
	for _, line := range splitLines(string(data)) {
		m := payloadItemRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		item := strings.Trim(m[1], `'"`)
		item = strings.TrimPrefix(item, "+.")
		domains = append(domains, item)
	}
	return RuleContentText(NormalizeRuleDomains(strings.Join(domains, "\n")))
}

func (pn *Panel) readRuleProviderFiles() map[string]string {
	out := map[string]string{}
	for _, id := range RuleIDs {
		out[id] = readRuleProviderFile(pn.P.RuleProviderFile(id))
	}
	return out
}

func RenderRuleProviderFile(content string) string {
	domains := NormalizeRuleDomains(content)
	if len(domains) == 0 {
		return "payload: []\n"
	}
	var b strings.Builder
	b.WriteString("payload:\n")
	for _, d := range domains {
		b.WriteString("  - '+." + d + "'\n")
	}
	return b.String()
}

func (pn *Panel) writeRuleProviderFiles(contents map[string]string) error {
	for _, id := range RuleIDs {
		if err := writeTextAtomic(pn.P.RuleProviderFile(id), RenderRuleProviderFile(contents[id]), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func (pn *Panel) snapshotRuleProviderFiles() map[string]*string {
	snap := map[string]*string{}
	for _, id := range RuleIDs {
		path := pn.P.RuleProviderFile(id)
		if data, err := os.ReadFile(path); err == nil {
			s := string(data)
			snap[path] = &s
		} else {
			snap[path] = nil
		}
	}
	return snap
}

func (pn *Panel) restoreRuleProviderFiles(snap map[string]*string) {
	for path, text := range snap {
		if text == nil {
			removeQuietly(path)
		} else {
			_ = writeTextAtomic(path, *text, 0o644)
		}
	}
}

func (pn *Panel) readMihomoSyncRules(text *string) map[string]string {
	var t string
	if text == nil {
		t = pn.readConfigText()
	} else {
		t = *text
	}
	if SyncBlocksMode(t) == "provider" {
		return pn.readRuleProviderFiles()
	}
	return ReadLegacyInlineSyncRules(t)
}

func buildSyncRuleLines(proxyPolicy, indent, homePolicy string) []string {
	lines := []string{
		indent + RuleSyncBegin + "\n",
		indent + "- RULE-SET," + RuleProviderNames["force-cn"] + ",DIRECT\n",
	}
	if homePolicy != "" {
		lines = append(lines, indent+"- RULE-SET,"+RuleProviderNames["force-home"]+","+homePolicy+"\n")
	}
	return append(lines,
		indent+"- RULE-SET,"+RuleProviderNames["force-nocn"]+","+proxyPolicy+"\n",
		indent+RuleSyncEnd+"\n",
	)
}

func buildFakeIPFilterLines(indent string) []string {
	return []string{
		indent + FakeIPFilterBegin + "\n",
		indent + "- rule-set:" + RuleProviderNames["force-cn"] + "\n",
		indent + FakeIPFilterEnd + "\n",
	}
}

func buildRuleProviderLines(indent string) []string {
	block := []string{indent + RuleProvidersBegin + "\n"}
	for _, id := range RuleIDs {
		name := RuleProviderNames[id]
		rel := "./rules/mosctl-" + id + ".yaml"
		block = append(block, fmt.Sprintf("%s%s: {type: file, behavior: domain, format: yaml, path: %s}\n", indent, name, rel))
	}
	return append(block, indent+RuleProvidersEnd+"\n")
}

func splice(lines []string, at, end int, insert []string) []string {
	out := make([]string, 0, len(lines)-(end-at)+len(insert))
	out = append(out, lines[:at]...)
	out = append(out, insert...)
	return append(out, lines[end:]...)
}

func removeMarkerBlock(lines []string, begin, endMarker string) []string {
	start := -1
	for i, l := range lines {
		if strings.TrimSpace(l) == begin {
			start = i
			break
		}
	}
	if start < 0 {
		return lines
	}
	end := start
	for i := start + 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == endMarker {
			end = i
			break
		}
	}
	return splice(lines, start, end+1, nil)
}

func findNestedKey(lines []string, section int, key string) int {
	parent := len(lineIndent(lines[section]))
	pat := regexp.MustCompile(`^\s*` + regexp.QuoteMeta(key) + `\s*:\s*(?:#.*)?$`)
	for i := section + 1; i < len(lines); i++ {
		if isYAMLSectionAtOrAbove(lines[i], parent) {
			break
		}
		if pat.MatchString(strings.TrimRight(lines[i], "\n")) {
			return i
		}
	}
	return -1
}

func sectionEndIndex(lines []string, section int) int {
	parent := len(lineIndent(lines[section]))
	for i := section + 1; i < len(lines); i++ {
		if isYAMLSectionAtOrAbove(lines[i], parent) {
			return i
		}
	}
	return len(lines)
}

var listItemRE = regexp.MustCompile(`^\s*-\s+`)

func listItemIndentAfterKey(lines []string, keyIndex int) string {
	keyIndent := lineIndent(lines[keyIndex])
	for i := keyIndex + 1; i < len(lines); i++ {
		line := lines[i]
		stripped := strings.TrimSpace(line)
		if stripped == "" || strings.HasPrefix(stripped, "#") {
			continue
		}
		if isYAMLSectionAtOrAbove(line, len(keyIndent)) {
			break
		}
		if listItemRE.MatchString(line) {
			return lineIndent(line)
		}
	}
	return keyIndent + "  "
}

func mappingChildIndentAfterKey(lines []string, keyIndex int) string {
	keyIndent := lineIndent(lines[keyIndex])
	for _, line := range lines[keyIndex+1:] {
		stripped := strings.TrimSpace(line)
		if stripped == "" || strings.HasPrefix(stripped, "#") {
			continue
		}
		indent := lineIndent(line)
		if len(indent) > len(keyIndent) {
			return indent
		}
		break
	}
	return keyIndent + "  "
}

func ensureTrailingNewline(lines []string) {
	if len(lines) > 0 && !strings.HasSuffix(lines[len(lines)-1], "\n") {
		lines[len(lines)-1] += "\n"
	}
}

func updateFakeIPFilterBlock(lines []string) []string {
	lines = removeMarkerBlock(lines, FakeIPFilterBegin, FakeIPFilterEnd)
	dns := findYAMLTopLevelKey(lines, "dns")
	if dns < 0 {
		ensureTrailingNewline(lines)
		lines = append(lines, "dns:\n", "  fake-ip-filter:\n")
		return append(lines, buildFakeIPFilterLines("    ")...)
	}
	ff := findNestedKey(lines, dns, "fake-ip-filter")
	if ff < 0 {
		child := lineIndent(lines[dns]) + "  "
		at := sectionEndIndex(lines, dns)
		insert := append([]string{child + "fake-ip-filter:\n"}, buildFakeIPFilterLines(child+"  ")...)
		return splice(lines, at, at, insert)
	}
	return splice(lines, ff+1, ff+1, buildFakeIPFilterLines(listItemIndentAfterKey(lines, ff)))
}

var emptyProvidersRE = regexp.MustCompile(`^rule-providers\s*:\s*(?:\{\s*\}|null|~)\s*(?:#.*)?$`)

func updateRuleProvidersBlock(lines []string) []string {
	lines = removeMarkerBlock(lines, RuleProvidersBegin, RuleProvidersEnd)
	for i, l := range lines {
		if emptyProvidersRE.MatchString(strings.TrimRight(l, "\n")) {
			lines[i] = "rule-providers:\n"
		}
	}
	idx := findYAMLTopLevelKey(lines, "rule-providers")
	if idx < 0 {
		ensureTrailingNewline(lines)
		lines = append(lines, "rule-providers:\n")
		return append(lines, buildRuleProviderLines("  ")...)
	}
	return splice(lines, idx+1, idx+1, buildRuleProviderLines(mappingChildIndentAfterKey(lines, idx)))
}

// RenderSyncBlocks writes the three marker blocks into a config text.
func RenderSyncBlocks(text string) string {
	lines := splitLinesKeep(text)
	if len(lines) == 0 {
		lines = []string{"rules:\n"}
	}
	proxyPolicy := ProxyPolicyName(text)
	homePolicy := HomePolicyName(text)
	start := -1
	for i, l := range lines {
		if strings.TrimSpace(l) == RuleSyncBegin {
			start = i
			break
		}
	}
	if start >= 0 {
		end := start
		for i := start + 1; i < len(lines); i++ {
			if strings.TrimSpace(lines[i]) == RuleSyncEnd {
				end = i
				break
			}
		}
		lines = splice(lines, start, end+1, buildSyncRuleLines(proxyPolicy, lineIndent(lines[start]), homePolicy))
	} else {
		ri := findYAMLTopLevelKey(lines, "rules")
		if ri < 0 {
			ensureTrailingNewline(lines)
			lines = append(lines, "rules:\n")
			ri = len(lines) - 1
		}
		lines = splice(lines, ri+1, ri+1, buildSyncRuleLines(proxyPolicy, listItemIndentAfterKey(lines, ri), homePolicy))
	}
	lines = updateFakeIPFilterBlock(lines)
	lines = updateRuleProvidersBlock(lines)
	return strings.Join(lines, "")
}

// ReapplySyncBlocks carries the sync blocks from source into target.
func (pn *Panel) ReapplySyncBlocks(source, target string) (bool, error) {
	data, err := os.ReadFile(source)
	if err != nil {
		return false, err
	}
	srcText := string(data)
	mode := SyncBlocksMode(srcText)
	if mode == "none" {
		return false, nil
	}
	if mode == "legacy" {
		if err := pn.writeRuleProviderFiles(ReadLegacyInlineSyncRules(srcText)); err != nil {
			return false, err
		}
	}
	tdata, err := os.ReadFile(target)
	if err != nil {
		return false, err
	}
	if err := os.WriteFile(target, []byte(RenderSyncBlocks(string(tdata))), 0o644); err != nil {
		return false, err
	}
	return true, nil
}

func (pn *Panel) refreshRuleProviders() (bool, string) {
	s := pn.controllerSettings()
	for _, id := range RuleIDs {
		name := RuleProviderNames[id]
		status, _, err := pn.controllerDo("PUT", s.BaseURL+"/providers/rules/"+url.PathEscape(name), s.Secret, nil, "", 5*time.Second)
		if err != nil {
			return false, name + ": " + err.Error()
		}
		if status != 200 && status != 204 {
			return false, fmt.Sprintf("%s: HTTP %d", name, status)
		}
	}
	return true, "ok"
}

func (pn *Panel) syncLoadModeLabel() string {
	if SyncBlocksMode(pn.readConfigText()) == "provider" {
		return "规则集热加载（无需重启）"
	}
	return "旧格式（下次保存时自动升级，需重启一次）"
}

// updateMihomoSyncBlockLocked: caller holds the config lock.
// Returns (ok, message, action) with action reloaded / restart / "".
func (pn *Panel) updateMihomoSyncBlockLocked(contents map[string]string) (bool, string, string) {
	text := pn.readConfigText()
	newText := RenderSyncBlocks(text)
	if newText == text {
		if err := pn.writeRuleProviderFiles(contents); err != nil {
			return false, err.Error(), ""
		}
		if ok, detail := pn.refreshRuleProviders(); ok {
			return true, "规则已热加载，无需重启 mihomo", "reloaded"
		} else {
			return true, fmt.Sprintf("规则集热加载失败（%s），改为重启 mihomo", detail), "restart"
		}
	}
	upgrading := SyncBlocksMode(text) == "legacy"
	snap := pn.snapshotRuleProviderFiles()
	if err := pn.writeRuleProviderFiles(contents); err != nil {
		pn.restoreRuleProviderFiles(snap)
		return false, err.Error(), ""
	}
	tmp, err := pn.writeTmpConfig(newText, ".rulesync")
	if err != nil {
		pn.restoreRuleProviderFiles(snap)
		return false, err.Error(), ""
	}
	ok, message := pn.validateConfig(tmp)
	removeQuietly(tmp)
	if !ok {
		pn.restoreRuleProviderFiles(snap)
		return false, "规则写入后配置校验失败，已取消保存：\n" + message, ""
	}
	if err := pn.writeConfigText(newText); err != nil {
		return false, err.Error(), ""
	}
	reloaded, detail := pn.hotReloadMihomo("")
	if reloaded {
		if upgrading {
			return true, "同步规则已一次性升级为规则集格式并热加载，未中断连接", "reloaded"
		}
		return true, "已写入规则集配置并热加载，未中断连接", "reloaded"
	}
	if upgrading {
		return true, fmt.Sprintf("同步规则已一次性升级为规则集格式（热加载失败：%s，改为重启 mihomo）", detail), "restart"
	}
	return true, "已写入规则集配置（本次需重启 mihomo）", "restart"
}

func copyMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// saveRuleContentLocked: caller holds the config lock. action is unchanged / reloaded / restart.
func (pn *Panel) saveRuleContentLocked(ruleID string, content any) (bool, string, string) {
	if !isSyncableRule(ruleID) {
		return false, "未知规则文件", ""
	}
	if !isSafeText(content, ruleContentMaxBytes) {
		return false, "规则内容不合法或过大", ""
	}
	text := content.(string)
	problem, note := RuleContentProblem(text)
	if problem != "" {
		return false, problem + "，未保存", ""
	}
	current := pn.readMihomoSyncRules(nil)
	next := copyMap(current)
	next[ruleID] = RuleContentText(NormalizeRuleDomains(text))
	if c := ruleConflictProblem(next); c != "" {
		return false, c, ""
	}
	suffix := ""
	if note != "" {
		suffix = "（" + note + "）"
	}
	if syncRulesUnchanged(current, next) {
		return true, RulesUnchangedMsg + suffix, "unchanged"
	}
	if ruleID == "force-home" && next[ruleID] != "" && HomePolicyName(pn.readConfigText()) == "" {
		return false, HomePolicyMissingMsg, ""
	}
	ok, message, action := pn.updateMihomoSyncBlockLocked(next)
	if ok {
		message += suffix
	}
	return ok, message, action
}

func (pn *Panel) restartMihomo() (bool, string) {
	return pn.runArgs(60*time.Second, "systemctl", "restart", "mihomo")
}

func (pn *Panel) scheduleMihomoRestart() {
	go func() {
		time.Sleep(time.Second)
		pn.runArgs(60*time.Second, "systemctl", "restart", "mihomo")
	}()
}

// ---------------------------------------------------------------- config file io

func (pn *Panel) readConfigText() string {
	data, err := os.ReadFile(pn.P.ConfigFile)
	if err != nil {
		if os.IsNotExist(err) {
			return "rules:\n"
		}
		return ""
	}
	return string(data)
}

func (pn *Panel) writeConfigText(text string) error {
	if err := os.MkdirAll(filepath.Dir(pn.P.ConfigFile), 0o755); err != nil {
		return err
	}
	if fileExists(pn.P.ConfigFile) {
		if err := os.MkdirAll(pn.P.BackupDir, 0o755); err != nil {
			return err
		}
		if err := copyFile2(pn.P.ConfigFile, filepath.Join(pn.P.BackupDir, "config.before-rule-sync."+stamp()+".yaml")); err != nil {
			return err
		}
		pn.pruneConfigBackups(0)
	}
	return os.WriteFile(pn.P.ConfigFile, []byte(text), 0o644)
}

func (pn *Panel) writeTmpConfig(text, suffix string) (string, error) {
	f, err := os.CreateTemp(pn.P.MihomoDir, "config.yaml.*"+suffix)
	if err != nil {
		return "", err
	}
	_, err = f.WriteString(text)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}
