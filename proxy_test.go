package phonezoom

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"
)

// ProxyFromEnvironment caches its environment, so exercise the production defaults
// in a fresh process. The local proxy refuses CONNECT and never contacts a provider.
func TestOutboundHTTPSProxy(t *testing.T) {
	if os.Getenv("MODULE_PROXY_TEST_CHILD") == "1" {
		exerciseOutboundProxy(t)
		return
	}
	var mu sync.Mutex
	connects := map[string]int{}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			t.Errorf("proxy method %s, want CONNECT", r.Method)
		}
		mu.Lock()
		connects[r.Host]++
		mu.Unlock()
		w.WriteHeader(http.StatusForbidden)
	}))
	defer proxy.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestOutboundHTTPSProxy$")
	cmd.Env = []string{"MODULE_PROXY_TEST_CHILD=1", "HTTPS_PROXY=" + proxy.URL, "NO_PROXY=core"}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("proxy subprocess: %v\n%s", err, out)
	}
	mu.Lock()
	defer mu.Unlock()
	want := map[string]int{"zoom.us:443": 2, "api.zoom.us:443": 1, "recordings.zoom.us:443": 1}
	if len(connects) != len(want) {
		t.Errorf("proxy destinations = %v, want %v", connects, want)
	}
	for host, count := range want {
		if connects[host] != count {
			t.Errorf("proxy CONNECT count for %s: %d, want %d", host, connects[host], count)
		}
	}
}

func exerciseOutboundProxy(t *testing.T) {
	ctx := context.Background()
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/modules/phone-zoom/settings" {
			t.Errorf("unexpected core path %s", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode([]map[string]string{
			{"key": "zoom_account_id", "value": t.Name()},
			{"key": "zoom_client_id", "value": t.Name()},
			{"key": "zoom_client_secret", "value": t.Name()},
		})
	}))
	defer core.Close()
	s := New(Config{Core: core.URL, Now: func() time.Time { return time.Time{} },
		ContractCallMaxBytes: func(context.Context) (int64, error) { return int64(maxBodyBytes), nil },
	})
	if _, err := s.Token(ctx); err == nil {
		t.Fatal("OAuth passed the refusing proxy")
	}
	// Freeze the clock before a cached token's expiry to exercise API and download paths.
	s.token, s.expiry = t.Name(), time.Now()
	if _, _, err := s.zoomDo(ctx, http.MethodGet, "/users", nil); err == nil {
		t.Fatal("API passed the refusing proxy")
	}
	for _, host := range []string{"zoom.us", "recordings.zoom.us"} {
		if _, _, err := s.downloadURL(ctx, "https://"+host+"/synthetic"); err == nil {
			t.Fatalf("%s download passed the refusing proxy", host)
		}
	}
}
