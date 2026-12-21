package push

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/maczh/mgin/config"
)

func setupSmartPush(t *testing.T, webhook string) {
	t.Helper()
	old, oldName := config.Config.Log.Wecom, config.Config.App.Name
	config.Config.App.Name = "push-test"
	config.Config.Log.Wecom.PerMinute = 0
	config.Config.Log.Wecom.Enabled = true
	config.Config.Log.Wecom.Webhook = webhook
	t.Cleanup(func() {
		smartErrors.Lock()
		defer smartErrors.Unlock()
		for _, state := range smartErrors.states {
			state.stopTimer()
		}
		clear(smartErrors.states)
		clear(smartErrors.windows)
		clear(smartErrors.logs[:])
		smartErrors.next, smartErrors.size = 0, 0
		config.Config.Log.Wecom, config.Config.App.Name = old, oldName
	})
}

func TestSmartErrorPushDisabled(t *testing.T) {
	setupSmartPush(t, "")
	config.Config.Log.Wecom.Enabled = false
	SmartErrorPush("disabled")
	config.Config.Log.Wecom.Enabled = true
	SmartErrorPush("missing webhook")
	logs := QuerySmartErrorPushLogs()
	if len(logs) != 2 || logs[0].Sent || logs[1].Sent || logs[0].Status != "disabled" || logs[1].Status != "missing webhook" {
		t.Fatalf("logs = %+v", logs)
	}
	if logs[0].Key == "" || logs[0].Message != "disabled" || logs[0].CreatedAt.IsZero() || !strings.HasSuffix(logs[0].File, "wecom_test.go") || logs[0].Line == 0 {
		t.Fatalf("incomplete disabled log = %+v", logs[0])
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestSmartErrorPushLogLimit(t *testing.T) {
	setupSmartPush(t, "")
	for i := 0; i < smartErrorLogLimit+10; i++ {
		SmartErrorPush(fmt.Sprintf("error-%d", i))
	}
	logs := QuerySmartErrorPushLogs()
	if len(logs) != smartErrorLogLimit || logs[0].Message != "error-10" || logs[len(logs)-1].Message != fmt.Sprintf("error-%d", smartErrorLogLimit+9) {
		t.Fatalf("incorrect history after wraparound: %+v", logs)
	}
}

// Stub the Webhook transport to exercise HTTP serialization without opening a port.
func mockWebhook(t *testing.T, responses ...string) *atomic.Int32 {
	t.Helper()
	setupSmartPush(t, "https://example.invalid")
	old := wecomClient
	t.Cleanup(func() { wecomClient = old })
	var requests atomic.Int32
	wecomClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		var body struct {
			MsgType  string `json:"msgtype"`
			Markdown struct {
				Content string `json:"content"`
			} `json:"markdown_v2"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || r.Method != "POST" || r.Header.Get("Content-Type") != "application/json" || body.MsgType != "markdown_v2" || !strings.Contains(body.Markdown.Content, "wecom_test.go:") {
			t.Errorf("unexpected request %+v, %v", body, err)
		}
		index := int(requests.Add(1)) - 1
		code, content := 200, `{"errcode":0}`
		if index < len(responses) {
			content = responses[index]
		}
		if content == "503" {
			code = 503
		}
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(content))}, nil
	})}
	return &requests
}

func TestSmartErrorPushSuppressesAndRecovers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		requests := mockWebhook(t)
		SmartErrorPushWithKey("mysql", "timeout port 101")
		SmartErrorPush("timeout port 102", "mysql")
		time.Sleep(2 * smartErrorQuietPeriod)
		synctest.Wait()
		if requests.Load() != 1 {
			t.Fatal("silence must not imply recovery")
		}
		SmartRecoverPush("mysql")
		SmartRecoverPush("mysql")
		SmartErrorPush("timeout port 103", "mysql")
		logs := QuerySmartErrorPushLogs()
		if requests.Load() != 3 || len(logs) != 4 || logs[1].Status != PushSuppressed || !logs[2].Recovery || !logs[2].Sent || logs[2].Count != 2 || logs[3].Count != 1 {
			t.Fatalf("logs=%+v", logs)
		}
	})
}

func TestRecoveryAfterSingleFailure(t *testing.T) {
	requests := mockWebhook(t)
	SmartErrorPush("down", "redis")
	SmartRecoverPush("redis")
	if requests.Load() != 2 || !QuerySmartErrorPushLogs()[1].Recovery {
		t.Fatal("missing recovery")
	}
}

func TestUnkeyedSilenceExpiresWithoutRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		requests := mockWebhook(t)
		reportError := func() { SmartErrorPush("config error") }
		reportError()
		time.Sleep(5 * time.Minute)
		reportError()
		time.Sleep(smartErrorQuietPeriod)
		synctest.Wait()
		if requests.Load() != 1 || len(smartErrors.states) != 0 {
			t.Fatal("unexpected recovery or leaked state")
		}
		reportError()
		if requests.Load() != 2 {
			t.Fatal("new incident suppressed")
		}
	})
}

func TestSmartErrorPushConcurrent(t *testing.T) {
	requests := mockWebhook(t)
	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() { SmartErrorPush("connection lost", "db"); _ = QuerySmartErrorPushLogs() })
	}
	wg.Wait()
	logs := QuerySmartErrorPushLogs()
	if requests.Load() != 1 || len(logs) != 100 {
		t.Fatalf("requests=%d logs=%d", requests.Load(), len(logs))
	}
	for i, e := range logs {
		if e.Count != i+1 || e.Sent != (i == 0) {
			t.Fatalf("log %d: %+v", i, e)
		}
	}
}

func TestDirectPush(t *testing.T) {
	requests := mockWebhook(t)
	for range 3 {
		Push("manual")
	}
	if requests.Load() != 3 || len(QuerySmartErrorPushLogs()) != 0 {
		t.Fatal("direct push changed")
	}
}

func TestRetryAfterWebhookFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		requests := mockWebhook(t, "503", `{"errcode":45009}`)
		SmartErrorPush("down", "db")
		SmartErrorPush("down", "db")
		time.Sleep(initialRetry)
		synctest.Wait()
		time.Sleep(2*initialRetry - time.Second)
		if requests.Load() != 2 {
			t.Fatal("retry did not back off")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		logs := QuerySmartErrorPushLogs()
		if len(logs) != 4 || logs[0].Error != "http status 503" || logs[2].Error != "wecom errcode 45009" || !logs[3].Sent {
			t.Fatalf("logs=%+v", logs)
		}
	})
}

func TestRecoveryCancelsUnsentAlert(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		requests := mockWebhook(t, "503")
		SmartErrorPush("down", "db")
		SmartRecoverPush("db")
		time.Sleep(time.Minute)
		synctest.Wait()
		if requests.Load() != 1 || len(smartErrors.states) != 0 {
			t.Fatal("delivered stale alert or orphan recovery")
		}
	})
}

func TestInvalidWebhookResponse(t *testing.T) {
	mockWebhook(t, "", "{}", "null", `{"errcode":null}`)
	for i := range 4 {
		key := strconv.Itoa(i)
		SmartErrorPush("down", key)
		SmartRecoverPush(key)
	}
	for _, e := range QuerySmartErrorPushLogs() {
		if e.Status != PushFailed || e.Error != "invalid response" {
			t.Fatalf("log=%+v", e)
		}
	}
}

func TestWebhookRollingLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		requests := mockWebhook(t)
		config.Config.Log.Wecom.PerMinute = 2
		SmartErrorPush("down", "one")
		SmartRecoverPush("one")
		SmartErrorPush("down", "two")
		SmartErrorPush("still down", "two")
		if requests.Load() != 2 || QuerySmartErrorPushLogs()[2].Status != PushRateLimited {
			t.Fatal("limit missed")
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if requests.Load() != 3 || !QuerySmartErrorPushLogs()[4].Sent {
			t.Fatal("queued fault not delivered")
		}
	})
}

func TestFilterHistory(t *testing.T) {
	mockWebhook(t)
	for range 4 {
		SmartErrorPush("error", "key")
	}
	f := SmartErrorPushFilter{Key: "key", Status: PushSuppressed, Offset: 1, Limit: 1}
	logs := FilterSmartErrorPushLogs(f)
	if len(logs) != 1 || logs[0].Count != 3 {
		t.Fatalf("logs=%+v", logs)
	}
	logs[0].Message = "changed"
	if FilterSmartErrorPushLogs(f)[0].Message != "error" {
		t.Fatal("returned mutable history")
	}
}

func TestRecoveryDuringDelivery(t *testing.T) {
	mockWebhook(t)
	transport := wecomClient.Transport
	wecomClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		logs := QuerySmartErrorPushLogs()
		if logs[len(logs)-1].Status != PushPending {
			t.Error("missing pending log")
		}
		SmartRecoverPush("db")
		return transport.RoundTrip(r)
	})
	SmartErrorPush("down", "db")
	logs := QuerySmartErrorPushLogs()
	if len(logs) != 2 || !logs[0].Sent || !logs[1].Sent || !logs[1].Recovery {
		t.Fatalf("logs=%+v", logs)
	}
}

func TestRecoveryRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		requests := mockWebhook(t, `{"errcode":0}`, "503")
		SmartErrorPush("down", "db")
		SmartRecoverPush("db")
		SmartRecoverPush("db")
		time.Sleep(initialRetry)
		synctest.Wait()
		logs := QuerySmartErrorPushLogs()
		if requests.Load() != 3 || logs[1].Status != PushFailed || !logs[2].Recovery || !logs[2].Sent || len(smartErrors.states) != 0 {
			t.Fatalf("logs=%+v", logs)
		}
	})
}

func TestRelapseCancelsQueuedRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		requests := mockWebhook(t)
		config.Config.Log.Wecom.PerMinute = 1
		SmartErrorPush("down", "db")
		SmartRecoverPush("db")
		SmartErrorPush("down again", "db")
		time.Sleep(time.Minute)
		synctest.Wait()
		if requests.Load() != 1 {
			t.Fatal("stale recovery sent")
		}
		SmartRecoverPush("db")
		if requests.Load() != 2 {
			t.Fatal("final recovery not sent")
		}
	})
}

func TestStateLimitAndIdleRetention(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		requests := mockWebhook(t)
		config.Config.Log.Wecom.PerMinute = smartErrorStateLimit
		for i := range smartErrorStateLimit {
			SmartErrorPush("down", strconv.Itoa(i))
		}
		SmartErrorPush("full", "extra")
		logs := FilterSmartErrorPushLogs(SmartErrorPushFilter{Key: "extra"})
		if len(logs) != 1 || logs[0].Status != PushStateLimit || len(smartErrors.states) != smartErrorStateLimit {
			t.Fatalf("logs=%+v states=%d", logs, len(smartErrors.states))
		}
		time.Sleep(idleRetention)
		SmartErrorPush("new", "extra")
		if requests.Load() != smartErrorStateLimit+1 || len(smartErrors.states) != 1 {
			t.Fatal("idle states not reclaimed")
		}
	})
}
