package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type mediaTestTransport func(*http.Request) (*http.Response, error)

func (f mediaTestTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func fixtureTMDB(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer test-token" {
		http.Error(w, "missing credential", http.StatusUnauthorized)
		return
	}
	const movie = `{"id":438631,"title":"Dune","release_date":"2021-10-22"}`
	const tv = `{"id":93405,"name":"Severance","first_air_date":"2022-02-18"}`
	switch r.URL.Path {
	case "/3/search/movie":
		if query := r.URL.Query(); query.Get("query") != "Dune" || query.Get("primary_release_year") != "2021" {
			http.Error(w, "bad movie search", http.StatusBadRequest)
			return
		}
		fmt.Fprintf(w, `{"results":[%s,{"id":841,"title":"Dune","release_date":"1984-12-14"}]}`, movie)
	case "/3/movie/438631":
		fmt.Fprint(w, movie)
	case "/3/search/tv":
		if query := r.URL.Query(); query.Get("query") != "Severance" || query.Get("first_air_date_year") != "2022" {
			http.Error(w, "bad show search", http.StatusBadRequest)
			return
		}
		fmt.Fprintf(w, `{"results":[%s]}`, tv)
	case "/3/tv/93405":
		fmt.Fprint(w, tv)
	case "/3/tv/93405/season/1/episode/2":
		fmt.Fprint(w, `{"name":"Half Loop"}`)
	case "/3/tv/93405/season/0/episode/1":
		fmt.Fprint(w, `{"name":"Behind / the Scenes"}`)
	default:
		http.NotFound(w, r)
	}
}

func testMediaApp(t *testing.T) *app {
	t.Helper()
	a := testApp(t)
	var err error
	a.media, err = openMediaMode(a.dataDir, t.TempDir(), t.TempDir(), tmdbClient{
		baseURL: "https://tmdb.example/3",
		token:   "test-token",
		client: &http.Client{Transport: mediaTestTransport(func(r *http.Request) (*http.Response, error) {
			recorder := httptest.NewRecorder()
			fixtureTMDB(recorder, r)
			return recorder.Result(), nil
		})},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.media.close)
	return a
}

func TestMediaMovieSearchPreviewAndMove(t *testing.T) {
	a := testMediaApp(t)
	handler := a.routes()
	source := "Imports/Dune.2021.2160p.WEB-DL.mkv"
	request := multipartPathRequest(t, source, map[string]string{"video.mkv": "movie bytes"})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusCreated {
		t.Fatalf("upload status = %d: %s", response.Code, response.Body.String())
	}
	list := serveMediaTest(t, handler, http.MethodGet, "/api/files", nil, http.StatusOK)
	files := decodeMediaTest[struct{ Files []fileInfo }](t, list).Files
	if len(files) != 1 || files[0].Media == nil || files[0].Media.Query != "Dune" || files[0].Media.Year != 2021 {
		t.Fatalf("movie guess missing from file list: %s", list.Body.String())
	}
	search := serveMediaTest(t, handler, http.MethodPost, "/api/media/search", mediaRequest{
		Source: source, Kind: "movie", Query: "Dune", Year: 2021,
	}, http.StatusOK)
	matches := decodeMediaTest[struct{ Matches []mediaMatch }](t, search).Matches
	if len(matches) != 2 || matches[0].Year != 2021 || matches[1].Year != 1984 {
		t.Fatalf("unexpected matches: %+v", matches)
	}
	preview := mediaPreviewTest(t, handler, mediaRequest{Source: source, Kind: "movie", ID: matches[0].ID})
	if preview["destination"] != "Dune (2021)/Dune (2021).mkv" {
		t.Fatal(preview)
	}
	original := filepath.Join(a.dataDir, source)
	target := filepath.Join(a.media.movies.Name(), preview["destination"])
	assertFileContents(t, original, "movie bytes")
	assertMissing(t, target)
	move := map[string]string{"token": preview["token"]}
	receipt := queueMediaTestMove(t, handler, move["token"])
	done := waitForMediaMove(t, handler, receipt.ID, moveComplete)
	if done.Copied != int64(len("movie bytes")) {
		t.Fatalf("completed byte count: %+v", done)
	}
	assertFileContents(t, target, "movie bytes")
	assertMissing(t, original)
	serveMediaTest(t, handler, http.MethodGet, "/files/"+source, nil, http.StatusNotFound)
	if retry := queueMediaTestMove(t, handler, move["token"]); retry.ID != receipt.ID || retry.State != moveComplete {
		t.Fatalf("duplicate completion did not return the same receipt: %+v", retry)
	}
	files = decodeMediaTest[struct{ Files []fileInfo }](t, serveMediaTest(t, handler, http.MethodGet, "/api/files", nil, http.StatusOK)).Files
	if len(files) != 0 {
		t.Fatalf("moved video still listed: %+v", files)
	}
	entries, err := os.ReadDir(filepath.Dir(target))
	if err != nil || len(entries) != 1 {
		t.Fatalf("unexpected library entries %v: %v", entries, err)
	}
}

func TestMediaTVVerifiesEpisodeAndUsesSeasonFolder(t *testing.T) {
	a := testMediaApp(t)
	handler := a.routes()
	const source = "Severance.2022.S01E02.1080p.MKV"
	upload := createResumable(t, handler, source, 7)
	request := mediaRequest{Source: source, Kind: "tv", Query: "Severance", Year: 2022, ID: 93405}
	serveMediaTest(t, handler, http.MethodPost, "/api/media/search", request, http.StatusNotFound)
	appendChunk(t, handler, upload.ID, 0, "episode", http.StatusOK)
	response := serveMediaTest(t, handler, http.MethodPost, "/api/media/search", request, http.StatusOK)
	if matches := decodeMediaTest[struct{ Matches []mediaMatch }](t, response).Matches; len(matches) != 1 || matches[0].ID != request.ID {
		t.Fatalf("unexpected TV matches: %+v", matches)
	}
	serveMediaTest(t, handler, http.MethodPost, "/api/media/preview", request, http.StatusBadRequest)
	specials := 0
	request.Season, request.Episode = &specials, 1
	special := mediaPreviewTest(t, handler, request)
	if special["destination"] != "Severance (2022)/Season 00/Severance (2022) - S00E01 - Behind the Scenes.MKV" {
		t.Fatal(special)
	}
	season := 1
	request.Season, request.Episode = &season, 99
	serveMediaTest(t, handler, http.MethodPost, "/api/media/preview", request, http.StatusNotFound)
	request.Episode = 2
	preview := mediaPreviewTest(t, handler, request)
	if preview["episodeTitle"] != "Half Loop" || preview["destination"] != "Severance (2022)/Season 01/Severance (2022) - S01E02 - Half Loop.MKV" {
		t.Fatal(preview)
	}
	move := queueMediaTestMove(t, handler, preview["token"])
	waitForMediaMove(t, handler, move.ID, moveComplete)
	assertFileContents(t, filepath.Join(a.media.tv.Name(), preview["destination"]), "episode")
	assertMissing(t, filepath.Join(a.dataDir, source))
}

func TestMediaStalePreviewAndLibraryCollision(t *testing.T) {
	a := testMediaApp(t)
	handler := a.routes()
	const source = "Dune.mp4"
	original := filepath.Join(a.dataDir, source)
	writeMediaTestFile(t, original, "original")
	request := mediaRequest{Source: source, Kind: "movie", ID: 438631}
	preview := mediaPreviewTest(t, handler, request)
	target := filepath.Join(a.media.movies.Name(), preview["destination"])
	if err := os.Mkdir(filepath.Dir(target), directoryMode); err != nil {
		t.Fatal(err)
	}
	writeMediaTestFile(t, target, "already in library")
	move := queueMediaTestMove(t, handler, preview["token"])
	failed := waitForMediaMove(t, handler, move.ID, moveFailed)
	if !strings.Contains(failed.Error, "already exists") {
		t.Fatalf("collision was not reported: %+v", failed)
	}
	serveMediaTest(t, handler, http.MethodPost, "/api/media/preview", request, http.StatusConflict)
	assertFileContents(t, original, "original")
	assertFileContents(t, target, "already in library")
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	writeMediaTestFile(t, original, "replacement")
	previousID := move.ID
	move = queueMediaTestMove(t, handler, preview["token"])
	failed = waitForMediaMove(t, handler, move.ID, moveFailed)
	if move.ID == previousID || !strings.Contains(failed.Error, "video changed") {
		t.Fatalf("changed upload was not reported on a new attempt: %+v", failed)
	}
	assertFileContents(t, original, "replacement")
	assertMissing(t, target)
}

func TestMediaDoesNotMoveWithoutValidPreview(t *testing.T) {
	a := testMediaApp(t)
	handler := a.routes()
	source := filepath.Join(a.dataDir, "Dune.mkv")
	writeMediaTestFile(t, source, "movie")
	preview := mediaPreviewTest(t, handler, mediaRequest{Source: "Dune.mkv", Kind: "movie", ID: 438631})
	serveMediaTest(t, handler, http.MethodPost, "/api/media/move", map[string]string{"token": preview["token"] + "x"}, http.StatusBadRequest)
	if _, ok := a.media.verify(preview["token"], "another user"); ok {
		t.Fatal("preview was accepted for another user")
	}
	plan, ok := a.media.verify(preview["token"], "dev")
	if !ok {
		t.Fatal("invalid fixture preview")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := a.executeMediaMove(ctx, plan, func(string, int64) {}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled move returned %v", err)
	}
	assertFileContents(t, source, "movie")
	assertMissing(t, filepath.Join(a.media.movies.Name(), preview["destination"]))
}

func TestMediaRejectsInvalidSourcesAndSymlinkFolders(t *testing.T) {
	a := testMediaApp(t)
	handler := a.routes()
	request := mediaRequest{Kind: "movie", ID: 438631}
	for _, invalid := range []string{"../Dune.mkv", "directory/../Dune.mkv", "Dune.srt", ".dumpster-uploads/hidden.mkv"} {
		request.Source = invalid
		serveMediaTest(t, handler, http.MethodPost, "/api/media/preview", request, http.StatusBadRequest)
	}
	external := t.TempDir()
	movie := filepath.Join(external, "Dune.mkv")
	writeMediaTestFile(t, movie, "external movie")
	request.Source = "Link.mkv"
	if err := os.Symlink(movie, filepath.Join(a.dataDir, request.Source)); err != nil {
		t.Fatal(err)
	}
	serveMediaTest(t, handler, http.MethodPost, "/api/media/preview", request, http.StatusNotFound)
	request.Source = "Dune.mkv"
	writeMediaTestFile(t, filepath.Join(a.dataDir, request.Source), "local movie")
	preview := mediaPreviewTest(t, handler, request)
	if err := os.Symlink(external, filepath.Join(a.media.movies.Name(), "Dune (2021)")); err != nil {
		t.Fatal(err)
	}
	serveMediaTest(t, handler, http.MethodPost, "/api/media/preview", request, http.StatusConflict)
	move := queueMediaTestMove(t, handler, preview["token"])
	failed := waitForMediaMove(t, handler, move.ID, moveFailed)
	if !strings.Contains(failed.Error, "symbolic link") {
		t.Fatalf("blocked library folder was not reported: %+v", failed)
	}
	assertMissing(t, filepath.Join(external, "Dune (2021).mkv"))
	assertFileContents(t, filepath.Join(a.dataDir, request.Source), "local movie")
}

func TestMediaDefaultsOffAndRequiresAuthentication(t *testing.T) {
	t.Setenv("MEDIA_MODE", "false")
	t.Setenv("TMDB_READ_TOKEN", "")
	a := testApp(t)
	if mode, err := mediaFromEnv(a.dataDir); err != nil || mode != nil {
		t.Fatalf("media mode off: got %v, %v", mode, err)
	}
	writeMediaTestFile(t, filepath.Join(a.dataDir, "Dune.mkv"), "movie")
	list := serveMediaTest(t, a.routes(), http.MethodGet, "/api/files", nil, http.StatusOK)
	if strings.Contains(list.Body.String(), `"media"`) {
		t.Fatal(list.Body.String())
	}
	serveMediaTest(t, a.routes(), http.MethodPost, "/api/media/search", mediaRequest{}, http.StatusMethodNotAllowed)
	t.Setenv("MEDIA_MODE", "true")
	if _, err := mediaFromEnv(a.dataDir); err == nil {
		t.Fatal("expected an error for enabled media mode without a token")
	}
	authApp := testMediaApp(t)
	authApp.authBypass = false
	for _, endpoint := range []string{"search", "preview", "move"} {
		serveMediaTest(t, authApp.routes(), http.MethodPost, "/api/media/"+endpoint, mediaRequest{}, http.StatusForbidden)
	}
	serveMediaTest(t, authApp.routes(), http.MethodGet, "/api/media/moves", nil, http.StatusForbidden)
	if _, err := openMediaMode(a.dataDir, a.dataDir, t.TempDir(), tmdbClient{}); err == nil {
		t.Fatal("accepted upload directory as library root")
	}
	nested := filepath.Join(a.dataDir, "movies")
	if err := os.Mkdir(nested, directoryMode); err != nil {
		t.Fatal(err)
	}
	if _, err := openMediaMode(a.dataDir, nested, t.TempDir(), tmdbClient{}); err == nil {
		t.Fatal("accepted a library inside the upload directory")
	}
}

func TestMediaFilenameGuesses(t *testing.T) {
	for _, tc := range []struct {
		path, kind, query string
		year, season, ep  int
	}{
		{"Dune.Part.Two.2024.2160p.WEB-DL.mkv", "movie", "Dune Part Two", 2024, -1, 0},
		{"1917 (2019).mp4", "movie", "1917", 2019, -1, 0},
		{"1917.mp4", "movie", "1917", 0, -1, 0},
		{"Severance.2022.S01E02.1080p.MKV", "tv", "Severance", 2022, 1, 2},
		{"Doctor.Who.2005.0x01.webm", "tv", "Doctor Who", 2005, 0, 1},
		{"Show (2019)/Season 14/S14E03.mkv", "tv", "Show", 2019, 14, 3},
		{"Show.S01E02E03.mkv", "tv", "Show", 0, -1, 0},
		{"Show.S01E02-E03.mkv", "tv", "Show", 0, -1, 0},
	} {
		t.Run(tc.path, func(t *testing.T) {
			guess := guessMedia(tc.path)
			season := -1
			if guess.Season != nil {
				season = *guess.Season
			}
			if guess.Kind != tc.kind || guess.Query != tc.query || guess.Year != tc.year ||
				season != tc.season || guess.Episode != tc.ep {
				t.Fatalf("guess: %+v; season: %d", guess, season)
			}
		})
	}
	if guessMedia("subtitle.srt") != nil {
		t.Fatal("sidecar file is not a video")
	}
	want := "Doctor Who (2005)/Season 00/Doctor Who (2005) - S00E01 - Behind the Scenes.mp4"
	if got := mediaDestination("tv", mediaMatch{Title: `Doctor: Who`, Year: 2005}, 0, 1, "Behind / the Scenes", "video.mp4"); got != want {
		t.Fatalf("destination %q, want %q", got, want)
	}
}

func serveMediaTest(t *testing.T, handler http.Handler, method, url string, body any, status int) *httptest.ResponseRecorder {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(method, url, bytes.NewReader(data))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != status {
		t.Fatalf("%s %s: got status %d, want %d: %s", method, url, response.Code, status, response.Body.String())
	}
	return response
}

func decodeMediaTest[T any](t *testing.T, response *httptest.ResponseRecorder) T {
	t.Helper()
	var result T
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func mediaPreviewTest(t *testing.T, handler http.Handler, request mediaRequest) map[string]string {
	t.Helper()
	return decodeMediaTest[map[string]string](t, serveMediaTest(t, handler, http.MethodPost, "/api/media/preview", request, http.StatusOK))
}

func queueMediaTestMove(t *testing.T, handler http.Handler, token string) mediaMove {
	t.Helper()
	response := serveMediaTest(t, handler, http.MethodPost, "/api/media/move", map[string]string{"token": token}, http.StatusAccepted)
	return decodeMediaTest[struct{ Move mediaMove }](t, response).Move
}

func listMediaTestMoves(t *testing.T, handler http.Handler) []mediaMove {
	t.Helper()
	response := serveMediaTest(t, handler, http.MethodGet, "/api/media/moves", nil, http.StatusOK)
	return decodeMediaTest[struct{ Moves []mediaMove }](t, response).Moves
}

func waitForMediaMove(t *testing.T, handler http.Handler, id, state string) mediaMove {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		for _, move := range listMediaTestMoves(t, handler) {
			if move.ID == id {
				if move.State == state {
					return move
				}
				if !move.active() {
					t.Fatalf("move %s ended in %s, wanted %s: %s", id, move.State, state, move.Error)
				}
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("move %s did not reach %s", id, state)
		case <-ticker.C:
		}
	}
}

func assertMissing(t *testing.T, name string) {
	t.Helper()
	if _, err := os.Lstat(name); !os.IsNotExist(err) {
		t.Fatalf("%s should not exist: %v", name, err)
	}
}

func writeMediaTestFile(t *testing.T, name, contents string) {
	t.Helper()
	if err := os.WriteFile(name, []byte(contents), fileMode); err != nil {
		t.Fatal(err)
	}
}
