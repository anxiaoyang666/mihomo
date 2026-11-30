package panel

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// UpdateCron replaces every crontab line containing jobID; returns (ok, message).
func (pn *Panel) UpdateCron(jobID, schedule, command string, enabled bool) (bool, string) {
	res := pn.Run([]string{"crontab", "-l"}, "", 15*time.Second)
	if res.Err != "" {
		pn.logf("ERROR", "写入 crontab 异常 (%s): %s", jobID, res.Err)
		return false, fmt.Sprintf("写入定时任务失败 (%s): %s", strings.Trim(jobID, "# "), res.Err)
	}
	var lines []string
	if res.Stdout != "" {
		for _, line := range strings.Split(strings.TrimSpace(res.Stdout), "\n") {
			if !strings.Contains(line, jobID) && strings.TrimSpace(line) != "" {
				lines = append(lines, line)
			}
		}
	}
	if enabled {
		lines = append(lines, fmt.Sprintf("%s %s %s", schedule, command, jobID))
	}
	w := pn.Run([]string{"crontab", "-"}, strings.Join(lines, "\n")+"\n", 15*time.Second)
	if !w.OK {
		detail := strings.TrimSpace(w.Stderr)
		if detail == "" {
			detail = strings.TrimSpace(w.Stdout)
		}
		if w.Err != "" {
			detail = w.Err
		}
		pn.logf("ERROR", "写入 crontab 失败 (%s): %s", jobID, detail)
		if detail == "" {
			detail = "crontab 返回非零"
		}
		return false, fmt.Sprintf("写入定时任务失败 (%s): %s", strings.Trim(jobID, "# "), detail)
	}
	return true, ""
}

var hhmmRE = regexp.MustCompile(`^(\d{2}):(\d{2})$`)

func ParseDailyTime(value string, defHour, defMinute int) (int, int) {
	m := hhmmRE.FindStringSubmatch(value)
	if m == nil {
		return defHour, defMinute
	}
	h, _ := strconv.Atoi(m[1])
	mi, _ := strconv.Atoi(m[2])
	if h >= 0 && h <= 23 && mi >= 0 && mi <= 59 {
		return h, mi
	}
	return defHour, defMinute
}

var safeCronRE = regexp.MustCompile(`^[\d*/, -]+\s+[\d*/, -]+\s+[\d*/, -]+\s+[\d*/, -]+\s+[\d*/, -]+$`)

func IsSafeCron(expr string) bool { return safeCronRE.MatchString(strings.TrimSpace(expr)) }

var digitsRE = regexp.MustCompile(`^\d+$`)

func CronToMode(expr, defaultTime string) M {
	parts := strings.Fields(expr)
	if len(parts) == 5 {
		minute, hour, day, month, weekday := parts[0], parts[1], parts[2], parts[3], parts[4]
		if day == "*" && month == "*" && weekday == "*" && digitsRE.MatchString(minute) {
			mi, _ := strconv.Atoi(minute)
			if digitsRE.MatchString(hour) {
				h, _ := strconv.Atoi(hour)
				return M{"mode": "daily", "time": fmt.Sprintf("%02d:%02d", h, mi)}
			}
			if hour == "*/6" || hour == "0,6,12,18" {
				return M{"mode": "every6h", "time": fmt.Sprintf("00:%02d", mi)}
			}
			if hour == "*/12" || hour == "0,12" {
				return M{"mode": "every12h", "time": fmt.Sprintf("00:%02d", mi)}
			}
		}
	}
	return M{"mode": "advanced", "time": defaultTime}
}

func BuildSchedule(mode, timeValue, advanced, defaultCron string) string {
	switch mode {
	case "daily", "every6h", "every12h", "advanced":
	default:
		mode = "daily"
	}
	if mode == "advanced" {
		a := advanced
		if a == "" {
			a = defaultCron
		}
		a = strings.TrimSpace(a)
		if IsSafeCron(a) {
			return a
		}
		return defaultCron
	}
	h, mi := ParseDailyTime(timeValue, 5, 0)
	switch mode {
	case "daily":
		return fmt.Sprintf("%d %d * * *", mi, h)
	case "every6h":
		return fmt.Sprintf("%d */6 * * *", mi)
	case "every12h":
		return fmt.Sprintf("%d */12 * * *", mi)
	}
	return defaultCron
}
