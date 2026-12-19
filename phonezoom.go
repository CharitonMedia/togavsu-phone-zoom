// Package phonezoom is the Zoom Phone and Meetings provider module for Togavsu.
// It feeds phone.provider.v1 and meetings.provider.v1; it never talks to the phone
// module by address.
package phonezoom

import (
	"context"
	"database/sql"
	"embed"
	"github.com/CharitonMedia/togavsu/pkg/modulekit"
	"io"
	"io/fs"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/CharitonMedia/togavsu-phone-zoom/internal/zoom"
)

// ID is the module id from the manifest.
const ID = "phone-zoom"

// Version is the module version from the manifest.
const Version = "1.2.1"

// Prefix is where the core serves the module's pages.
const Prefix = "/m/" + ID

//go:embed package
var packageFS embed.FS

//go:embed pages
var pagesFS embed.FS

// Files returns the package files (manifest and migrations) by package path.
func Files() (map[string][]byte, error) {
	out := map[string][]byte{}
	err := fs.WalkDir(packageFS, "package", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := packageFS.ReadFile(p)
		if err != nil {
			return err
		}
		out[strings.TrimPrefix(p, "package/")] = b
		return nil
	})
	return out, err
}

// Config is what the container gets: the core's address, its secrets and its own DB.
type Config struct {
	Core          string
	Token         string
	WebhookSecret string
	DB            *sql.DB
	HTTP          *http.Client
	Now           func() time.Time
	Log           *log.Logger

	// ZoomAPIBase is the Zoom REST root (…/v2). Empty uses Zoom's production host.
	ZoomAPIBase string
	// ZoomOAuthBase is the Zoom OAuth host. Empty uses Zoom's production host.
	ZoomOAuthBase string
	// DownloadOrigins replaces the production HTTPS zoom.us domain allowlist in tests.
	// Each entry is an exact origin; loopback HTTP origins are for the local fake.
	DownloadOrigins []string
	// ShareOrigin is where CORE-44 file share links are read. Empty uses Core: a
	// share link names the firm's public domain, but the module reads its path
	// from the core's own address and never contacts another host.
	ShareOrigin string
	// SoftphoneEmbedURL overrides the Smart Embed descriptor in local tests.
	SoftphoneEmbedURL string

	// ContractCallMaxBytes overrides the core runtime limit reader for isolated tests.
	// By default it reads modules.contract_call_max_bytes using this module’s bearer.
	ContractCallMaxBytes func(context.Context) (int64, error)
}

// Server is the module's HTTP server.
type Server struct {
	c Config

	tokenMu sync.Mutex
	token   string
	expiry  time.Time
}

// New returns the server.
func New(c Config) *Server {
	if c.HTTP == nil {
		c.HTTP = http.DefaultClient
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Log == nil {
		c.Log = log.New(io.Discard, "", zero)
	}
	if c.ZoomAPIBase == "" {
		c.ZoomAPIBase = defaultZoomAPIBase
	}
	if c.ZoomOAuthBase == "" {
		c.ZoomOAuthBase = defaultZoomOAuthBase
	}
	s := &Server{c: c}
	if s.c.ContractCallMaxBytes == nil {
		s.c.ContractCallMaxBytes = s.contractCallMaxBytes
	}
	return s
}

func (s *Server) now() time.Time { return s.c.Now() }

// softphoneDescriptor returns the Soft Embed descriptor, with Config overrides.
func (s *Server) softphoneDescriptor() zoom.SoftphoneDescriptor {
	d := zoom.Descriptor()
	if s.c.SoftphoneEmbedURL != "" {
		d.EmbedURL = s.c.SoftphoneEmbedURL
	}
	d.AllowedOrigin = zoom.Origin(d.EmbedURL)
	return d
}

// Handler serves every page, JSON endpoint, contract operation and webhook.
func (s *Server) Handler() http.Handler {
	m := http.NewServeMux()
	for _, rt := range s.routes() {
		m.HandleFunc(rt.Method+" "+rt.Path, rt.handler)
	}
	// The setup bar and Customize forms; the core changes only the viewer's layout.
	m.Handle("/layout/", modulekit.LayoutFormHandler(s.layoutClient()))
	m.HandleFunc("POST /hooks/zoom", s.zoomHook)
	m.HandleFunc("POST /events", s.events)
	m.HandleFunc("POST /contracts/phone/artifact", s.contractPhoneArtifact)
	m.HandleFunc("POST /contracts/phone/transcript", s.contractPhoneTranscript)
	m.HandleFunc("POST /contracts/phone/softphone", s.contractPhoneSoftphone)
	m.HandleFunc("POST /contracts/phone/place_call", s.contractPhonePlaceCall)
	m.HandleFunc("POST /contracts/phone/staff_mapping", s.contractPhoneStaffMapping)
	m.HandleFunc("POST /contracts/phone/backfill", s.contractPhoneBackfill)
	m.HandleFunc("POST /contracts/meetings/artifact", s.contractMeetingsArtifact)
	m.HandleFunc("POST /contracts/meetings/transcript", s.contractMeetingsTranscript)
	m.HandleFunc("POST /contracts/meetings/summary", s.contractMeetingsSummary)
	m.HandleFunc("POST /contracts/meetings/create_meeting_link", s.contractMeetingsCreateLink)
	m.HandleFunc("POST /contracts/meetings/staff_mapping", s.contractMeetingsStaffMapping)
	m.HandleFunc("POST /contracts/sms/numbers", s.contractSMSNumbers)
	m.HandleFunc("POST /contracts/sms/send", s.contractSMSSend)
	m.HandleFunc("POST /contracts/sms/media", s.contractSMSMedia)
	m.HandleFunc("POST /contracts/sms/media_filed", s.contractSMSMediaFiled)
	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
	m.HandleFunc("GET /static/{name}", s.static)
	return m
}
