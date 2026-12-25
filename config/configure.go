package config

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/knadh/koanf"
	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/providers/file"
	"github.com/levigross/grequests"
	"github.com/sadlil/gologger"
	clientv3 "go.etcd.io/etcd/client/v3"
)

type config struct {
	mu        sync.RWMutex
	Cnf       *koanf.Koanf
	WorkDir   string    `json:"-" bson:"-"`
	App       app       `json:"app" bson:"app"`
	Config    appConfig `json:"config" bson:"config"`
	Log       appLog    `json:"log" bson:"log"`
	Logger    appLogger `json:"logger" bson:"logger"`
	Discovery discovery `json:"discovery" bson:"discovery"`
	Jwt       jwtConfig `json:"jwt" bson:"jwt"`
	Sys       sys       `json:"sys" bson:"sys"`
	Casbin    casbin    `json:"casbin" bson:"casbin"`
}

type app struct {
	Name    string `json:"name" bson:"name"`
	Project string `json:"project" bson:"project"`
	Port    int    `json:"port" bson:"port"`
	PortSSL int    `json:"portSSL" bson:"portSSL"`
	Cert    string `json:"cert" bson:"cert"`
	Key     string `json:"key" bson:"key"`
	Debug   bool   `json:"debug" bson:"debug"`
	IpAddr  string `json:"ipAddr" bson:"ipAddr"`
}

type appConfig struct {
	Server      string `json:"server" bson:"server"`
	Type        string `json:"type" bson:"type"`
	Token       string `json:"token" bson:"token"` //polaris使用的token
	APIVersion  string `json:"apiVersion" bson:"apiVersion"`
	Username    string `json:"username" bson:"username"`
	Password    string `json:"password" bson:"password"`
	AccessToken string `json:"accessToken" bson:"accessToken"`
	Namespace   string `json:"namespace" bson:"namespace"`
	ReloadToken string `json:"reloadToken" bson:"reloadToken"`
	Path        string `json:"path" bson:"path"`
	Env         string `json:"env" bson:"env"`
	Used        string `json:"used" bson:"used"`
	Prefix      struct {
		Mysql         string `json:"mysql" bson:"mysql"`
		Postgres      string `json:"postgres" bson:"postgres"`
		Mongodb       string `json:"mongodb" bson:"mongodb"`
		Redis         string `json:"redis" bson:"redis"`
		Clickhouse    string `json:"clickhouse" bson:"clickhouse"`
		Nacos         string `json:"nacos" bson:"nacos"`
		Elasticsearch string `json:"elasticsearch" bson:"elasticsearch"`
		Kafka         string `json:"kafka" bson:"kafka"`
		Sqlite        string `json:"sqlite" bson:"sqlite"`
		Etcd          string `json:"etcd" bson:"etcd"`
		Consul        string `json:"consul" bson:"consul"`
	} `json:"prefix" bson:"prefix"`
}

type jwtConfig struct {
	Secret string `json:"secret" bson:"secret"`
}

// LogOutput configures one application log destination. External targets name a registered RecordHandler.
type LogOutput struct {
	Target  string   `json:"target"`
	Format  string   `json:"format"`
	Fields  []string `json:"fields"`
	LogText string   `json:"logtext"`
	File    string   `json:"file"`
}

type appLogger struct {
	Outputs []LogOutput `json:"outputs" bson:"outputs"`

	Level string `json:"level" bson:"level"`
	Out   string `json:"out" bson:"out"`
	File  string `json:"file" bson:"file"`
}

// VictoriaLogsConfig configures the built-in HTTPS collector.
type VictoriaLogsConfig struct {
	BatchSize          int    `json:"batch_size" koanf:"batch_size"`
	URL                string `json:"url"`
	APIToken           string `json:"api_token" koanf:"api_token"`
	HTTPUser           string `json:"http_user" koanf:"http_user"`
	HTTPPass           string `json:"http_pass" koanf:"http_pass"`
	APICert            string `json:"api_crt" koanf:"api_crt"`
	InsecureSkipVerify bool   `json:"insecure_skip_verify" koanf:"insecure_skip_verify"`
	Request            bool   `json:"request"`
	Client             bool   `json:"client"`
	Timeout            int    `json:"timeout"`
}

type appLog struct {
	Wecom struct {
		Enabled   bool   `json:"enabled"`
		Webhook   string `json:"webhook"`
		PerMinute int    `json:"perMinute"`
	} `json:"wecom"`
	VictoriaLogs VictoriaLogsConfig `json:"victorialogs"`

	RequestTableName string `json:"request" bson:"request"`
	CallTableName    string `json:"call" bson:"call"`
	LogDb            string `json:"logDb" bson:"logDb"`
	DbName           string `json:"dbName" bson:"dbName"`
	Get              string `json:"get" bson:"get"`
	Req              string `json:"req" bson:"req"`
	Api              string `json:"api" bson:"api"` //api日志表名
	Kafka            struct {
		Use   bool   `json:"use" bson:"use"`
		Topic string `json:"topic" bson:"topic"`
	} `json:"kafka" bson:"kafka"`
	// Sink 接口日志异步总线的运行参数，作用于每一个日志 handler。
	Sink struct {
		Queue    int `json:"queue" bson:"queue"`       // 每个 handler 的队列长度，默认/最大 1024
		Workers  int `json:"workers" bson:"workers"`   // 每个 handler 的消费协程数，默认 1
		Shutdown int `json:"shutdown" bson:"shutdown"` // 进程退出时等待队列排空的毫秒数，默认 3000
	} `json:"sink" bson:"sink"`
}

type discovery struct {
	Registry          string           `json:"registry" bson:"registry"`
	Registries        []RegistryConfig `json:"registries" bson:"registries"`
	DefaultRegistry   string           `json:"defaultRegistry" bson:"defaultRegistry"`
	CallType          string           `json:"callType" bson:"callType"`
	CacheTTL          time.Duration    `json:"cacheTTL" bson:"cacheTTL"`
	CacheRefresh      time.Duration    `json:"cacheRefresh" bson:"cacheRefresh"`
	CircuitFailures   int              `json:"circuitFailures" bson:"circuitFailures"`
	CircuitOpenWindow time.Duration    `json:"circuitOpenWindow" bson:"circuitOpenWindow"`
}

// RegistryConfig describes one named registry instance. Prefix identifies the
// component configuration (for example nacos-public-test.yml).
type RegistryConfig struct {
	Name        string `json:"name" bson:"name"`
	Type        string `json:"type" bson:"type"`
	Prefix      string `json:"prefix" bson:"prefix"`
	Namespace   string `json:"namespace" bson:"namespace"`
	Group       string `json:"group" bson:"group"`
	ClusterName string `json:"clusterName" bson:"clusterName"`
}

type sys struct {
	Enabled bool   `json:"enabled" bson:"enabled"` //是否启用系统内置基础功能(sys模块)
	Initdb  bool   `json:"initdb" bson:"initdb"`   //是否初始化基础数据(sys模块)
	BaseUri string `json:"baseUri" bson:"baseUri"` //基础API路径
	Swagger struct {
		Enabled bool   `json:"enabled" bson:"enabled"` //是否启用swagger
		Uri     string `json:"uri" bson:"uri"`         //swagger路径
	}
	Casbin bool `json:"casbin" bson:"casbin"` //是否在sys模块中启用casbin
}

type casbin struct {
	Enabled   bool   `json:"enabled" bson:"enabled"`       //是否启用casbin
	ModelFile string `json:"model_file" bson:"model_file"` //casbin模型文件路径
}

var Config = &config{}

// Snapshot is an immutable point-in-time copy of the published configuration.
// It excludes the mutex so it can be returned and read without copying a lock.
// Nested field types stay unexported on purpose: callers only need to read
// their exported fields, and must not be able to mutate a published snapshot.
type Snapshot struct {
	Cnf       *koanf.Koanf
	WorkDir   string
	App       app
	Config    appConfig
	Log       appLog
	Logger    appLogger
	Discovery discovery
	Jwt       jwtConfig
	Sys       sys
	Casbin    casbin
}

func (c *config) snapshot() Snapshot {
	var s Snapshot
	if c == nil {
		return s
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	s.Cnf = c.Cnf
	s.WorkDir = c.WorkDir
	s.App = c.App
	s.Config = c.Config
	s.Log = c.Log
	s.Logger = c.Logger
	s.Discovery = c.Discovery
	s.Jwt = c.Jwt
	s.Sys = c.Sys
	s.Casbin = c.Casbin
	return s
}

// Current returns a snapshot that is safe to read while a reload publishes a
// new configuration. Production code must use this instead of reading the
// exported fields of Config directly.
func Current() Snapshot {
	return Config.snapshot()
}

var logger = gologger.GetLogger()

const config_file = "./application.yml"
const configRequestTimeout = 10 * time.Second

func (c *config) Init(cf string) {
	if c == nil {
		return
	}
	target := c
	if cf == "" {
		cf = config_file
	}
	logger.Debug("读取配置文件:" + cf)
	candidate := &config{WorkDir: filepath.Dir(cf), Cnf: koanf.New(".")}
	f := file.Provider(cf)
	err := candidate.Cnf.Load(f, yaml.Parser())
	if err != nil {
		logger.Error("读取配置文件错误:" + err.Error())
		return
	}
	// Init may be called more than once in tests or during controlled reloads.
	// Build all typed fields on the private candidate so failed loads leave the
	// previously published configuration untouched.
	c = candidate
	c.App.Name = c.Cnf.String("go.application.name")
	c.App.Project = c.Cnf.String("go.application.project")
	if c.App.Project == "" {
		c.App.Project = "DEFAULT"
	}
	c.App.Port = c.Cnf.Int("go.application.port")
	c.App.PortSSL = c.Cnf.Int("go.application.port_ssl")
	c.App.Cert = c.Cnf.String("go.application.cert")
	c.App.Key = c.Cnf.String("go.application.key")
	c.App.Debug = c.Cnf.Bool("go.application.debug")
	c.App.IpAddr = c.Cnf.String("go.application.ip")
	c.Config.Server = c.Cnf.String("go.config.server")
	c.Config.Type = c.Cnf.String("go.config.server_type")
	c.Config.Token = c.Cnf.String("go.config.token")
	c.Config.APIVersion = normalizeNacosVersion(c.Cnf.String("go.config.apiversion"))
	c.Config.Username = c.Cnf.String("go.config.username")
	c.Config.Password = c.Cnf.String("go.config.password")
	c.Config.AccessToken = c.Cnf.String("go.config.accessToken")
	c.Config.Namespace = c.Cnf.String("go.config.namespace")
	c.Config.ReloadToken = strings.TrimSpace(c.Cnf.String("go.config.reload.token"))
	c.Config.Path = c.Cnf.String("go.config.path")
	c.Config.Env = c.Cnf.String("go.config.env")
	c.Config.Used = c.Cnf.String("go.config.used")
	c.Config.Prefix.Mysql = c.Cnf.String("go.config.prefix.mysql")
	c.Config.Prefix.Clickhouse = c.Cnf.String("go.config.prefix.clickhouse")
	c.Config.Prefix.Mongodb = c.Cnf.String("go.config.prefix.mongodb")
	c.Config.Prefix.Redis = c.Cnf.String("go.config.prefix.redis")
	c.Config.Prefix.Elasticsearch = c.Cnf.String("go.config.prefix.elasticsearch")
	c.Config.Prefix.Kafka = c.Cnf.String("go.config.prefix.kafka")
	c.Config.Prefix.Sqlite = c.Cnf.String("go.config.prefix.sqlite")
	c.Config.Prefix.Nacos = c.Cnf.String("go.config.prefix.nacos")
	c.Config.Prefix.Etcd = c.Cnf.String("go.config.prefix.etcd")
	c.Config.Prefix.Consul = c.Cnf.String("go.config.prefix.consul")
	c.Log.LogDb = c.Cnf.String("go.log.db")
	c.Log.Wecom.PerMinute = c.Cnf.Int("go.log.wecom.perMinute")
	if c.Log.Wecom.PerMinute == 0 {
		c.Log.Wecom.PerMinute = 20
	}
	c.Log.Wecom.Enabled = c.Cnf.Bool("go.log.wecom.enabled")
	c.Log.Wecom.Webhook = c.Cnf.String("go.log.wecom.webhook")
	c.Log.RequestTableName = c.Cnf.String("go.log.req")
	c.Log.CallTableName = c.Cnf.String("go.log.call")
	c.Log.DbName = c.Cnf.String("go.log.dbName")
	c.Log.Get = c.Cnf.String("go.log.get")
	c.Log.Req = c.Cnf.String("go.log.req")
	c.Log.Api = c.Cnf.String("go.log.api")
	c.Cnf.Unmarshal("go.log.kafka", &c.Log.Kafka)
	if c.Log.Kafka.Topic == "" {
		c.Log.Kafka.Topic = c.App.Name
	}
	c.Log.VictoriaLogs = VictoriaLogsConfig{}
	c.Cnf.Unmarshal("go.log.victorialogs", &c.Log.VictoriaLogs)
	c.Cnf.Unmarshal("go.log.sink", &c.Log.Sink)
	if c.Log.Sink.Queue <= 0 || c.Log.Sink.Queue > 100 {
		c.Log.Sink.Queue = 100
	}
	if c.Log.Sink.Workers != 1 {
		c.Log.Sink.Workers = 1
	}
	if c.Log.Sink.Shutdown <= 0 {
		c.Log.Sink.Shutdown = 3000
	}
	c.Logger.Outputs = nil
	if err := c.Cnf.Unmarshal("go.logger.outputs", &c.Logger.Outputs); err != nil {
		logger.Error("日志输出配置解析错误: " + err.Error())
		c.Logger.Outputs = nil
	}
	c.Logger.Level = c.Cnf.String("go.logger.level")
	c.Logger.Out = c.Cnf.String("go.logger.out")
	c.Logger.File = c.Cnf.String("go.logger.file")
	c.Discovery.Registry = c.Cnf.String("go.discovery.registry")
	c.Discovery.Registries = nil
	if err := c.Cnf.Unmarshal("go.discovery.registries", &c.Discovery.Registries); err != nil {
		logger.Error("注册中心列表配置解析错误: " + err.Error())
		c.Discovery.Registries = nil
	}
	c.Discovery.DefaultRegistry = strings.TrimSpace(c.Cnf.String("go.discovery.defaultRegistry"))
	c.Discovery.CallType = c.Cnf.String("go.discovery.callType")
	if c.Discovery.CallType == "" {
		c.Discovery.CallType = "x-form"
	}
	c.Discovery.CacheTTL = time.Duration(c.Cnf.Int("go.discovery.cacheTTL")) * time.Second
	if c.Discovery.CacheTTL <= 0 {
		c.Discovery.CacheTTL = 60 * time.Second
	}
	c.Discovery.CacheRefresh = time.Duration(c.Cnf.Int("go.discovery.cacheRefresh")) * time.Second
	if c.Discovery.CacheRefresh <= 0 {
		c.Discovery.CacheRefresh = 60 * time.Second
	}
	c.Discovery.CircuitFailures = c.Cnf.Int("go.discovery.circuitFailures")
	c.Discovery.CircuitOpenWindow = 30 * time.Second
	if raw := c.Cnf.String("go.discovery.circuitOpenWindow"); raw != "" {
		if parsed, err := time.ParseDuration(raw); err == nil && parsed > 0 {
			c.Discovery.CircuitOpenWindow = parsed
		}
	} else if seconds := c.Cnf.Int("go.discovery.circuitOpenWindow"); seconds > 0 {
		c.Discovery.CircuitOpenWindow = time.Duration(seconds) * time.Second
	}
	c.Jwt.Secret = c.Cnf.String("go.jwt.secret")
	c.Sys.Enabled = c.Cnf.Bool("go.sys.enabled")
	c.Sys.Initdb = c.Cnf.Bool("go.sys.initdb")
	c.Sys.BaseUri = c.Cnf.String("go.sys.baseUri")
	c.Sys.Swagger.Enabled = c.Cnf.Bool("go.sys.swagger.enabled")
	c.Sys.Swagger.Uri = c.Cnf.String("go.sys.swagger.uri")
	if c.Sys.BaseUri == "" {
		c.Sys.BaseUri = "/api/v1"
	}
	if c.Sys.Swagger.Uri == "" {
		c.Sys.Swagger.Uri = "/swagger/sys"
	}
	c.Casbin.Enabled = c.Cnf.Bool("go.casbin.enabled")
	c.Casbin.ModelFile = c.Cnf.String("go.casbin.model_file")
	if !(strings.Contains(c.Casbin.ModelFile, "/") || strings.Contains(c.Casbin.ModelFile, "\\")) {
		c.Casbin.ModelFile = filepath.Join(c.WorkDir, c.Casbin.ModelFile)
	}
	c.Sys.Casbin = c.Cnf.Bool("go.sys.casbin")

	// Publish only after the candidate is fully populated. Readers using the
	// config accessors synchronize on this mutex; direct public-field reads are
	// retained for compatibility and must not race with Init.
	target.mu.Lock()
	defer target.mu.Unlock()
	target.Cnf = candidate.Cnf
	target.WorkDir = candidate.WorkDir
	target.App = candidate.App
	target.Config = candidate.Config
	target.Log = candidate.Log
	target.Logger = candidate.Logger
	target.Discovery = candidate.Discovery
	target.Jwt = candidate.Jwt
	target.Sys = candidate.Sys
	target.Casbin = candidate.Casbin
}

func (c *config) GetConfigString(name string) string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.Cnf == nil {
		return ""
	}
	if c.Cnf.Exists(name) {
		return c.Cnf.String(name)
	} else {
		return ""
	}
}

func (c *config) GetConfigStringArray(name string) []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.Cnf == nil {
		return nil
	}
	if c.Cnf.Exists(name) {
		return c.Cnf.Strings(name)
	} else {
		return nil
	}
}

func (c *config) GetConfigInt(name string) int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.Cnf == nil {
		return 0
	}
	if c.Cnf.Exists(name) {
		return c.Cnf.Int(name)
	} else {
		return 0
	}
}

func (c *config) GetConfigBool(name string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.Cnf == nil {
		return false
	}
	if c.Cnf.Exists(name) {
		return c.Cnf.Bool(name)
	} else {
		return false
	}
}

// GetConfigDuration returns a duration config value. Values may be expressed
// as Go duration strings (for example "500ms") or as seconds for numeric YAML.
func (c *config) GetConfigDuration(name string, fallback time.Duration) time.Duration {
	if c == nil || c.Cnf == nil || !c.Cnf.Exists(name) {
		return fallback
	}
	if value := c.Cnf.String(name); value != "" {
		if d, err := time.ParseDuration(value); err == nil && d > 0 {
			return d
		}
	}
	if seconds := c.Cnf.Int(name); seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	return fallback
}

func (c *config) Exists(name string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.Cnf == nil {
		return false
	}
	return c.Cnf.Exists(name)
}

// GetConfigString/Exists read from the snapshot's own koanf instance so a
// multi-key operation can use one coherent view of the configuration.
func (s Snapshot) GetConfigString(name string) string {
	if s.Cnf == nil || !s.Cnf.Exists(name) {
		return ""
	}
	return s.Cnf.String(name)
}

func (s Snapshot) Exists(name string) bool {
	return s.Cnf != nil && s.Cnf.Exists(name)
}

func (c *config) GetConfigUrl(prefix string) string { return c.snapshot().GetConfigUrl(prefix) }

func (s Snapshot) GetConfigUrl(prefix string) string {
	configUrl := s.Config.Server
	switch s.Config.Type {
	case "nacos":
		base := strings.TrimRight(configUrl, "/")
		dataID := url.QueryEscape(prefix + "-" + s.Config.Env + ".yml")
		group := url.QueryEscape(s.App.Project)
		namespace := url.QueryEscape(s.Config.Namespace)
		switch normalizeNacosVersion(s.Config.APIVersion) {
		case "v2":
			configUrl = fmt.Sprintf("%s/nacos/v2/cs/config?group=%s&dataId=%s&namespaceId=%s", base, group, dataID, namespace)
		case "v3":
			configUrl = fmt.Sprintf("%s/nacos/v3/client/cs/config?groupName=%s&dataId=%s&namespaceId=%s", base, group, dataID, namespace)
		default:
			configUrl = fmt.Sprintf("%s/nacos/v1/cs/configs?group=%s&dataId=%s&tenant=%s", base, group, dataID, namespace)
		}
	case "polaris":
		if strings.Contains(prefix, "@") {
			strs := strings.SplitN(prefix, "@v", 2)
			if len(strs) != 2 || strs[0] == "" || strs[1] == "" {
				logger.Error("非法 Polaris 配置版本前缀: " + prefix)
				return ""
			}
			prefix = strs[0]
			version := strs[1]
			configUrl = configUrl + "/config/v1/configfiles/release?namespace=default&group=" + s.App.Project + "&name=" + prefix + "-" + s.Config.Env + ".yml&release_name=" + version
			break
		} else {
			configUrl = configUrl + "/config/v1/configfiles/release?namespace=default&group=" + s.App.Project + "&name=" + prefix + "-" + s.Config.Env + ".yml"
		}
	case "consul":
		configUrl = fmt.Sprintf("%s/v1/kv/%s/%s-%s.yml?dc=dc1&raw=true", configUrl, s.App.Project, prefix, s.Config.Env)
	case "springconfig":
		configUrl = fmt.Sprintf("%s/%s/%s-%s.yml", configUrl, s.App.Project, prefix, s.Config.Env)
	case "file":
		if s.WorkDir != "" {
			configUrl = s.WorkDir + "/" + prefix + "-" + s.Config.Env + ".yml"
			break
		}
		path, _ := filepath.Abs(filepath.Dir(os.Args[0]))
		if s.Config.Path != "" {
			path = strings.TrimSuffix(s.Config.Path, "/")
		}
		configUrl = path + "/" + prefix + "-" + s.Config.Env + ".yml"
	default:
		configUrl = configUrl + prefix + "-" + s.Config.Env + ".yml"
	}
	logger.Debug("配置文件地址: " + configUrl)
	return configUrl
}

func (c *config) GetConfigData(prefix string) []byte { return c.snapshot().GetConfigData(prefix) }

func (s Snapshot) GetConfigData(prefix string) []byte {
	switch s.Config.Type {
	case "nacos":
		return s.getNacosConfigData(prefix)
	case "etcd":
		cli, err := clientv3.New(clientv3.Config{Endpoints: []string{s.Config.Server}, DialTimeout: 5 * time.Second})
		if err != nil {
			return nil
		}
		defer cli.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		resp, err := cli.Get(ctx, fmt.Sprintf("/config/%s/%s-%s.yml", s.App.Project, prefix, s.Config.Env))
		if err != nil {
			return nil
		}
		if len(resp.Kvs) == 0 {
			logger.Error("无法获取配置文件: " + prefix + "-" + s.Config.Env + ".yml (etcd 中不存在该配置键)")
			return nil
		}
		return resp.Kvs[0].Value
	case "polaris":
		ctx, cancel := context.WithTimeout(context.Background(), configRequestTimeout)
		defer cancel()
		resp, err := grequests.Get(s.GetConfigUrl(prefix), grequests.FromRequestOptions(&grequests.RequestOptions{
			Context: ctx,
			Headers: map[string]string{
				"X-Polaris-Token": s.Config.Token,
			},
		}))
		if err != nil {
			logger.Error("Polaris 配置请求失败: " + err.Error())
			return nil
		}
		if !resp.Ok {
			logger.Error(fmt.Sprintf("Polaris 配置请求返回 HTTP %d", resp.StatusCode))
			return nil
		}
		res := polaris_config_resp{}
		err = resp.JSON(&res)
		if err != nil {
			logger.Error("Polaris 配置响应解析失败: " + err.Error())
			return nil
		}
		if res.Code != 200000 {
			logger.Error("Polaris 配置中心返回错误: " + res.Info)
			return nil
		}
		return []byte(res.ConfigFileRelease.Content)
	case "file":
		data, err := os.ReadFile(s.GetConfigUrl(prefix))
		if err != nil {
			return nil
		}
		return data
	default:
		ctx, cancel := context.WithTimeout(context.Background(), configRequestTimeout)
		defer cancel()
		resp, err := grequests.DoRegularRequest("GET", s.GetConfigUrl(prefix), &grequests.RequestOptions{Context: ctx})
		if err != nil {
			return nil
		}
		if !resp.Ok {
			logger.Error(fmt.Sprintf("配置中心请求返回 HTTP %d", resp.StatusCode))
			return nil
		}
		return resp.Bytes()
	}
}

func normalizeNacosVersion(version string) string {
	switch strings.ToLower(strings.TrimSpace(version)) {
	case "2", "v2":
		return "v2"
	case "3", "v3":
		return "v3"
	default:
		return "v1"
	}
}

func (c *config) getNacosConfigData(prefix string) []byte {
	return c.snapshot().getNacosConfigData(prefix)
}

func (s Snapshot) getNacosConfigData(prefix string) []byte {
	ctx, cancel := context.WithTimeout(context.Background(), configRequestTimeout)
	defer cancel()
	params := map[string]string{}
	headers := map[string]string{"User-Agent": "Nacos-Go-Client:mgin", "Client-Version": "Nacos-Go-Client:mgin"}
	token := s.Config.AccessToken
	if token == "" && s.Config.Username != "" {
		loginPath := "/nacos/v1/auth/login"
		if normalizeNacosVersion(s.Config.APIVersion) == "v3" {
			loginPath = "/nacos/v3/auth/user/login"
		}
		resp, err := grequests.Post(strings.TrimRight(s.Config.Server, "/")+loginPath, grequests.FromRequestOptions(&grequests.RequestOptions{Data: map[string]string{"username": s.Config.Username, "password": s.Config.Password}, Context: ctx}))
		if err != nil || !resp.Ok {
			logger.Error("Nacos 配置中心登录失败")
			return nil
		}
		var login struct {
			AccessToken string `json:"accessToken"`
		}
		if err := resp.JSON(&login); err != nil || login.AccessToken == "" {
			return nil
		}
		token = login.AccessToken
	}
	if token != "" {
		params["accessToken"] = token
		headers["Authorization"] = "Bearer " + token
	}
	resp, err := grequests.Get(s.GetConfigUrl(prefix), grequests.FromRequestOptions(&grequests.RequestOptions{Params: params, Headers: headers, Context: ctx}))
	if err != nil || !resp.Ok {
		return nil
	}
	return decodeNacosConfig(normalizeNacosVersion(s.Config.APIVersion), resp.Bytes())
}

func decodeNacosConfig(version string, body []byte) []byte {
	if version == "v1" {
		return body
	}
	if version == "v2" {
		var result struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
			Data    string `json:"data"`
		}
		if err := json.Unmarshal(body, &result); err != nil || result.Code != 0 {
			return nil
		}
		return []byte(result.Data)
	}
	var result struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    struct {
			Content string `json:"content"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &result); err != nil || result.Code != 0 {
		return nil
	}
	return []byte(result.Data.Content)
}

type polaris_config_resp struct {
	Code              int         `json:"code"`
	Info              string      `json:"info"`
	ConfigFileGroup   interface{} `json:"configFileGroup"`
	ConfigFile        interface{} `json:"configFile"`
	ConfigFileRelease struct {
		Id                 string        `json:"id"`
		Name               string        `json:"name"`
		Namespace          string        `json:"namespace"`
		Group              string        `json:"group"`
		FileName           string        `json:"fileName"`
		Content            string        `json:"content"`
		Comment            string        `json:"comment"`
		Md5                string        `json:"md5"`
		Version            string        `json:"version"`
		CreateTime         string        `json:"createTime"`
		CreateBy           string        `json:"createBy"`
		ModifyTime         string        `json:"modifyTime"`
		ModifyBy           string        `json:"modifyBy"`
		Tags               []interface{} `json:"tags"`
		Active             bool          `json:"active"`
		Format             string        `json:"format"`
		ReleaseDescription string        `json:"releaseDescription"`
		ReleaseType        string        `json:"releaseType"`
		BetaLabels         []interface{} `json:"betaLabels"`
	} `json:"configFileRelease"`
	ConfigFileReleaseHistory interface{} `json:"configFileReleaseHistory"`
	ConfigFileTemplate       interface{} `json:"configFileTemplate"`
}
