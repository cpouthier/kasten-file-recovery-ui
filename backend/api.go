package main

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

// apiError maps Kubernetes errors to HTTP codes.
func apiError(w http.ResponseWriter, err error) {
	switch {
	case apierrors.IsNotFound(err):
		writeError(w, http.StatusNotFound, err)
	case apierrors.IsForbidden(err):
		writeError(w, http.StatusForbidden, err)
	case apierrors.IsAlreadyExists(err), apierrors.IsConflict(err):
		writeError(w, http.StatusConflict, err)
	case apierrors.IsInvalid(err), apierrors.IsBadRequest(err):
		writeError(w, http.StatusBadRequest, err)
	case errors.Is(err, errNotReady):
		writeError(w, http.StatusConflict, err)
	default:
		writeError(w, http.StatusBadGateway, err)
	}
}

var errDenied = errors.New("you are not allowed to do this in this namespace")

func (s *server) routes() http.Handler {
	api := http.NewServeMux()
	api.HandleFunc("GET /api/me", s.handleMe)
	api.HandleFunc("GET /api/namespaces", s.handleNamespaces)
	api.HandleFunc("GET /api/namespaces/{ns}/restorepoints", s.handleRestorePoints)
	api.HandleFunc("GET /api/namespaces/{ns}/restorepoints/{rp}/pvcs", s.handlePVCs)
	api.HandleFunc("GET /api/sessions", s.handleListSessions)
	api.HandleFunc("POST /api/sessions", s.handleCreateSession)
	api.HandleFunc("GET /api/sessions/{id}", s.handleGetSession)
	api.HandleFunc("DELETE /api/sessions/{id}", s.handleDeleteSession)
	api.HandleFunc("GET /api/sessions/{id}/files", s.handleFiles)
	api.HandleFunc("GET /api/sessions/{id}/download", s.handleDownload)
	api.HandleFunc("GET /api/sessions/{id}/targets", s.handleTargets)
	api.HandleFunc("POST /api/sessions/{id}/restore", s.handleRestore)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
	mux.Handle("/api/", s.withIdentity(api))
	mux.Handle("/", http.FileServer(http.Dir(s.cfg.staticDir)))
	return securityHeaders(mux)
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'")
		next.ServeHTTP(w, r)
	})
}

// withIdentity resolves the caller and rejects cross-site writes: every
// mutating call must carry a custom header, which a foreign page cannot set
// without a CORS preflight.
func (s *server) withIdentity(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := s.identityFrom(r)
		if !ok {
			writeError(w, http.StatusUnauthorized, errors.New("no authenticated user"))
			return
		}
		if r.Method != http.MethodGet && r.Header.Get("X-Requested-With") != "kasten-file-recovery-ui" {
			writeError(w, http.StatusForbidden, errors.New("missing X-Requested-With header"))
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, id)))
	})
}

func (s *server) handleMe(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"identity":        identityOf(r.Context()),
		"authMode":        s.cfg.authMode,
		"clusterName":     s.cfg.clusterName,
		"version":         version,
		"kastenNamespace": s.cfg.kastenNamespace,
	})
}

type namespaceView struct {
	Name          string    `json:"name"`
	RestorePoints int       `json:"restorePoints"`
	Latest        time.Time `json:"latest"`
}

func (s *server) handleNamespaces(w http.ResponseWriter, r *http.Request) {
	rps, err := s.listRestorePoints(r.Context(), "")
	if err != nil {
		apiError(w, err)
		return
	}
	byNS := map[string]*namespaceView{}
	for _, rp := range rps {
		v := byNS[rp.Namespace]
		if v == nil {
			v = &namespaceView{Name: rp.Namespace}
			byNS[rp.Namespace] = v
		}
		v.RestorePoints++
		if rp.Time.After(v.Latest) {
			v.Latest = rp.Time
		}
	}
	out := []namespaceView{}
	for ns, v := range byNS {
		ok, err := s.can(r.Context(), ns, permList)
		if err != nil {
			log.Printf("authorization check for %s: %v", ns, err)
			continue
		}
		if ok {
			out = append(out, *v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	writeJSON(w, http.StatusOK, out)
}

func (s *server) allow(w http.ResponseWriter, r *http.Request, ns string, p perm) bool {
	ok, err := s.can(r.Context(), ns, p)
	if err != nil {
		apiError(w, err)
		return false
	}
	if !ok {
		writeError(w, http.StatusForbidden, errDenied)
		return false
	}
	return true
}

func (s *server) handleRestorePoints(w http.ResponseWriter, r *http.Request) {
	ns := r.PathValue("ns")
	if !s.allow(w, r, ns, permList) {
		return
	}
	rps, err := s.listRestorePoints(r.Context(), ns)
	if err != nil {
		apiError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rps)
}

func (s *server) handlePVCs(w http.ResponseWriter, r *http.Request) {
	ns := r.PathValue("ns")
	if !s.allow(w, r, ns, permList) {
		return
	}
	pvcs, err := s.restorePointPVCs(r.Context(), ns, r.PathValue("rp"))
	if err != nil {
		apiError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, pvcs)
}

// visibleSessions are the sessions of the caller, everybody shares them
// when authentication is off.
func (s *server) visibleSessions(r *http.Request) []*session {
	id := identityOf(r.Context())
	out := []*session{}
	for _, sess := range s.sessions.all() {
		if s.cfg.authMode != "oidc" || sess.User == id.User {
			out = append(out, sess)
		}
	}
	return out
}

func (s *server) sessionFor(w http.ResponseWriter, r *http.Request) *session {
	sess := s.sessions.get(r.PathValue("id"))
	if sess == nil || (s.cfg.authMode == "oidc" && sess.User != identityOf(r.Context()).User) {
		writeError(w, http.StatusNotFound, errors.New("session not found"))
		return nil
	}
	return sess
}

func (s *server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	out := []sessionView{}
	for _, sess := range s.visibleSessions(r) {
		out = append(out, sess.view())
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *server) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Namespace    string `json:"namespace"`
		RestorePoint string `json:"restorePoint"`
		PVC          string `json:"pvc"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil || req.Namespace == "" || req.RestorePoint == "" || req.PVC == "" {
		writeError(w, http.StatusBadRequest, errors.New("namespace, restorePoint and pvc are required"))
		return
	}
	if !s.allow(w, r, req.Namespace, permBrowse) {
		return
	}
	rp, err := s.getRestorePoint(r.Context(), req.Namespace, req.RestorePoint)
	if err != nil {
		if apierrors.IsNotFound(err) {
			apiError(w, err)
		} else {
			writeError(w, http.StatusBadRequest, err)
		}
		return
	}
	sess, err := s.createSession(r.Context(), identityOf(r.Context()).User, rp, req.PVC)
	if err != nil {
		apiError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, sess.view())
}

func (s *server) handleGetSession(w http.ResponseWriter, r *http.Request) {
	if sess := s.sessionFor(w, r); sess != nil {
		writeJSON(w, http.StatusOK, sess.view())
	}
}

func (s *server) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	sess := s.sessionFor(w, r)
	if sess == nil {
		return
	}
	if sess.jobRunning() {
		writeError(w, http.StatusConflict, errors.New("a restore is running, wait for it to finish"))
		return
	}
	s.closeSession(sess)
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) handleFiles(w http.ResponseWriter, r *http.Request) {
	sess := s.sessionFor(w, r)
	if sess == nil {
		return
	}
	c, err := s.sftpClient(r.Context(), sess)
	if err != nil {
		apiError(w, err)
		return
	}
	entries, err := listDir(c, sess, r.URL.Query().Get("path"))
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, entries)
}

// handleDownload streams one file, or a directory as a .tar.gz.
func (s *server) handleDownload(w http.ResponseWriter, r *http.Request) {
	sess := s.sessionFor(w, r)
	if sess == nil {
		return
	}
	c, err := s.sftpClient(r.Context(), sess)
	if err != nil {
		apiError(w, err)
		return
	}
	rel := cleanRel(r.URL.Query().Get("path"))
	fi, err := c.Lstat(sess.remote(rel))
	if err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}
	base := path.Base(rel)
	if rel == "/" {
		base = sess.PVC
	}
	if fi.Mode().IsRegular() {
		f, err := c.Open(sess.remote(rel))
		if err != nil {
			writeError(w, http.StatusBadGateway, err)
			return
		}
		defer f.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.FormatInt(fi.Size(), 10))
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": base}))
		_, _ = io.Copy(w, f)
		return
	}
	if !fi.IsDir() {
		writeError(w, http.StatusBadRequest, fmt.Errorf("%s is not a regular file or a directory", rel))
		return
	}
	p, err := buildPlan(r.Context(), c, sess, []string{rel}, false)
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	parent := path.Dir(rel)
	nameOf := func(item string) string {
		if rel == "/" {
			return path.Join(base, item)
		}
		return strings.TrimPrefix(strings.TrimPrefix(item, parent), "/")
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": base + ".tar.gz"}))
	gz := gzip.NewWriter(w)
	if err := writeTar(r.Context(), c, sess, p, nameOf, gz, nil, func(int64) {}); err != nil {
		log.Printf("session %s: download of %s: %v", sess.ID, rel, err)
		return
	}
	_ = gz.Close()
}

func (s *server) handleTargets(w http.ResponseWriter, r *http.Request) {
	sess := s.sessionFor(w, r)
	if sess == nil {
		return
	}
	t, err := s.restoreTargets(r.Context(), sess.Namespace, sess.PVC)
	if err != nil {
		apiError(w, err)
		return
	}
	allowed, err := s.can(r.Context(), sess.Namespace, permRestore)
	if err != nil {
		apiError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"targets": t, "allowed": allowed})
}

func (s *server) handleRestore(w http.ResponseWriter, r *http.Request) {
	sess := s.sessionFor(w, r)
	if sess == nil {
		return
	}
	if !s.allow(w, r, sess.Namespace, permRestore) {
		return
	}
	var req restoreRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if req.Destination != "original" && req.Destination != "folder" {
		writeError(w, http.StatusBadRequest, errors.New("destination must be original or folder"))
		return
	}
	if _, err := s.startRestore(sess, req); err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	log.Printf("session %s: %s started a restore of %d path(s) (%s, %s)", sess.ID, identityOf(r.Context()).User, len(req.Paths), req.Method, req.Destination)
	writeJSON(w, http.StatusAccepted, sess.view())
}
