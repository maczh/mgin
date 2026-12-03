package nacos

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	stdjson "encoding/json"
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
	"github.com/maczh/mgin/v2/pkg/utils"
	"github.com/sadlil/gologger"

	"github.com/knadh/koanf"
	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/providers/rawbytes"
)

type NacosClient struct {
	nsurl         string
	endpointHosts map[string]string
	group         string
	cluster       string
	lan           bool
	lanNetwork    string
	healthCheck   bool
	ephemeral     bool
	conf          *koanf.Koanf
	confUrl       string
	confData      []byte
	ver           string
	namespace     string
	accessToken   string
	accessKey     string
	secretKey     string
	headers       map[string]string
	param         map[string]string
	worker        *nacosHeartbeatWorker
	httpClient    *http.Client
}

var logger = gologger.GetLogger()

type nacosHeartbeatWorker struct {
	ticker       *time.Ticker
	quit         chan struct{}
	quitOnce     sync.Once
	wg           *sync.WaitGroup
	failCount    int
	maxFails     int
	heartbeatFn  func() error
	reregisterFn func() error
}

func (n *NacosClient) doRequest(method, endpoint string, params map[string]string) (int, []byte, error) {
	values := make(url.Values, len(params))
	for key, value := range params {
		values.Set(key, value)
	}
	requestURL := endpoint
	var body io.Reader
	if method == http.MethodGet || method == http.MethodDelete || method == http.MethodPut {
		if encoded := values.Encode(); encoded != "" {
			requestURL += "?" + encoded
		}
	} else {
		body = strings.NewReader(values.Encode())
	}
	req, err := http.NewRequest(method, requestURL, body)
	if err != nil {
		return 0, nil, err
	}
	if host := n.endpointHosts[endpoint]; host != "" {
		req.Host = host
	}
	for key, value := range n.headers {
		req.Header.Set(key, value)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	client := n.httpClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	return resp.StatusCode, data, err
}

func (w *nacosHeartbeatWorker) Start(nc *NacosClient) {
	defer w.wg.Done()
	w.ticker = time.NewTicker(5 * time.Second)
	defer w.ticker.Stop()
	if w.maxFails <= 0 {
		w.maxFails = 3
	}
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
	heartbeat := nc.heartbeat
	if w.heartbeatFn != nil {
		heartbeat = w.heartbeatFn
	}
	if err := safeNacosOperation("heartbeat", heartbeat); err != nil {
		w.failCount++
		logger.Error(fmt.Sprintf("Nacos心跳失败(%d/%d): %s", w.failCount, w.maxFails, err.Error()))
		if w.failCount >= w.maxFails {
			w.failCount = 0
			reregister := nc.reRegister
			if w.reregisterFn != nil {
				reregister = w.reregisterFn
			}
			if err := safeNacosOperation("re-register", reregister); err != nil {
				logger.Error("Nacos心跳连续失败且重新注册失败: " + err.Error())
			}
		}
		return
	}
	w.failCount = 0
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

// heartbeat performs one health renewal. MSE uses the instance registration
// endpoint for AK/SK-authenticated renewal, while ordinary v1/v2 Nacos uses
// the legacy /beat endpoint.
func (n *NacosClient) heartbeat() error {
	params := heartbeatParams(n)
	method, endpoint := http.MethodPut, n.nsurl+"/beat"
	if n.ver == "v3" || n.isMSE() {
		params = cloneParams(n.param)
		n.authorize(params)
		params["heartBeat"] = "true"
		method, endpoint = http.MethodPost, n.nsurl
	}
	status, body, err := n.doRequest(method, endpoint, params)
	if err != nil {
		return err
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return fmt.Errorf("unexpected status %d: %s", status, body)
	}
	return nil
}

func (n *NacosClient) Register(nacosConfigData []byte) {
	if n == nil {
		return
	}
	if nacosConfigData != nil {
		n.confData = nacosConfigData
	}
	if n.conf == nil {
		var err error
		n.conf = koanf.New(".")
		err = n.conf.Load(rawbytes.Provider(n.confData), yaml.Parser())
		if err != nil {
			logger.Error("Nacos注册中心配置文件解析错误:" + err.Error())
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
		n.endpointHosts = make(map[string]string)
		endpoint := namingURL(ipstr, portstr, n.ver)
		resolved, host, err := resolveEndpoint(endpoint)
		if err != nil {
			logger.Error("Nacos endpoint DNS解析失败: " + err.Error())
			return
		}
		n.nsurl = resolved
		n.endpointHosts[resolved] = host
		n.group = n.conf.String("go.nacos.group")
		if n.group == "" {
			n.group = "DEFAULT_GROUP"
		}
		localip, _ := localIPv4s(n.lan, n.lanNetwork)
		ip := "127.0.0.1"
		if len(localip) > 0 {
			ip = localip[0]
		}
		if config.Config.App.IpAddr != "" {
			ip = config.Config.App.IpAddr
		}
		n.cluster = n.conf.String("go.nacos.clusterName")
		if n.cluster == "" {
			n.cluster = "DEFAULT"
		}
		port := uint64(config.Config.App.Port)
		metadata := make(map[string]string)
		if port == 0 || config.Config.App.PortSSL != 0 {
			port = uint64(config.Config.App.PortSSL)
			metadata["ssl"] = "true"
		}
		n.headers = map[string]string{"User-Agent": "Nacos-Go-Client:mgin-v2", "Client-Version": "Nacos-Go-Client:mgin-v2"}
		n.accessToken = n.conf.String("go.nacos.accessToken")
		n.accessKey = n.conf.String("go.nacos.accessKey")
		n.secretKey = n.conf.String("go.nacos.secretKey")
		if n.accessToken == "" && !n.isMSE() {
			n.accessToken = n.login(ipstr, portstr)
		}
		n.param = map[string]string{
			"ip":          ip,
			"port":        fmt.Sprintf("%d", port),
			"weight":      "1",
			"clusterName": n.cluster,
			"groupName":   n.group,
			"serviceName": config.Config.App.Name,
			"metadata":    toJSON(metadata),
			"namespaceId": n.namespace,
		}
		if !n.ephemeral {
			n.param["ephemeral"] = "false"
			n.param["healthyCheckType"] = "NONE"
		} else {
			n.param["ephemeral"] = "true"
		}
		if n.accessToken != "" {
			n.param["accessToken"] = n.accessToken
			n.headers["Authorization"] = "Bearer " + n.accessToken
		}
		n.authorize(n.param)
		status, body, err := n.doRequest(http.MethodPost, n.nsurl, n.param)
		if err != nil {
			logger.Error("Nacos注册服务失败:" + err.Error())
			return
		}
		if status != http.StatusOK {
			logger.Error("Nacos注册服务失败:" + string(body))
			return
		}
		if n.healthCheck && n.ephemeral {
			// 健康检查开启时保持原有心跳线程逻辑。
			n.worker = &nacosHeartbeatWorker{
				wg: &sync.WaitGroup{}, quit: make(chan struct{}), maxFails: 3,
			}
			n.worker.wg.Add(1)
			utils.GoSafe(func() { n.worker.Start(n) })
		}
		logger.Info("Nacos注册服务成功:" + ip + ":" + strconv.Itoa(int(port)))
	}

}

func (n *NacosClient) GetServiceURL(servicename string, groupName ...string) (string, string) {
	var instance InstanceResp
	var err error
	query := map[string]string{
		"serviceName": servicename,
		"namespaceId": n.namespace,
	}
	n.authorize(query)
	addClusterQuery(query, n.ver, n.cluster)
	if len(groupName) > 0 {
		for _, g := range groupName {
			query["groupName"] = g
			status, body, requestErr := n.doRequest(http.MethodGet, n.nsurl+"/list", query)
			err = requestErr
			if err != nil {
				logger.Error("获取Nacos服务" + servicename + "失败:" + err.Error())
				continue
			}
			if status != http.StatusOK {
				logger.Error("获取Nacos服务" + servicename + "失败:" + string(body))
				continue
			}
			err = decodeInstances(n.ver, body, &instance)
			if err != nil {
				logger.Error("解析Nacos服务" + servicename + "失败:" + err.Error())
				continue
			}
			if len(instance.Hosts) == 0 {
				continue
			}
			r := rand.New(rand.NewSource(time.Now().UnixNano()))
			idx := r.Intn(len(instance.Hosts))
			protocol := "http://"
			if instance.Hosts[idx].Metadata != nil && instance.Hosts[idx].Metadata["ssl"] == "true" {
				protocol = "https://"
			}
			url := protocol + instance.Hosts[idx].IP + ":" + strconv.Itoa(instance.Hosts[idx].Port)
			logger.Debug("Nacos获取" + servicename + "服务成功:" + url)
			return url, g

		}
	} else {
		status, body, requestErr := n.doRequest(http.MethodGet, n.nsurl+"/list", query)
		err = requestErr
		if err != nil {
			logger.Error("获取Nacos服务" + servicename + "失败:" + err.Error())
			return "", ""
		}
		if status != http.StatusOK {
			logger.Error("获取Nacos服务" + servicename + "失败:" + string(body))
			return "", ""
		}
		err = decodeInstances(n.ver, body, &instance)
		if err != nil {
			logger.Error("解析Nacos服务" + servicename + "失败:" + err.Error())
			return "", ""
		}
		if len(instance.Hosts) == 0 {
			return "", ""
		}
		r := rand.New(rand.NewSource(time.Now().UnixNano()))
		idx := r.Intn(len(instance.Hosts))
		protocol := "http://"
		if instance.Hosts[idx].Metadata != nil && instance.Hosts[idx].Metadata["ssl"] == "true" {
			protocol = "https://"
		}
		url := protocol + instance.Hosts[idx].IP + ":" + strconv.Itoa(instance.Hosts[idx].Port)
		logger.Debug("Nacos获取" + servicename + "服务成功:" + url)
		strs := strings.Split(instance.Hosts[idx].ServiceName, "@@")
		return url, strs[0]
	}
	return "", ""
}

// GetServices v2 新增：返回该服务的所有可用实例 URL 列表（健康检查通过 + enabled）。
// 直接复用 GetServiceURL 已有的 /list 调用，去掉"随机选 1 个"这一步。
func (n *NacosClient) GetServices(servicename string, groupName ...string) ([]string, error) {
	var instance InstanceResp
	var status int
	var body []byte
	var err error

	doList := func(group string) {
		q := map[string]string{"serviceName": servicename, "namespaceId": n.namespace}
		n.authorize(q)
		addClusterQuery(q, n.ver, n.cluster)
		if group != "" {
			q["groupName"] = group
		}
		status, body, err = n.doRequest(http.MethodGet, n.nsurl+"/list", q)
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

// reRegister 在心跳连续失败后主动重新注册本实例，恢复其在 Nacos 中的可用状态。
// 依赖 Register 阶段已填充的 nsurl / param（含 ip、port、serviceName 等），可安全重复调用。
func (n *NacosClient) reRegister() error {
	params := cloneParams(n.param)
	n.authorize(params)
	status, body, err := n.doRequest(http.MethodPost, n.nsurl, params)
	if err != nil {
		logger.Error("Nacos重新注册失败:" + err.Error())
		return err
	}
	if status != http.StatusOK {
		logger.Error("Nacos重新注册失败:" + string(body))
		return fmt.Errorf("nacos re-register status %d", status)
	}
	logger.Info("Nacos服务实例重新注册成功")
	return nil
}

func (n *NacosClient) DeRegister() {
	// 1) 先停止心跳协程，避免注销后又被心跳 PUT 重新写入（复活实例）。
	if n.worker != nil {
		n.worker.quitOnce.Do(func() { close(n.worker.quit) })
		n.worker.wg.Wait()
	}
	// 2) 显式 DELETE，立即从 Nacos 摘除本实例（否则需等待心跳超时）。
	if n.nsurl != "" && len(n.param) > 0 {
		status, _, err := n.doRequest(http.MethodDelete, n.nsurl, n.param)
		if err != nil {
			logger.Error("Nacos注销服务失败:" + err.Error())
		} else if status < http.StatusOK || status >= http.StatusMultipleChoices {
			logger.Error(fmt.Sprintf("Nacos注销服务失败: unexpected status %d", status))
		}
	}
	logger.Info("Nacos注销服务成功")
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

// resolveEndpoint resolves a hostname once during client initialization and
// keeps the original host for virtual-host routing.
func resolveEndpoint(endpoint string) (string, string, error) {
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return "", "", err
	}
	host := parsed.Hostname()
	if host == "" {
		return "", "", fmt.Errorf("missing host in endpoint %q", endpoint)
	}
	if net.ParseIP(host) != nil {
		return endpoint, "", nil
	}
	addresses, err := net.LookupHost(host)
	if err != nil {
		return "", "", fmt.Errorf("resolve %q: %w", host, err)
	}
	if len(addresses) == 0 {
		return "", "", fmt.Errorf("resolve %q: no addresses", host)
	}
	parsed.Host = net.JoinHostPort(addresses[0], parsed.Port())
	return parsed.String(), parsed.Host, nil
}

func cloneParams(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
func (n *NacosClient) isMSE() bool {
	return n.conf != nil && n.conf.Bool("go.nacos.mse")
}

func (n *NacosClient) authorize(params map[string]string) {
	if !n.isMSE() {
		addAuth(params, n.accessToken)
		return
	}
	if n.accessKey == "" || n.secretKey == "" {
		logger.Error("MSE Nacos认证配置错误：accessKey和secretKey不能为空")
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
	} else {
		params["clusterName"] = cluster
	}
}
func heartbeatParams(n *NacosClient) map[string]string {
	if n.ver == "v3" {
		params := cloneParams(n.param)
		params["heartBeat"] = "true"
		n.authorize(params)
		return params
	}
	params := map[string]string{"serviceName": n.param["serviceName"], "groupName": n.param["groupName"], "namespaceId": n.param["namespaceId"], "beat": toJSON(map[string]any{"ip": n.param["ip"], "port": n.param["port"], "serviceName": n.param["serviceName"], "cluster": n.param["clusterName"], "weight": 1, "metadata": stdjson.RawMessage(n.param["metadata"])})}
	n.authorize(params)
	return params
}
func decodeInstances(version string, body []byte, target *InstanceResp) error {
	if normalizeVersion(version) == "v1" {
		return stdjson.Unmarshal(body, target)
	}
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
	if normalizeVersion(version) == "v2" {
		return stdjson.Unmarshal(response.Data, target)
	}
	wrapped := append([]byte(`{"hosts":`), response.Data...)
	wrapped = append(wrapped, '}')
	return stdjson.Unmarshal(wrapped, target)
}
func (n *NacosClient) login(server, port string) string {
	username := n.conf.String("go.nacos.username")
	if username == "" {
		return ""
	}
	path := "/nacos/v1/auth/login"
	if n.ver == "v3" {
		path = "/nacos/v3/auth/user/login"
	}
	loginClient := &NacosClient{headers: n.headers}
	status, body, err := loginClient.doRequest(http.MethodPost, fmt.Sprintf("http://%s:%s%s", strings.TrimSpace(server), strings.TrimSpace(port), path), map[string]string{"username": username, "password": n.conf.String("go.nacos.password")})
	if err != nil || status < http.StatusOK || status >= http.StatusMultipleChoices {
		return ""
	}
	var result struct {
		AccessToken string `json:"accessToken"`
	}
	if stdjson.Unmarshal(body, &result) != nil {
		return ""
	}
	return result.AccessToken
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
	Name        string `json:"name"`
	Clusters    string `json:"clusters"`
	CacheMillis int    `json:"cacheMillis"`
	Hosts       []struct {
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
	} `json:"hosts"`
	LastRefTime                 int64             `json:"lastRefTime"`
	Checksum                    string            `json:"checksum"`
	UseSpecifiedURL             bool              `json:"useSpecifiedURL"`
	Env                         string            `json:"env"`
	ProtectThreshold            interface{}       `json:"protectThreshold"`
	ReachLocalSiteCallThreshold interface{}       `json:"reachLocalSiteCallThreshold"`
	Dom                         string            `json:"dom"`
	Metadata                    map[string]string `json:"metadata"`
}
