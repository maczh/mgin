package nacos

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/knadh/koanf"
	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/providers/rawbytes"
)

func TestSyncedHeartbeatResponses(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       error
	}{
		{"success", `{"code":10200,"clientBeatInterval":5000}`, nil},
		{"missing", `{"code":20404}`, errInstanceNotFound},
		{"registration is not beat", `{"code":0,"data":"ok"}`, errHeartbeatNotApplied},
		{"interval success", `{"code":0,"clientBeatInterval":5000}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := (&NacosClient{ver: "v2"}).checkHeartbeatResponse(http.StatusOK, []byte(tc.body))
			if !errors.Is(err, tc.want) {
				t.Fatalf("error=%v, want %v", err, tc.want)
			}
		})
	}
}

func TestSyncedHeartbeatRouting(t *testing.T) {
	for _, tc := range []struct {
		name, version, path, method, body string
		mse                               bool
		interval                          time.Duration
	}{
		{"v2 beat", "v2", "/nacos/v1/ns/instance/beat", http.MethodPut, `{"code":10200,"clientBeatInterval":3000}`, false, 3 * time.Second},
		{"MSE renewal", "v2", "/nacos/v2/ns/instance", http.MethodPost, `{"code":0,"data":"ok"}`, true, 0},
		{"v3 renewal", "v3", "/nacos/v3/client/ns/instance", http.MethodPost, `{"code":0,"data":"ok"}`, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != tc.method || r.URL.Path != tc.path {
					t.Errorf("request=%s %s", r.Method, r.URL.Path)
				}
				if err := r.ParseForm(); err != nil {
					t.Error(err)
				}
				if r.PostForm.Get("serviceName") == "" {
					t.Error("missing form serviceName")
				}
				if tc.mse && (r.PostForm.Get("ak") != "key" || r.PostForm.Get("signature") == "" || r.PostForm.Get("heartBeat") != "true") {
					t.Error("missing MSE renewal credentials")
				}
				if _, err := w.Write([]byte(tc.body)); err != nil {
					t.Error(err)
				}
			}))
			defer srv.Close()
			conf := koanf.New(".")
			if err := conf.Load(rawbytes.Provider([]byte(fmt.Sprintf("go:\n  nacos:\n    mse: %t\n", tc.mse))), yaml.Parser()); err != nil {
				t.Fatal(err)
			}
			endpoint := srv.URL + "/nacos/" + tc.version + "/ns/instance"
			if tc.version == "v3" {
				endpoint = srv.URL + "/nacos/v3/client/ns/instance"
			}
			n := &NacosClient{ver: tc.version, conf: conf, endpoints: []string{endpoint}, nsurl: endpoint, accessKey: "key", secretKey: "secret", param: map[string]string{"serviceName": "svc", "groupName": "group", "metadata": "{}", "ip": "127.0.0.1", "port": "8080"}}
			got, err := n.heartbeat()
			if err != nil || got != tc.interval {
				t.Fatalf("heartbeat=(%s, %v)", got, err)
			}
		})
	}
}

func TestSyncedFailoverAndGetServices(t *testing.T) {
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	defer bad.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("accessToken") != "token" {
			t.Error("missing discovery token")
		}
		if _, err := w.Write([]byte(`{"code":0,"data":{"hosts":[{"ip":"127.0.0.1","port":8080,"healthy":true,"enabled":true}]}}`)); err != nil {
			t.Error(err)
		}
	}))
	defer good.Close()
	n := &NacosClient{ver: "v2", endpoints: []string{bad.URL, good.URL}, nsurl: bad.URL, accessToken: "token"}
	urls, err := n.GetServices("svc")
	if err != nil || len(urls) != 1 || urls[0] != "http://127.0.0.1:8080" {
		t.Fatalf("services=%v, err=%v", urls, err)
	}
	if n.currentEndpoint() != good.URL {
		t.Fatal("successful endpoint was not retained")
	}
}

func TestSyncedMissingInstanceRegistersImmediately(t *testing.T) {
	calls := 0
	w := &nacosHeartbeatWorker{maxFails: 3, heartbeatFn: func() error { return errInstanceNotFound }, reregisterFn: func() error { calls++; return nil }}
	w.runHeartbeatCycle(&NacosClient{})
	if calls != 1 || w.failCount != 0 {
		t.Fatalf("registrations=%d, failures=%d", calls, w.failCount)
	}
}
