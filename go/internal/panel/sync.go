package panel

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	syncJobsKeep    = 5
	syncPeerTimeout = 15 * time.Second
	syncBusyRetries = 3
	syncBusyDelay   = 3 * time.Second
	syncSelfMessage = "本机（跳过）"
)

var syncBusyHints = []string{"稍后再试", "操作进行中", "正在进行中"}

var peerSplitRE = regexp.MustCompile(`[\n,|]+`)

// ParsePeers parses RULE_SYNC_PEERS (string or JSON list).
func ParsePeers(value any) []string {
	var parts []string
	switch x := value.(type) {
	case []any:
		for _, it := range x {
			parts = append(parts, strOr(it))
		}
	case []string:
		parts = x
	default:
		parts = peerSplitRE.Split(strOr(value), -1)
	}
	var peers []string
	for _, item := range parts {
		peer := strings.TrimRight(strings.TrimSpace(item), "/")
		if peer == "" {
			continue
		}
		if !strings.HasPrefix(peer, "http://") && !strings.HasPrefix(peer, "https://") {
			peer = "http://" + peer
		}
		peers = append(peers, peer)
	}
	out := dedupe(peers)
	return out
}

func (pn *Panel) readSyncSettings() M {
	env := pn.ReadEnv()
	peers := ParsePeers(env["RULE_SYNC_PEERS"])
	if peers == nil {
		peers = []string{}
	}
	return M{
		"enabled":        isTrue(env["RULE_SYNC_ENABLED"]),
		"token":          env["RULE_SYNC_TOKEN"],
		"peers":          peers,
		"peers_text":     strings.Join(peers, "\n"),
		"syncable_rules": []string{"force-cn", "force-home", "force-nocn"},
	}
}

func firstTruthy(data M, keys ...string) any {
	for _, k := range keys {
		if pyTruthy(data[k]) {
			return data[k]
		}
	}
	return ""
}

func (pn *Panel) writeSyncSettings(data M) (bool, string) {
	peers := ParsePeers(firstTruthy(data, "peers_text", "peers"))
	token := strings.TrimSpace(strOr(data["token"]))
	if token == "" {
		token = tokenURLSafe(24)
	}
	if !isSafeText(token, 200) || strings.ContainsAny(token, "\n\r") {
		return false, "同步密钥不合法"
	}
	err := pn.WriteEnv(map[string]string{
		"RULE_SYNC_ENABLED": strings.ToLower(fmt.Sprint(isTrue(data["enabled"]))),
		"RULE_SYNC_TOKEN":   token,
		"RULE_SYNC_PEERS":   strings.Join(peers, "|"),
	}, "RULE_SYNC_ENABLED", "RULE_SYNC_TOKEN", "RULE_SYNC_PEERS")
	if err != nil {
		return false, err.Error()
	}
	return true, "规则同步设置已保存"
}

var inetRE = regexp.MustCompile(`inet (\d+\.\d+\.\d+\.\d+)/`)

func (pn *Panel) localIPv4Addresses() map[string]bool {
	addrs := map[string]bool{"127.0.0.1": true, "localhost": true}
	res := pn.Run([]string{"ip", "-4", "-o", "addr"}, "", 5*time.Second)
	for _, m := range inetRE.FindAllStringSubmatch(res.Stdout, -1) {
		addrs[m[1]] = true
	}
	return addrs
}

func (pn *Panel) isSelfPeer(peer, ownPort string) bool {
	u, err := url.Parse(peer)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	port := 80
	if u.Scheme == "https" {
		port = 443
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil {
			return false
		}
		port = n
	}
	own, err := strconv.Atoi(strings.TrimSpace(ownPort))
	if err != nil {
		return false
	}
	return port == own && pn.localIPv4Addresses()[host]
}

func syncPeerBusy(msg string) bool {
	for _, h := range syncBusyHints {
		if strings.Contains(msg, h) {
			return true
		}
	}
	return false
}

// postJSON posts payload and returns (status, body, err). HTTP >= 400 is
// returned as status with err == nil.
func (pn *Panel) postJSON(u string, payload []byte, headers map[string]string, timeout time.Duration) (int, []byte, error) {
	req, err := http.NewRequest("POST", u, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := *pn.HTTP
	client.Timeout = timeout
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
	return resp.StatusCode, body, err
}

func httpErrorText(status int) string {
	return fmt.Sprintf("HTTP Error %d: %s", status, http.StatusText(status))
}

func (pn *Panel) pushRuleToPeer(peer string, payload []byte, headers map[string]string, sleep func(time.Duration)) (bool, string) {
	u := strings.TrimRight(peer, "/") + "/api/rule-sync"
	attempt := 0
	for {
		busy := false
		var message string
		status, body, err := pn.postJSON(u, payload, headers, syncPeerTimeout)
		switch {
		case err != nil:
			message = err.Error()
		case status >= 400:
			message = httpErrorText(status)
			busy = status == 409
		default:
			var v any
			if jerr := json.Unmarshal(body, &v); jerr != nil {
				message = jerr.Error()
				break
			}
			m, _ := v.(map[string]any)
			if pyTruthy(m["success"]) {
				return true, "成功"
			}
			message = strOr(m["message"])
			if message == "" {
				message = "未知错误"
			}
			busy = syncPeerBusy(message)
		}
		if !busy || attempt >= syncBusyRetries {
			if busy && attempt > 0 {
				message += fmt.Sprintf("（已重试 %d 次）", attempt)
			}
			return false, message
		}
		attempt++
		sleep(syncBusyDelay)
	}
}

type syncResult struct {
	Peer    string `json:"peer"`
	Success bool   `json:"success"`
	Message string `json:"message"`
}

type syncJob struct {
	ID         string       `json:"id"`
	RuleID     string       `json:"rule_id"`
	StartedAt  int64        `json:"started_at"`
	FinishedAt *int64       `json:"finished_at"`
	Total      int          `json:"total"`
	Done       int          `json:"done"`
	Results    []syncResult `json:"results"`
}

func (pn *Panel) findSyncJob(id string) any {
	pn.syncMu.Lock()
	defer pn.syncMu.Unlock()
	var job *syncJob
	if id == "latest" {
		if len(pn.syncJobs) > 0 {
			job = pn.syncJobs[len(pn.syncJobs)-1]
		}
	} else {
		for _, j := range pn.syncJobs {
			if j.ID == id {
				job = j
				break
			}
		}
	}
	if job == nil {
		return nil
	}
	return deepCopyJSON(job)
}

func (pn *Panel) runBroadcastJob(job *syncJob, peers []string, payload []byte, headers map[string]string) {
	for _, peer := range peers {
		ok, msg := pn.pushRuleToPeer(peer, payload, headers, time.Sleep)
		pn.syncMu.Lock()
		job.Results = append(job.Results, syncResult{peer, ok, msg})
		job.Done++
		pn.syncMu.Unlock()
	}
	pn.syncMu.Lock()
	t := unixNow()
	job.FinishedAt = &t
	pn.syncMu.Unlock()
}

// startBroadcast pushes one rule to peers in the background.
func (pn *Panel) startBroadcast(ruleID string, content any, hostURL string) (string, string) {
	if !isSyncableRule(ruleID) {
		return "", ""
	}
	s := pn.readSyncSettings()
	peers := s["peers"].([]string)
	token := s["token"].(string)
	if !s["enabled"].(bool) {
		return "", "规则同步未启用。"
	}
	if len(peers) == 0 {
		return "", "规则同步已启用，但没有配置其他节点。"
	}
	if token == "" {
		return "", "规则同步已启用，但缺少同步密钥。"
	}
	payload := jsonMarshal(M{"token": token, "rules": M{ruleID: content}, "source": strings.TrimRight(hostURL, "/")})
	headers := map[string]string{"Content-Type": "application/json", "X-Mosdns-Sync-Token": token}
	ownPort, ok := pn.ReadEnv()["WEB_PORT"]
	if !ok {
		ownPort = "7838"
	}
	var remote []string
	results := []syncResult{}
	for _, peer := range peers {
		if pn.isSelfPeer(peer, ownPort) {
			results = append(results, syncResult{peer, true, syncSelfMessage})
		} else {
			remote = append(remote, peer)
		}
	}
	job := &syncJob{ID: randHex(4), RuleID: ruleID, StartedAt: unixNow(), Total: len(peers), Done: len(results), Results: results}
	pn.syncMu.Lock()
	pn.syncJobs = append(pn.syncJobs, job)
	if len(pn.syncJobs) > syncJobsKeep {
		pn.syncJobs = pn.syncJobs[len(pn.syncJobs)-syncJobsKeep:]
	}
	pn.syncMu.Unlock()
	go pn.runBroadcastJob(job, remote, payload, headers)
	return job.ID, fmt.Sprintf("正在后台同步到 %d 个节点…", len(remote))
}

// ApplySyncedRules handles POST /api/rule-sync after token check.
func (pn *Panel) ApplySyncedRules(rules any) (bool, string) {
	rm, ok := rules.(map[string]any)
	if !ok {
		return false, "同步内容不合法"
	}
	if !pn.tryConfigLock() {
		return false, BusyMessage
	}
	defer pn.configUnlock()
	current := pn.readMihomoSyncRules(nil)
	next := copyMap(current)
	var applied []string
	// Python iterates dict order (JSON order); Go maps are unordered, so keep a stable order.
	for _, id := range orderedKeys(rm) {
		content := rm[id]
		if !isSyncableRule(id) {
			continue
		}
		if !isSafeText(content, ruleContentMaxBytes) {
			return false, "规则内容不合法或过大"
		}
		next[id] = RuleContentText(NormalizeRuleDomains(content.(string)))
		applied = append(applied, id)
	}
	if len(applied) == 0 {
		return false, "没有可同步的规则"
	}
	if syncRulesUnchanged(current, next) {
		return true, RulesUnchangedMsg
	}
	if contains(applied, "force-home") && next["force-home"] != "" && HomePolicyName(pn.readConfigText()) == "" {
		return false, HomePolicyMissingMsg
	}
	ok, message, action := pn.updateMihomoSyncBlockLocked(next)
	if !ok {
		return false, message
	}
	prefix := "已同步规则：" + strings.Join(applied, ", ") + "，"
	if action == "restart" {
		pn.scheduleMihomoRestart()
		return true, prefix + message + "，mihomo 将在后台重启"
	}
	return true, prefix + message
}

// orderedKeys returns keys in RuleIDs order first, then the rest sorted.
func orderedKeys(m map[string]any) []string {
	var out []string
	for _, id := range RuleIDs {
		if _, ok := m[id]; ok {
			out = append(out, id)
		}
	}
	for _, k := range sortedKeys(m) {
		if !isSyncableRule(k) {
			out = append(out, k)
		}
	}
	return out
}

func (pn *Panel) testSyncPeers(data M, hostURL string) (bool, string, []syncResult) {
	peers := ParsePeers(firstTruthy(data, "peers_text", "peers"))
	token := strings.TrimSpace(strOr(data["token"]))
	if len(peers) == 0 {
		return false, "请先填写其他 mosctl / mihomo 面板地址", []syncResult{}
	}
	if token == "" {
		return false, "请先填写同步密钥", []syncResult{}
	}
	payload := jsonMarshal(M{"token": token, "rules": M{}, "source": strings.TrimRight(hostURL, "/")})
	headers := map[string]string{"Content-Type": "application/json", "X-Mosdns-Sync-Token": token}
	ownPort, ok := pn.ReadEnv()["WEB_PORT"]
	if !ok {
		ownPort = "7838"
	}
	results := []syncResult{}
	for _, peer := range peers {
		if pn.isSelfPeer(peer, ownPort) {
			results = append(results, syncResult{peer, true, "本机（跳过）"})
			continue
		}
		status, body, err := pn.postJSON(strings.TrimRight(peer, "/")+"/api/rule-sync", payload, headers, 8*time.Second)
		if err != nil {
			results = append(results, syncResult{peer, false, err.Error()})
			continue
		}
		if status >= 400 {
			results = append(results, syncResult{peer, false, httpErrorText(status)})
			continue
		}
		var v any
		_ = json.Unmarshal(body, &v)
		m, _ := v.(map[string]any)
		message := strOr(m["message"])
		if message == "" || message == "没有可同步的规则" {
			message = "接口可访问，密钥已通过"
		}
		results = append(results, syncResult{peer, true, message})
	}
	all := true
	for _, r := range results {
		all = all && r.Success
	}
	return all, "连通性测试完成", results
}
