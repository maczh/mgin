package push

import (
	"strconv"
	"sync"
	"time"

	"github.com/maczh/mgin/config"
)

const (
	smartErrorLogLimit    = 1000
	smartErrorStateLimit  = 1000
	smartErrorQuietPeriod = 10 * time.Minute
	idleRetention         = 24 * time.Hour
	defaultPerMinute      = 20
	initialRetry          = 5 * time.Second
	maxRetry              = 5 * time.Minute
)

// PushStatus describes one decision or delivery attempt.
type PushStatus string

const (
	PushPending        PushStatus = "pending"
	PushSent           PushStatus = "sent"
	PushFailed         PushStatus = "failed"
	PushSuppressed     PushStatus = "suppressed"
	PushDisabled       PushStatus = "disabled"
	PushMissingWebhook PushStatus = "missing webhook"
	PushRateLimited    PushStatus = "rate limited"
	PushStateLimit     PushStatus = "state limit"
)

// SmartErrorPushLog records one call, recovery or deferred delivery.
type SmartErrorPushLog struct {
	CreatedAt          time.Time
	Key, Message, File string
	Line, Count        int
	Recovery, Sent     bool
	Status             PushStatus
	Error              string
}

type smartErrorState struct {
	app, webhook                  string
	latest                        SmartErrorPushLog
	automatic                     bool
	recovering, notified, sending bool
	retry                         time.Duration
	timer                         *time.Timer
}

var smartErrors = struct {
	sync.Mutex
	states     map[string]*smartErrorState
	windows    map[string][]time.Time
	logs       [smartErrorLogLimit]*SmartErrorPushLog
	next, size int
}{states: make(map[string]*smartErrorState), windows: make(map[string][]time.Time)}

// SmartErrorPush groups unkeyed faults by caller and expires them silently.
// Supply a stable key when the caller can signal recovery via SmartRecoverPush.
func SmartErrorPush(message string, key ...string) {
	file, line := callerLocation()
	var incident string
	if len(key) > 0 {
		incident = key[0]
	}
	report(file, line, message, incident)
}

// SmartErrorPushWithKey groups dynamic error details under one incident.
func SmartErrorPushWithKey(key, message string) {
	file, line := callerLocation()
	report(file, line, message, key)
}

func report(file string, line int, message, key string) {
	automatic := key == ""
	if automatic {
		key = file + ":" + strconv.Itoa(line)
	}
	cfg := config.Current()
	smartErrors.Lock()
	defer smartErrors.Unlock()
	entry := SmartErrorPushLog{CreatedAt: time.Now(), Key: key, Message: message, File: file, Line: line}
	state := currentState(cfg, key)
	if state == nil && len(smartErrors.states) >= smartErrorStateLimit {
		// Retire stale destinations and idle keys before rejecting a new incident.
		for k, old := range smartErrors.states {
			if currentState(cfg, k) != nil && !old.sending && entry.CreatedAt.Sub(old.latest.CreatedAt) >= idleRetention {
				old.stopTimer()
				delete(smartErrors.states, k)
			}
		}
	}
	switch {
	case !cfg.Log.Wecom.Enabled:
		entry.Status = PushDisabled
	case cfg.Log.Wecom.Webhook == "":
		entry.Status = PushMissingWebhook
	case state == nil && len(smartErrors.states) >= smartErrorStateLimit:
		entry.Status = PushStateLimit
	}
	if entry.Status != "" {
		record(&entry)
		return
	}
	if state == nil {
		state = &smartErrorState{app: cfg.App.Name, webhook: cfg.Log.Wecom.Webhook, automatic: automatic}
		smartErrors.states[key] = state
	}
	if state.recovering {
		state.recovering = false
		state.retry = 0
		state.stopTimer()
	}
	entry.Count = state.latest.Count + 1
	state.latest = entry
	if state.sending || state.notified || state.timer != nil {
		entry.Status = PushSuppressed
		record(&entry)
		return
	}
	state.deliver(cfg, entry.CreatedAt)
}

// SmartRecoverPush closes one active incident. Repeated successes are no-ops.
func SmartRecoverPush(key string) {
	smartErrors.Lock()
	defer smartErrors.Unlock()
	if smartErrors.states[key] == nil {
		return
	}
	cfg := config.Current()
	state := currentState(cfg, key)
	if state == nil || state.recovering {
		return
	}
	state.recovering = true
	state.retry = 0
	state.stopTimer()
	if !state.sending {
		state.reconcile(cfg)
	}
}

// All state transitions hold smartErrors.Mutex except during network I/O.
func currentState(cfg config.Snapshot, key string) *smartErrorState {
	s := smartErrors.states[key]
	if s != nil && (!cfg.Log.Wecom.Enabled || s.webhook != cfg.Log.Wecom.Webhook || s.app != cfg.App.Name) {
		s.stopTimer()
		delete(smartErrors.states, key)
		return nil
	}
	return s
}

func (s *smartErrorState) stopTimer() {
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
}

func (s *smartErrorState) schedule(delay time.Duration) {
	var timer *time.Timer
	timer = time.AfterFunc(delay, func() {
		cfg := config.Current()
		smartErrors.Lock()
		defer smartErrors.Unlock()
		if s.timer != timer || currentState(cfg, s.latest.Key) != s {
			return
		}
		s.timer = nil
		s.reconcile(cfg)
	})
	s.timer = timer
}

// Compare the desired state with the last acknowledged webhook message.
// A success arriving during an in-flight alert must wait for its result.
func (s *smartErrorState) reconcile(cfg config.Snapshot) {
	now := time.Now()
	if s.automatic && !s.recovering && !now.Before(s.latest.CreatedAt.Add(smartErrorQuietPeriod)) {
		delete(smartErrors.states, s.latest.Key)
		return
	}
	if s.recovering && !s.notified {
		// The alert never reached WeCom, or its recovery has been acknowledged.
		delete(smartErrors.states, s.latest.Key)
		return
	}
	if !s.recovering && s.notified {
		if s.automatic {
			s.schedule(s.latest.CreatedAt.Add(smartErrorQuietPeriod).Sub(now))
		}
		return
	}
	s.deliver(cfg, now)
}

// deliver is entered with the lock held and always returns with it held.
func (s *smartErrorState) deliver(cfg config.Snapshot, now time.Time) {
	entry := s.latest
	entry.CreatedAt = now
	entry.Recovery = s.recovering
	if entry.Recovery {
		entry.Message = "故障已恢复: " + entry.Message
	}
	if delay := reserve(s.webhook, cfg.Log.Wecom.PerMinute, now); delay > 0 {
		entry.Status = PushRateLimited
		record(&entry)
		s.schedule(delay)
		return
	}
	entry.Status = PushPending
	record(&entry)
	s.sending = true
	result := func() string {
		smartErrors.Unlock()
		defer smartErrors.Lock()
		return send(cfg, entry)
	}()
	cfg = config.Current()
	s.sending = false
	if result == "" {
		entry.Status, entry.Sent = PushSent, true
		s.notified = !entry.Recovery
		s.retry = 0
	} else {
		entry.Status, entry.Error = PushFailed, result
	}
	if smartErrors.states[entry.Key] != s || currentState(cfg, entry.Key) != s {
		return
	}
	if !entry.Sent && entry.Recovery == s.recovering {
		s.retry = min(maxRetry, max(initialRetry, 2*s.retry))
		s.schedule(s.retry)
		return
	}
	s.reconcile(cfg)
}

// Count attempts (including failures and recoveries) over a rolling minute.
func reserve(webhook string, limit int, now time.Time) time.Duration {
	if limit <= 0 {
		limit = defaultPerMinute
	}
	for url, times := range smartErrors.windows {
		for len(times) > 0 && now.Sub(times[0]) >= time.Minute {
			times = times[1:]
		}
		if len(times) == 0 {
			delete(smartErrors.windows, url)
		} else {
			smartErrors.windows[url] = times
		}
	}
	times := smartErrors.windows[webhook]
	if len(times) >= limit {
		return times[len(times)-limit].Add(time.Minute).Sub(now)
	}
	smartErrors.windows[webhook] = append(times, now)
	return 0
}

func record(entry *SmartErrorPushLog) {
	smartErrors.logs[smartErrors.next] = entry
	smartErrors.next = (smartErrors.next + 1) % smartErrorLogLimit
	smartErrors.size = min(smartErrors.size+1, smartErrorLogLimit)
}

// QuerySmartErrorPushLogs returns the latest 1000 records, oldest first.
func QuerySmartErrorPushLogs() []SmartErrorPushLog {
	return FilterSmartErrorPushLogs(SmartErrorPushFilter{})
}

// SmartErrorPushFilter uses an inclusive start, exclusive end and zero-based offset.
type SmartErrorPushFilter struct {
	Key           string
	Status        PushStatus
	From, Until   time.Time
	Offset, Limit int
}

// FilterSmartErrorPushLogs returns a chronological copy. Zero values omit filters.
func FilterSmartErrorPushLogs(f SmartErrorPushFilter) []SmartErrorPushLog {
	smartErrors.Lock()
	defer smartErrors.Unlock()
	logs := make([]SmartErrorPushLog, 0, smartErrors.size)
	start := smartErrors.next + smartErrorLogLimit - smartErrors.size
	for i := 0; i < smartErrors.size; i++ {
		e := smartErrors.logs[(start+i)%smartErrorLogLimit]
		if f.Key != "" && e.Key != f.Key || f.Status != "" && e.Status != f.Status || e.CreatedAt.Before(f.From) || !f.Until.IsZero() && !e.CreatedAt.Before(f.Until) {
			continue
		}
		if f.Offset > 0 {
			f.Offset--
			continue
		}
		logs = append(logs, *e)
		if f.Limit > 0 && len(logs) >= f.Limit {
			break
		}
	}
	return logs
}
