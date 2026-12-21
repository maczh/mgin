package polaris

import (
	"crypto/md5"
	"fmt"
	jsoniter "github.com/json-iterator/go"
	"github.com/knadh/koanf"
	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/providers/rawbytes"
	"github.com/levigross/grequests"
	"github.com/maczh/mgin/cache"
	"github.com/maczh/mgin/config"
	"github.com/maczh/mgin/internal/safego"
	"github.com/maczh/mgin/push"
	registryModel "github.com/maczh/mgin/registry/model"
	"github.com/sadlil/gologger"
	"io"
	"math/rand"
	"net"
	"strings"
	"sync"
	"time"
)

type PolarisClient struct {
	apiBaseUrl  string
	apiBaseUrls []string
	namespace   string
	token       string
	weight      int
	lan         bool
	lanNetwork  string
	conf        *koanf.Koanf
	confUrl     string
	confData    []byte
	instanceId  string
}

var logger = gologger.GetLogger()

func (c *PolarisClient) Register(registryConfigData []byte) {
	cfg := config.Current()
	if registryConfigData == nil || len(registryConfigData) == 0 {
		logger.Error("Polaris 配置错误，无法获取配置地址")
		push.SmartErrorPush("Polaris配置错误，无法获取配置地址")
		return
	}
	c.confData = registryConfigData
	if c.conf == nil {
		c.conf = koanf.New(".")
		err := c.conf.Load(rawbytes.Provider(c.confData), yaml.Parser())
		if err != nil {
			logger.Error("Polaris 注册中心配置文件解析错误:" + err.Error())
			push.SmartErrorPush("Polaris注册中心配置文件解析错误: " + err.Error())
			c.conf = nil
			return
		}
		c.token = c.conf.String("go.polaris.token")
		c.lan = c.conf.Bool("go.polaris.lan")
		c.lanNetwork = c.conf.String("go.polaris.lanNet")
		ipstr := c.conf.String("go.polaris.server")
		portstr := c.conf.String("go.polaris.port")
		ips, ports := strings.Split(ipstr, ","), strings.Split(portstr, ",")
		for i, ip := range ips {
			if i < len(ports) && strings.TrimSpace(ip) != "" {
				c.apiBaseUrls = append(c.apiBaseUrls, fmt.Sprintf("http://%s:%s", strings.TrimSpace(ip), strings.TrimSpace(ports[i])))
			}
		}
		if len(c.apiBaseUrls) > 0 {
			c.apiBaseUrl = c.apiBaseUrls[0]
		} else {
			c.apiBaseUrl = fmt.Sprintf("http://%s:%s", ipstr, portstr)
		}
		c.namespace = c.conf.String("go.polaris.namespace")
		if c.namespace == "" {
			c.namespace = "default"
		}
		localip, err := localIPv4s(c.lan, c.lanNetwork)
		if err != nil || len(localip) == 0 {
			logger.Error("Polaris 注册中心获取本机IP失败")
			return
		}
		ip := localip[0]
		if cfg.App.IpAddr != "" {
			ip = cfg.App.IpAddr
		}
		//创建服务
		serviceUrl := fmt.Sprintf("%s/naming/v1/services", c.apiBaseUrl)
		createSerfviceReq := []ServiceCreateRequest{
			{
				Name:      cfg.App.Name,
				Namespace: c.namespace,
			},
		}
		resp, err := grequests.Post(serviceUrl, grequests.FromRequestOptions(&grequests.RequestOptions{
			Headers: map[string]string{
				"X-Polaris-Token": c.token,
			},
			JSON: createSerfviceReq,
		}))
		if err != nil {
			logger.Error("Polaris 服务创建失败:" + err.Error())
			return
		}
		var res ServiceCreateResponse
		if err = resp.JSON(&res); err != nil {
			logger.Error("Polaris 服务创建失败:" + err.Error())
			return
		}
		if res.Code != SUCCESS && res.Code != EXISTS {
			logger.Error("Polaris 服务创建失败:" + res.Info)
			return
		}
		//注册服务实例
		instanceUrl := fmt.Sprintf("%s/naming/v1/instances", c.apiBaseUrl)
		registerReq := []InstanceRegisterRequest{
			{
				Service:   cfg.App.Name,
				Namespace: c.namespace,
				Host:      ip,
				Port:      cfg.App.Port,
				Weight:    &c.weight,
				Metadata: map[string]string{
					"ssl": "false",
				},
			},
		}
		registerReq[0].SetHealthy(true)
		registerReq[0].SetProtocol("http")
		if cfg.App.PortSSL != 0 {
			registerReq[0].Port = cfg.App.PortSSL
			registerReq[0].Metadata["ssl"] = "true"
		}
		logger.Debug("注册实例请求参数: " + toJSON(registerReq))
		resp, err = grequests.Post(instanceUrl, grequests.FromRequestOptions(&grequests.RequestOptions{
			Headers: map[string]string{
				"X-Polaris-Token": c.token,
			},
			JSON: registerReq,
		}))
		if err != nil {
			logger.Error("Polaris 服务实例注册失败:" + err.Error())
			return
		}
		var res1 InstanceRegisterResponse
		if err = resp.JSON(&res1); err != nil {
			logger.Error("Polaris 服务实例注册失败:" + err.Error())
			return
		}
		if res1.Code != SUCCESS && res1.Code != EXISTS {
			logger.Error("Polaris 服务实例注册失败:" + toJSON(res1))
			return
		}
		if len(res1.Responses) == 0 {
			logger.Error("Polaris 服务实例注册响应为空")
			return
		}
		serviceId := res1.Responses[0].Instance.Id
		c.instanceId = serviceId
		cache.OnGetCache("polaris").Set("serviceId", serviceId, 0)
		logger.Info(fmt.Sprintf("%s服务注册成功", cfg.App.Name))
	}
}

func (c *PolarisClient) GetServiceURL(servicename string, namespaces ...string) (string, string) {
	if len(c.apiBaseUrls) > 1 {
		for _, endpoint := range c.apiBaseUrls {
			copyClient := *c
			copyClient.apiBaseUrl = endpoint
			copyClient.apiBaseUrls = nil
			if url, namespace := copyClient.GetServiceURL(servicename, namespaces...); url != "" {
				return url, namespace
			}
		}
		return "", ""
	}
	if len(namespaces) == 0 {
		namespaces = append(namespaces, c.namespace)
	}
	if namespaces[0] == "" {
		namespaces[0] = c.namespace
	}
	currentNameSpace := namespaces[0]
	logger.Debug(fmt.Sprintf("namespaces=%s, polarisClient=%s", toJSON(namespaces), toJSON(c)))
	for _, namespace := range namespaces {
		query := map[string]string{
			"service":   servicename,
			"namespace": namespace,
		}
		resp, err := grequests.Get(fmt.Sprintf("%s/naming/v1/instances", c.apiBaseUrl), grequests.FromRequestOptions(&grequests.RequestOptions{
			Headers: map[string]string{
				"X-Polaris-Token": c.token,
			},
			Params: query,
		}))
		if err != nil {
			logger.Error("Polaris 查询服务实例失败:" + err.Error())
			continue
		}
		var res QueryInstanceResponse
		err = resp.JSON(&res)
		if err != nil {
			logger.Error("Polaris 查询服务实例失败:" + err.Error())
			continue
		}
		if res.Code != SUCCESS {
			logger.Error("Polaris 查询服务实例失败:" + res.Info)
			continue
		}
		if len(res.Instances) == 0 {
			continue
		}
		logger.Debug("查询服务结果: " + toJSON(res.Instances))
		currentNameSpace = namespace
		r := rand.New(rand.NewSource(time.Now().UnixNano()))
		ins := res.Instances[r.Intn(len(res.Instances))]
		protocol := "http"
		if ins.Metadata["ssl"] == "true" {
			protocol = "https"
		}
		return fmt.Sprintf("%s://%s:%d", protocol, ins.Host, ins.Port), currentNameSpace
	}
	return "", currentNameSpace
}

func (c *PolarisClient) GetServiceInstances(service string, namespaces ...string) ([]registryModel.ServiceInstance, string) {
	namespace := c.namespace
	if len(namespaces) > 0 && namespaces[0] != "" {
		namespace = namespaces[0]
	}
	resp, err := grequests.Get(fmt.Sprintf("%s/naming/v1/instances", c.apiBaseUrl), grequests.FromRequestOptions(&grequests.RequestOptions{Headers: map[string]string{"X-Polaris-Token": c.token}, Params: map[string]string{"service": service, "namespace": namespace}}))
	if err != nil {
		return nil, namespace
	}
	var result QueryInstanceResponse
	if err := resp.JSON(&result); err != nil || result.Code != SUCCESS {
		return nil, namespace
	}
	out := make([]registryModel.ServiceInstance, 0, len(result.Instances))
	for _, in := range result.Instances {
		if !in.Healthy || in.Isolate {
			continue
		}
		proto := in.Protocol
		if proto == "" {
			proto = "http"
		}
		w := in.Weight
		if w <= 0 {
			w = 1
		}
		out = append(out, registryModel.ServiceInstance{URL: fmt.Sprintf("%s://%s:%d", proto, in.Host, in.Port), Weight: w, Metadata: in.Metadata})
	}
	return out, namespace
}

// SubscribeOffline polls Polaris health because the HTTP naming API does not
// provide a portable client watch stream. Notifications are edge-triggered.
func (c *PolarisClient) SubscribeOffline(callback func(service, group string)) error {
	_, err := c.WatchService(config.Current().App.Name, "", func() { callback(config.Current().App.Name, "") })
	return err
}

func (c *PolarisClient) WatchService(service, namespace string, callback func()) (func(), error) {
	if callback == nil || c.apiBaseUrl == "" {
		return nil, fmt.Errorf("polaris is not initialized")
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
				url, _ := c.GetServiceURL(service, namespace)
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

func (c *PolarisClient) DeRegister() {
	query := DeregisterInstanceRequest{}
	if c.instanceId != "" {
		query.ID = c.instanceId
	} else {
		serviceId, exists := cache.OnGetCache("polaris").Get("serviceId")
		if exists {
			if sid, ok := serviceId.(string); ok {
				query.ID = sid
			}
		} else {

			localip, err := localIPv4s(c.lan, c.lanNetwork)
			if err != nil || len(localip) == 0 {
				logger.Error("Polaris 注册中心获取本机IP失败")
				return
			}
			ip := localip[0]
			if config.Current().App.IpAddr != "" {
				ip = config.Current().App.IpAddr
			}
			query.Service = config.Current().App.Name
			query.Namespace = c.namespace
			query.Host = ip
			port := int64(config.Current().App.Port)
			if port == 0 || config.Current().App.PortSSL != 0 {
				port = int64(config.Current().App.PortSSL)
			}
			query.Port = port
		}
	}
	_, err := grequests.Post(fmt.Sprintf("%s/naming/v1/instances/delete", c.apiBaseUrl), grequests.FromRequestOptions(&grequests.RequestOptions{
		Headers: map[string]string{
			"X-Polaris-Token": c.token,
		},
		JSON: []DeregisterInstanceRequest{query},
	}))
	if err != nil {
		logger.Error("Polaris 服务实例注销失败:" + err.Error())
		return
	}
	cache.OnGetCache("polaris").Delete("serviceId")
	//查询服务是否存在其他实例
	resp, err := grequests.Get(fmt.Sprintf("%s/naming/v1/instances", c.apiBaseUrl), grequests.FromRequestOptions(&grequests.RequestOptions{
		Headers: map[string]string{
			"X-Polaris-Token": c.token,
		},
		Params: map[string]string{
			"service":   config.Current().App.Name,
			"namespace": c.namespace,
		},
	}))
	if err != nil {
		logger.Error("Polaris 查询服务实例失败:" + err.Error())
		return
	}
	var res QueryInstanceResponse
	if err = resp.JSON(&res); err != nil {
		logger.Error("Polaris 查询服务实例失败:" + err.Error())
		return
	}
	if res.Code != SUCCESS {
		logger.Error("Polaris 查询服务实例失败:" + res.Info)
		return
	}
	if len(res.Instances) > 0 {
		//存在其他实例,不注销服务
		return
	}
	//注销服务
	resp, err = grequests.Post(fmt.Sprintf("%s/naming/v1/services/delete", c.apiBaseUrl), grequests.FromRequestOptions(&grequests.RequestOptions{
		Headers: map[string]string{
			"X-Polaris-Token": c.token,
		},
		JSON: []map[string]string{
			{
				"name":      config.Current().App.Name,
				"namespace": c.namespace,
			},
		},
	}))
	if err != nil {
		logger.Error("Polaris 服务注销失败:" + err.Error())
		return
	}
	var res1 DeleteServiceResponse
	err = resp.JSON(&res1)
	if res1.Code != SUCCESS {
		logger.Error("Polaris 服务注销失败:" + res1.Info)
		return
	}
}

// localIPv4s 函数用于获取本地 IPv4 地址
// lan 表示是否使用局域网地址
// lanNetwork 是局域网网络前缀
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

var json = jsoniter.ConfigCompatibleWithStandardLibrary

// toJSON 函数用于将对象转换为 JSON 字符串
func toJSON(o any) string {
	j, err := json.Marshal(o)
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

// getInstanceId 函数用于生成服务实例 ID
func getInstanceId(ip string, port uint64) string {
	h := md5.New()
	_, _ = io.WriteString(h, fmt.Sprintf("http://%s:%d", ip, port))
	md := fmt.Sprintf("%x", h.Sum(nil))[:4]
	return md
}
