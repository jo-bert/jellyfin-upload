package main

import (
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const webPolicy = "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; form-action 'none'; base-uri 'none'; frame-ancestors 'none'"

func apiJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func apiError(w http.ResponseWriter, status int, message string) {
	apiJSON(w, status, struct {
		Error string `json:"error"`
	}{message})
}

func newHandler(volume mediaVolume, jellyfin string, allowedUsers map[string]struct{}, webDir string) (http.Handler, error) {
	mux := http.NewServeMux()
	mux.HandleFunc("/upload/api/storage", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			apiError(w, http.StatusMethodNotAllowed, "Use GET or HEAD to check storage.")
			return
		}
		volume.status(w, r)
	})

	var upload sync.Mutex
	mux.HandleFunc("/upload/api/videos", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			apiError(w, http.StatusMethodNotAllowed, "Use POST to upload a video.")
			return
		}
		switch authStatus(r, jellyfin, allowedUsers) {
		case http.StatusOK:
		case http.StatusUnauthorized:
			apiError(w, http.StatusUnauthorized, "Sign in with your authorized Jellyfin username and password.")
			return
		default:
			apiError(w, http.StatusServiceUnavailable, "Could not sign in to Jellyfin. Try again when the server is running.")
			return
		}
		contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || contentType != "application/octet-stream" {
			apiError(w, http.StatusUnsupportedMediaType, "Send the raw video as application/octet-stream.")
			return
		}
		name, valid := videoPath(r.Header.Get("X-Filename"))
		if !valid {
			apiError(w, http.StatusBadRequest, "Choose a supported video with a valid file and folder name.")
			return
		}
		if !upload.TryLock() {
			apiError(w, http.StatusTooManyRequests, "Another upload is in progress. Try again when it finishes.")
			return
		}
		defer upload.Unlock()
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(12 * time.Hour))
		volume.save(w, r, name)
	})

	if webDir != "" {
		assets := []struct{ pattern, file string }{
			{"GET /upload", "index.html"},
			{"GET /upload/{$}", "index.html"},
			{"GET /upload/styles.css", "styles.css"},
			{"GET /upload/app.js", "app.js"},
		}
		for _, asset := range assets {
			path := filepath.Join(webDir, asset.file)
			info, err := os.Stat(path)
			if err != nil {
				return nil, fmt.Errorf("frontend: %w", err)
			}
			if !info.Mode().IsRegular() {
				return nil, fmt.Errorf("frontend asset %q is not a regular file", path)
			}
			mux.HandleFunc(asset.pattern, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Security-Policy", webPolicy)
				http.ServeFile(w, r, path)
			})
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		mux.ServeHTTP(w, r)
	}), nil
}
