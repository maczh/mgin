package nacos

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	stdjson "encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/knadh/koanf"
	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/providers/rawbytes"
)

func TestHeartbeatParamsAcrossVersions(t *testing.T) {
	client := &NacosClient{
		ver: "v1",
		param: map[string]string{
			"serviceName": "svc", "groupName": "DEFAULT_GROUP", "namespaceId": "public",
			"ip": "127.0.0.1", "port": "8080", "clusterName": "DEFAULT",
			"metadata": "{}",
		},
	}
	params := heartbeatParams(client)
	var beat map[string]any
	if err := stdjson.Unmarshal([]byte(params["beat"]), &beat); err != nil {
		t.Fatalf("decode v1 beat: %v", err)
	}
	if beat["ip"] != "127.0.0.1" || beat["port"] != "8080" {
		t.Fatalf("v1 beat = %#v", beat)
	}

	client.ver = "v3"
	params = heartbeatParams(client)
	if params["heartBeat"] != "true" {
		t.Fatalf("v3 heartbeat flag = %q", params["heartBeat"])
	}
	if params["serviceName"] != "svc" {
		t.Fatalf("v3 serviceName = %q", params["serviceName"])
	}

	client.ver = "v2"
	params = heartbeatParams(client)
	if params["serviceName"] != "DEFAULT_GROUP@@svc" {
		t.Fatalf("v2 beat serviceName = %q", params["serviceName"])
	}
}

func TestHeartbeatResponseCodes(t *testing.T) {
	v2 := &NacosClient{ver: "v2"}
	if err := v2.checkHeartbeatResponse(200, []byte(`{"code":10200,"clientBeatInterval":5000}`)); err != nil {
		t.Fatalf("10200: %v", err)
	}
	if err := v2.checkHeartbeatResponse(200, []byte(`{"code":20404,"clientBeatInterval":5000}`)); !errors.Is(err, errInstanceNotFound) {
		t.Fatalf("20404 err = %v", err)
	}
	if err := v2.checkHeartbeatResponse(200, []byte(`{"code":0,"message":"success","data":"ok"}`)); !errors.Is(err, errHeartbeatNotApplied) {
		t.Fatalf("register response should not count as heartbeat, err = %v", err)
	}
	if err := v2.checkHeartbeatResponse(200, []byte(`{"code":0,"clientBeatInterval":5000}`)); err != nil {
		t.Fatalf("code 0 with interval: %v", err)
	}
}

func TestMSEHeartbeatUsesSDKBeatAPI(t *testing.T) {
	// The SDK uses the v1 naming heartbeat API, including on Nacos 2.x.
	var method, path, formService, formAK, formSignature string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.Path
		_ = r.ParseForm()
		formService = r.PostForm.Get("serviceName")
		formAK = r.PostForm.Get("ak")
		formSignature = r.PostForm.Get("signature")
		_, _ = w.Write([]byte(`{"code":10200,"clientBeatInterval":5000}`))
	}))
	defer srv.Close()

	conf := koanf.New(".")
	if err := conf.Load(rawbytes.Provider([]byte("go:\n  nacos:\n    mse: true\n")), yaml.Parser()); err != nil {
		t.Fatalf("load conf: %v", err)
	}
	n := &NacosClient{
		ver:       "v2",
		conf:      conf,
		accessKey: "ak",
		secretKey: "sk",
		endpoints: []string{srv.URL + "/nacos/v2/ns/instance"},
		nsurl:     srv.URL + "/nacos/v2/ns/instance",
		param: map[string]string{
			"serviceName": "svc", "groupName": "G", "namespaceId": "public",
			"ip": "127.0.0.1", "port": "8080", "clusterName": "DEFAULT",
			"metadata": "{}", "weight": "1",
		},
	}
	interval, err := n.heartbeat()
	if err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	if method != http.MethodPut || path != "/nacos/v1/ns/instance/beat" {
		t.Fatalf("heartbeat request = %s %s", method, path)
	}
	if formService != "G@@svc" || formAK != "ak" || formSignature == "" {
		t.Fatalf("renew body service=%q ak=%q signature=%q", formService, formAK, formSignature)
	}
	if interval != 5*time.Second {
		t.Fatalf("interval = %s", interval)
	}
}

func TestNacosVersionPaths(t *testing.T) {
	tests := map[string]string{
		"v1": "http://127.0.0.1:8848/nacos/v1/ns/instance",
		"2":  "http://127.0.0.1:8848/nacos/v2/ns/instance",
		"v3": "http://127.0.0.1:8848/nacos/v3/client/ns/instance",
	}
	for version, want := range tests {
		if got := namingURL("127.0.0.1", "8848", version); got != want {
			t.Errorf("%s path = %q, want %q", version, got, want)
		}
	}
}

func TestDecodeInstancesAcrossVersions(t *testing.T) {
	host := `{"ip":"127.0.0.1","port":8080,"weight":1,"healthy":true,"enabled":true,"serviceName":"DEFAULT_GROUP@@svc","metadata":{}}`
	tests := map[string]string{
		"v1": `{"hosts":[` + host + `]}`,
		"v2": `{"code":0,"message":"success","data":{"hosts":[` + host + `]}}`,
		"v3": `{"code":0,"message":"success","data":[` + host + `]}`,
	}
	for version, body := range tests {
		var result InstanceResp
		if err := decodeInstances(version, []byte(body), &result); err != nil {
			t.Fatalf("%s: %v", version, err)
		}
		if len(result.Hosts) != 1 || result.Hosts[0].Port != 8080 {
			t.Fatalf("%s result = %+v", version, result)
		}
	}
}

func TestMSEAuthorizeSignsNamingRequest(t *testing.T) {
	conf := koanf.New(".")
	if err := conf.Load(rawbytes.Provider([]byte("go:\n  nacos:\n    mse: true\n")), yaml.Parser()); err != nil {
		t.Fatalf("load conf: %v", err)
	}
	n := &NacosClient{conf: conf, accessKey: "ak", secretKey: "sk"}

	params := map[string]string{"serviceName": "svc", "groupName": "DEFAULT_GROUP"}
	n.authorize(params)
	if params["ak"] != "ak" {
		t.Fatalf("ak = %q", params["ak"])
	}
	if !strings.HasSuffix(params["data"], "@@DEFAULT_GROUP@@svc") {
		t.Fatalf("data = %q, want <timestamp>@@DEFAULT_GROUP@@svc", params["data"])
	}
	mac := hmac.New(sha1.New, []byte("sk"))
	_, _ = mac.Write([]byte(params["data"]))
	if want := base64.StdEncoding.EncodeToString(mac.Sum(nil)); params["signature"] != want {
		t.Fatalf("signature = %q, want %q", params["signature"], want)
	}

	// 服务名已带分组前缀时不能重复拼接。
	prefixed := map[string]string{"serviceName": "DEFAULT_GROUP@@svc", "groupName": "DEFAULT_GROUP"}
	n.authorize(prefixed)
	if strings.Contains(prefixed["data"], "DEFAULT_GROUP@@DEFAULT_GROUP") {
		t.Fatalf("data = %q, group prefix duplicated", prefixed["data"])
	}
}

func TestServiceNameForVersion(t *testing.T) {
	v1 := &NacosClient{ver: "v1", group: "G"}
	if got := v1.serviceNameFor("svc", "G"); got != "G@@svc" {
		t.Fatalf("v1 serviceName = %q", got)
	}
	if got := v1.serviceNameFor("G@@svc", "G"); got != "G@@svc" {
		t.Fatalf("v1 prefixed serviceName duplicated: %q", got)
	}
	v3 := &NacosClient{ver: "v3", group: "G"}
	if got := v3.serviceNameFor("svc", "G"); got != "svc" {
		t.Fatalf("v3 serviceName = %q", got)
	}
}

func TestCheckNamingResponse(t *testing.T) {
	v3 := &NacosClient{ver: "v3"}
	if err := v3.checkNamingResponse(200, []byte(`{"code":0,"message":"success"}`)); err != nil {
		t.Fatalf("code 0: %v", err)
	}
	if err := v3.checkNamingResponse(200, []byte(`{"code":21003,"message":"not found"}`)); !errors.Is(err, errInstanceNotFound) {
		t.Fatalf("code 21003 err = %v", err)
	}
	if err := v3.checkNamingResponse(200, []byte(`{"code":500,"message":"boom"}`)); err == nil {
		t.Fatal("nonzero code should fail")
	}
	v1 := &NacosClient{ver: "v1"}
	if err := v1.checkNamingResponse(200, []byte("ok")); err != nil {
		t.Fatalf("v1 ok: %v", err)
	}
}

func TestSelectHostSkipsUnavailable(t *testing.T) {
	hosts := []InstanceHost{
		{IP: "unhealthy", Healthy: false, Enabled: true, Weight: 100},
		{IP: "disabled", Healthy: true, Enabled: false, Weight: 100},
		{IP: "zero-weight", Healthy: true, Enabled: true, Weight: 0},
		{IP: "ok", Healthy: true, Enabled: true, Weight: 1},
	}
	for i := 0; i < 50; i++ {
		host := selectHost(hosts)
		if host == nil || host.IP != "ok" {
			t.Fatalf("selected %+v", host)
		}
	}
	if selectHost([]InstanceHost{{IP: "unhealthy", Weight: 1}}) != nil {
		t.Fatal("expected no host")
	}
}

func TestDoRequestFailsOver(t *testing.T) {
	var badCalls, goodCalls int32
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&badCalls, 1)
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer bad.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&goodCalls, 1)
		_, _ = w.Write([]byte("ok"))
	}))
	defer good.Close()

	n := &NacosClient{endpoints: []string{bad.URL, good.URL}, nsurl: bad.URL}
	status, body, err := n.doRequest(http.MethodGet, "/list", nil)
	if err != nil || status != http.StatusOK || string(body) != "ok" {
		t.Fatalf("status=%d body=%q err=%v", status, body, err)
	}
	if n.currentEndpoint() != good.URL {
		t.Fatalf("current endpoint = %q", n.currentEndpoint())
	}
	if atomic.LoadInt32(&badCalls) != 1 || atomic.LoadInt32(&goodCalls) != 1 {
		t.Fatalf("bad=%d good=%d", badCalls, goodCalls)
	}
}

func TestRegisterSendsGroupedNameForV1(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		got = r.FormValue("serviceName")
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	n := &NacosClient{
		ver:       "v1",
		endpoints: []string{srv.URL + "/nacos/v1/ns/instance"},
		nsurl:     srv.URL + "/nacos/v1/ns/instance",
		group:     "MY_GROUP",
		param: map[string]string{
			"serviceName": "MY_GROUP@@svc", "groupName": "MY_GROUP",
			"ip": "127.0.0.1", "port": "8080",
		},
	}
	if !n.register() {
		t.Fatal("register failed")
	}
	if got != "MY_GROUP@@svc" {
		t.Fatalf("serviceName = %q", got)
	}
}

func TestV3HeartbeatInstanceNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":21003,"message":"instance not found"}`))
	}))
	defer srv.Close()

	n := &NacosClient{
		ver:       "v3",
		endpoints: []string{srv.URL + "/nacos/v3/client/ns/instance"},
		nsurl:     srv.URL + "/nacos/v3/client/ns/instance",
		param: map[string]string{
			"serviceName": "svc", "groupName": "G", "namespaceId": "public",
			"ip": "127.0.0.1", "port": "8080", "clusterName": "DEFAULT",
			"metadata": "{}", "weight": "1",
		},
	}
	if _, err := n.heartbeat(); !errors.Is(err, errInstanceNotFound) {
		t.Fatalf("heartbeat err = %v", err)
	}
}

func TestDoRequestRelogsOn401(t *testing.T) {
	conf := koanf.New(".")
	if err := conf.Load(rawbytes.Provider([]byte("go:\n  nacos:\n    username: test\n    password: test\n")), yaml.Parser()); err != nil {
		t.Fatalf("load conf: %v", err)
	}
	var logins int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/nacos/v1/auth/login") {
			atomic.AddInt32(&logins, 1)
			_, _ = w.Write([]byte(`{"accessToken":"new","tokenTtl":18000}`))
			return
		}
		if r.FormValue("accessToken") != "new" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"hosts":[]}`))
	}))
	defer srv.Close()

	n := &NacosClient{
		ver:         "v1",
		conf:        conf,
		endpoints:   []string{srv.URL},
		nsurl:       srv.URL,
		accessToken: "old",
	}
	params := map[string]string{"accessToken": "old"}
	status, _, err := n.doRequest(http.MethodGet, "/list", params)
	if err != nil || status != http.StatusOK {
		t.Fatalf("status=%d err=%v", status, err)
	}
	if atomic.LoadInt32(&logins) != 1 {
		t.Fatalf("logins = %d", logins)
	}
	if params["accessToken"] != "new" {
		t.Fatalf("accessToken = %q", params["accessToken"])
	}
}
