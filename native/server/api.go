package main

import (
	_ "embed"
	"encoding/json"
	"net/http"
	"strconv"
	"time"
)

//go:embed web/index.html
var indexHTML []byte

// NewRouter builds the panel's HTTP API + embedded UI.
func NewRouter(st *Store) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(indexHTML)
	})

	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, st.Status())
	})

	mux.HandleFunc("/api/groups", func(w http.ResponseWriter, r *http.Request) {
		tab := r.URL.Query().Get("tab")
		writeJSON(w, st.Groups(tab, r.URL.Query().Get("q")))
	})

	mux.HandleFunc("/api/members", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		limit, _ := strconv.Atoi(q.Get("limit"))
		if limit <= 0 || limit > 5000 {
			limit = 500
		}
		path := q.Get("path")
		_, hasPath := map[string]bool{"1": true}[q.Get("hasPath")]
		writeJSON(w, st.GroupMembers(
			q.Get("tab"), q.Get("key"), path, hasPath, q.Get("q"), limit,
		))
	})

	mux.HandleFunc("/api/logs", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		offset, _ := strconv.Atoi(q.Get("offset"))
		limit, _ := strconv.Atoi(q.Get("limit"))
		if limit <= 0 || limit > 1000 {
			limit = 200
		}
		entries, total := st.Logs(q.Get("level"), q.Get("q"), offset, limit)
		writeJSON(w, map[string]any{"entries": entries, "total": total})
	})

	mux.HandleFunc("/api/hosts", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, st.HostStats(r.URL.Query().Get("q")))
	})

	mux.HandleFunc("/api/config", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			writeJSON(w, st.Status().Config)
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var cfg Config
		if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		st.SetConfig(cfg)
		writeJSON(w, st.Status().Config)
	})

	mux.HandleFunc("/api/close", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if err := st.CloseActive(r.Context(), r.URL.Query().Get("id")); err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
	})

	mux.HandleFunc("/api/delete", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		q := r.URL.Query()
		switch {
		case q.Get("closed") != "":
			writeJSON(w, map[string]bool{"ok": st.DeleteClosed(q.Get("closed"))})
		case q.Get("group") != "":
			writeJSON(w, map[string]int{"removed": st.DeleteClosedGroup(q.Get("group"))})
		case q.Get("host") != "":
			writeJSON(w, map[string]bool{"ok": st.DeleteHost(q.Get("host"))})
		case q.Get("clearClosed") == "1":
			st.ClearClosed()
			writeJSON(w, map[string]bool{"ok": true})
		default:
			http.Error(w, "nothing to delete", http.StatusBadRequest)
		}
	})

	return withServerHeader(mux)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	enc := json.NewEncoder(w)
	_ = enc.Encode(v)
}

func withServerHeader(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Server", "ucontroller-web")
		w.Header().Set("Cache-Control", "no-store")
		start := time.Now()
		next.ServeHTTP(w, r)
		_ = start
	})
}
