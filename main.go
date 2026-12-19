package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	staging = ".jellyfin-upload-staging"
	library = "Shared Media"
	maxSize = 12 << 30
	reserve = 3 << 30
)

const clientAuth = `MediaBrowser Client="Shared Media Uploader", Device="Mac", DeviceId="shared-media-uploader", Version="1.0"`

var authClient = http.Client{
	Timeout: 8 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func authStatus(r *http.Request, jellyfin string, allowedUsers map[string]struct{}) int {
	user, password, ok := r.BasicAuth()
	user = strings.ToLower(user)
	_, allowed := allowedUsers[user]
	if !ok || !allowed || password == "" {
		return http.StatusUnauthorized
	}
	payload, _ := json.Marshal(struct{ Username, Pw string }{user, password})
	login, err := http.NewRequestWithContext(r.Context(), http.MethodPost, jellyfin+"/Users/AuthenticateByName", bytes.NewReader(payload))
	if err != nil {
		return http.StatusServiceUnavailable
	}
	login.Header.Set("Authorization", clientAuth)
	login.Header.Set("Content-Type", "application/json")
	res, err := authClient.Do(login)
	if err != nil {
		return http.StatusServiceUnavailable
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden:
		return http.StatusUnauthorized
	case http.StatusOK:
	default:
		return http.StatusServiceUnavailable
	}
	var result struct {
		AccessToken string
		User        struct {
			Policy struct {
				IsAdministrator, IsDisabled, EnableRemoteAccess bool
			}
		}
	}
	if err := json.NewDecoder(res.Body).Decode(&result); err != nil || result.AccessToken == "" {
		return http.StatusServiceUnavailable
	}
	// The token is needed only to close the uploader's own login session.
	logout, _ := http.NewRequest(http.MethodPost, jellyfin+"/Sessions/Logout", nil)
	logout.Header.Set("Authorization", clientAuth+`, Token="`+result.AccessToken+`"`)
	if resp, err := authClient.Do(logout); err == nil {
		resp.Body.Close()
	}
	p := result.User.Policy
	if p.IsAdministrator || p.IsDisabled || !p.EnableRemoteAccess {
		return http.StatusUnauthorized
	}
	return http.StatusOK
}

//go:embed upload.html
var page string

// The page has one fixed script; no uploaded content is ever served here.
func pagePolicy() string {
	_, rest, ok := strings.Cut(page, "<script>")
	script, _, end := strings.Cut(rest, "</script>")
	if !ok || !end {
		log.Fatal("missing upload script")
	}
	hash := sha256.Sum256([]byte(script))
	return "default-src 'none'; style-src 'unsafe-inline'; connect-src 'self'; form-action 'none'; base-uri 'none'; frame-ancestors 'none'; script-src 'sha256-" + base64.StdEncoding.EncodeToString(hash[:]) + "'"
}

func videoPath(encoded string) (string, bool) {
	name, err := url.PathUnescape(encoded)
	if err != nil || !utf8.ValidString(name) || len(name) > 960 {
		return "", false
	}
	for part := range strings.SplitSeq(name, "/") {
		if part == "" || len(part) > 240 || part != strings.TrimSpace(part) || strings.HasPrefix(part, ".") || strings.ContainsAny(part, `\:`) || strings.ContainsFunc(part, unicode.IsControl) {
			return "", false
		}
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".mp4", ".mkv", ".m4v", ".mov", ".webm", ".avi", ".mpg", ".mpeg", ".ts", ".m2ts":
		return name, true
	}
	return "", false
}

var errUploadFolder = errors.New("upload folder is not a regular directory")

func uploadDirs(root *os.Root, name string, create bool) error {
	parent := filepath.Dir(name)
	if parent == "." {
		return nil
	}
	dir := library
	for part := range strings.SplitSeq(parent, "/") {
		dir = filepath.Join(dir, part)
		info, err := root.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			if !create {
				return nil
			}
			if err := root.Mkdir(dir, 0755); err == nil {
				continue
			} else if !errors.Is(err, os.ErrExist) {
				return err
			}
			info, err = root.Lstat(dir)
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return errUploadFolder
		}
	}
	return nil
}

func destinationError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, os.ErrExist):
		http.Error(w, "That name already exists in this folder. Rename your file and try again.", http.StatusConflict)
	case errors.Is(err, errUploadFolder):
		http.Error(w, "An upload folder conflicts with an existing file or link. Rename the folder and try again.", http.StatusConflict)
	default:
		storageError(w, err)
	}
}

type mediaVolume struct {
	mount   string
	uuid    string
	ffprobe string
}

// Given a mount path, diskutil must report that exact mount and the configured UUID.
func (v mediaVolume) open(ctx context.Context) (*os.Root, uint64, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	root, err := os.OpenRoot(v.mount)
	if err != nil {
		return nil, 0, err
	}
	free, err := v.check(ctx, root)
	if err != nil {
		root.Close()
		return nil, 0, err
	}
	return root, free, nil
}

func (v mediaVolume) check(ctx context.Context, root *os.Root) (uint64, error) {
	output, err := exec.CommandContext(ctx, "/usr/sbin/diskutil", "info", "-plist", v.mount).Output()
	if err != nil {
		return 0, fmt.Errorf("inspect media volume: %w", err)
	}
	decoder := xml.NewDecoder(bytes.NewReader(output))
	var mountPoint, uuid string
	for mountPoint == "" || uuid == "" {
		token, err := decoder.Token()
		if err != nil {
			return 0, fmt.Errorf("missing media volume identity: %w", err)
		}
		if start, ok := token.(xml.StartElement); ok && start.Name.Local == "key" {
			var key string
			if err := decoder.DecodeElement(&key, &start); err != nil {
				return 0, err
			}
			switch key {
			case "MountPoint":
				if err := decoder.Decode(&mountPoint); err != nil {
					return 0, err
				}
			case "VolumeUUID":
				if err := decoder.Decode(&uuid); err != nil {
					return 0, err
				}
			}
		}
	}
	if mountPoint != v.mount || !strings.EqualFold(uuid, v.uuid) {
		return 0, errors.New("configured media volume is not mounted at the expected path")
	}
	pinned, err := root.Stat(".")
	if err != nil {
		return 0, err
	}
	current, err := os.Lstat(v.mount)
	if err != nil || !os.SameFile(pinned, current) {
		return 0, errors.New("media mount changed")
	}
	dev := pinned.Sys().(*syscall.Stat_t).Dev
	for _, dir := range []string{staging, library} {
		info, err := root.Lstat(dir)
		if err != nil {
			return 0, err
		}
		if !info.IsDir() || info.Sys().(*syscall.Stat_t).Dev != dev {
			return 0, errors.New("media directory is not on the configured volume")
		}
		// The service runs with identical real and effective IDs. Check write/search
		// access without touching the library and triggering a Jellyfin scan.
		const writeSearch = 2 | 1
		if err := syscall.Access(filepath.Join(v.mount, dir), writeSearch); err != nil {
			return 0, err
		}
	}
	var space syscall.Statfs_t
	if err := syscall.Statfs(v.mount, &space); err != nil {
		return 0, err
	}
	const mountReadOnly = 1 // Darwin MNT_RDONLY
	if space.Flags&mountReadOnly != 0 {
		return 0, errors.New("media volume is read-only")
	}
	return space.Bavail * uint64(space.Bsize), nil
}

func (v mediaVolume) status(w http.ResponseWriter, r *http.Request) {
	root, _, err := v.open(r.Context())
	if err != nil {
		http.Error(w, "Media storage is offline or not writable. Uploads are paused.", http.StatusServiceUnavailable)
		return
	}
	defer root.Close()
	w.WriteHeader(http.StatusNoContent)
}

func (v mediaVolume) save(w http.ResponseWriter, r *http.Request, name string) {
	size := r.ContentLength
	if size <= 0 || size > maxSize {
		http.Error(w, "Choose a non-empty video no larger than 12 GiB.", http.StatusRequestEntityTooLarge)
		return
	}
	root, free, err := v.open(r.Context())
	if err != nil {
		storageError(w, err)
		return
	}
	defer root.Close()
	if err := uploadDirs(root, name, false); err != nil {
		destinationError(w, err)
		return
	}
	destination := filepath.Join(library, name)
	if _, err := root.Lstat(destination); err == nil {
		destinationError(w, os.ErrExist)
		return
	} else if !errors.Is(err, os.ErrNotExist) {
		storageError(w, err)
		return
	}
	if free < uint64(size)+reserve {
		http.Error(w, "Not enough free space on the media drive.", http.StatusInsufficientStorage)
		return
	}
	incoming := filepath.Join(staging, "incoming-"+rand.Text())
	f, err := root.OpenFile(incoming, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		storageError(w, err)
		return
	}
	defer root.Remove(incoming)
	defer f.Close()
	written, copyErr := io.Copy(f, http.MaxBytesReader(w, r.Body, size))
	var fileErr *os.PathError
	if errors.As(copyErr, &fileErr) {
		storageError(w, copyErr)
		return
	}
	if copyErr != nil || written != size {
		http.Error(w, "Upload interrupted. No video was saved. Try again.", http.StatusBadRequest)
		return
	}
	if err := f.Sync(); err != nil {
		storageError(w, err)
		return
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		storageError(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	// Probe only local files in supported container families, never playlists or URLs.
	probe := exec.CommandContext(ctx, v.ffprobe, "-v", "error", "-protocol_whitelist", "fd,file", "-format_whitelist", "mov,matroska,webm,avi,mpeg,mpegts", "-select_streams", "V:0", "-show_entries", "stream=index", "-of", "csv=p=0", "-fd", "3", "-i", "fd:")
	probe.ExtraFiles = []*os.File{f}
	output, probeErr := probe.Output()
	if r.Context().Err() != nil {
		return
	}
	checkCtx, cancelCheck := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancelCheck()
	if _, err := v.check(checkCtx, root); err != nil {
		storageError(w, err)
		return
	}
	if probeErr != nil || len(output) == 0 {
		http.Error(w, "This file is not a readable video in a supported format.", http.StatusUnprocessableEntity)
		return
	}
	if err := uploadDirs(root, name, true); err != nil {
		destinationError(w, err)
		return
	}
	// Same filesystem: publish atomically without ever replacing an existing file.
	if err := root.Link(incoming, destination); err != nil {
		destinationError(w, err)
		return
	}
	w.WriteHeader(http.StatusCreated)
	_, _ = io.WriteString(w, "Uploaded. It will appear in Jellyfin under Shared Media → Videos after the library scan.")
}

func storageError(w http.ResponseWriter, err error) {
	log.Printf("media drive: %v", err)
	if errors.Is(err, syscall.ENOSPC) {
		http.Error(w, "Not enough free space on the media drive.", http.StatusInsufficientStorage)
		return
	}
	http.Error(w, "Media storage is offline or not writable. No video was saved. Try again when it is available.", http.StatusServiceUnavailable)
}

func main() {
	mediaMount := flag.String("media-mount", "", "absolute mount path of the expected macOS media volume")
	ffprobe := flag.String("ffprobe", "ffprobe", "ffprobe executable name or path")
	jellyfinPort := flag.Uint("jellyfin-port", 8096, "Jellyfin HTTP port on loopback")
	listenPort := flag.Uint("listen-port", 18768, "uploader HTTP port on loopback; use an HTTPS reverse proxy for remote access")
	flag.Usage = func() {
		fmt.Fprintln(flag.CommandLine.Output(), "Usage: jellyfin-upload [options] VOLUME_UUID_FILE")
		fmt.Fprintln(flag.CommandLine.Output(), "Set JELLYFIN_UPLOAD_USERS to a comma-separated list of authorized non-admin Jellyfin usernames.")
		fmt.Fprintln(flag.CommandLine.Output(), "The media volume must contain writable Shared Media and .jellyfin-upload-staging directories.")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() != 1 || !filepath.IsAbs(*mediaMount) || *jellyfinPort == 0 || *jellyfinPort > 65535 || *listenPort == 0 || *listenPort > 65535 {
		flag.Usage()
		os.Exit(2)
	}
	allowedUsers := make(map[string]struct{})
	for user := range strings.SplitSeq(os.Getenv("JELLYFIN_UPLOAD_USERS"), ",") {
		if user = strings.ToLower(strings.TrimSpace(user)); user != "" {
			allowedUsers[user] = struct{}{}
		}
	}
	if len(allowedUsers) == 0 {
		log.Fatal("JELLYFIN_UPLOAD_USERS must contain at least one authorized username")
	}
	jellyfin := fmt.Sprintf("http://127.0.0.1:%d", *jellyfinPort)
	data, err := os.ReadFile(flag.Arg(0))
	if err != nil {
		log.Fatal(err)
	}
	volume := mediaVolume{mount: filepath.Clean(*mediaMount), uuid: strings.TrimSpace(string(data)), ffprobe: *ffprobe}
	if volume.uuid == "" {
		log.Fatal("Media storage volume UUID is empty")
	}
	policy := pagePolicy()
	var upload sync.Mutex
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" && r.URL.Path != "/upload" && r.URL.Path != "/upload/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", policy)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			if r.URL.Query().Get("storage") == "1" {
				volume.status(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, page)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "GET, HEAD, POST")
			http.Error(w, "Method not allowed.", http.StatusMethodNotAllowed)
			return
		}
		switch authStatus(r, jellyfin, allowedUsers) {
		case http.StatusOK:
		case http.StatusUnauthorized:
			http.Error(w, "Sign in with your authorized Jellyfin username and password.", http.StatusUnauthorized)
			return
		default:
			http.Error(w, "Couldn't sign in to Jellyfin. Try again when the server is running.", http.StatusServiceUnavailable)
			return
		}
		name, valid := videoPath(r.Header.Get("X-Filename"))
		if !valid {
			http.Error(w, "Choose a supported video with a valid file and folder name.", http.StatusBadRequest)
			return
		}
		if !upload.TryLock() {
			http.Error(w, "Another upload is in progress. Try again when it finishes.", http.StatusTooManyRequests)
			return
		}
		defer upload.Unlock()
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(12 * time.Hour))
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		volume.save(w, r, name)
	})
	server := http.Server{
		Addr:              fmt.Sprintf("127.0.0.1:%d", *listenPort),
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    8 << 10,
	}
	log.Fatal(server.ListenAndServe())
}
