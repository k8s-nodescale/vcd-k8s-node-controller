package mgmt

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"html"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

//go:embed ui.html
var uiFS embed.FS

//go:embed login.html
var loginFS embed.FS

// Server is the HTTP surface. It only ever edits the K8sWorkerPool object, so
// the page can do nothing an operator could not do with kubectl - and the
// controller stays the only thing that talks to vCD.
type Server struct {
	Client    client.Client
	Collector *Collector
	// Auth is the account list read from the Secret. Nil means no
	// authentication at all, which only a local run should do.
	Auth *Authenticator
	// PathPrefix is where the ingress mounts the page, /nodescale-ui by
	// default. Everything the server answers lives under it, so the ingress
	// needs no rewrite.
	PathPrefix string
	// Release is the version the page prints in its header, injected into the
	// HTML at serve time. Empty means "dev".
	Release string

	// cluster is the kubeadm cluster name, read once.
	clusterOnce sync.Once
	cluster     string
}

// prefix is the path prefix in the one form the mux accepts.
func (s *Server) prefix() string {
	p := strings.TrimSuffix(strings.TrimSpace(s.PathPrefix), "/")
	if p == "" {
		return ""
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return p
}

// Handler is the whole surface, prefix included.
func (s *Server) Handler() http.Handler {
	p := s.prefix()
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+p+"/{$}", s.index)
	mux.HandleFunc("GET "+p+"/healthz", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("GET "+p+"/login", s.loginPage)
	mux.HandleFunc("POST "+p+"/api/login", s.postLogin)
	mux.HandleFunc("POST "+p+"/api/logout", s.postLogout)
	mux.HandleFunc("GET "+p+"/api/me", s.me)
	mux.HandleFunc("GET "+p+"/api/pools", s.listPools)
	mux.HandleFunc("GET "+p+"/api/pools/{name}", s.getPool)
	mux.HandleFunc("POST "+p+"/api/pools/{name}/replicas", s.postReplicas)
	mux.HandleFunc("POST "+p+"/api/pools/{name}/flavor", s.postFlavor)
	mux.HandleFunc("POST "+p+"/api/pools/{name}/delete-workers", s.postDeleteWorkers)
	mux.HandleFunc("POST "+p+"/api/pools/{name}/reconcile-profile", s.postReconcileProfile)
	mux.HandleFunc("POST "+p+"/api/pools/{name}/disks", s.postDisks)
	mux.HandleFunc("POST "+p+"/api/pools/{name}/cpu-per-core", s.postCPUPerCore)
	mux.HandleFunc("POST "+p+"/api/pools/{name}/refresh-capacity", s.postRefreshCapacity)
	mux.HandleFunc("POST "+p+"/api/pools/{name}/preflight", s.postPreflight)
	if p != "" {
		mux.HandleFunc("GET "+p, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, p+"/", http.StatusFound)
		})
	}
	return s.withAuth(mux)
}

// me tells the page who it is talking to: a viewer gets a read-only page, and
// the header shows the name. When authentication is off the role is admin and
// the page says so, because everything really is allowed.
func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFrom(r.Context())
	auth := s.Auth != nil && !s.Auth.Disabled
	role := string(actor.Role)
	if !auth {
		role = string(RoleAdmin)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"username": actor.Username,
		"role":     role,
		"auth":     auth,
		"cluster":  s.clusterName(r.Context()),
	})
}

// index serves the page with its own prefix baked in.
func (s *Server) index(w http.ResponseWriter, r *http.Request) {
	page, err := uiFS.ReadFile("ui.html")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	out := strings.ReplaceAll(string(page), "__PREFIX__", s.prefix())
	release := s.Release
	if release == "" {
		release = "dev"
	}
	out = strings.ReplaceAll(out, "__VERSION__", html.EscapeString(release))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = io.WriteString(w, out)
}

// loginPage serves the form. A browser that already holds a session goes back
// to the page instead of signing in twice.
func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	if s.Auth != nil && !s.Auth.Disabled {
		if _, ok := s.actorFromSession(r); ok {
			http.Redirect(w, r, s.prefix()+"/", http.StatusFound)
			return
		}
	}
	s.renderLogin(w, http.StatusOK, safeNext(s.prefix(), r.URL.Query().Get("next")), "")
}

// postLogin checks the form, sets the cookie and sends the browser on to the
// page it asked for. The password never appears in a URL or a log.
func (s *Server) postLogin(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.renderLogin(w, http.StatusBadRequest, s.prefix()+"/", "The form could not be read.")
		return
	}
	name := strings.TrimSpace(r.PostFormValue("username"))
	next := safeNext(s.prefix(), r.PostFormValue("next"))
	if s.Auth == nil || s.Auth.Disabled {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	role, ok := s.Auth.Lookup(name, r.PostFormValue("password"))
	if !ok {
		logf("auth: rejected a sign-in as %q from %s", name, r.RemoteAddr)
		s.renderLogin(w, http.StatusUnauthorized, next, "Wrong user name or password.")
		return
	}
	_, hash, _ := s.Auth.account(name)
	setSessionCookie(w, r, s.prefix(), issueSession(s.Auth.SessionKey(), name, hash, s.Auth.TTL()), s.Auth.TTL())
	logf("auth: %q signed in as %s", name, role)
	http.Redirect(w, r, next, http.StatusSeeOther)
}

// postLogout drops the cookie. The token stays valid until it expires, but the
// browser no longer sends it.
func (s *Server) postLogout(w http.ResponseWriter, r *http.Request) {
	clearSessionCookie(w, s.prefix())
	if actor, ok := actorFrom(r.Context()); ok {
		logf("auth: %q signed out", actor.Username)
	}
	http.Redirect(w, r, s.prefix()+"/login", http.StatusSeeOther)
}

// renderLogin writes the form with the prefix, the next hop and any error.
func (s *Server) renderLogin(w http.ResponseWriter, status int, next, message string) {
	page, err := loginFS.ReadFile("login.html")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	out := strings.ReplaceAll(string(page), "__PREFIX__", s.prefix())
	cluster := s.clusterName(context.Background())
	out = strings.ReplaceAll(out, "__CLUSTER__", html.EscapeString(cluster))
	title := ""
	if cluster != "" {
		title = html.EscapeString(cluster) + " - "
	}
	out = strings.ReplaceAll(out, "__CLUSTER_TITLE__", title)
	out = strings.Replace(out, "__NEXT__", html.EscapeString(next), 1)
	out = strings.Replace(out, "__ERROR__", html.EscapeString(message), 1)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, out)
}

func (s *Server) listPools(w http.ResponseWriter, r *http.Request) {
	pools, at, err := s.Collector.Snapshot()
	if err != nil && len(pools) == 0 {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"pools":       pools,
		"collectedAt": at.UTC().Format(time.RFC3339),
		"stale":       err != nil,
	})
}

func (s *Server) getPool(w http.ResponseWriter, r *http.Request) {
	pools, _, _ := s.Collector.Snapshot()
	name := r.PathValue("name")
	for i := range pools {
		if pools[i].Name == name {
			writeJSON(w, http.StatusOK, pools[i])
			return
		}
	}
	writeError(w, http.StatusNotFound, errors.New("no such pool"))
}

func (s *Server) postReplicas(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Replicas int32 `json:"replicas"`
	}
	if err := decode(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.SetReplicas(r.Context(), r.PathValue("name"), body.Replicas); err != nil {
		writeError(w, statusFor(err), err)
		return
	}
	s.collectNow(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "replicas": body.Replicas})
}

func (s *Server) postReconcileProfile(w http.ResponseWriter, r *http.Request) {
	if err := s.ReconcileProfile(r.Context(), r.PathValue("name")); err != nil {
		writeError(w, statusFor(err), err)
		return
	}
	s.collectNow(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) postFlavor(w http.ResponseWriter, r *http.Request) {
	var body Flavor
	if err := decode(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.SetFlavor(r.Context(), r.PathValue("name"), body); err != nil {
		writeError(w, statusFor(err), err)
		return
	}
	s.collectNow(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) postDisks(w http.ResponseWriter, r *http.Request) {
	var body struct {
		OSDiskGB int32        `json:"osDiskGB"`
		Disks    []DiskTarget `json:"disks"`
	}
	if err := decode(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.SetDisks(r.Context(), r.PathValue("name"), body.OSDiskGB, body.Disks); err != nil {
		writeError(w, statusFor(err), err)
		return
	}
	s.collectNow(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) postCPUPerCore(w http.ResponseWriter, r *http.Request) {
	var body struct {
		CPUPerCore int32 `json:"cpuPerCore"`
	}
	if err := decode(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.SetCPUPerCore(r.Context(), r.PathValue("name"), body.CPUPerCore); err != nil {
		writeError(w, statusFor(err), err)
		return
	}
	s.collectNow(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cpuPerCore": body.CPUPerCore})
}

func (s *Server) postRefreshCapacity(w http.ResponseWriter, r *http.Request) {
	if err := s.RefreshCapacity(r.Context(), r.PathValue("name")); err != nil {
		writeError(w, statusFor(err), err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) postPreflight(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Enabled bool `json:"enabled"`
	}
	if err := decode(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.SetPreflight(r.Context(), r.PathValue("name"), body.Enabled); err != nil {
		writeError(w, statusFor(err), err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "enabled": body.Enabled})
}

func (s *Server) postDeleteWorkers(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Workers []string `json:"workers"`
	}
	if err := decode(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.DeleteWorkers(r.Context(), r.PathValue("name"), body.Workers); err != nil {
		writeError(w, statusFor(err), err)
		return
	}
	s.collectNow(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// collectNow refreshes the cached snapshot after a write. Without it the page
// that made the change gets the collector's previous pass back on the refresh it
// does immediately afterwards - up to a full collector period (15s) of "my click
// did nothing", which is exactly how the CPU assumption switch looked broken
// (2026-11-20). The collection is cheap next to a round trip to the cluster.
func (s *Server) collectNow(ctx context.Context) {
	if s.Collector == nil {
		return
	}
	if _, err := s.Collector.CollectOnce(ctx); err != nil {
		logf("collection after a write failed: %v", err)
	}
}

// statusFor maps an API error onto the status the page shows.
func statusFor(err error) int {
	switch {
	case errors.Is(err, ErrInvalid):
		return http.StatusBadRequest
	case apierrors.IsNotFound(err):
		return http.StatusNotFound
	case apierrors.IsInvalid(err), apierrors.IsBadRequest(err), apierrors.IsForbidden(err):
		return http.StatusBadRequest
	default:
		return http.StatusInternalServerError
	}
}

func decode(r *http.Request, v any) error {
	defer func() { _ = r.Body.Close() }()
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("trailing data after the JSON body")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}
