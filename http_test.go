package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAPIOnlyWhenStorageIsUnavailable(t *testing.T) {
	volume := mediaVolume{mount: filepath.Join(t.TempDir(), "missing")}
	api, err := newHandler(volume, "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/upload", http.StatusNotFound},
		{http.MethodPost, "/upload", http.StatusNotFound},
		{http.MethodGet, "/upload/api/storage", http.StatusServiceUnavailable},
		{http.MethodPost, "/upload/api/storage", http.StatusMethodNotAllowed},
		{http.MethodGet, "/upload/api/videos", http.StatusMethodNotAllowed},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			got := httptest.NewRecorder()
			api.ServeHTTP(got, httptest.NewRequest(tc.method, tc.path, nil))
			if tc.want == http.StatusNotFound {
				if got.Code != tc.want {
					t.Fatalf("status = %d, want %d", got.Code, tc.want)
				}
				return
			}
			assertAPIError(t, got, tc.want)
		})
	}
}

func TestInvalidUploadsDoNotReachStorage(t *testing.T) {
	jellyfin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users/AuthenticateByName":
			var credentials struct{ Username, Pw string }
			if err := json.NewDecoder(r.Body).Decode(&credentials); err != nil || credentials.Pw != "test-password" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = fmt.Fprintf(w, `{"AccessToken":"test-token","User":{"Policy":{"EnableRemoteAccess":true,"IsAdministrator":%t}}}`, credentials.Username == "admin")
		case "/Sessions/Logout":
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer jellyfin.Close()
	api, err := newHandler(mediaVolume{mount: filepath.Join(t.TempDir(), "missing")}, jellyfin.URL, map[string]struct{}{"viewer": {}, "admin": {}}, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, user, password, filename, mediaType string
		length                                    int64
		want                                      int
	}{
		{"anonymous", "", "", "episode.mp4", "application/octet-stream", 1, http.StatusUnauthorized},
		{"wrong password", "viewer", "bad", "episode.mp4", "application/octet-stream", 1, http.StatusUnauthorized},
		{"administrator", "admin", "test-password", "episode.mp4", "application/octet-stream", 1, http.StatusUnauthorized},
		{"traversal", "viewer", "test-password", "..%2Fepisode.mp4", "application/octet-stream", 1, http.StatusBadRequest},
		{"wrong type", "viewer", "test-password", "episode.mp4", "multipart/form-data", 1, http.StatusUnsupportedMediaType},
		{"over limit", "viewer", "test-password", "season%2Fepisode.mp4", "application/octet-stream", maxSize + 1, http.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/upload/api/videos", strings.NewReader("x"))
			r.ContentLength = tc.length
			r.Header.Set("Content-Type", tc.mediaType)
			r.Header.Set("X-Filename", tc.filename)
			if tc.user != "" {
				r.SetBasicAuth(tc.user, tc.password)
			}
			got := httptest.NewRecorder()
			api.ServeHTTP(got, r)
			assertAPIError(t, got, tc.want)
		})
	}
}

func TestFrontendDoesNotExposeOtherFiles(t *testing.T) {
	webDir := t.TempDir()
	for _, name := range []string{"index.html", "styles.css", "app.js", "volume-uuid.txt"} {
		if err := os.WriteFile(filepath.Join(webDir, name), []byte("asset contents"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	h, err := newHandler(mediaVolume{}, "", nil, webDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/upload/volume-uuid.txt", "/upload/.git/config"} {
		got := httptest.NewRecorder()
		h.ServeHTTP(got, httptest.NewRequest(http.MethodGet, path, nil))
		if got.Code != http.StatusNotFound {
			t.Fatalf("GET %s = %d, want 404", path, got.Code)
		}
	}
}

func assertAPIError(t *testing.T, got *httptest.ResponseRecorder, want int) {
	t.Helper()
	if got.Code != want || got.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("got %d %s: %s, want %d JSON", got.Code, got.Header().Get("Content-Type"), got.Body.String(), want)
	}
	var body struct {
		Error string `json:"error"`
	}
	if err := json.NewDecoder(got.Body).Decode(&body); err != nil || body.Error == "" {
		t.Fatalf("missing JSON error message: %s", got.Body.String())
	}
}
