// Package texting is the Texting module for Togavsu: firm numbers, client texts filed on
// the right matter, consent and opt-out, quiet hours, event and invoice reminders, and the
// sms.send.v1 contract for other modules. Providers carry the messages through
// sms.provider.v1; this module talks to no phone company itself.
package texting

import (
	"context"
	"database/sql"
	"embed"
	"io"
	"io/fs"
	"log"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ID is the module id from the manifest.
const ID = "texting"

// Version is the module version from the manifest.
const Version = "1.0.3"

// Prefix is where the core serves the module's pages.
const Prefix = "/m/" + ID

//go:embed package
var packageFS embed.FS

//go:embed pages
var pagesFS embed.FS

// Files returns the package files (manifest, pending and migrations) by package path.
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
	// SkewSeconds is how far a webhook timestamp may be from the module's clock; zero
	// means five minutes.
	SkewSeconds int
	Log         *log.Logger
}

// Server is the module's HTTP server and inbox processor.
type Server struct {
	c    Config
	tick sync.Mutex
	// guardMu and guarded track the database guards (guards.go), added once per process.
	guardMu sync.Mutex
	guarded bool
	// guardFailed is set while the last try to add the guards failed; the health check
	// then reports the module unhealthy. It is read without guardMu, so /healthz never
	// waits on a guard install or a database that hangs.
	guardFailed atomic.Bool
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
	return &Server{c: c}
}

func (s *Server) now() time.Time { return s.c.Now().UTC() }

// Handler serves every page, JSON endpoint, the event webhook and the sms.send.v1 operation.
func (s *Server) Handler() http.Handler {
	m := http.NewServeMux()
	for _, rt := range s.routes() {
		m.HandleFunc(rt.Method+" "+rt.Path, rt.handler)
	}
	m.HandleFunc("POST /events", s.events)
	m.HandleFunc("POST /contracts/sms/send", s.smsSend)
	m.HandleFunc("GET /healthz", s.healthz)
	m.HandleFunc("GET /static/{name}", s.static)
	// The setup bar's and Customize buttons' forms (layouts.go).
	m.HandleFunc("POST /layout/{action}", s.layoutForms)
	return m
}

// Run works the inbox, due texts, due reminders and expired pictures every 15 seconds,
// as Unified's processor did, until ctx ends.
func (s *Server) Run(ctx context.Context) {
	every := nanosPerSecond * time.Duration(processEverySeconds)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		s.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Tick runs one pass of the processor. Tests call it with a controlled clock.
func (s *Server) Tick(ctx context.Context) {
	s.tick.Lock()
	defer s.tick.Unlock()
	err := s.ensureGuards(ctx)
	if err != nil {
		s.c.Log.Printf("texting: record guards: %v", err)
	}
	s.guardFailed.Store(err != nil)
	for _, step := range []struct {
		name string
		fn   func(context.Context) error
	}{
		{"inbox", s.processInbox},
		{"scheduled texts", s.sendDue},
		{"reminders", s.runReminders},
		{"pictures", s.expireMedia},
		{"picture confirmations", s.confirmOwedMedia},
		{"spam", s.deleteOldUnlinked},
		{"records", s.fileDue},
		{"daily", s.daily},
		{"cleanup", s.pruneInbox},
	} {
		if err := step.fn(ctx); err != nil {
			s.c.Log.Printf("texting: %s: %v", step.name, err)
		}
	}
}

// healthz answers ok, or 503 while the database guards that keep texts on a matter from
// being deleted or changed couldn't be added (guards.go). The details are in the log.
func (s *Server) healthz(w http.ResponseWriter, _ *http.Request) {
	if s.guardFailed.Load() {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, "unhealthy: Texting couldn't add the database guards that keep texts on a matter from being deleted or changed; they are tried again on every pass")
		return
	}
	_, _ = io.WriteString(w, "ok")
}
