package control

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/mmgghh/ssh-proxy/internal/profile"
	"github.com/mmgghh/ssh-proxy/internal/supervisor"
)

type Server struct {
	Manager  *supervisor.Manager
	Importer profile.Importer
}

type connectionKey struct{}

type api struct {
	Server
	previews  previewCache
	resolving chan struct{}
	watchers  chan struct{}
	edits     sync.Mutex // Serialize compare-and-save with edits and baseline refreshes.
}

// Serve accepts operations until ctx is cancelled. The caller owns the Socket
// and Manager and shuts down the Manager before releasing the daemon lock.
func (s Server) Serve(ctx context.Context, socket *Socket) error {
	handler := &api{
		Server: s, resolving: make(chan struct{}, 4), watchers: make(chan struct{}, 16),
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	httpServer := &http.Server{
		Handler:     handler,
		BaseContext: func(net.Listener) context.Context { return ctx },
		ConnContext: func(ctx context.Context, conn net.Conn) context.Context {
			return context.WithValue(ctx, connectionKey{}, conn.(*net.UnixConn))
		},
		ReadHeaderTimeout: 2 * time.Second,
		ReadTimeout:       5 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	httpServer.SetKeepAlivesEnabled(false)
	stopped := make(chan error, 1)
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				// The canceled request contexts stop active streams and SSH
				// resolution before the daemon releases its runtime lock.
				drain, done := context.WithTimeout(context.Background(), 6*time.Second)
				err := httpServer.Shutdown(drain)
				done()
				if err != nil {
					_ = httpServer.Close()
				}
				stopped <- err
				return
			case now := <-ticker.C:
				handler.previews.expire(now)
			}
		}
	}()
	err := httpServer.Serve(socket.listener)
	cancel()
	shutdownErr := <-stopped
	if errors.Is(err, http.ErrServerClosed) {
		return shutdownErr
	}
	return err
}

func (a *api) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn := r.Context().Value(connectionKey{}).(*net.UnixConn)
	if err := checkPeer(conn); err != nil {
		_ = conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
		writeError(w, http.StatusForbidden, err)
		return
	}
	if r.URL.Path == "/v1/watch" && r.Method == http.MethodGet {
		a.watch(w, r, conn)
		return
	}
	w = deadlineWriter{w, conn}
	switch {
	case r.URL.Path == "/v1/profiles":
		a.profiles(w, r)
	case r.URL.Path == "/v1/profile-export" && r.Method == http.MethodPost:
		var selectors []string
		if err := readJSON(w, r, &selectors); err != nil {
			writeOperation(w, err)
			return
		}
		bundle, err := a.Manager.ExportProfiles(selectors)
		if err != nil {
			writeOperation(w, err)
			return
		}
		writeJSON(w, http.StatusOK, bundle)
	case r.URL.Path == "/v1/profile-import" && r.Method == http.MethodPost:
		bundle, err := profile.DecodeBundle(r.Body)
		if err == nil {
			err = a.Manager.ImportProfiles(bundle)
		}
		writeOperation(w, err)
	case r.URL.Path == "/v1/profile-selector" && r.Method == http.MethodGet:
		view, err := a.Manager.Resolve(r.URL.Query().Get("profile"))
		if err != nil {
			writeOperation(w, err)
			return
		}
		writeJSON(w, http.StatusOK, makeView(view))
	case r.URL.Path == "/v1/preview" && r.Method == http.MethodPost:
		a.preview(w, r)
	case r.URL.Path == "/v1/apply" && r.Method == http.MethodPost:
		a.apply(w, r)
	case strings.HasPrefix(r.URL.Path, "/v1/profiles/"):
		a.oneProfile(w, r)
	default:
		writeError(w, http.StatusNotFound, errors.New("unknown control operation"))
	}
}

type deadlineWriter struct {
	http.ResponseWriter
	conn net.Conn
}

func (w deadlineWriter) WriteHeader(status int) {
	// Allow time to compute a preview before starting its reply deadline.
	_ = w.conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
	w.ResponseWriter.WriteHeader(status)
}

func (a *api) views() []View {
	base := a.Manager.List()
	result := make([]View, 0, len(base))
	for _, view := range base {
		result = append(result, makeView(view))
	}
	return result
}

func (a *api) profiles(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, a.views())
	case http.MethodPost:
		var in registration
		if err := readJSON(w, r, &in); err != nil {
			writeOperation(w, err)
			return
		}
		p, err := a.Manager.RegisterDestination(in.Name, in.Connection, in.Overrides, in.Destination)
		if err != nil {
			writeOperation(w, err)
			return
		}
		view, err := a.Manager.Status(p.ID)
		if err != nil {
			writeOperation(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, makeView(view))
	default:
		writeMethod(w)
	}
}

func (a *api) oneProfile(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/v1/profiles/")
	idText, action, hasAction := strings.Cut(rest, "/")
	if idText == "" || (hasAction && action == "") || strings.Contains(action, "/") {
		writeError(w, http.StatusNotFound, errors.New("unknown profile operation"))
		return
	}
	id := profile.ID(idText)
	switch {
	case action == "" && r.Method == http.MethodGet:
		view, err := a.Manager.Status(id)
		if err != nil {
			writeOperation(w, err)
			return
		}
		writeJSON(w, http.StatusOK, makeView(view))
	case action == "" && r.Method == http.MethodPut:
		var in edit
		if err := readJSON(w, r, &in); err != nil {
			writeOperation(w, err)
			return
		}
		a.editProfile(w, id, in)
	case action == "" && r.Method == http.MethodDelete:
		writeOperation(w, a.Manager.Delete(id))
	case action == "history" && r.Method == http.MethodGet:
		events, err := a.Manager.History(id)
		if err != nil {
			writeOperation(w, err)
			return
		}
		if events == nil {
			events = []supervisor.Event{}
		}
		writeJSON(w, http.StatusOK, events)
	case (action == "on" || action == "off") && r.Method == http.MethodPost:
		writeOperation(w, a.Manager.SetDesired(id, action == "on"))
	case action == "reconnect" && r.Method == http.MethodPost:
		writeOperation(w, a.Manager.Reconnect(id))
	default:
		writeMethod(w)
	}
}

func (a *api) editProfile(w http.ResponseWriter, id profile.ID, in edit) {
	a.edits.Lock()
	defer a.edits.Unlock()
	if in.Revision != "" {
		current, err := a.Manager.Status(id)
		if err != nil {
			writeOperation(w, err)
			return
		}
		if in.Revision != revision(current.Profile) {
			writeError(w, http.StatusConflict, errors.New("profile changed since it was opened; reload and retry the edit"))
			return
		}
	}
	writeOperation(w, a.Manager.Edit(id, in.Name, in.Overrides))
}

func readJSON(w http.ResponseWriter, r *http.Request, value any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return errors.New("expected one JSON value per request")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, apiError{Message: err.Error()})
}

func writeMethod(w http.ResponseWriter) {
	writeError(w, http.StatusMethodNotAllowed, errors.New("method is not supported for this operation"))
}

func writeOperation(w http.ResponseWriter, err error) {
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, supervisor.ErrNotFound):
		writeError(w, http.StatusNotFound, err)
	case errors.Is(err, supervisor.ErrDisabled), errors.Is(err, supervisor.ErrAmbiguous),
		errors.Is(err, profile.ErrImportStale), errors.Is(err, profile.ErrNameConflict):
		writeError(w, http.StatusConflict, err)
	case errors.Is(err, supervisor.ErrClosed):
		writeError(w, http.StatusServiceUnavailable, err)
	default:
		writeError(w, http.StatusBadRequest, err)
	}
}

type savedPreview struct {
	preview profile.ImportPreview
	expires time.Time
}

const (
	previewCapacity = 32
	previewLifetime = 10 * time.Minute
)

type previewCache struct {
	mu      sync.Mutex
	entries map[profile.ID]savedPreview
}

func (c *previewCache) expire(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.expireLocked(now)
}

func (c *previewCache) expireLocked(now time.Time) {
	for token, entry := range c.entries {
		if !now.Before(entry.expires) {
			delete(c.entries, token)
		}
	}
}

func (c *previewCache) insert(token profile.ID, preview profile.ImportPreview, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.expireLocked(now)
	if c.entries == nil {
		c.entries = make(map[profile.ID]savedPreview)
	}
	if len(c.entries) >= previewCapacity {
		var oldest profile.ID
		for key, entry := range c.entries {
			if oldest == "" || entry.expires.Before(c.entries[oldest].expires) {
				oldest = key
			}
		}
		delete(c.entries, oldest)
	}
	c.entries[token] = savedPreview{preview: preview, expires: now.Add(previewLifetime)}
}

func (c *previewCache) take(token profile.ID, now time.Time) (profile.ImportPreview, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.expireLocked(now)
	entry, ok := c.entries[token]
	delete(c.entries, token)
	return entry.preview, ok
}
