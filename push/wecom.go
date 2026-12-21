package push

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/maczh/mgin/config"
)

const (
	wecomRequestTimeout = 5 * time.Second
	maxWebhookResponse  = 4096
)

// Push sends a fault notification immediately, without smart suppression.
func Push(message string) {
	cfg := config.Current()
	if !cfg.Log.Wecom.Enabled || cfg.Log.Wecom.Webhook == "" {
		return
	}
	file, line := callerLocation()
	send(cfg, SmartErrorPushLog{CreatedAt: time.Now(), Message: message, File: file, Line: line})
}

var wecomClient = &http.Client{Timeout: wecomRequestTimeout}

func send(cfg config.Snapshot, entry SmartErrorPushLog) string {
	title := "系统故障"
	if entry.Recovery {
		title = "系统故障恢复"
	}
	if entry.Key != "" {
		entry.Message = "[" + entry.Key + "] " + entry.Message
	}
	payload := map[string]any{"msgtype": "markdown_v2", "markdown_v2": map[string]string{
		"content": "### " + cfg.App.Name + title + "\n---\n| 字段 | 值 |\n| :----- | ------: |\n| 时间 | " + entry.CreatedAt.Format("2006-01-02 15:04:05") + " |\n| 定位 | " + entry.File + ":" + strconv.Itoa(entry.Line) + " |\n| 内容 | " + entry.Message + " |",
	}}
	body, err := json.Marshal(payload)
	if err != nil {
		return "marshal failed"
	}
	resp, err := wecomClient.Post(cfg.Log.Wecom.Webhook, "application/json", bytes.NewReader(body))
	if err != nil {
		// A transport error can include the secret webhook URL.
		return "request failed"
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Sprintf("http status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxWebhookResponse+1))
	if err != nil || len(data) > maxWebhookResponse {
		return "invalid response"
	}
	var result struct {
		Code *int `json:"errcode"`
	}
	if err := json.Unmarshal(data, &result); err != nil || result.Code == nil {
		return "invalid response"
	}
	if *result.Code != 0 {
		return fmt.Sprintf("wecom errcode %d", *result.Code)
	}
	return ""
}

func callerLocation() (string, int) {
	_, file, line, ok := runtime.Caller(2)
	if strings.HasSuffix(file, "/logs/logger.go") {
		_, file, line, ok = runtime.Caller(3)
	}
	if !ok {
		return "unknown", 0
	}
	return file, line
}
