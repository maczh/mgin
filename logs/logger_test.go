package logs

import (
	"testing"

	"github.com/maczh/mgin/config"
	"github.com/maczh/mgin/push"
)

func TestPushBypassesSmartHistory(t *testing.T) {
	old := config.Config.Log.Wecom.Enabled
	config.Config.Log.Wecom.Enabled = false
	defer func() { config.Config.Log.Wecom.Enabled = old }()
	before := len(push.QuerySmartErrorPushLogs())
	Push("微服务{}获取失败: {}", "orders", "timeout")
	logs := push.QuerySmartErrorPushLogs()
	if len(logs) != before {
		t.Fatal("logs.Push should remain a direct notification")
	}
}
