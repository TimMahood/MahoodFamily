package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// HTTP API (all under /v1, every call needs "Authorization: Bearer <family token>"):
//
//	GET  /v1/family                  -> {"name","files","bytes","latest"}       check the token works
//	POST /v1/files?name=<file name>  body = encrypted bytes -> FileMeta          upload
//	GET  /v1/files?after=<seq>       -> {"files":[FileMeta...],"latest":<seq>}   list new files
//	GET  /v1/files/<id>              -> the encrypted bytes                      download
//	GET  /v1/events?after=<seq>      -> Server-Sent Events, one "file" event per new upload
//
// GET /healthz needs no token and answers "ok".

type Server struct {
	store       *Store
	maxUpload   int64
	quota       int64
	heartbeat   time.Duration
	version     string
	logRequests bool
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintf(w, "Mahood family sync server %s is running.\nIt only stores encrypted files; there is nothing to see here.\n", s.version)
	})
	mux.HandleFunc("GET /v1/family", s.auth(s.handleFamily))
	mux.HandleFunc("POST /v1/files", s.auth(s.handleUpload))
	mux.HandleFunc("GET /v1/files", s.auth(s.handleList))
	mux.HandleFunc("GET /v1/files/{id}", s.auth(s.handleDownload))
	mux.HandleFunc("GET /v1/events", s.auth(s.handleEvents))
	var h http.Handler = mux
	if s.logRequests {
		h = logRequests(h)
	}
	return h
}

type authedHandler func(w http.ResponseWriter, r *http.Request, f *Family)

func (s *Server) auth(next authedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok {
			// EventSource clients can't set headers, so allow ?token= for /v1/events only.
			if r.URL.Path == "/v1/events" {
				token = r.URL.Query().Get("token")
			}
		}
		f := s.store.Authenticate(strings.TrimSpace(token))
		if f == nil {
			w.Header().Set("WWW-Authenticate", `Bearer realm="family"`)
			jsonError(w, http.StatusUnauthorized, "missing or wrong family token")
			return
		}
		next(w, r, f)
	}
}

func (s *Server) handleFamily(w http.ResponseWriter, r *http.Request, f *Family) {
	n, bytes := s.store.Usage(f.ID)
	_, latest, err := s.store.List(f.ID, 1<<62, 0)
	if err != nil {
		serverError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name": f.Name, "files": n, "bytes": bytes, "latest": latest,
		"maxUpload": s.maxUpload, "quota": s.quota, "version": s.version,
	})
}

func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request, f *Family) {
	if r.ContentLength > s.maxUpload {
		jsonError(w, http.StatusRequestEntityTooLarge, ErrTooLarge.Error())
		return
	}
	m, err := s.store.Put(f.ID, r.URL.Query().Get("name"), r.Body, s.maxUpload, s.quota)
	switch {
	case errors.Is(err, ErrBadName):
		jsonError(w, http.StatusBadRequest, "name must be 1-200 letters, numbers, dots, dashes or underscores")
	case errors.Is(err, ErrTooLarge):
		jsonError(w, http.StatusRequestEntityTooLarge, err.Error())
	case errors.Is(err, ErrQuota):
		jsonError(w, http.StatusInsufficientStorage, err.Error())
	case err != nil:
		serverError(w, err)
	default:
		writeJSON(w, http.StatusCreated, m)
	}
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request, f *Family) {
	after, err := parseAfter(r)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	limit := 1000
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n < limit {
			limit = n
		}
	}
	files, latest, err := s.store.List(f.ID, after, limit)
	if err != nil {
		serverError(w, err)
		return
	}
	more := len(files) > 0 && files[len(files)-1].Seq < latest
	writeJSON(w, http.StatusOK, map[string]any{"files": files, "latest": latest, "more": more})
}

func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request, f *Family) {
	file, meta, err := s.store.Open(f.ID, r.PathValue("id"))
	if errors.Is(err, ErrNotFound) {
		jsonError(w, http.StatusNotFound, "no such file")
		return
	}
	if err != nil {
		serverError(w, err)
		return
	}
	defer file.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(meta.Size, 10))
	w.Header().Set("X-File-Name", meta.Name)
	w.Header().Set("X-File-Seq", strconv.FormatInt(meta.Seq, 10))
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	io.Copy(w, file)
}

// handleEvents streams new files as Server-Sent Events. It first replays any
// files after ?after= (or the Last-Event-ID header a reconnecting client sends),
// then sends each new upload the moment it lands, and a comment every
// heartbeat so proxies and phone networks keep the connection open.
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request, f *Family) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		serverError(w, errors.New("streaming not supported"))
		return
	}
	after, err := parseAfter(r)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	if id := r.Header.Get("Last-Event-ID"); id != "" {
		if n, err := strconv.ParseInt(id, 10, 64); err == nil {
			after = n
		}
	}
	// Subscribe before replaying so nothing uploaded in between is missed.
	ch, cancel, err := s.store.Subscribe(f.ID)
	if err != nil {
		serverError(w, err)
		return
	}
	defer cancel()

	// Streams outlive the server's write timeout, so lift it for this request.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no") // tell nginx not to buffer
	w.WriteHeader(http.StatusOK)

	sent := after
	send := func(m FileMeta) bool {
		if m.Seq <= sent {
			return true
		}
		b, _ := json.Marshal(m)
		if _, err := fmt.Fprintf(w, "id: %d\nevent: file\ndata: %s\n\n", m.Seq, b); err != nil {
			return false
		}
		sent = m.Seq
		return true
	}

	fmt.Fprintf(w, "retry: 5000\n: connected to %s\n\n", f.Name)
	for {
		backlog, latest, err := s.store.List(f.ID, sent, 1000)
		if err != nil {
			return
		}
		for _, m := range backlog {
			if !send(m) {
				return
			}
		}
		if len(backlog) == 0 || sent >= latest {
			break
		}
	}
	flusher.Flush()

	tick := time.NewTicker(s.heartbeat)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case m := <-ch:
			if !send(m) {
				return
			}
			flusher.Flush()
		case <-tick.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func parseAfter(r *http.Request) (int64, error) {
	v := r.URL.Query().Get("after")
	if v == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, errors.New("after must be a whole number")
	}
	return n, nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func jsonError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func serverError(w http.ResponseWriter, err error) {
	log.Printf("error: %v", err)
	jsonError(w, http.StatusInternalServerError, "server error")
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (r *statusRecorder) WriteHeader(code int)        { r.code = code; r.ResponseWriter.WriteHeader(code) }
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }
func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// logRequests logs method, path and status, never tokens or query strings.
func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, code: 200}
		next.ServeHTTP(rec, r)
		log.Printf("%s %s %d %s", r.Method, r.URL.Path, rec.code, time.Since(start).Round(time.Millisecond))
	})
}
