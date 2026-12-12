package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type mediaMode struct {
	uploads, movies, tv *os.Root
	catalog             tmdbClient
	key                 [32]byte
	moves               mediaMoveQueue
}

func mediaFromEnv(dataDir string) (*mediaMode, error) {
	if !envBool("MEDIA_MODE") {
		return nil, nil
	}
	token := envOr("TMDB_READ_TOKEN", "")
	if token == "" {
		return nil, errors.New("TMDB_READ_TOKEN is required")
	}
	return openMediaMode(dataDir, envOr("MOVIES_DIR", ""), envOr("TV_DIR", ""), tmdbClient{
		baseURL: "https://api.themoviedb.org/3",
		token:   token,
		client:  &http.Client{Timeout: 8 * time.Second},
	})
}

func openMediaMode(dataDir, moviesDir, tvDir string, catalog tmdbClient) (*mediaMode, error) {
	m := &mediaMode{catalog: catalog}
	if _, err := rand.Read(m.key[:]); err != nil {
		return nil, err
	}
	type directory struct {
		name, path string
		root       **os.Root
		info       os.FileInfo
	}
	dirs := []directory{
		{name: "DATA_DIR", path: dataDir, root: &m.uploads},
		{name: "MOVIES_DIR", path: moviesDir, root: &m.movies},
		{name: "TV_DIR", path: tvDir, root: &m.tv},
	}
	for i := range dirs {
		dir := &dirs[i]
		if dir.path == "" {
			return nil, fmt.Errorf("%s is required", dir.name)
		}
		absolute, err := filepath.Abs(dir.path)
		if err == nil {
			dir.path, err = filepath.EvalSymlinks(absolute)
		}
		if err == nil {
			dir.info, err = os.Stat(dir.path)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", dir.name, err)
		}
		if !dir.info.IsDir() {
			return nil, fmt.Errorf("%s must be a directory", dir.name)
		}
		for _, other := range dirs[:i] {
			if containsMediaDir(dir.info, other.path) || containsMediaDir(other.info, dir.path) {
				return nil, fmt.Errorf("%s and %s must be separate, non-nested directories", dir.name, other.name)
			}
		}
	}
	for _, dir := range dirs {
		root, err := os.OpenRoot(dir.path)
		if err != nil {
			m.close()
			return nil, fmt.Errorf("%s: %w", dir.name, err)
		}
		*dir.root = root
	}
	m.moves.ctx, m.moves.cancel = context.WithCancel(context.Background())
	return m, nil
}

func containsMediaDir(parent os.FileInfo, child string) bool {
	for dir := child; ; dir = filepath.Dir(dir) {
		info, err := os.Stat(dir)
		if err == nil && os.SameFile(parent, info) {
			return true
		}
		if filepath.Dir(dir) == dir {
			return false
		}
	}
}

func (m *mediaMode) close() {
	m.moves.close()
	for _, root := range []*os.Root{m.uploads, m.movies, m.tv} {
		if root != nil {
			root.Close()
		}
	}
}

func (m *mediaMode) library(kind string) *os.Root {
	if kind == "tv" {
		return m.tv
	}
	return m.movies
}

func validMediaSource(name string) bool {
	return name != "" && safeRelativePath(name) == name && isVideo(name)
}

func (a *app) mediaSource(name string) (os.FileInfo, error) {
	a.uploadMu.Lock()
	defer a.uploadMu.Unlock()
	if a.pendingFiles[name] {
		return nil, os.ErrNotExist
	}
	info, err := a.media.uploads.Lstat(filepath.FromSlash(name))
	if err == nil && !info.Mode().IsRegular() {
		return nil, os.ErrNotExist
	}
	return info, err
}

type mediaRequest struct {
	Source  string `json:"source"`
	Kind    string `json:"kind"`
	Query   string `json:"query"`
	Year    int    `json:"year"`
	ID      int64  `json:"id"`
	Season  *int   `json:"season"`
	Episode int    `json:"episode"`
}

func mediaJSON(w http.ResponseWriter, r *http.Request, value any) bool {
	contentType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if contentType != "application/json" {
		mediaError(w, http.StatusUnsupportedMediaType, "Expected application/json.")
		return false
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	if err := decoder.Decode(value); err != nil || decoder.Decode(new(any)) != io.EOF {
		mediaError(w, http.StatusBadRequest, "Invalid media request.")
		return false
	}
	return true
}

func mediaError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func (a *app) mediaInput(w http.ResponseWriter, r *http.Request) (mediaRequest, os.FileInfo, bool) {
	var request mediaRequest
	if !mediaJSON(w, r, &request) {
		return request, nil, false
	}
	if !validMediaSource(request.Source) || (request.Kind != "movie" && request.Kind != "tv") {
		mediaError(w, http.StatusBadRequest, "Choose an uploaded video and a library.")
		return request, nil, false
	}
	info, err := a.mediaSource(request.Source)
	if errors.Is(err, os.ErrNotExist) {
		mediaError(w, http.StatusNotFound, "That video is no longer available in Dumpster.")
	} else if err != nil {
		a.serverError(w, "read media source", err)
	}
	return request, info, err == nil
}

func (a *app) lookupError(w http.ResponseWriter, err error, missing string) {
	if errors.Is(err, errTMDBNotFound) {
		mediaError(w, http.StatusNotFound, missing)
		return
	}
	a.logger.Printf("look up media metadata: %v", err)
	mediaError(w, http.StatusBadGateway, "TMDB lookup failed. Try again or check Dumpster's TMDB configuration.")
}

func (a *app) searchMedia(w http.ResponseWriter, r *http.Request) {
	request, _, ok := a.mediaInput(w, r)
	if !ok {
		return
	}
	query := strings.TrimSpace(request.Query)
	if query == "" || len(query) > 1024 || request.Year < 0 || request.Year > 9999 {
		mediaError(w, http.StatusBadRequest, "Enter a title and an optional four-digit year.")
		return
	}
	matches, err := a.media.catalog.search(r.Context(), request.Kind, query, request.Year)
	if err != nil {
		a.lookupError(w, err, "No matching titles found.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"matches": matches})
}

type mediaPlan struct {
	Source      string `json:"s"`
	Kind        string `json:"k"`
	Destination string `json:"d"`
	User        string `json:"u"`
	Size        int64  `json:"n"`
	Modified    int64  `json:"m"`
	Expires     int64  `json:"e"`
}

func (p mediaPlan) matches(info os.FileInfo) bool {
	return p.Size == info.Size() && p.Modified == info.ModTime().UnixNano()
}

func (m *mediaMode) signature(payload string) string {
	mac := hmac.New(sha256.New, m.key[:])
	io.WriteString(mac, payload)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (m *mediaMode) sign(plan mediaPlan) string {
	data, _ := json.Marshal(plan)
	payload := base64.RawURLEncoding.EncodeToString(data)
	return payload + "." + m.signature(payload)
}

func (m *mediaMode) verify(token, user string) (mediaPlan, bool) {
	var plan mediaPlan
	payload, signature, ok := strings.Cut(token, ".")
	if !ok || !hmac.Equal([]byte(signature), []byte(m.signature(payload))) {
		return plan, false
	}
	data, err := base64.RawURLEncoding.DecodeString(payload)
	ok = err == nil && json.Unmarshal(data, &plan) == nil &&
		plan.User == user && plan.Expires > time.Now().Unix()
	return plan, ok
}

func (a *app) previewMedia(w http.ResponseWriter, r *http.Request) {
	request, info, ok := a.mediaInput(w, r)
	if !ok {
		return
	}
	if request.ID <= 0 {
		mediaError(w, http.StatusBadRequest, "Choose a title from the search results.")
		return
	}
	var season int
	if request.Kind == "tv" {
		if request.Season == nil || *request.Season < 0 || *request.Season > 999 || request.Episode < 1 || request.Episode > 999 {
			mediaError(w, http.StatusBadRequest, "Enter a valid season (0–999) and episode (1–999).")
			return
		}
		season = *request.Season
	}
	match, err := a.media.catalog.title(r.Context(), request.Kind, request.ID)
	if err != nil {
		a.lookupError(w, err, "That title is no longer available in TMDB.")
		return
	}
	var episodeTitle string
	if request.Kind == "tv" {
		episodeTitle, err = a.media.catalog.episode(r.Context(), request.ID, season, request.Episode)
		if err != nil {
			a.lookupError(w, err, "TMDB doesn't list that episode for this show. Check the season and episode numbers.")
			return
		}
	}
	destination := mediaDestination(request.Kind, match, season, request.Episode, episodeTitle, request.Source)
	if destination == "" {
		mediaError(w, http.StatusUnprocessableEntity, "TMDB doesn't have a usable title and year for this match.")
		return
	}
	if err := checkMediaDestination(a.media.library(request.Kind), filepath.FromSlash(destination)); err != nil {
		a.mediaMoveError(w, err)
		return
	}
	token := a.media.sign(mediaPlan{
		Source: request.Source, Kind: request.Kind, Destination: destination,
		User: r.Header.Get("Dumpster-User-Login"), Size: info.Size(),
		Modified: info.ModTime().UnixNano(), Expires: time.Now().Add(15 * time.Minute).Unix(),
	})
	writeJSON(w, http.StatusOK, map[string]string{
		"destination": destination, "episodeTitle": episodeTitle, "token": token,
	})
}

var (
	errMediaChanged = errors.New("source changed")
	errMediaBusy    = errors.New("source is being moved")
	errMediaFolder  = errors.New("library folder is not a real directory")
)

func (a *app) mediaMoveError(w http.ResponseWriter, err error) {
	status, message := a.mediaMoveFailure(err)
	mediaError(w, status, message)
}

func (a *app) mediaMoveFailure(err error) (int, string) {
	switch {
	case errors.Is(err, os.ErrExist):
		return http.StatusConflict, "A file already exists at that library destination. Nothing was overwritten."
	case errors.Is(err, errMediaChanged):
		return http.StatusConflict, "The video changed or was already moved. Refresh the file list and preview it again."
	case errors.Is(err, errMediaBusy):
		return http.StatusConflict, "This video already has a library move in progress."
	case errors.Is(err, errMediaFolder):
		return http.StatusConflict, "A library folder is blocked by a file or symbolic link."
	case errors.Is(err, errMediaQueueFull):
		return http.StatusServiceUnavailable, "The library move queue is full. Try again after a move finishes."
	case errors.Is(err, context.Canceled):
		return http.StatusServiceUnavailable, "The move stopped before it could finish."
	default:
		a.logger.Printf("move media: %v", err)
		return http.StatusInternalServerError, "Couldn't move the video. Check the library mount, permissions, and free space."
	}
}

func (a *app) moveMedia(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Token string `json:"token"`
	}
	if !mediaJSON(w, r, &request) {
		return
	}
	plan, ok := a.media.verify(request.Token, r.Header.Get("Dumpster-User-Login"))
	if !ok {
		mediaError(w, http.StatusBadRequest, "This preview is invalid or expired. Preview the destination again.")
		return
	}
	move, err := a.media.moves.enqueue(plan, a.executeMediaMove, a.mediaMoveFailure)
	if err != nil {
		a.mediaMoveError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"move": move})
}

func checkMediaDestination(root *os.Root, name string) error {
	folder := ""
	for _, segment := range strings.Split(filepath.Dir(name), string(filepath.Separator)) {
		folder = filepath.Join(folder, segment)
		info, err := root.Lstat(folder)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return errMediaFolder
		}
	}
	_, err := root.Lstat(name)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err == nil:
		return os.ErrExist
	default:
		return err
	}
}

func (a *app) executeMediaMove(ctx context.Context, plan mediaPlan, update func(string, int64)) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	info, err := a.mediaSource(plan.Source)
	if errors.Is(err, os.ErrNotExist) || (err == nil && !plan.matches(info)) {
		return errMediaChanged
	}
	if err != nil {
		return err
	}
	sourceName := filepath.FromSlash(plan.Source)
	source, err := a.media.uploads.Open(sourceName)
	if errors.Is(err, os.ErrNotExist) {
		return errMediaChanged
	}
	if err != nil {
		return err
	}
	defer source.Close()
	opened, err := source.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(opened, info) || !plan.matches(opened) {
		return errMediaChanged
	}

	library := a.media.library(plan.Kind)
	target := filepath.FromSlash(plan.Destination)
	parent := filepath.Dir(target)
	if err := checkMediaDestination(library, target); err != nil {
		return err
	}
	if err := library.MkdirAll(parent, directoryMode); err != nil {
		return err
	}
	// Stage on the destination mount. Publish only the complete file with an
	// atomic no-overwrite link, including when /data is on a different device.
	id, err := uploadID()
	if err != nil {
		return err
	}
	tempName := filepath.Join(parent, ".dumpster-media-"+id)
	temp, err := library.OpenFile(tempName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode)
	if err != nil {
		return err
	}
	defer library.Remove(tempName)
	copyErr := copyMedia(ctx, temp, source, plan.Size, func(copied int64) {
		update(moveCopying, copied)
	})
	if copyErr == nil {
		update(moveFinalizing, plan.Size)
		copyErr = temp.Chmod(fileMode)
	}
	if copyErr == nil {
		copyErr = temp.Sync()
	}
	if err := errors.Join(copyErr, temp.Close()); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := a.checkMediaSource(sourceName, info, plan); err != nil {
		return err
	}
	if err := library.Link(tempName, target); err != nil {
		return err
	}
	// Flush the new name and any new parent folders before removing the source.
	if err := syncMediaFolders(library, parent); err != nil {
		return errors.Join(fmt.Errorf("sync library folders: %w", err), library.Remove(target))
	}
	if err := a.removeMediaSource(sourceName, info, plan); err != nil {
		return errors.Join(fmt.Errorf("remove original: %w", err), library.Remove(target))
	}
	return nil
}

func (a *app) checkMediaSource(name string, initial os.FileInfo, plan mediaPlan) error {
	current, err := a.media.uploads.Lstat(name)
	if errors.Is(err, os.ErrNotExist) || (err == nil && (!os.SameFile(current, initial) || !plan.matches(current))) {
		return errMediaChanged
	}
	return err
}

func (a *app) removeMediaSource(name string, initial os.FileInfo, plan mediaPlan) error {
	a.uploadMu.Lock()
	defer a.uploadMu.Unlock()
	if err := a.checkMediaSource(name, initial, plan); err != nil {
		return err
	}
	return a.media.uploads.Remove(name)
}

func syncMediaFolders(root *os.Root, parent string) error {
	for dir := parent; ; dir = filepath.Dir(dir) {
		f, err := root.Open(dir)
		if err != nil {
			return err
		}
		if err := errors.Join(f.Sync(), f.Close()); err != nil {
			return err
		}
		if dir == "." {
			return nil
		}
	}
}

func copyMedia(ctx context.Context, dst, src *os.File, size int64, progress func(int64)) error {
	var copied int64
	for copied < size {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := io.CopyN(dst, src, min(size-copied, 8<<20))
		copied += n
		progress(copied)
		if err != nil {
			return err
		}
	}
	return nil
}
