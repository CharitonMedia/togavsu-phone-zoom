package acceptance

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	phonezoom "github.com/CharitonMedia/togavsu-phone-zoom"
	"github.com/CharitonMedia/togavsu-phone-zoom/internal/fakezoom"
	"github.com/CharitonMedia/togavsu/pkg/modulekit"
	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"
	"github.com/google/uuid"
)

// Acceptance suite on the real composed core (pkg/modulekit/coretest). phone-zoom is
// installed from its signed package; a throwaway phone-fixture consumer records contract
// event deliveries and calls phone.provider.v1 / meetings.provider.v1 through the core.

const fixtureID = "phone"

type kit struct {
	*coretest.Core
	t          *testing.T
	logs       *syncBuffer
	api        map[string]any
	signed     []byte
	fixture    []byte
	priv       ed25519.PrivateKey
	fake       *fakezoom.Server
	cons       *fixtureConsumer
	creds      testCreds
	server     *phonezoom.Server
	stopWorker func()
	faults     *faultHTTP

	// Texting (PRD section 9): a texting fixture consumer of sms.provider.v1 and a
	// local stand-in for the core's CORE-44 file share links.
	sms        *smsConsumer
	smsFixture []byte
	share      *shareServer

	// moduleSecret is phone-zoom's webhook secret, so a test can post a forged or
	// mismatched contract call straight to the module (the core never would).
	moduleSecret string
}

type testCreds struct {
	AccountID     string
	ClientID      string
	ClientSecret  string
	WebhookSecret string
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// fixtureConsumer is a throwaway module (never ships) that consumes the Zoom contracts
// and records every POST /events body the core delivers.
type fixtureConsumer struct {
	secret string
	mu     sync.Mutex
	events []map[string]any
}

func (f *fixtureConsumer) Handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("POST /events", f.recordEvent)
	m.HandleFunc("GET /home", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<html><body>phone-fixture</body></html>")
	})
	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	})
	return m
}

func (f *fixtureConsumer) recordEvent(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "unreadable", http.StatusBadRequest)
		return
	}
	if r.Header.Get(modulekit.TimestampHeader) == "" || !strings.HasPrefix(r.Header.Get(modulekit.SignatureHeader), "t=") || modulekit.VerifyWebhookHeaders(f.secret, r.Header, raw, time.Now(), 0) != nil {
		http.Error(w, "invalid timestamped signature", http.StatusUnauthorized)
		return
	}
	var transport struct {
		ID         string          `json:"id"`
		Contract   string          `json:"contract"`
		ConsumerID string          `json:"consumer_id"`
		Action     string          `json:"action"`
		OccurredAt string          `json:"occurred_at"`
		Payload    json.RawMessage `json:"payload"`
	}
	if err := json.Unmarshal(raw, &transport); err != nil {
		http.Error(w, "bad transport", http.StatusBadRequest)
		return
	}
	var ev map[string]any
	if err := json.Unmarshal(transport.Payload, &ev); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if transport.ConsumerID != fixtureID || transport.ID == "" || transport.ID != ev["event_id"] || transport.Contract != ev["contract"] || transport.OccurredAt != ev["occurred_at"] || transport.Action != transport.Contract+"."+fmt.Sprint(ev["event"]) || ev["data"] == nil {
		http.Error(w, "contract envelope mismatch", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.events = append(f.events, ev)
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"handled":true}`)
}

func (f *fixtureConsumer) Events() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]map[string]any, len(f.events))
	copy(out, f.events)
	return out
}

func (f *fixtureConsumer) Clear() {
	f.mu.Lock()
	f.events = nil
	f.mu.Unlock()
}

func (f *fixtureConsumer) Count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.events)
}

// newKit starts the core, fake Zoom, phone-zoom and phone-fixture servers, and builds
// both signed packages without installing them.
func newKit(t *testing.T) *kit {
	t.Helper()
	c := coretest.New(t)
	fake := fakezoom.Start(t, fakezoom.Config{TokenExpiresIn: 3600})
	fake.RecordRequests()
	cons := &fixtureConsumer{}
	share := startShareServer(t)
	creds := testCreds{
		AccountID:     uuid.NewString(),
		ClientID:      uuid.NewString(),
		ClientSecret:  uuid.NewString(),
		WebhookSecret: uuid.NewString(),
	}
	k := &kit{Core: c, t: t, logs: &syncBuffer{}, fake: fake, cons: cons, creds: creds, sms: &smsConsumer{}, share: share}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("module log:\n%s", k.logs.String())
		}
	})

	c.Serve(phonezoom.ID, func(m coretest.Module) http.Handler {
		client := zoomAndCoreClient(fake, m.CoreURL, share.URL)
		k.faults = &faultHTTP{base: client.Transport}
		client.Transport = k.faults
		srv := phonezoom.New(phonezoom.Config{
			Core:            m.CoreURL,
			Token:           m.Token,
			WebhookSecret:   m.WebhookSecret,
			DB:              m.DB,
			HTTP:            client,
			Log:             log.New(k.logs, "", 0),
			ZoomAPIBase:     fake.URL + "/v2",
			ZoomOAuthBase:   fake.URL,
			DownloadOrigins: []string{fake.URL},
			ShareOrigin:     share.URL,
		})
		k.server = srv
		k.moduleSecret = m.WebhookSecret
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); srv.RunWorker(ctx) }()
		var once sync.Once
		k.stopWorker = func() { once.Do(func() { cancel(); <-done }) }
		t.Cleanup(k.stopWorker)
		return srv.Handler()
	})
	c.Serve(fixtureID, func(m coretest.Module) http.Handler {
		cons.secret = m.WebhookSecret
		return cons.Handler()
	})
	c.Serve(smsFixtureID, func(m coretest.Module) http.Handler {
		return k.sms.Handler(m)
	})

	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	k.priv = priv
	k.signed, _, err = modulekit.BuildInstallable(priv, shipped(t))
	if err != nil {
		t.Fatal(err)
	}
	k.fixture, err = modulekit.Build(priv, fixtureFiles())
	if err != nil {
		t.Fatal(err)
	}
	k.smsFixture, err = modulekit.Build(priv, smsFixtureFiles())
	if err != nil {
		t.Fatal(err)
	}
	c.TrustKey("phone-zoom acceptance key", pub)

	r := c.NewClient().Do("GET", "/api/v1/openapi.json", nil)
	if r.Code != http.StatusOK {
		t.Fatalf("openapi: %d", r.Code)
	}
	if err := json.Unmarshal([]byte(r.Body), &k.api); err != nil {
		t.Fatal(err)
	}
	return k
}

// installed installs phone-zoom and phone-fixture, approves both, links contracts and
// writes Zoom settings.
func installed(t *testing.T) *kit {
	t.Helper()
	k := newKit(t)
	k.Install(k.signed)
	k.Install(k.fixture)
	k.ApproveAll(phonezoom.ID)
	k.ApproveAll(fixtureID)
	k.linkContracts()
	k.putZoomSettings()
	return k
}

func (k *kit) linkContracts() {
	k.t.Helper()
	for _, contract := range []string{"phone.provider.v1", "meetings.provider.v1"} {
		k.Admin.Must(http.StatusCreated, "POST", "/api/v1/modules/contract-links", map[string]any{
			"contract":    contract,
			"consumer_id": fixtureID,
			"provider_id": phonezoom.ID,
		})
	}
}

func (k *kit) putZoomSettings() {
	k.t.Helper()
	k.Admin.Must(http.StatusOK, "PUT", "/api/v1/modules/"+phonezoom.ID+"/settings", map[string]string{
		"zoom_account_id":     k.creds.AccountID,
		"zoom_client_id":      k.creds.ClientID,
		"zoom_client_secret":  k.creds.ClientSecret,
		"zoom_webhook_secret": k.creds.WebhookSecret,
		// Explicit fixture polling cadence; production inherits the manifest default.
		"inbox_retry_seconds": "1",
	})
}

func shipped(t *testing.T) map[string][]byte {
	t.Helper()
	f, err := phonezoom.Files()
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func fixtureFiles() map[string][]byte {
	return map[string][]byte{
		modulekit.ManifestFile: []byte(`id: phone
name: Phone Fixture
version: "1.0.0"
author: Chariton Media
homepage: https://example.test/phone-fixture
license: Same as Togavsu
price: Free
container:
  image: ghcr.io/charitonmedia/togavsu-phone-fixture
  digest: sha256:0000000000000000000000000000000000000000000000000000000000000000
  port: 8080
  events: /events
consumes:
  - contract: phone.provider.v1
  - contract: meetings.provider.v1
permissions:
  - scope: contracts:call
    reason: Call phone and meetings providers in acceptance tests.
  - scope: calendar:write
    reason: Fixture phone consumer writes returned join links on core calendar events.
  - scope: events:read
    reason: Receive contract event deliveries from linked providers.
tabs:
  - id: home
    title: Fixture
    placement: home
    path: /home
`),
	}
}

// has reports whether the core serves the operation at method and path.
func (k *kit) has(method, path string) bool {
	paths, _ := k.api["paths"].(map[string]any)
	ops, _ := paths[path].(map[string]any)
	_, ok := ops[strings.ToLower(method)]
	return ok
}

// needs fails the test unless the pinned core has every CORE item named.
func (k *kit) needs(items ...string) {
	k.t.Helper()
	for _, item := range items {
		if !k.landed(item) {
			k.t.Fatalf("pinned core lacks required %s", item)
		}
	}
}

func (k *kit) landed(item string) bool {
	switch item {
	case "CORE-07":
		return k.has("POST", "/hooks/{module_id}/{hook_id}")
	case "CORE-31":
		return k.has("POST", "/api/v1/modules/contract-links") &&
			k.has("POST", "/api/v1/modules/contracts/{contract}/{operation}") &&
			k.has("POST", "/api/v1/modules/contracts/{contract}/events")
	}
	return false
}

func (k *kit) want(r coretest.Resp, code int) coretest.Resp {
	k.t.Helper()
	if r.Code != code {
		k.t.Fatalf("status %d, want %d: %s", r.Code, code, r.Body)
	}
	return r
}

func (k *kit) decode(r coretest.Resp, v any) {
	k.t.Helper()
	if err := json.Unmarshal([]byte(r.Body), v); err != nil {
		k.t.Fatalf("not JSON (%d): %s", r.Code, r.Body)
	}
}

func (k *kit) moduleCount(q string, args ...any) int {
	k.t.Helper()
	var n int
	if err := k.ModuleDB(phonezoom.ID).QueryRow(q, args...).Scan(&n); err != nil {
		k.t.Fatalf("%s: %v", q, err)
	}
	return n
}

// signZoom builds Zoom's x-zm-signature over raw body for timestamp ts.
func signZoom(body []byte, secret, ts string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("v0:" + ts + ":" + string(body)))
	return "v0=" + hex.EncodeToString(mac.Sum(nil))
}

// postZoomHook POSTs body to the core's inbound Zoom webhook with optional sig/ts.
// Empty sig or ts are omitted so missing-header paths can be exercised.
func (k *kit) postZoomHook(body []byte, sig, ts string) coretest.Resp {
	k.t.Helper()
	headers := []string{"Content-Type", "application/json"}
	if sig != "" {
		headers = append(headers, "x-zm-signature", sig)
	}
	if ts != "" {
		headers = append(headers, "x-zm-request-timestamp", ts)
	}
	return k.NewClient().Raw("POST", "/hooks/"+phonezoom.ID+"/zoom", body, headers...)
}

// postZoomSigned posts a fresh, correctly signed Zoom webhook body.
func (k *kit) postZoomSigned(body []byte) coretest.Resp {
	k.t.Helper()
	ts := strconv.FormatInt(time.Now().UTC().Unix(), 10)
	return k.postZoomHook(body, signZoom(body, k.creds.WebhookSecret, ts), ts)
}

// deliverAndWait pumps contract deliveries to phone-fixture and waits until at least
// want events are recorded. There is no deadline; t is the running test (use the
// subtest when inside t.Run so a failure does not abort sibling cases).
func (k *kit) deliverAndWait(t *testing.T, want int) {
	t.Helper()

	for {
		k.DeliverEvents()
		if k.cons.Count() >= want {
			return
		}

		time.Sleep(20 * time.Millisecond)
	}
}

// callContract calls a provider operation through the fixture's module token.
func (k *kit) callContract(contract, op string, input any) coretest.Resp {
	k.t.Helper()
	in, err := json.Marshal(input)
	if err != nil {
		k.t.Fatal(err)
	}
	body := map[string]any{
		"request_id": uuid.New().String(),
		"input":      json.RawMessage(in),
	}
	return k.ModuleClient(fixtureID).Do("POST", "/api/v1/modules/contracts/"+contract+"/"+op, body)
}

// zoomAndCoreClient allows Zoom traffic only to the fake, core API traffic to the
// core's host and share-link reads to the local share server. Production Zoom
// hosts are refused (MOD-ZOM-07).
func zoomAndCoreClient(fake *fakezoom.Server, coreURL string, extra ...string) *http.Client {
	u, err := url.Parse(coreURL)
	if err != nil {
		panic(err)
	}
	fakeU, err := url.Parse(fake.URL)
	if err != nil {
		panic(err)
	}
	hosts := []string{fakeU.Host, u.Host}
	for _, e := range extra {
		eu, err := url.Parse(e)
		if err != nil {
			panic(err)
		}
		hosts = append(hosts, eu.Host)
	}
	return &http.Client{Transport: &hostAllow{hosts: hosts}}
}

type hostAllow struct {
	hosts []string
}

func (g *hostAllow) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL == nil {
		return nil, fmt.Errorf("acceptance: refuse request with nil URL")
	}
	for _, h := range g.hosts {
		if hostTwinOK(h, req.URL.Host) {
			return http.DefaultTransport.RoundTrip(req)
		}
	}
	return nil, fmt.Errorf("acceptance: refuse host %q (allowed %v)", req.URL.Host, g.hosts)
}

func hostTwinOK(allowed, got string) bool {
	if got == allowed {
		return true
	}
	ah, ap, errA := net.SplitHostPort(allowed)
	gh, gp, errG := net.SplitHostPort(got)
	if errA != nil || errG != nil || ap != gp {
		return false
	}
	a, b := strings.ToLower(ah), strings.ToLower(gh)
	if a == b {
		return true
	}
	pair := map[string]bool{"127.0.0.1": true, "localhost": true}
	return pair[a] && pair[b]
}

// faultHTTP fails before a core push is accepted, to prove durable retry behavior.
type faultHTTP struct {
	base          http.RoundTripper
	mu            sync.Mutex
	failPushes    int
	failOnAttempt int
	failSettings  bool
	attempts      int
	settingsReads int
}

func (f *faultHTTP) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	if r.Method == http.MethodGet && r.URL.Path == "/api/v1/modules/phone-zoom/settings" {
		f.settingsReads++
	}
	fail := false
	if strings.HasSuffix(r.URL.Path, "/events") && strings.Contains(r.URL.Path, "/contracts/") {
		f.attempts++
		if f.failOnAttempt == f.attempts {
			fail = true
		}
		if f.failPushes > 0 {
			f.failPushes--
			fail = true
		}
	}
	if f.failSettings && (strings.HasSuffix(r.URL.Path, "/settings") || strings.HasSuffix(r.URL.Path, "/own-settings")) {
		fail = true
	}
	f.mu.Unlock()
	if fail {
		return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader(`{}`)), Header: make(http.Header)}, nil
	}
	return f.base.RoundTrip(r)
}
