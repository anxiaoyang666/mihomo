package panel

import (
	"os"
	"path/filepath"
)

// PanelVersion must equal PANEL_VERSION in manager/app.py (a test checks it).
const PanelVersion = "0.1.64"

const (
	DefaultPanelRepoURL  = "https://github.com/anxiaoyang666/mihomo.git"
	DefaultPanelBranch   = "main"
	BusyMessage          = "另一个操作正在进行中，请稍后再试。"
	LogTailBytes         = 256 * 1024
	DownloadMaxBytes     = 50 * 1024 * 1024
	DefaultBackupKeep    = 10
	LoginMaxFailures     = 5
	LoginLockoutSeconds  = 60
	SessionDays          = 30
	MaxContentLength     = 1 * 1024 * 1024
	DefaultWebPort       = 7838
	RulesUnchangedMsg    = "规则内容没有变化，未重启"
	ConfigUnchangedMsg   = "配置内容没有变化，未重启"
	HomePolicyMissingMsg = "当前配置里没有「🏠 家宽」策略组，强制家宽无处可走，未保存"
)

// Paths are the files the panel touches. Defaults match app.py; MIHOMO_DIR,
// MIHOMO_LOG_DIR and MIHOMO_CORE_BIN override them for local testing only.
type Paths struct {
	MihomoDir        string
	ScriptDir        string
	ManagerDir       string
	EnvFile          string
	ConfigFile       string
	LogFile          string
	BackupDir        string
	SubscriptionFile string
	SubscriptionLog  string
	GeoLog           string
	RulesDir         string
	DevicesFile      string
	TrafficFile      string
	AutoUpdateState  string
	AutoUpdateLog    string
	NotifyState      string
	NotifyLog        string
	PanelHealthLog   string
	CoreBin          string
	CLIBin           string
	SystemdDir       string
	LogrotateFile    string
}

func NewPaths(mihomoDir, logDir string) Paths {
	if mihomoDir == "" {
		mihomoDir = "/etc/mihomo"
	}
	if logDir == "" {
		logDir = "/var/log"
	}
	return Paths{
		MihomoDir:        mihomoDir,
		ScriptDir:        filepath.Join(mihomoDir, "scripts"),
		ManagerDir:       filepath.Join(mihomoDir, "manager"),
		EnvFile:          filepath.Join(mihomoDir, ".env"),
		ConfigFile:       filepath.Join(mihomoDir, "config.yaml"),
		LogFile:          filepath.Join(logDir, "mihomo.log"),
		BackupDir:        filepath.Join(mihomoDir, "backup"),
		SubscriptionFile: filepath.Join(mihomoDir, ".last_subscription"),
		SubscriptionLog:  filepath.Join(logDir, "mihomo-subscription.log"),
		GeoLog:           filepath.Join(logDir, "mihomo-geo.log"),
		RulesDir:         filepath.Join(mihomoDir, "rules"),
		DevicesFile:      filepath.Join(mihomoDir, "devices.json"),
		TrafficFile:      filepath.Join(mihomoDir, "traffic_daily.json"),
		AutoUpdateState:  filepath.Join(mihomoDir, "auto_update_state.json"),
		AutoUpdateLog:    filepath.Join(logDir, "mihomo-auto-update.log"),
		NotifyState:      filepath.Join(mihomoDir, "notify_state.json"),
		NotifyLog:        filepath.Join(logDir, "mihomo-notify.log"),
		PanelHealthLog:   filepath.Join(logDir, "mihomo-panel-upgrade-health.log"),
		CoreBin:          "/usr/bin/mihomo-core",
		CLIBin:           "/usr/bin/mihomo",
		SystemdDir:       "/etc/systemd/system",
		LogrotateFile:    "/etc/logrotate.d/mihomo",
	}
}

// PathsFromEnv builds Paths from the process environment.
func PathsFromEnv() Paths {
	p := NewPaths(os.Getenv("MIHOMO_DIR"), os.Getenv("MIHOMO_LOG_DIR"))
	if v := os.Getenv("MIHOMO_CORE_BIN"); v != "" {
		p.CoreBin = v
	}
	return p
}

// RuleProviderFile returns the provider file for a rule id.
func (p Paths) RuleProviderFile(id string) string {
	return filepath.Join(p.RulesDir, "mosctl-"+id+".yaml")
}
