package push

import (
	"bytes"
	"encoding/json"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/maczh/mgin/v2/pkg/config"
)

// Push sends a fault notification to the configured WeCom group bot.
func Push(message string) {
	cfg := config.Config
	if cfg == nil || !cfg.Log.Wecom.Enabled || cfg.Log.Wecom.Webhook == "" {
		return
	}
	_, file, line, ok := runtime.Caller(1)
	if strings.HasSuffix(file, "logger.go") {
		_, file, line, ok = runtime.Caller(2)
	}
	if !ok {
		file = "unknown"
	}
	payload := map[string]any{"msgtype": "markdown_v2", "markdown_v2": map[string]string{"content": "### " + cfg.App.Name + "系统故障\n---\n| 字段 | 值 |\n| :----- | ------: |\n| 时间 | " + time.Now().Format("2006-01-02 15:04:05") + " |\n| 定位 | " + file + ":" + strconv.Itoa(line) + " |\n| 内容 | " + message + " |"}}
	body, err := json.Marshal(payload)
	if err != nil {
		return
	}
	_, _ = http.Post(cfg.Log.Wecom.Webhook, "application/json", bytes.NewReader(body))
}
