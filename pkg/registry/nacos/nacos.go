package nacos

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/maczh/mgin/v2/pkg/config"
	"github.com/maczh/mgin/v2/pkg/push"
	"github.com/maczh/mgin/v2/pkg/utils"
	"github.com/sadlil/gologger"

	"github.com/knadh/koanf"
	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/providers/rawbytes"
)

type NacosClient struct {
	nsurl       string
	endpoints   []string
	group       string
	cluster     string
	lan         bool
	lanNetwork  string
	healthCheck bool
	ephemeral   bool
	conf        *koanf.Koanf
	confUrl     string
	confData    []byte
	ver         string
	namespace   string
	service     string
	accessKey   string
	secretKey   string
	headers     map[string]string
	param       map[string]string
	worker      *nacosHeartbeatWorker
	httpClient  *http.Client

	accessToken string
	tokenTTL    int64
	lastLogin   time.Time

	stopCh         chan struct{}
	initOnce       sync.Once
	httpOnce       sync.Once
	stopOnce       sync.Once
	retryOnce      sync.Once
	deregisterOnce sync.Once
	wg             sync.WaitGroup

	mu         sync.Mutex
	endpointMu sync.RWMutex
	tokenMu    sync.RWMutex
	loginMu    sync.Mutex
	registered bool
	closed     bool
}

var logger = gologger.GetLogger()

var (
	errInstanceNotFound    = errors.New("nacos: instance not found")
	errHeartbeatNotApplied = errors.New("nacos: heartbeat was not applied by server")
)

const (
	codeInstanceNotFound = 21003
	codeBeatOK           = 10200
	codeResourceNotFound = 20404
)

type nacosHeartbeatWorker struct {
	ticker       *time.Ticker
	quit         chan struct{}
	quitOnce     sync.Once
	wg           *sync.WaitGroup
	failCount    int
	maxFails     int
	period       time.Duration
	lastLog      time.Time
	heartbeatFn  func() error
	reregisterFn func() error
}

// client returns the shared HTTP client. A dedicated Transport keeps
// connections alive across heartbeats, discovery calls and registration.
func (n *NacosClient) client() *http.Client {
	n.httpOnce.Do(func() {
		if n.httpClient != nil {
			return
		}
		n.httpClient = &http.Client{
			Timeout: 10 * time.Second,
			Transport: &http.Transport{
				Proxy:                 http.ProxyFromEnvironment,
				DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
				MaxIdleConns:          100,
				MaxIdleConnsPerHost:   10,
				IdleConnTimeout:       90 * time.Second,
				TLSHandshakeTimeout:   10 * time.Second,
				ExpectContinueTimeout: time.Second,
			},
		}
	})
	return n.httpClient
}

func (n *NacosClient) endpointList() []string {
	n.endpointMu.RLock()
	defer n.endpointMu.RUnlock()
	return append([]string(nil), n.endpoints...)
}

func (n *NacosClient) currentEndpoint() string {
	n.endpointMu.RLock()
	defer n.endpointMu.RUnlock()
	return n.nsurl
}

func (n *NacosClient) setCurrentEndpoint(endpoint string) {
	n.endpointMu.Lock()
	n.nsurl = endpoint
	n.endpointMu.Unlock()
}

// doRequestURL performs one HTTP call against a fully-qualified URL.
func (n *NacosClient) doRequestURL(method, endpoint string, params map[string]string) (int, []byte, error) {
	values := make(url.Values, len(params))
	for key, value := range params {
		values.Set(key, value)
	}
	requestURL := endpoint
	var body io.Reader
	encoded := values.Encode()
	if method == http.MethodGet || method == http.MethodDelete {
		if encoded != "" {
			requestURL += "?" + encoded
		}
	} else {
		body = strings.NewReader(encoded)
		// MSE 的鉴权过滤器从表单体读取 ak/data/signature；PUT /beat 如果只把
		// 参数放在 query，会被判定为 "No identity info in request"。同时保留
		// query 以兼容只从 query 取参的 Nacos v1 实现。
		if method == http.MethodPut && encoded != "" {
			requestURL += "?" + encoded
		}
	}
	req, err := http.NewRequest(method, requestURL, body)
	if err != nil {
		return 0, nil, err
	}
	for key, value := range n.headers {
		req.Header.Set(key, value)
	}
	// 默认 Nacos 鉴权也接受 Authorization: Bearer <token>，与 accessToken 参数双保险。
	if token := params["accessToken"]; token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := n.client().Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		return resp.StatusCode, nil, readErr
	}
	return resp.StatusCode, data, nil
}

// doRequest calls a naming API path against the endpoint list. It starts from
// the current endpoint and rotates through the others on transport or HTTP
// errors, so registration and heartbeats survive a failed Nacos node.
func (n *NacosClient) doRequest(method, path string, params map[string]string) (int, []byte, error) {
	endpoints := n.endpointList()
	if len(endpoints) == 0 {
		return 0, nil, errors.New("nacos: no endpoint configured")
	}
	start := 0
	current := n.currentEndpoint()
	for i, endpoint := range endpoints {
		if endpoint == current {
			start = i
			break
		}
	}
	var lastStatus int
	var lastBody []byte
	var lastErr error
	for i := 0; i < len(endpoints); i++ {
		endpoint := endpoints[(start+i)%len(endpoints)]
		requestEndpoint := endpoint
		// Nacos 2.x still exposes HTTP heartbeats through the v1 naming API.
		if path == "/beat" {
			requestEndpoint = strings.TrimSuffix(endpoint, "/v2/ns/instance")
			if requestEndpoint != endpoint {
				requestEndpoint += "/v1/ns/instance"
			}
		}
		status, body, err := n.doRequestURL(method, requestEndpoint+path, params)
		if err != nil {
			logger.Error(fmt.Sprintf("Nacos请求失败 method=%s path=%s endpoint=%s err=%s",
				method, path, endpoint, err.Error()))
			lastStatus, lastBody, lastErr = 0, nil, err
			continue
		}
		if (status == http.StatusUnauthorized || status == http.StatusForbidden) && n.canRelogin() {
			logger.Error(fmt.Sprintf("Nacos请求鉴权失败，尝试重新登录 method=%s path=%s endpoint=%s status=%d",
				method, path, endpoint, status))
			if n.relogin() {
				// 重新登录后替换请求里携带的旧 accessToken/AK 签名。
				if params != nil {
					n.authorize(params)
				}
				status, body, err = n.doRequestURL(method, requestEndpoint+path, params)
				if err != nil {
					lastStatus, lastBody, lastErr = 0, nil, err
					continue
				}
			}
		}
		if status >= http.StatusOK && status < http.StatusMultipleChoices {
			n.setCurrentEndpoint(endpoint)
			return status, body, nil
		}
		logger.Error(fmt.Sprintf("Nacos请求返回非2xx响应 method=%s path=%s endpoint=%s status=%d body=%s",
			method, path, endpoint, status, truncateLog(body, 256)))
		lastStatus, lastBody, lastErr = status, body, nil
	}
	if lastErr != nil {
		return 0, nil, lastErr
	}
	return lastStatus, lastBody, fmt.Errorf("nacos: all endpoints failed, status %d: %s", lastStatus, strings.TrimSpace(string(lastBody)))
}

func (w *nacosHeartbeatWorker) Start(nc *NacosClient) {
	defer w.wg.Done()
	if w.maxFails <= 0 {
		w.maxFails = 3
	}
	if w.period <= 0 {
		w.period = 5 * time.Second
	}
	logger.Info(fmt.Sprintf("Nacos心跳线程启动 service=%s ip=%s:%s ver=%s mse=%t period=%s",
		nc.param["serviceName"], nc.param["ip"], nc.param["port"], nc.ver, nc.isMSE(), w.period))
	defer logger.Info(fmt.Sprintf("Nacos心跳线程退出 service=%s ip=%s:%s",
		nc.param["serviceName"], nc.param["ip"], nc.param["port"]))
	w.ticker = time.NewTicker(w.period)
	defer w.ticker.Stop()
	for {
		select {
		case <-w.quit:
			return
		case <-w.ticker.C:
			w.runHeartbeatCycle(nc)
		}
	}
}

func (w *nacosHeartbeatWorker) runHeartbeatCycle(nc *NacosClient) {
	var interval time.Duration
	err := safeNacosOperation("heartbeat", func() error {
		if w.heartbeatFn != nil {
			return w.heartbeatFn()
		}
		var err error
		interval, err = nc.heartbeat()
		return err
	})
	if err != nil {
		if errors.Is(err, errInstanceNotFound) {
			// Nacos 明确告知实例不存在时立即补注册，不等待失败阈值。
			w.failCount = 0
			logger.Info(fmt.Sprintf("Nacos心跳返回实例不存在，立即重新注册 service=%s ip=%s:%s",
				nc.param["serviceName"], nc.param["ip"], nc.param["port"]))
			if w.reRegister(nc) != nil {
				logger.Error("Nacos实例不存在且重新注册失败")
			}
			return
		}
		w.failCount++
		logger.Error(fmt.Sprintf("Nacos心跳失败(%d/%d): %s", w.failCount, w.maxFails, err.Error()))
		if w.failCount >= w.maxFails {
			logger.Info(fmt.Sprintf("Nacos心跳连续失败达到阈值，触发重新注册 service=%s ip=%s:%s fails=%d",
				nc.param["serviceName"], nc.param["ip"], nc.param["port"], w.failCount))
			w.failCount = 0
			if w.reRegister(nc) != nil {
				logger.Error("Nacos心跳连续失败且重新注册失败")
			}
		}
		return
	}
	w.failCount = 0
	if interval > 0 {
		interval = clampBeatInterval(interval)
		if interval != w.period && w.ticker != nil {
			w.period = interval
			w.ticker.Reset(interval)
		}
	}
	// 即使日志级别过滤了 DBG，也保证每分钟至少有一条“心跳正常”记录。
	// if w.lastLog.IsZero() || time.Since(w.lastLog) >= time.Minute {
	// logger.Info(fmt.Sprintf("Nacos心跳正常 service=%s ip=%s:%s period=%s",
	// nc.param["serviceName"], nc.param["ip"], nc.param["port"], w.period))
	// w.lastLog = time.Now()
	// }
}

func (w *nacosHeartbeatWorker) reRegister(nc *NacosClient) error {
	return safeNacosOperation("re-register", func() error {
		if w.reregisterFn != nil {
			return w.reregisterFn()
		}
		if !nc.reRegister() {
			return errors.New("nacos: re-register failed")
		}
		return nil
	})
}

func safeNacosOperation(name string, operation func() error) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("Nacos %s panic: %v", name, recovered)
			logger.Error(err.Error() + "\n" + string(debug.Stack()))
		}
	}()
	return operation()
}

func clampBeatInterval(interval time.Duration) time.Duration {
	if interval < time.Second {
		return time.Second
	}
	if interval > 30*time.Second {
		return 30 * time.Second
	}
	return interval
}

// heartbeat performs one health renewal. Nacos may return an HTTP error even
// when the request itself was sent successfully, so both transport and status
// errors must be treated as a failed heartbeat.
func (n *NacosClient) heartbeat() (time.Duration, error) {
	// v3 exposes instance renewal; v1/v2 use the SDK-compatible beat API.
	if n.ver == "v3" || n.isMSE() {
		return n.renewByInstance()
	}
	method, path := http.MethodPut, "/beat"
	params := heartbeatParams(n)
	n.authorize(params)
	// 	pathLabel := path
	// 	if pathLabel == "" {
	// 		pathLabel = "<instance>"
	// 	}
	// // 	logger.Debug(fmt.Sprintf("Nacos心跳请求 method=%s path=%s endpoint=%s ver=%s mse=%t auth=%s service=%s ip=%s:%s",
	// // 		method, pathLabel, n.currentEndpoint(), n.ver, n.isMSE(), n.authMode(),
	// // 		n.param["serviceName"], n.param["ip"], n.param["port"]))
	status, body, err := n.doRequest(method, path, params)
	if err != nil {
		logger.Error(fmt.Sprintf("Nacos心跳请求失败 endpoint=%s err=%s", n.currentEndpoint(), err.Error()))
		return 0, err
	}
	if err := n.checkHeartbeatResponse(status, body); err != nil {
		logger.Error(fmt.Sprintf("Nacos心跳响应异常 endpoint=%s status=%d body=%s",
			n.currentEndpoint(), status, truncateLog(body, 512)))
		return 0, err
	}
	var interval time.Duration
	if n.ver != "v3" {
		var beat struct {
			ClientBeatInterval int64 `json:"clientBeatInterval"`
		}
		if stdjson.Unmarshal(body, &beat) == nil && beat.ClientBeatInterval > 0 {
			interval = time.Duration(beat.ClientBeatInterval) * time.Millisecond
		}
	}
	// 	logger.Debug(fmt.Sprintf("Nacos心跳响应 endpoint=%s status=%d interval=%s body=%s",
	// 		n.currentEndpoint(), status, interval, truncateLog(body, 512)))
	return interval, nil
}

// renewByInstance refreshes the instance through the registration API. Nacos v3
// uses heartBeat=true for this semantic; Nacos 2.x ignores the flag, but
// re-registering resets the instance's lastBeat, which is what keeps an
// ephemeral instance from expiring.
func (n *NacosClient) renewByInstance() (time.Duration, error) {
	params := cloneParams(n.param)
	params["heartBeat"] = "true"
	n.authorize(params)
	// 	logger.Debug(fmt.Sprintf("Nacos心跳请求 method=POST path=<instance> endpoint=%s ver=%s mse=%t auth=%s service=%s ip=%s:%s",
	// 		n.currentEndpoint(), n.ver, n.isMSE(), n.authMode(),
	// 		n.param["serviceName"], n.param["ip"], n.param["port"]))
	status, body, err := n.doRequest(http.MethodPost, "", params)
	if err != nil {
		logger.Error(fmt.Sprintf("Nacos心跳请求失败 endpoint=%s err=%s", n.currentEndpoint(), err.Error()))
		return 0, err
	}
	if err := n.checkNamingResponse(status, body); err != nil {
		logger.Error(fmt.Sprintf("Nacos心跳响应异常 endpoint=%s status=%d body=%s",
			n.currentEndpoint(), status, truncateLog(body, 512)))
		return 0, err
	}
	// 	logger.Debug(fmt.Sprintf("Nacos心跳响应 endpoint=%s status=%d body=%s",
	// 		n.currentEndpoint(), status, truncateLog(body, 512)))
	return 0, nil
}

// checkHeartbeatResponse understands the naming beat response, whose success
// code is 10200 and whose "instance not found" code is 20404. v3 uses the
// standard Result envelope instead.
func (n *NacosClient) checkHeartbeatResponse(status int, body []byte) error {
	if n.ver == "v3" {
		return n.checkNamingResponse(status, body)
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		var result nacosResult
		if stdjson.Unmarshal(body, &result) == nil {
			if result.Code == codeResourceNotFound || result.Code == codeInstanceNotFound {
				return errInstanceNotFound
			}
			if result.Code != 0 {
				return fmt.Errorf("nacos code %d: %s", result.Code, result.Message)
			}
		}
		if status == http.StatusNotFound {
			return errInstanceNotFound
		}
		return fmt.Errorf("unexpected status %d: %s", status, strings.TrimSpace(string(body)))
	}
	var result nacosResult
	if err := stdjson.Unmarshal(body, &result); err != nil {
		// 部分兼容网关对成功心跳返回纯文本 "ok"。
		return nil
	}
	switch result.Code {
	case codeBeatOK:
		return nil
	case codeResourceNotFound, codeInstanceNotFound:
		return errInstanceNotFound
	case 0:
		// 注册接口（含 heartBeat=true 被忽略的情况）也返回 code=0，
		// 只有带 clientBeatInterval 的才是真正的心跳响应。
		var beat struct {
			ClientBeatInterval int64 `json:"clientBeatInterval"`
		}
		if stdjson.Unmarshal(body, &beat) == nil && beat.ClientBeatInterval > 0 {
			return nil
		}
		return fmt.Errorf("%w: %s", errHeartbeatNotApplied, truncateLog(body, 128))
	default:
		return fmt.Errorf("nacos code %d: %s", result.Code, result.Message)
	}
}

// checkNamingResponse accepts Nacos v2/v3 envelopes only when code is zero.
// v1 APIs return plain "ok" bodies and are judged by HTTP status alone.
func (n *NacosClient) checkNamingResponse(status int, body []byte) error {
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		var result nacosResult
		if stdjson.Unmarshal(body, &result) == nil && result.Code != 0 {
			if result.Code == codeInstanceNotFound {
				return errInstanceNotFound
			}
			return fmt.Errorf("nacos code %d: %s", result.Code, result.Message)
		}
		if status == http.StatusNotFound {
			return errInstanceNotFound
		}
		return fmt.Errorf("unexpected status %d: %s", status, strings.TrimSpace(string(body)))
	}
	if n.ver == "v1" {
		return nil
	}
	if strings.TrimSpace(string(body)) == "" {
		return nil
	}
	var result nacosResult
	if err := stdjson.Unmarshal(body, &result); err != nil {
		// Some MSE-compatible gateways return a plain "ok" body.
		return nil
	}
	if result.Code == codeInstanceNotFound {
		return errInstanceNotFound
	}
	if result.Code != 0 && result.Code != codeBeatOK {
		return fmt.Errorf("nacos code %d: %s", result.Code, result.Message)
	}
	return nil
}

func (n *NacosClient) Register(nacosConfigData []byte) {
	if n == nil {
		return
	}
	n.initOnce.Do(func() { n.init(nacosConfigData) })
	if n.param == nil || len(n.endpoints) == 0 {
		return
	}
	if n.register() {
		return
	}
	n.scheduleRegisterRetry()
}

func (n *NacosClient) init(nacosConfigData []byte) {
	cfg := config.Config
	if len(nacosConfigData) == 0 {
		logger.Error("Nacos 配置错误，无法获取配置地址")
		push.Push("Nacos配置错误，无法获取配置地址")
		return
	}
	n.confData = nacosConfigData
	n.stopCh = make(chan struct{})
	n.conf = koanf.New(".")
	if err := n.conf.Load(rawbytes.Provider(n.confData), yaml.Parser()); err != nil {
		logger.Error("Nacos注册中心配置文件解析错误:" + err.Error())
		push.Push(fmt.Sprintf("Nacos注册中心配置文件解析错误: %s", err.Error()))
		n.conf = nil
		return
	}

	n.lan = n.conf.Bool("go.nacos.lan")
	n.lanNetwork = n.conf.String("go.nacos.lanNet")
	n.healthCheck = n.conf.Bool("go.nacos.healthCheck")
	n.ephemeral = true
	if n.conf.Exists("go.nacos.ephemeral") {
		n.ephemeral = n.conf.Bool("go.nacos.ephemeral")
	}
	ipstr := n.conf.String("go.nacos.server")
	portstr := n.conf.String("go.nacos.port")
	n.ver = normalizeVersion(n.conf.String("go.nacos.apiversion"))
	n.namespace = n.conf.String("go.nacos.namespace")
	ips := strings.Split(ipstr, ",")
	ports := strings.Split(portstr, ",")
	for i, ip := range ips {
		if i >= len(ports) {
			break
		}
		ip = strings.TrimSpace(ip)
		port := strings.TrimSpace(ports[i])
		if ip == "" || port == "" {
			continue
		}
		n.endpoints = append(n.endpoints, namingURL(ip, port, n.ver))
	}
	if len(n.endpoints) == 0 {
		ip := strings.TrimSpace(strings.Split(ipstr, ",")[0])
		port := strings.TrimSpace(strings.Split(portstr, ",")[0])
		if ip != "" && port != "" {
			n.endpoints = append(n.endpoints, namingURL(ip, port, n.ver))
		}
	}
	if len(n.endpoints) == 0 {
		logger.Error("Nacos 配置错误，无法获取注册中心地址")
		return
	}
	n.nsurl = n.endpoints[0]
	n.group = n.conf.String("go.nacos.group")
	n.param = make(map[string]string)
	n.headers = map[string]string{"User-Agent": "Nacos-Go-Client:mgin-v2", "Client-Version": "Nacos-Go-Client:mgin-v2"}
	n.accessToken = n.conf.String("go.nacos.accessToken")
	n.accessKey = n.conf.String("go.nacos.accessKey")
	n.secretKey = n.conf.String("go.nacos.secretKey")
	if n.isMSE() {
		// MSE 使用 AK/SK 签名，不参与用户名密码登录，也不要携带 accessToken。
		if n.accessKey == "" || n.secretKey == "" {
			logger.Error("Nacos MSE 已开启，但未配置 accessKey/secretKey，无法生成签名，注册终止")
			return
		}
		n.accessToken = ""
		// MSE 的引擎鉴权可能同时启用默认 token 插件；配置了用户名密码时
		// 额外登录一次，作为 AK/SK 之外的兜底身份信息。
		if n.conf.String("go.nacos.username") != "" {
			token, ttl := n.login()
			n.accessToken = token
			n.tokenTTL = ttl
			n.lastLogin = time.Now()
		}
	} else if n.accessToken == "" {
		token, ttl := n.login()
		n.accessToken = token
		n.tokenTTL = ttl
		n.lastLogin = time.Now()
	}
	if n.tokenTTL <= 0 {
		n.tokenTTL = 18000
	}
	if n.group == "" {
		n.group = "DEFAULT_GROUP"
	}
	localip, err := localIPv4s(n.lan, n.lanNetwork)
	if err != nil || len(localip) == 0 {
		logger.Error("Nacos注册中心获取本机IP失败")
		return
	}
	ip := localip[0]
	if cfg.App.IpAddr != "" {
		ip = cfg.App.IpAddr
	}
	n.cluster = n.conf.String("go.nacos.clusterName")
	if n.cluster == "" {
		n.cluster = "DEFAULT"
	}
	port := uint64(cfg.App.Port)
	metadata := make(map[string]string)
	if port == 0 || cfg.App.PortSSL != 0 {
		port = uint64(cfg.App.PortSSL)
		metadata["ssl"] = "true"
	}
	n.service = cfg.App.Name
	for k, v := range map[string]string{
		"ip":          ip,
		"port":        fmt.Sprintf("%d", port),
		"weight":      "1",
		"clusterName": n.cluster,
		"groupName":   n.group,
		"metadata":    toJSON(metadata),
		"namespaceId": n.namespace,
	} {
		n.param[k] = v
	}
	// v1 的 HTTP API 只认 group@@service，v2/v3 则分别接收 groupName/serviceName。
	n.param["serviceName"] = n.serviceNameFor(n.service, n.group)
	if !n.ephemeral {
		n.param["ephemeral"] = "false"
		n.param["healthyCheckType"] = "NONE"
	}
	ephemeral := "true"
	if n.param["ephemeral"] == "false" {
		ephemeral = "false"
	}
	logger.Info(fmt.Sprintf("Nacos初始化完成 ver=%s mse=%t auth=%s healthCheck=%t ephemeral=%s service=%s group=%s namespace=%s cluster=%s endpoints=%s",
		n.ver, n.isMSE(), n.authMode(), n.healthCheck, ephemeral, n.param["serviceName"], n.group, n.namespace, n.cluster, strings.Join(n.endpoints, ",")))
	if n.accessToken != "" {
		n.startTokenRefresh()
	}
}

// register performs one registration attempt. It is idempotent: success is
// recorded so repeated Register calls do not spawn extra heartbeat workers.
func (n *NacosClient) register() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		return false
	}
	if n.registered {
		return true
	}
	params := cloneParams(n.param)
	n.authorize(params)
	status, body, err := n.doRequest(http.MethodPost, "", params)
	if err != nil {
		logger.Error("Nacos注册服务失败:" + err.Error())
		return false
	}
	if err := n.checkNamingResponse(status, body); err != nil {
		logger.Error("Nacos注册服务失败:" + err.Error())
		return false
	}
	n.registered = true
	if n.healthCheck && n.ephemeral && n.worker == nil {
		worker := &nacosHeartbeatWorker{
			wg:       &sync.WaitGroup{},
			quit:     make(chan struct{}),
			maxFails: 3,
			period:   5 * time.Second,
		}
		worker.wg.Add(1)
		n.worker = worker
		utils.GoSafe(func() { worker.Start(n) })
	} else if !n.healthCheck {
		logger.Info("Nacos healthCheck=false，不启动心跳线程，实例健康状态由 Nacos 服务端检查")
	}
	logger.Info("Nacos注册服务成功:" + n.param["ip"] + ":" + n.param["port"])
	return true
}

// scheduleRegisterRetry retries registration with exponential backoff when the
// registry is unavailable at startup. The loop stops on success or DeRegister.
func (n *NacosClient) scheduleRegisterRetry() {
	if n.stopCh == nil {
		return
	}
	n.retryOnce.Do(func() {
		n.wg.Add(1)
		utils.GoSafe(func() {
			defer n.wg.Done()
			backoff := time.Second
			for {
				select {
				case <-n.stopCh:
					return
				case <-time.After(backoff):
				}
				if n.register() {
					return
				}
				backoff *= 2
				if backoff > 30*time.Second {
					backoff = 30 * time.Second
				}
			}
		})
	})
}

func (n *NacosClient) serviceNameFor(service, group string) string {
	if n.ver != "v1" || strings.Contains(service, "@@") {
		return service
	}
	if group == "" {
		group = n.group
	}
	return group + "@@" + service
}

func (n *NacosClient) authMode() string {
	n.tokenMu.RLock()
	token := n.accessToken
	n.tokenMu.RUnlock()
	switch {
	case n.isMSE() && n.accessKey != "" && token != "":
		return "ak/sk+token"
	case n.isMSE() && n.accessKey != "":
		return "ak/sk"
	case token != "":
		return "token"
	default:
		return "none"
	}
}

func (n *NacosClient) canRelogin() bool {
	return n.conf != nil && n.conf.String("go.nacos.username") != ""
}

func (n *NacosClient) relogin() bool {
	if !n.canRelogin() {
		return false
	}
	n.loginMu.Lock()
	defer n.loginMu.Unlock()
	n.tokenMu.RLock()
	token := n.accessToken
	last := n.lastLogin
	n.tokenMu.RUnlock()
	if token != "" && time.Since(last) < 5*time.Second {
		return true
	}
	token, ttl := n.login()
	if token == "" {
		return false
	}
	n.tokenMu.Lock()
	n.accessToken = token
	n.tokenTTL = ttl
	n.lastLogin = time.Now()
	n.tokenMu.Unlock()
	logger.Info("Nacos访问令牌已刷新")
	return true
}

func (n *NacosClient) startTokenRefresh() {
	if n.stopCh == nil || !n.canRelogin() {
		return
	}
	n.wg.Add(1)
	utils.GoSafe(func() {
		defer n.wg.Done()
		for {
			n.tokenMu.RLock()
			token := n.accessToken
			ttl := n.tokenTTL
			n.tokenMu.RUnlock()
			if token == "" {
				return
			}
			if ttl <= 0 {
				ttl = 18000
			}
			delay := time.Duration(ttl) * time.Second * 8 / 10
			if delay < 5*time.Second {
				delay = 5 * time.Second
			}
			select {
			case <-n.stopCh:
				return
			case <-time.After(delay):
			}
			if n.relogin() {
				continue
			}
			select {
			case <-n.stopCh:
				return
			case <-time.After(5 * time.Second):
			}
		}
	})
}

func (n *NacosClient) GetServiceURL(servicename string, groupName ...string) (string, string) {
	groups := groupName
	if len(groups) == 0 {
		groups = []string{n.group}
	}
	for _, group := range groups {
		if group == "" {
			group = n.group
		}
		if url, ok := n.getServiceURL(servicename, group); ok {
			return url, group
		}
	}
	return "", ""
}

func (n *NacosClient) getServiceURL(service, group string) (string, bool) {
	query := map[string]string{
		"serviceName": n.serviceNameFor(service, group),
		"namespaceId": n.namespace,
	}
	if n.ver != "v1" {
		query["groupName"] = group
	}
	addClusterQuery(query, n.ver, n.cluster)
	n.authorize(query)
	status, body, err := n.doRequest(http.MethodGet, "/list", query)
	if err != nil {
		logger.Error("获取Nacos服务" + service + "失败:" + err.Error())
		return "", false
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		logger.Error("获取Nacos服务" + service + "失败:" + strings.TrimSpace(string(body)))
		return "", false
	}
	var result InstanceResp
	if err := decodeInstances(n.ver, body, &result); err != nil {
		logger.Error("解析Nacos服务" + service + "失败:" + err.Error())
		return "", false
	}
	host := selectHost(result.Hosts)
	if host == nil {
		return "", false
	}
	protocol := "http://"
	if host.Metadata["ssl"] == "true" {
		protocol = "https://"
	}
	url := protocol + host.IP + ":" + strconv.Itoa(host.Port)
	logger.Debug("Nacos获取" + service + "服务成功:" + url)
	return url, true
}

// GetServices v2 新增：返回该服务的所有可用实例 URL 列表（健康检查通过 + enabled）。
// 直接复用 GetServiceURL 已有的 /list 调用，去掉"随机选 1 个"这一步。
func (n *NacosClient) GetServices(servicename string, groupName ...string) ([]string, error) {
	var instance InstanceResp
	var status int
	var body []byte
	var err error

	doList := func(group string) {
		if group == "" {
			group = n.group
		}
		q := map[string]string{"serviceName": n.serviceNameFor(servicename, group), "namespaceId": n.namespace}
		n.authorize(q)
		addClusterQuery(q, n.ver, n.cluster)
		if group != "" {
			q["groupName"] = group
		}
		status, body, err = n.doRequest(http.MethodGet, "/list", q)
	}

	if len(groupName) > 0 && groupName[0] != "" {
		for _, g := range groupName {
			doList(g)
			if err != nil {
				logger.Error("获取Nacos服务" + servicename + "失败:" + err.Error())
				continue
			}
			if status != http.StatusOK {
				logger.Error("获取Nacos服务" + servicename + "失败: status " + strconv.Itoa(status))
				continue
			}
			if uerr := decodeInstances(n.ver, body, &instance); uerr != nil {
				logger.Error("解析Nacos服务" + servicename + "失败:" + uerr.Error())
				continue
			}
			urls := []string{}
			for _, h := range instance.Hosts {
				if !h.Healthy || !h.Enabled {
					continue
				}
				protocol := "http://"
				if h.Metadata != nil && h.Metadata["ssl"] == "true" {
					protocol = "https://"
				}
				urls = append(urls, protocol+h.IP+":"+strconv.Itoa(h.Port))
			}
			if len(urls) > 0 {
				logger.Debug("Nacos获取" + servicename + "服务列表成功:" + strings.Join(urls, ","))
				return urls, nil
			}
		}
		return nil, nil
	}

	doList("")
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		logger.Error("获取Nacos服务" + servicename + "失败: status " + strconv.Itoa(status))
		return nil, nil
	}
	if uerr := decodeInstances(n.ver, body, &instance); uerr != nil {
		return nil, uerr
	}
	urls := []string{}
	for _, h := range instance.Hosts {
		if !h.Healthy || !h.Enabled {
			continue
		}
		protocol := "http://"
		if h.Metadata != nil && h.Metadata["ssl"] == "true" {
			protocol = "https://"
		}
		urls = append(urls, protocol+h.IP+":"+strconv.Itoa(h.Port))
	}
	logger.Debug("Nacos获取" + servicename + "服务列表成功:" + strings.Join(urls, ","))
	return urls, nil
}

func (n *NacosClient) DeRegister() {
	n.deregisterOnce.Do(func() {
		n.stopOnce.Do(func() {
			if n.stopCh != nil {
				close(n.stopCh)
			}
		})
		n.mu.Lock()
		n.closed = true
		worker := n.worker
		n.worker = nil
		registered := n.registered
		n.registered = false
		n.mu.Unlock()
		if worker != nil {
			worker.quitOnce.Do(func() { close(worker.quit) })
			worker.wg.Wait()
		}
		n.wg.Wait()
		if !registered || n.param == nil {
			return
		}
		logger.Info(fmt.Sprintf("Nacos开始注销服务 service=%s ip=%s:%s",
			n.param["serviceName"], n.param["ip"], n.param["port"]))
		params := cloneParams(n.param)
		n.authorize(params)
		status, body, err := n.doRequest(http.MethodDelete, "", params)
		if err != nil {
			logger.Error("Nacos注销服务失败:" + err.Error())
		} else if err := n.checkNamingResponse(status, body); err != nil {
			logger.Error("Nacos注销服务失败:" + err.Error())
		} else {
			logger.Info("Nacos注销服务成功")
		}
	})
}

// reRegister 在心跳连续失败（注册中心抖动/会话失效）时重新发起注册，
// 保证实例不脱管。
func (n *NacosClient) reRegister() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed || n.param == nil || len(n.endpoints) == 0 {
		return false
	}
	params := cloneParams(n.param)
	n.authorize(params)
	status, body, err := n.doRequest(http.MethodPost, "", params)
	if err != nil {
		logger.Error("Nacos重新注册失败: " + err.Error())
		return false
	}
	if err := n.checkNamingResponse(status, body); err != nil {
		logger.Error("Nacos重新注册失败: " + err.Error())
		return false
	}
	logger.Info("Nacos心跳失败已重新注册成功")
	return true
}

func localIPv4s(lan bool, lanNetwork string) ([]string, error) {
	var ips, ipLans, ipWans []string
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ips, err
	}

	for _, a := range addrs {
		if ipnet, ok := a.(*net.IPNet); ok && ipnet.IP.IsGlobalUnicast() && ipnet.IP.To4() != nil {
			if ipnet.IP.IsPrivate() {
				ipLans = append(ipLans, ipnet.IP.String())
				if lan && strings.HasPrefix(ipnet.IP.String(), lanNetwork) {
					ips = append(ips, ipnet.IP.String())
				}
			}
			if !ipnet.IP.IsPrivate() {
				ipWans = append(ipWans, ipnet.IP.String())
				if !lan {
					ips = append(ips, ipnet.IP.String())
				}
			}
		}
	}
	if len(ips) == 0 {
		if lan {
			ips = append(ips, ipWans...)
		} else {
			ips = append(ips, ipLans...)
		}
	}
	return ips, nil
}

func normalizeVersion(version string) string {
	switch strings.ToLower(strings.TrimSpace(version)) {
	case "2", "v2":
		return "v2"
	case "3", "v3":
		return "v3"
	default:
		return "v1"
	}
}

func namingURL(server, port, version string) string {
	base := fmt.Sprintf("http://%s:%s/nacos", strings.TrimSpace(server), strings.TrimSpace(port))
	if normalizeVersion(version) == "v3" {
		return base + "/v3/client/ns/instance"
	}
	return base + "/" + normalizeVersion(version) + "/ns/instance"
}

func cloneParams(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func (n *NacosClient) isMSE() bool {
	return n.conf != nil && n.conf.Bool("go.nacos.mse")
}

func (n *NacosClient) authorize(params map[string]string) {
	// Keep the token captured during registration available to heartbeat and
	// discovery requests. authorize removes stale request fields below; when a
	// client was initialized from an already-populated registration map, the
	// token may only still exist in n.param.
	n.tokenMu.RLock()
	token := n.accessToken
	n.tokenMu.RUnlock()
	if token == "" && n.param != nil {
		token = n.param["accessToken"]
	}
	delete(params, "ak")
	delete(params, "data")
	delete(params, "signature")
	delete(params, "accessToken")
	if !n.isMSE() || n.accessKey == "" || n.secretKey == "" {
		addAuth(params, token)
		return
	}
	service := params["serviceName"]
	group := params["groupName"]
	if group != "" && !strings.Contains(service, "@@") {
		service = group + "@@" + service
	}
	data := strconv.FormatInt(time.Now().UnixMilli(), 10) + "@@" + service
	mac := hmac.New(sha1.New, []byte(n.secretKey))
	_, _ = mac.Write([]byte(data))
	params["ak"] = n.accessKey
	params["data"] = data
	params["signature"] = base64.StdEncoding.EncodeToString(mac.Sum(nil))
	// 部分 MSE 实例的 /beat 由默认 token 插件鉴权，AK/SK 之外再带一个 token。
	if token != "" {
		params["accessToken"] = token
	}
}

func addAuth(params map[string]string, token string) {
	if token != "" {
		params["accessToken"] = token
	}
}

func addClusterQuery(params map[string]string, version, cluster string) {
	if cluster == "" {
		return
	}
	if normalizeVersion(version) == "v1" {
		params["clusters"] = cluster
		return
	}
	params["clusterName"] = cluster
}

func heartbeatParams(n *NacosClient) map[string]string {
	if n.ver == "v3" {
		params := cloneParams(n.param)
		params["heartBeat"] = "true"
		return params
	}
	weight := 1.0
	if value, err := strconv.ParseFloat(n.param["weight"], 64); err == nil && value > 0 {
		weight = value
	}
	// v1/v2 的 /beat 接口都要求 group@@service 形式，而 v2 注册使用独立
	// groupName，所以这里必须单独拼接一次。
	serviceName := n.param["serviceName"]
	if !strings.Contains(serviceName, "@@") {
		group := n.param["groupName"]
		if group == "" {
			group = n.group
		}
		if group != "" {
			serviceName = group + "@@" + serviceName
		}
	}
	return map[string]string{
		"serviceName": serviceName, "groupName": n.param["groupName"],
		"namespaceId": n.param["namespaceId"],
		"beat": toJSON(map[string]any{
			"ip": n.param["ip"], "port": n.param["port"], "serviceName": serviceName,
			"cluster": n.param["clusterName"], "weight": weight, "metadata": stdjson.RawMessage(n.param["metadata"]),
		}),
	}
}

func decodeInstances(version string, body []byte, target *InstanceResp) error {
	switch normalizeVersion(version) {
	case "v1":
		return stdjson.Unmarshal(body, target)
	case "v2":
		var response struct {
			Code    int                `json:"code"`
			Message string             `json:"message"`
			Data    stdjson.RawMessage `json:"data"`
		}
		if err := stdjson.Unmarshal(body, &response); err != nil {
			return err
		}
		if response.Code != 0 {
			return fmt.Errorf("nacos: %s", response.Message)
		}
		return stdjson.Unmarshal(response.Data, target)
	default:
		var response struct {
			Code    int                `json:"code"`
			Message string             `json:"message"`
			Data    stdjson.RawMessage `json:"data"`
		}
		if err := stdjson.Unmarshal(body, &response); err != nil {
			return err
		}
		if response.Code != 0 {
			return fmt.Errorf("nacos: %s", response.Message)
		}
		wrapped := append([]byte(`{"hosts":`), response.Data...)
		wrapped = append(wrapped, '}')
		return stdjson.Unmarshal(wrapped, target)
	}
}

func (n *NacosClient) login() (string, int64) {
	username := n.conf.String("go.nacos.username")
	if username == "" {
		return "", 0
	}
	path := "/nacos/v1/auth/login"
	if n.ver == "v3" {
		path = "/nacos/v3/auth/user/login"
	}
	params := map[string]string{"username": username, "password": n.conf.String("go.nacos.password")}
	for _, endpoint := range n.endpointList() {
		parsed, err := url.Parse(endpoint)
		if err != nil {
			continue
		}
		base := parsed.Scheme + "://" + parsed.Host
		status, body, err := n.doRequestURL(http.MethodPost, base+path, params)
		if err != nil || status < http.StatusOK || status >= http.StatusMultipleChoices {
			logger.Error("Nacos登录失败: " + endpoint)
			continue
		}
		var result struct {
			AccessToken string `json:"accessToken"`
			TokenTTL    int64  `json:"tokenTtl"`
			Data        struct {
				AccessToken string `json:"accessToken"`
				TokenTTL    int64  `json:"tokenTtl"`
			} `json:"data"`
		}
		if err := stdjson.Unmarshal(body, &result); err != nil {
			continue
		}
		token := result.AccessToken
		ttl := result.TokenTTL
		if token == "" {
			token = result.Data.AccessToken
			ttl = result.Data.TokenTTL
		}
		if token != "" {
			return token, ttl
		}
	}
	logger.Error("Nacos登录失败")
	return "", 0
}

// truncateLog keeps log messages readable and bounded.
func truncateLog(body []byte, limit int) string {
	text := strings.TrimSpace(string(body))
	if len(text) <= limit {
		return text
	}
	return text[:limit] + fmt.Sprintf("...(truncated, %d bytes)", len(text))
}

func toJSON(o any) string {
	j, err := stdjson.Marshal(o)
	if err != nil {
		return "{}"
	} else {
		js := string(j)
		js = strings.Replace(js, "\\u003c", "<", -1)
		js = strings.Replace(js, "\\u003e", ">", -1)
		js = strings.Replace(js, "\\u0026", "&", -1)
		return js
	}
}

type InstanceResp struct {
	Name                        string            `json:"name"`
	Clusters                    string            `json:"clusters"`
	CacheMillis                 int               `json:"cacheMillis"`
	Hosts                       []InstanceHost    `json:"hosts"`
	LastRefTime                 int64             `json:"lastRefTime"`
	Checksum                    string            `json:"checksum"`
	UseSpecifiedURL             bool              `json:"useSpecifiedURL"`
	Env                         string            `json:"env"`
	ProtectThreshold            interface{}       `json:"protectThreshold"`
	ReachLocalSiteCallThreshold interface{}       `json:"reachLocalSiteCallThreshold"`
	Dom                         string            `json:"dom"`
	Metadata                    map[string]string `json:"metadata"`
}

type InstanceHost struct {
	Service     string            `json:"service"`
	IP          string            `json:"ip"`
	Port        int               `json:"port"`
	ClusterName string            `json:"clusterName"`
	Weight      float64           `json:"weight"`
	Healthy     bool              `json:"healthy"`
	InstanceID  string            `json:"instanceId"`
	Metadata    map[string]string `json:"metadata"`
	Marked      bool              `json:"marked"`
	Enabled     bool              `json:"enabled"`
	ServiceName string            `json:"serviceName"`
	Ephemeral   bool              `json:"ephemeral"`
}

type nacosResult struct {
	Code    int                `json:"code"`
	Message string             `json:"message"`
	Data    stdjson.RawMessage `json:"data"`
}

// selectHost picks a healthy, enabled instance using weighted random selection.
func selectHost(hosts []InstanceHost) *InstanceHost {
	total := 0.0
	for i := range hosts {
		host := &hosts[i]
		if host.Healthy && host.Enabled && !host.Marked && host.Weight > 0 {
			total += host.Weight
		}
	}
	if total <= 0 {
		return nil
	}
	pick := rand.Float64() * total
	for i := range hosts {
		host := &hosts[i]
		if !host.Healthy || !host.Enabled || host.Marked || host.Weight <= 0 {
			continue
		}
		if pick < host.Weight {
			return host
		}
		pick -= host.Weight
	}
	return nil
}
