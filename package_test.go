package phonezoom

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strings"
	"testing"
)

func manifest(t *testing.T) string {
	t.Helper()
	files, err := Files()
	if err != nil {
		t.Fatal(err)
	}
	m, ok := files["togavsu-module.yaml"]
	if !ok {
		t.Fatal("no togavsu-module.yaml in the package")
	}
	return string(m)
}

func TestPackageFiles(t *testing.T) {
	files, err := Files()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	want := "migrations/0001_inbox.sql migrations/0002_contract_sender.sql migrations/0003_sms_send_outages.sql migrations/0004_carrier_records.sql migrations/0005_sms_media_gone.sql migrations/0006_one_time_work.sql pending.yaml togavsu-module.yaml"
	if got := strings.Join(names, " "); got != want {
		t.Fatalf("package files:\n%s\nwant\n%s", got, want)
	}
}

func TestManifestShape(t *testing.T) {
	m := manifest(t)
	for _, want := range []string{"id: phone-zoom\n", `version: "` + Version + `"`, "author: Chariton Media", "license: Same as Togavsu", "price: Free",
		"homepage: https://github.com/CharitonMedia/togavsu-phone-zoom", "events: /events", "phone.provider.v1", "meetings.provider.v1"} {
		if !strings.Contains(m, want) {
			t.Errorf("manifest lacks %q", want)
		}
	}
	if n := strings.Count(m, "  - scope: "); n != 6 {
		t.Errorf("%d scopes, want 6", n)
	}
	// Without both layout scopes the core refuses a read and answers a change with
	// no arrangement.
	for _, scope := range []string{"layouts:read", "layouts:write"} {
		if !strings.Contains(m, "  - scope: "+scope+"\n") {
			t.Errorf("manifest lacks scope %s", scope)
		}
	}
	for _, k := range []string{"zoom_account_id", "zoom_client_id", "zoom_client_secret", "zoom_webhook_secret"} {
		if !strings.Contains(m, "key: "+k) {
			t.Errorf("setting %s missing", k)
		}
	}
	if !strings.Contains(m, "path: /hooks/zoom") {
		t.Error("inbound webhook path")
	}
	if !strings.Contains(m, "heading: Zoom") {
		t.Error("help heading")
	}
}

func TestManifestPathsServed(t *testing.T) {
	_ = manifest(t)
	h := New(Config{}).Handler()
	// Tab, events and inbound hooks — not contract operation paths (POST-only).
	checks := []struct{ method, path string }{
		{http.MethodGet, "/setup"},
		{http.MethodPost, "/events"},
		{http.MethodPost, "/hooks/zoom"},
	}
	for _, c := range checks {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(c.method, c.path, nil))
		if c.path == "/hooks/zoom" {
			if rec.Code == http.StatusNotFound {
				t.Errorf("%s %s = 404", c.method, c.path)
			}
			continue
		}
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s = %d, want 401", c.method, c.path, rec.Code)
		}
	}
}

func TestMigrationRules(t *testing.T) {
	files, _ := Files()
	coreFK := regexp.MustCompile(`REFERENCES core\.[a-z_]+ \(id\)( ON DELETE [A-Z ]+)?`)
	for name, b := range files {
		if !strings.HasPrefix(name, "migrations/") {
			continue
		}
		var stmts []string
		for _, line := range strings.Split(string(b), "\n") {
			if i := strings.Index(line, "--"); i >= 0 {
				line = line[:i]
			}
			stmts = append(stmts, line)
		}
		for _, st := range strings.Split(strings.Join(stmts, "\n"), ";") {
			st = strings.TrimSpace(st)
			if st == "" {
				continue
			}
			if !regexp.MustCompile(`^CREATE (TABLE|INDEX|UNIQUE INDEX|VIEW) `).MatchString(st) {
				t.Errorf("%s: statement %q", name, st[:min(40, len(st))])
			}
		}
		for _, fk := range coreFK.FindAllStringSubmatch(string(b), -1) {
			if fk[1] != " ON DELETE RESTRICT" {
				t.Errorf("%s: %s", name, fk[0])
			}
		}
	}
}
