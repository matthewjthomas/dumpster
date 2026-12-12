package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestMediaMoveReturnsBeforeCopyAndSurvivesRequestCancellation(t *testing.T) {
	a := testMediaApp(t)
	handler := a.routes()
	const source = "Dune.mkv"
	writeMediaTestFile(t, filepath.Join(a.dataDir, source), "movie bytes")
	preview := mediaPreviewTest(t, handler, mediaRequest{Source: source, Kind: "movie", ID: 438631})

	// Hold the source lock so the worker cannot open the upload. The confirm
	// request must return without waiting on the worker or on any disk I/O.
	a.uploadMu.Lock()
	locked := true
	defer func() {
		if locked {
			a.uploadMu.Unlock()
		}
	}()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	body, _ := json.Marshal(map[string]string{"token": preview["token"]})
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/media/move", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	reply := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, request)
		reply <- w
	}()
	var receipt mediaMove
	select {
	case w := <-reply:
		if w.Code != http.StatusAccepted {
			t.Fatalf("confirm status %d: %s", w.Code, w.Body.String())
		}
		receipt = decodeMediaTest[struct{ Move mediaMove }](t, w).Move
	case <-time.After(5 * time.Second):
		t.Fatal("confirmation waited for the copy")
	}
	cancel()
	copying := waitForMediaMove(t, handler, receipt.ID, moveCopying)
	if copying.Copied != 0 {
		t.Fatalf("the copy should still be blocked: %+v", copying)
	}
	if retry := queueMediaTestMove(t, handler, preview["token"]); retry.ID != receipt.ID {
		t.Fatalf("replayed confirmation produced a duplicate move: %+v", retry)
	}
	plan, ok := a.media.verify(preview["token"], "dev")
	if !ok {
		t.Fatal("fixture preview did not verify")
	}
	plan.Destination = "Other/Other.mkv"
	serveMediaTest(t, handler, http.MethodPost, "/api/media/move",
		map[string]string{"token": a.media.sign(plan)}, http.StatusConflict)
	a.uploadMu.Unlock()
	locked = false
	waitForMediaMove(t, handler, receipt.ID, moveComplete)
	assertFileContents(t, filepath.Join(a.media.movies.Name(), preview["destination"]), "movie bytes")
}

func TestMediaMoveReportsCopiedBytesAndQueuesOtherFiles(t *testing.T) {
	a := testMediaApp(t)
	handler := a.routes()
	const movie = "Dune.mkv"
	const movieSize = 9 << 20
	original := filepath.Join(a.dataDir, movie)
	writeMediaTestFile(t, original, "movie bytes")
	if err := os.Truncate(original, movieSize); err != nil {
		t.Fatal(err)
	}
	preview := mediaPreviewTest(t, handler, mediaRequest{Source: movie, Kind: "movie", ID: 438631})
	plan, ok := a.media.verify(preview["token"], "dev")
	if !ok {
		t.Fatal("fixture preview did not verify")
	}
	episode := "Severance.S01E02.mkv"
	writeMediaTestFile(t, filepath.Join(a.dataDir, episode), "episode bytes")
	season := 1
	tvPreview := mediaPreviewTest(t, handler, mediaRequest{Source: episode, Kind: "tv", ID: 93405, Season: &season, Episode: 2})

	copyGate := make(chan struct{})
	finishGate := make(chan struct{})
	releaseCopy := sync.OnceFunc(func() { close(copyGate) })
	releaseFinish := sync.OnceFunc(func() { close(finishGate) })
	t.Cleanup(releaseCopy)
	t.Cleanup(releaseFinish)
	runner := func(ctx context.Context, plan mediaPlan, report func(string, int64)) error {
		return a.executeMediaMove(ctx, plan, func(state string, copied int64) {
			report(state, copied)
			if plan.Source == movie && state == moveCopying && copied < movieSize {
				select {
				case <-copyGate:
				case <-ctx.Done():
				}
			}
			if plan.Source == movie && state == moveFinalizing {
				select {
				case <-finishGate:
				case <-ctx.Done():
				}
			}
		})
	}
	first, err := a.media.moves.enqueue(plan, runner, a.mediaMoveFailure)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.After(5 * time.Second)
	poll := time.NewTicker(5 * time.Millisecond)
	defer poll.Stop()
	for {
		move := waitForMediaMove(t, handler, first.ID, moveCopying)
		if move.Copied > 0 {
			if move.Copied >= move.Size || move.Size != movieSize {
				t.Fatalf("wanted intermediate progress: %+v", move)
			}
			break
		}
		select {
		case <-deadline:
			t.Fatal("did not see copied bytes")
		case <-poll.C:
		}
	}
	assertMissing(t, filepath.Join(a.media.movies.Name(), preview["destination"]))
	if _, err := os.Stat(original); err != nil {
		t.Fatalf("the upload was removed while copying: %v", err)
	}
	second := queueMediaTestMove(t, handler, tvPreview["token"])
	queued := waitForMediaMove(t, handler, second.ID, moveQueued)
	if queued.Copied != 0 {
		t.Fatalf("queued move already copied data: %+v", queued)
	}
	files := decodeMediaTest[struct{ Files []fileInfo }](t,
		serveMediaTest(t, handler, http.MethodGet, "/api/files", nil, http.StatusOK)).Files
	if len(files) != 2 || !files[0].Moving || !files[1].Moving {
		t.Fatalf("both files should be marked as moving: %+v", files)
	}
	if got := a.media.moves.list("another-user"); len(got) != 0 {
		t.Fatalf("another user can see move history: %+v", got)
	}
	releaseCopy()
	finalizing := waitForMediaMove(t, handler, first.ID, moveFinalizing)
	if finalizing.Copied != finalizing.Size {
		t.Fatalf("finalizing began before all bytes were copied: %+v", finalizing)
	}
	assertMissing(t, filepath.Join(a.media.movies.Name(), preview["destination"]))
	releaseFinish()
	waitForMediaMove(t, handler, first.ID, moveComplete)
	waitForMediaMove(t, handler, second.ID, moveComplete)
	assertFileContents(t, filepath.Join(a.media.tv.Name(), tvPreview["destination"]), "episode bytes")
}

func TestStoppingMediaWorkerKeepsOriginalAndRemovesPartialCopy(t *testing.T) {
	a := testMediaApp(t)
	handler := a.routes()
	const source = "Dune.mkv"
	const size = 9 << 20
	original := filepath.Join(a.dataDir, source)
	writeMediaTestFile(t, original, "movie bytes")
	if err := os.Truncate(original, size); err != nil {
		t.Fatal(err)
	}
	preview := mediaPreviewTest(t, handler, mediaRequest{Source: source, Kind: "movie", ID: 438631})
	plan, ok := a.media.verify(preview["token"], "dev")
	if !ok {
		t.Fatal("fixture preview did not verify")
	}
	started := make(chan struct{})
	runner := func(ctx context.Context, plan mediaPlan, report func(string, int64)) error {
		return a.executeMediaMove(ctx, plan, func(state string, copied int64) {
			report(state, copied)
			if state == moveCopying && copied < size {
				close(started)
				<-ctx.Done()
			}
		})
	}
	move, err := a.media.moves.enqueue(plan, runner, a.mediaMoveFailure)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("move did not start copying")
	}
	a.media.moves.close()
	waitForMediaMove(t, handler, move.ID, moveFailed)
	if info, err := os.Stat(original); err != nil || info.Size() != size {
		t.Fatalf("the source should be unchanged: %v, %v", info, err)
	}
	entries, err := os.ReadDir(filepath.Dir(filepath.Join(a.media.movies.Name(), preview["destination"])))
	if err != nil || len(entries) != 0 {
		t.Fatalf("expected no library files after interruption: %v, %v", entries, err)
	}
}
