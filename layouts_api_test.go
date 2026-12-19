package phonezoom

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeToken builds a throwaway token at runtime; tests never hold a literal one.
func fakeToken(t *testing.T) string {
	t.Helper()
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// layoutCore is a fake core: it verifies context tokens with the roles given and
// answers layout calls with status and body, recording each one.
type layoutCore struct {
	srv    *httptest.Server
	module string
	roles  []string
	status int
	answer string

	mu    sync.Mutex
	calls []layoutCoreCall
}

type layoutCoreCall struct {
	Method, Path, Body, Context, Auth string
}

func newLayoutCore(t *testing.T, roles ...string) *layoutCore {
	c := &layoutCore{module: ID, roles: roles, status: http.StatusOK, answer: `{"page":"setup","panels":[]}`}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/api/v1/modules/"+c.module+"/context-tokens/verify" {
			_ = json.NewEncoder(w).Encode(map[string]any{"viewer_user_id": "user-1", "roles": c.roles})
			return
		}
		c.mu.Lock()
		c.calls = append(c.calls, layoutCoreCall{r.Method, r.URL.Path, string(raw), r.Header.Get(contextHeader), r.Header.Get("Authorization")})
		c.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(c.status)
		_, _ = io.WriteString(w, c.answer)
	}))
	t.Cleanup(c.srv.Close)
	return c
}

func (c *layoutCore) last(t *testing.T) layoutCoreCall {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.calls) == 0 {
		t.Fatal("the core got no layout call")
	}
	return c.calls[len(c.calls)-1]
}

func layoutReq(t *testing.T, h http.Handler, method, path, ctx, body string) *httptest.ResponseRecorder {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	r := httptest.NewRequest(method, path, rd)
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	if ctx != "" {
		r.Header.Set(contextHeader, ctx)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// Each layout agent endpoint calls the matching core layout call as the viewer, sends
// the body on, and answers the core's JSON as is.
func TestLayoutAgentEndpoints(t *testing.T) {
	core := newLayoutCore(t, "admin")
	tok, ctx := fakeToken(t), fakeToken(t)
	h := New(Config{Core: core.srv.URL, Token: tok, Log: log.New(io.Discard, "", zero)}).Handler()
	base := "/api/v1/modules/phone-zoom/layout-pages/setup"
	cases := []struct {
		method, path, body string
		coreMethod, core   string
		coreBody           string
	}{
		{"GET", "/api/layouts/setup", "", "GET", base, ""},
		{"POST", "/api/layouts/setup/panels/webhook/up", `{"past":"scopes"}`, "POST", base + "/panels/webhook/up", `{"past":"scopes"}`},
		{"POST", "/api/layouts/setup/panels/texting/hide", "", "POST", base + "/panels/texting/hide", `{"past":""}`},
		{"POST", "/api/layouts/setup/setups", `{"name":" Mine ","default":true}`, "POST", base + "/setups", `{"default":true,"name":"Mine"}`},
		{"POST", "/api/layouts/setup/setups/s1/apply", "", "POST", base + "/setups/s1/apply", ""},
		{"POST", "/api/layouts/setup/setups/s1/default", "", "POST", base + "/setups/s1/default", ""},
		{"POST", "/api/layouts/setup/setups/s1/rename", `{"name":"Short"}`, "POST", base + "/setups/s1/rename", `{"name":"Short"}`},
		{"POST", "/api/layouts/setup/setups/s1/overwrite", "", "POST", base + "/setups/s1/overwrite", `{}`},
		{"DELETE", "/api/layouts/setup/setups/s1", "", "DELETE", base + "/setups/s1", ""},
		{"POST", "/api/layouts/setup/reset", `{"setup_id":"s2"}`, "POST", base + "/reset", `{"setup_id":"s2"}`},
		{"POST", "/api/layouts/setup/reset", "", "POST", base + "/reset", `{"setup_id":""}`},
		{"POST", "/api/layouts/setup/role-layout", `{"role":"staff"}`, "POST", base + "/role-layout", `{"role":"staff"}`},
	}
	for _, tc := range cases {
		core.answer = `{"acknowledged":true}`
		w := layoutReq(t, h, tc.method, tc.path, ctx, tc.body)
		if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"acknowledged":true}` {
			t.Errorf("%s %s: %d %s", tc.method, tc.path, w.Code, w.Body)
			continue
		}
		got := core.last(t)
		if got.Method != tc.coreMethod || got.Path != tc.core || got.Body != tc.coreBody {
			t.Errorf("%s %s: core got %s %s %s, want %s %s %s", tc.method, tc.path, got.Method, got.Path, got.Body, tc.coreMethod, tc.core, tc.coreBody)
		}
		if got.Context != ctx || got.Auth != "Bearer "+tok {
			t.Errorf("%s %s: core got context %q auth %q", tc.method, tc.path, got.Context, got.Auth)
		}
	}
}

// The core's refusals keep their meaning, an unknown page or op is not_found without
// a core call, and no core answers not available.
func TestLayoutAgentEndpointErrors(t *testing.T) {
	core := newLayoutCore(t, "admin")
	ctx := fakeToken(t)
	h := New(Config{Core: core.srv.URL, Token: fakeToken(t), Log: log.New(io.Discard, "", zero)}).Handler()
	for code, want := range map[string]int{"validation": http.StatusUnprocessableEntity, "forbidden": http.StatusForbidden,
		"not_found": http.StatusNotFound, "layout_limit": http.StatusConflict, "unauthenticated": http.StatusUnauthorized, "": http.StatusBadGateway} {
		core.status = map[string]int{"validation": http.StatusBadRequest, "forbidden": http.StatusForbidden, "not_found": http.StatusNotFound,
			"layout_limit": http.StatusConflict, "unauthenticated": http.StatusUnauthorized, "": http.StatusInternalServerError}[code]
		core.answer = `{"code":"` + code + `","message":"That name is taken."}`
		w := layoutReq(t, h, "POST", "/api/layouts/setup/setups", ctx, `{"name":"Mine"}`)
		var body struct{ Code, Message string }
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		if w.Code != want || body.Code == "" || body.Message == "" {
			t.Errorf("core %q: %d %s, want %d", code, w.Code, w.Body, want)
		}
	}
	core.mu.Lock()
	before := len(core.calls)
	core.mu.Unlock()
	for _, p := range []string{"/api/layouts/nope", "/api/layouts/setup/panels/scopes/sideways"} {
		method := "GET"
		if strings.Contains(p, "panels") {
			method = "POST"
		}
		if w := layoutReq(t, h, method, p, ctx, ""); w.Code != http.StatusNotFound {
			t.Errorf("%s: %d %s", p, w.Code, w.Body)
		}
	}
	core.mu.Lock()
	after := len(core.calls)
	core.mu.Unlock()
	if after != before {
		t.Errorf("an unknown page or op reached the core")
	}
	staff := newLayoutCore(t, "staff")
	hs := New(Config{Core: staff.srv.URL, Token: fakeToken(t)}).Handler()
	if w := layoutReq(t, hs, "GET", "/api/layouts/setup", ctx, ""); w.Code != http.StatusNotFound {
		t.Errorf("staff on the admin-only setup screen: %d", w.Code)
	}
	for _, c := range []Config{{Token: fakeToken(t)}, {Core: core.srv.URL}} {
		w := layoutReq(t, New(c).Handler(), "GET", "/api/layouts/setup", ctx, "")
		if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "core_unavailable") {
			t.Errorf("no core %+v: %d %s", c, w.Code, w.Body)
		}
	}
}

// The setup tab draws its panels in the order the core answers, with Customize
// buttons while editing.
func TestSetupDrawsCoreOrder(t *testing.T) {
	core := newLayoutCore(t, "admin")
	core.answer = `{"page":"setup","panels":[
		{"id":"credentials","title":"Credentials","column":"main"},
		{"id":"scopes","title":"Server-to-Server OAuth scopes","column":"main"},
		{"id":"webhook","title":"Inbound webhook","column":"side","side":true},
		{"id":"texting","title":"Texting","hidden":true}]}`
	s := New(Config{Core: core.srv.URL, Token: fakeToken(t), Log: log.New(io.Discard, "", zero)})
	r := httptest.NewRequest("GET", "/setup?edit=1", nil)
	d := pageData{Title: "Zoom setup", Data: map[string]any{"Settings": map[string]string{}}}
	l := s.arrange(r, viewer{Token: fakeToken(t)}, "setup", d)
	var main []string
	for _, p := range l.Main {
		main = append(main, p.ID)
		if p.Buttons == "" {
			t.Errorf("panel %s has no Customize buttons while editing", p.ID)
		}
	}
	if got := strings.Join(main, " "); got != "credentials scopes" || len(l.Side) != 1 || l.Side[0].ID != "webhook" || l.Bar == "" {
		t.Fatalf("drawn main %q side %+v", got, l.Side)
	}
	if !strings.Contains(string(l.Hidden), "texting") {
		t.Errorf("hidden list %q leaves out texting", l.Hidden)
	}
}
