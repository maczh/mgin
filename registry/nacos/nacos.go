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
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/maczh/mgin/config"
	"github.com/maczh/mgin/internal/safego"
	registryModel "github.com/maczh/mgin/registry/model"
	"github.com/sadlil/gologger"

	"github.com/knadh/koanf"
	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/providers/rawbytes"
)

type NacosClient struct {
	nsurl         string
	endpoints     []string
	endpointHosts map[string]string
	group         string
	cluster       string
	lan           bool
	lanNetwork    string
	healthCheck   bool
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
	ticker    *time.Ticker
	quit      chan struct{}
	quitOnce  sync.Once
	wg        *sync.WaitGroup
	failCount int
	maxFails  int
}

// doRequest is the small HTTP surface needed by Nacos naming. Keeping it here
// avoids pulling in a general-purpose request package (or the Nacos SDK).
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
	data, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		return resp.StatusCode, nil, readErr
	}
	return resp.StatusCode, data, nil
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
			if err := nc.heartbeat(); err != nil {
				w.failCount++
				logger.Error(fmt.Sprintf("Nacos心跳失败(%d/%d): %s", w.failCount, w.maxFails, err.Error()))
				if w.failCount >= w.maxFails {
					w.failCount = 0
					if !nc.reRegister() {
						logger.Error("Nacos心跳连续失败且重新注册失败")
					}
				}
				continue
			}
			w.failCount = 0
		}
	}
}

// heartbeat performs one health renewal. Nacos may return an HTTP error even
// when the request itself was sent successfully, so both transport and status
// errors must be treated as a failed heartbeat.
func (n *NacosClient) heartbeat() error {
	params := heartbeatParams(n)
	n.authorize(params)
	method, endpoint := http.MethodPut, n.nsurl+"/beat"
	// MSE's AK/SK authentication is enforced on the instance API. Reuse the
	// registration endpoint for renewal, as Nacos v3 does, instead of calling
	// the legacy /beat compatibility endpoint which MSE may reject with
	// "No identity info in request".
	if n.ver == "v3" || n.isMSE() {
		params = cloneParams(n.param)
		n.authorize(params)
		method, endpoint = http.MethodPost, n.nsurl
		params["heartBeat"] = "true"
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
	cfg := config.Current()
	if nacosConfigData == nil || len(nacosConfigData) == 0 {
		logger.Error("Nacos 配置错误，无法获取配置地址")
		return
	}
	n.confData = nacosConfigData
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
		ipstr := n.conf.String("go.nacos.server")
		portstr := n.conf.String("go.nacos.port")
		n.ver = normalizeVersion(n.conf.String("go.nacos.apiversion"))
		n.namespace = n.conf.String("go.nacos.namespace")
		ips := strings.Split(ipstr, ",")
		ports := strings.Split(portstr, ",")
		n.endpointHosts = make(map[string]string)
		for i, ip := range ips {
			if i < len(ports) && strings.TrimSpace(ip) != "" {
				endpoint := namingURL(strings.TrimSpace(ip), strings.TrimSpace(ports[i]), n.ver)
				resolved, host, err := resolveEndpoint(endpoint)
				if err != nil {
					logger.Error("Nacos endpoint DNS解析失败: " + err.Error())
					continue
				}
				n.endpoints = append(n.endpoints, resolved)
				n.endpointHosts[resolved] = host
			}
		}
		if len(n.endpoints) > 0 {
			n.nsurl = n.endpoints[0]
		} else {
			endpoint := namingURL(ipstr, portstr, n.ver)
			resolved, host, err := resolveEndpoint(endpoint)
			if err != nil {
				logger.Error("Nacos endpoint DNS解析失败: " + err.Error())
				return
			}
			n.nsurl = resolved
			n.endpointHosts[resolved] = host
		}
		n.group = n.conf.String("go.nacos.group")
		n.param = make(map[string]string)
		n.headers = map[string]string{"User-Agent": "Nacos-Go-Client:mgin", "Client-Version": "Nacos-Go-Client:mgin"}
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
		} else if n.accessToken == "" {
			n.accessToken = n.login(ipstr, portstr)
		}
		if n.accessToken != "" {
			n.param["accessToken"] = n.accessToken
			n.headers["Authorization"] = "Bearer " + n.accessToken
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
		for k, v := range map[string]string{
			"ip":          ip,
			"port":        fmt.Sprintf("%d", port),
			"weight":      "1",
			"clusterName": n.cluster,
			"groupName":   n.group,
			"serviceName": cfg.App.Name,
			"metadata":    toJSON(metadata),
			"namespaceId": n.namespace,
		} {
			n.param[k] = v
		}
		if !n.healthCheck {
			n.param["ephemeral"] = "false"
			n.param["healthyCheckType"] = "NONE"
		}
		// 注册请求同样需要凭据：MSE 模式下由 AK/SK 生成签名，普通 Nacos 附加 accessToken。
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
		if n.healthCheck {
			// 健康检查开启时保持原有心跳线程逻辑。
			n.worker = &nacosHeartbeatWorker{
				wg:       &sync.WaitGroup{},
				quit:     make(chan struct{}),
				maxFails: 3,
			}
			n.worker.wg.Add(1)
			safego.Run(func() { n.worker.Start(n) })
		}
		logger.Info("Nacos注册服务成功:" + ip + ":" + strconv.Itoa(int(port)))
	}

}

func (n *NacosClient) GetServiceURL(servicename string, groupName ...string) (string, string) {
	if len(n.endpoints) > 1 {
		for _, endpoint := range n.endpoints {
			copyClient := *n
			copyClient.nsurl = endpoint
			copyClient.endpoints = nil
			if url, group := copyClient.GetServiceURL(servicename, groupName...); url != "" {
				return url, group
			}
		}
		return "", ""
	}
	var instance InstanceResp
	var err error
	query := map[string]string{
		"serviceName": servicename,
		"namespaceId": n.namespace,
	}
	addClusterQuery(query, n.ver, n.cluster)
	if len(groupName) > 0 {
		for _, g := range groupName {
			requestParams := cloneParams(query)
			requestParams["groupName"] = g
			n.authorize(requestParams)
			status, body, requestErr := n.doRequest(http.MethodGet, n.nsurl+"/list", requestParams)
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
		n.authorize(query)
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

func (n *NacosClient) GetServiceInstances(service string, groupName ...string) ([]registryModel.ServiceInstance, string) {
	group := n.group
	if len(groupName) > 0 && groupName[0] != "" {
		group = groupName[0]
	}
	params := map[string]string{"serviceName": service, "groupName": group, "namespaceId": n.namespace}
	addClusterQuery(params, n.ver, n.cluster)
	n.authorize(params)
	status, body, err := n.doRequest(http.MethodGet, n.nsurl+"/list", params)
	if err != nil || status != http.StatusOK {
		return nil, group
	}
	var result InstanceResp
	if err := decodeInstances(n.ver, body, &result); err != nil {
		return nil, group
	}
	out := make([]registryModel.ServiceInstance, 0, len(result.Hosts))
	for _, host := range result.Hosts {
		if !host.Healthy || !host.Enabled || host.Marked {
			continue
		}
		protocol := "http://"
		if host.Metadata["ssl"] == "true" {
			protocol = "https://"
		}
		weight := int(host.Weight)
		if weight <= 0 {
			weight = 1
		}
		out = append(out, registryModel.ServiceInstance{URL: fmt.Sprintf("%s%s:%d", protocol, host.IP, host.Port), Weight: weight, Metadata: host.Metadata})
	}
	return out, group
}

// SubscribeOffline provides a portable fallback for Nacos installations that
// do not expose a client-side instance event stream. It emits only on a
// healthy-to-empty transition, so cache consumers are not invalidated repeatedly.
func (n *NacosClient) SubscribeOffline(callback func(service, group string)) error {
	_, err := n.WatchService(config.Current().App.Name, "", func() { callback(config.Current().App.Name, "") })
	return err
}

func (n *NacosClient) WatchService(service, group string, callback func()) (func(), error) {
	if callback == nil || n.nsurl == "" {
		return nil, fmt.Errorf("nacos is not initialized")
	}
	stop := make(chan struct{})
	var stopOnce sync.Once
	safego.Run(func() {
		wasAvailable := true
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				url, _ := n.GetServiceURL(service, group)
				available := url != ""
				if wasAvailable && !available {
					callback()
				}
				wasAvailable = available
			}
		}
	})
	return func() { stopOnce.Do(func() { close(stop) }) }, nil
}

func (n *NacosClient) DeRegister() {
	if n.worker != nil {
		n.worker.quitOnce.Do(func() { close(n.worker.quit) })
		n.worker.wg.Wait()
	}
	if n.nsurl == "" || n.param == nil {
		return
	}
	params := cloneParams(n.param)
	n.authorize(params)
	status, _, err := n.doRequest(http.MethodDelete, n.nsurl, params)
	if err != nil {
		logger.Error("Nacos注销服务失败:" + err.Error())
	} else if status < http.StatusOK || status >= http.StatusMultipleChoices {
		logger.Error(fmt.Sprintf("Nacos注销服务失败: unexpected status %d", status))
	} else {
		logger.Info("Nacos注销服务成功")
	}
}

// reRegister 在心跳连续失败（注册中心抖动/会话失效）时重新发起注册，
// 保证实例不脱管。
func (n *NacosClient) reRegister() bool {
	if n.nsurl == "" || n.param == nil {
		return false
	}
	params := cloneParams(n.param)
	n.authorize(params)
	status, body, err := n.doRequest(http.MethodPost, n.nsurl, params)
	if err != nil {
		logger.Error("Nacos重新注册失败: " + err.Error())
		return false
	}
	if status != http.StatusOK {
		logger.Error("Nacos重新注册失败: " + string(body))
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

// resolveEndpoint resolves a hostname once during client initialization. The
// returned host is retained for the HTTP Host header while the URL uses the
// resolved address, so subsequent requests do not perform DNS lookups.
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
	token := n.accessToken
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
	params := map[string]string{
		"serviceName": n.param["serviceName"], "groupName": n.param["groupName"],
		"namespaceId": n.param["namespaceId"],
		"beat": toJSON(map[string]any{
			"ip": n.param["ip"], "port": n.param["port"], "serviceName": n.param["serviceName"],
			"cluster": n.param["clusterName"], "weight": 1, "metadata": stdjson.RawMessage(n.param["metadata"]),
		}),
	}
	n.authorize(params)
	return params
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
		logger.Error("Nacos登录失败")
		return ""
	}
	var result struct {
		AccessToken string `json:"accessToken"`
	}
	if err := stdjson.Unmarshal(body, &result); err != nil {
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
