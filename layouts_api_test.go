package phonezoom

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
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

	// verifyStatus, when set, is the core's answer to a context check.
	verifyStatus int
	// stall makes the core take layout reads and never answer them.
	stall bool

	mu    sync.Mutex
	calls []layoutCoreCall
}

type layoutCoreCall struct {
	Method, Path, Body, Context, Auth, Idem string
}

func newLayoutCore(t *testing.T, roles ...string) *layoutCore {
	c := &layoutCore{module: ID, roles: roles, status: http.StatusOK, answer: `{"page":"setup","panels":[]}`}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/api/v1/modules/"+c.module+"/context-tokens/verify" {
			if c.verifyStatus != 0 {
				w.WriteHeader(c.verifyStatus)
				_, _ = io.WriteString(w, `{"code":"unauthenticated"}`)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"viewer_user_id": "user-1", "roles": c.roles})
			return
		}
		c.mu.Lock()
		c.calls = append(c.calls, layoutCoreCall{r.Method, r.URL.Path, string(raw), r.Header.Get(contextHeader), r.Header.Get("Authorization"), r.Header.Get(idempotencyHeader)})
		c.mu.Unlock()
		if c.stall && strings.Contains(r.URL.Path, "/layout-pages/") {
			<-r.Context().Done()
			return
		}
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

// layoutCalls are the layout calls the core got, oldest first.
func (c *layoutCore) layoutCalls() []layoutCoreCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []layoutCoreCall
	for _, call := range c.calls {
		if strings.Contains(call.Path, "/layout-pages/") {
			out = append(out, call)
		}
	}
	return out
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
			t.Errorf("%s %s: core got the wrong context token (%v) or module token (%v)", tc.method, tc.path, got.Context == ctx, got.Auth == "Bearer "+tok)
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
		"not_found": http.StatusNotFound, "layout_limit": http.StatusConflict, "unauthenticated": http.StatusUnauthorized, "": http.StatusBadGateway,
		"conflict": http.StatusConflict, "idempotency_conflict": http.StatusConflict, "scope_denied": http.StatusForbidden} {
		core.status = map[string]int{"validation": http.StatusBadRequest, "forbidden": http.StatusForbidden, "not_found": http.StatusNotFound,
			"layout_limit": http.StatusConflict, "unauthenticated": http.StatusUnauthorized, "": http.StatusInternalServerError,
			"conflict": http.StatusConflict, "idempotency_conflict": http.StatusConflict, "scope_denied": http.StatusForbidden}[code]
		core.answer = `{"code":"` + code + `","message":"That name is taken."}`
		w := layoutReq(t, h, "POST", "/api/layouts/setup/setups", ctx, `{"name":"Mine"}`)
		var body struct{ Code, Message string }
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		if w.Code != want || body.Code == "" || body.Message == "" || (want == http.StatusConflict && body.Code != code) {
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

// A duplicate setup name on rename keeps the core's 409 conflict, and the caller's
// Idempotency-Key reaches the core on writes, never on reads.
func TestLayoutAgentConflictAndIdempotencyKey(t *testing.T) {
	core := newLayoutCore(t, "admin")
	h := New(Config{Core: core.srv.URL, Token: fakeToken(t), Log: log.New(io.Discard, "", zero)}).Handler()
	ctx, key := fakeToken(t), fakeToken(t)
	core.status, core.answer = http.StatusConflict, `{"code":"conflict","message":"You already have a setup with that name."}`
	w := layoutReq(t, h, "POST", "/api/layouts/setup/setups/s1/rename", ctx, `{"name":"Mine"}`)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"conflict"`) {
		t.Fatalf("rename to a taken name: %d %s", w.Code, w.Body)
	}
	core.status, core.answer = http.StatusOK, `{"acknowledged":true}`
	for _, tc := range []struct{ method, path string }{{"POST", "/api/layouts/setup/panels/scopes/down"}, {"GET", "/api/layouts/setup"}} {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		r.Header.Set(contextHeader, ctx)
		r.Header.Set(idempotencyHeader, key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s: %d", tc.method, tc.path, rec.Code)
		}
		got := core.last(t)
		if want := tc.method != "GET"; (got.Idem == key) != want {
			t.Errorf("%s %s: key passed to the core %v, want %v", tc.method, tc.path, got.Idem == key, want)
		}
	}
}

// A context check the core refuses is 401; a core that fails the check (5xx) or can't
// be reached is core_unavailable, not a sign-in problem.
func TestLayoutVerifyFailureIsNotSignIn(t *testing.T) {
	for status, want := range map[int]int{http.StatusUnauthorized: http.StatusUnauthorized, http.StatusInternalServerError: http.StatusBadGateway} {
		core := newLayoutCore(t, "admin")
		core.verifyStatus = status
		h := New(Config{Core: core.srv.URL, Token: fakeToken(t), Log: log.New(io.Discard, "", zero)}).Handler()
		if w := layoutReq(t, h, "GET", "/api/layouts/setup", fakeToken(t), ""); w.Code != want {
			t.Errorf("verify %d: %d %s, want %d", status, w.Code, w.Body, want)
		}
	}
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	h := New(Config{Core: dead.URL, Token: fakeToken(t), Log: log.New(io.Discard, "", zero)}).Handler()
	if w := layoutReq(t, h, "GET", "/api/layouts/setup", fakeToken(t), ""); w.Code != http.StatusBadGateway {
		t.Errorf("unreachable core: %d %s", w.Code, w.Body)
	}
}

func layoutForm(t *testing.T, h http.Handler, action string, f url.Values, header string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest("POST", "/layout/"+action, strings.NewReader(f.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if header != "" {
		r.Header.Set(contextHeader, header)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// The setup bar and Customize forms have the setup tab's admin check: staff are
// refused without a core layout call, an undeclared page is not_found, a context token
// beside the form that differs from the form's is refused, and an admin's form goes
// through as the form's token.
func TestLayoutFormsNeedTheScreensAccess(t *testing.T) {
	ctx := fakeToken(t)
	form := url.Values{"context": {ctx}, "page": {"setup"}, "back": {"/m/phone-zoom/setup"}, "panel": {"scopes"}, "op": {"hide"}}

	staff := newLayoutCore(t, "staff")
	hs := New(Config{Core: staff.srv.URL, Token: fakeToken(t), Log: log.New(io.Discard, "", zero)}).Handler()
	if w := layoutForm(t, hs, "panel", form, ""); w.Code != http.StatusNotFound || len(staff.layoutCalls()) != 0 {
		t.Errorf("staff form: %d, core layout calls %d", w.Code, len(staff.layoutCalls()))
	}

	admin := newLayoutCore(t, "admin")
	admin.answer = `{"acknowledged":true}`
	h := New(Config{Core: admin.srv.URL, Token: fakeToken(t), Log: log.New(io.Discard, "", zero)}).Handler()
	other := url.Values{}
	for k, v := range form {
		other[k] = v
	}
	other.Set("page", "nope")
	if w := layoutForm(t, h, "panel", other, ""); w.Code != http.StatusNotFound {
		t.Errorf("undeclared page form: %d", w.Code)
	}
	if w := layoutForm(t, h, "panel", form, fakeToken(t)); w.Code != http.StatusForbidden || len(admin.layoutCalls()) != 0 {
		t.Errorf("form with another context beside it: %d, core layout calls %d", w.Code, len(admin.layoutCalls()))
	}
	w := layoutForm(t, h, "panel", form, ctx)
	calls := admin.layoutCalls()
	if w.Code != http.StatusSeeOther || len(calls) != 1 || calls[0].Path != "/api/v1/modules/phone-zoom/layout-pages/setup/panels/scopes/hide" || calls[0].Context != ctx {
		t.Fatalf("admin form: %d, %d core layout calls", w.Code, len(calls))
	}
}

// The setup tab reads the layout with the token the guard verified: the header's when
// the frame sends only a header, the address's when the address has one.
func TestSetupLayoutUsesTheVerifiedToken(t *testing.T) {
	core := newLayoutCore(t, "admin")
	h := New(Config{Core: core.srv.URL, Token: fakeToken(t), Log: log.New(io.Discard, "", zero)}).Handler()
	header, query := fakeToken(t), fakeToken(t)
	for _, tc := range []struct {
		name, path, want string
	}{
		{"header only", "/setup", header},
		{"address and header", "/setup?context=" + query, query},
	} {
		before := len(core.layoutCalls())
		r := httptest.NewRequest("GET", tc.path, nil)
		r.Header.Set(contextHeader, header)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		calls := core.layoutCalls()
		if w.Code != http.StatusOK || len(calls) != before+1 || calls[len(calls)-1].Context != tc.want {
			t.Errorf("%s: %d, the layout read used the verified token: %v", tc.name, w.Code, len(calls) == before+1 && calls[len(calls)-1].Context == tc.want)
		}
		if !strings.Contains(w.Body.String(), `name="context" value="`+tc.want+`"`) {
			t.Errorf("%s: the page's forms carry another token", tc.name)
		}
	}
}

// A core that takes the layout read and never answers still lets the setup tab draw,
// in the declared order with no setup bar, once the layout wait runs out.
func TestSetupDrawsWhenTheLayoutReadStalls(t *testing.T) {
	core := newLayoutCore(t, "admin")
	core.stall = true
	s := New(Config{Core: core.srv.URL, Token: fakeToken(t), Log: log.New(io.Discard, "", zero)})
	d := pageData{Title: "Zoom setup", Data: map[string]any{"Settings": map[string]string{}}}
	start := time.Now()
	l := s.arrange(httptest.NewRequest("GET", "/setup", nil), viewer{Token: fakeToken(t)}, "setup", d)
	if took := time.Since(start); took > layoutWait+time.Duration(two)*second {
		t.Fatalf("the screen waited %s", took)
	}
	var ids []string
	for _, p := range l.Main {
		ids = append(ids, p.ID)
	}
	if got := strings.Join(ids, " "); got != "scopes webhook texting credentials" || l.Bar != "" {
		t.Fatalf("stalled core drew %q, bar %v", got, l.Bar != "")
	}
}

// Customize buttons move past panels that are drawn: a panel the core lists but this
// screen has no body for is left out of the neighbors.
func TestSetupButtonsSkipPanelsNotDrawn(t *testing.T) {
	core := newLayoutCore(t, "admin")
	core.answer = `{"page":"setup","panels":[
		{"id":"scopes","title":"Server-to-Server OAuth scopes"},
		{"id":"retired","title":"Retired panel"},
		{"id":"webhook","title":"Inbound webhook"},
		{"id":"texting","title":"Texting","hidden":true},
		{"id":"credentials","title":"Credentials"}]}`
	s := New(Config{Core: core.srv.URL, Token: fakeToken(t), Log: log.New(io.Discard, "", zero)})
	d := pageData{Title: "Zoom setup", Data: map[string]any{"Settings": map[string]string{}}}
	l := s.arrange(httptest.NewRequest("GET", "/setup?edit=1", nil), viewer{Token: fakeToken(t)}, "setup", d)
	buttons := map[string]string{}
	for _, p := range l.Main {
		buttons[p.ID] = string(p.Buttons)
	}
	if strings.Contains(buttons["scopes"], `value="retired"`) || !strings.Contains(buttons["scopes"], `name="past" value="webhook"`) {
		t.Errorf("scopes moves down past a panel that isn't drawn: %s", buttons["scopes"])
	}
	if !strings.Contains(buttons["webhook"], `name="past" value="scopes"`) || !strings.Contains(buttons["webhook"], `name="past" value="credentials"`) {
		t.Errorf("webhook's neighbors are not the drawn panels")
	}
	if !strings.Contains(string(l.Hidden), "Texting") {
		t.Errorf("hidden list lost texting")
	}
}

// With every main panel moved to the side, the panels still sit in the side column.
func TestSetupSideOnly(t *testing.T) {
	core := newLayoutCore(t, "admin")
	core.answer = `{"page":"setup","panels":[{"id":"scopes","title":"Scopes","side":true},{"id":"credentials","title":"Credentials","side":true}]}`
	s := New(Config{Core: core.srv.URL, Token: fakeToken(t), Log: log.New(io.Discard, "", zero)})
	d := pageData{Title: "Zoom setup", Data: map[string]any{"Settings": map[string]string{}}}
	d.Layout = s.arrange(httptest.NewRequest("GET", "/setup", nil), viewer{Token: fakeToken(t)}, "setup", d)
	var b strings.Builder
	if err := pages.ExecuteTemplate(&b, "screen", d); err != nil {
		t.Fatal(err)
	}
	main, side, ok := strings.Cut(b.String(), `<div class="matter-side">`)
	if !ok || !strings.Contains(main, `<div class="matter-main"></div>`) || !strings.Contains(side, `data-panel="scopes"`) || !strings.Contains(side, `data-panel="credentials"`) {
		t.Errorf("side-only setup tab lost its columns")
	}
}
