package pkg

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"
)

// newHLSTestService builds a service with no S3 and no credentials. Everything
// these tests exercise is pure HTTP/task handling.
func newHLSTestService(t *testing.T, enabled bool) *HTTPService {
	t.Helper()

	conf := &Config{
		HLS: &HLSConf{
			Enabled:           enabled,
			DurationThreshold: 1200,
			SegmentTime:       6,
			WorkerLimit:       1,
			UploadConcurrency: 1,
		},
		WistiaConf: &WistiaConf{WorkerLimit: 1},
		DBConf:     &DBConfig{FilePath: filepath.Join(t.TempDir(), "t.db")},
		TempDir:    t.TempDir(),
	}

	return NewHTTP(conf)
}

// hlsTestRouter mounts the handler the same way Start does so mux.Vars works.
func hlsTestRouter(s *HTTPService) *mux.Router {
	router := mux.NewRouter()
	router.HandleFunc("/hls/{hash}", s.PatchHLS).Methods("POST")
	router.HandleFunc("/hls", s.PatchHLS).Methods("POST")
	return router
}

// hlsMoveTestRouter mounts both patch and move handlers for the mutual
// exclusion tests.
func hlsMoveTestRouter(s *HTTPService) *mux.Router {
	router := hlsTestRouter(s)
	router.HandleFunc("/move/{hash}", s.VideoToS3).Methods("POST")
	router.HandleFunc("/move", s.VideoToS3).Methods("POST")
	return router
}

// injectRunningTask adds a running task to the global map and removes it when
// the test ends.
func injectRunningTask(t *testing.T, id, kind string, hashes ...string) {
	t.Helper()
	tasksMu.Lock()
	tasks[id] = &Task{
		ID:     id,
		Kind:   kind,
		Hashes: hashes,
		Status: TASK_STATUS_RUNNING,
	}
	tasksMu.Unlock()
	t.Cleanup(func() {
		tasksMu.Lock()
		delete(tasks, id)
		tasksMu.Unlock()
	})
}

// waitForHLSIdle waits until no running hls task owns hash, so a background
// goroutine cannot write the global map after the test cleanup runs.
func waitForHLSIdle(t *testing.T, hash string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for findBusyTask("hls", hash) != nil {
		if time.Now().After(deadline) {
			t.Fatalf("hls task for %q did not finish within 5s", hash)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func deleteTask(t *testing.T, id string) {
	t.Helper()
	tasksMu.Lock()
	delete(tasks, id)
	tasksMu.Unlock()
}

func decodeTask(t *testing.T, recorder *httptest.ResponseRecorder) Task {
	t.Helper()
	var payload struct {
		Status bool `json:"status"`
		Data   Task `json:"data"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode body: %v (body=%s)", err, recorder.Body.String())
	}
	if !payload.Status {
		t.Fatalf("status field = false, want true (body=%s)", recorder.Body.String())
	}
	return payload.Data
}

func TestHLSPatchDisabled(t *testing.T) {
	s := newHLSTestService(t, false)
	router := hlsTestRouter(s)

	req := httptest.NewRequest(http.MethodPost, "/hls/abc", nil)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusBadRequest)
	}

	var payload APIStandardError
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode body: %v (body=%s)", err, recorder.Body.String())
	}
	if payload.Status {
		t.Fatalf("status field = true, want false")
	}
	if !strings.Contains(payload.Error, "hls is disabled") {
		t.Fatalf("error = %q, want it to mention the disabled check", payload.Error)
	}
}

func TestHLSPatchEmptyBody(t *testing.T) {
	s := newHLSTestService(t, true)
	router := hlsTestRouter(s)

	req := httptest.NewRequest(http.MethodPost, "/hls", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d (body=%s)", recorder.Code, http.StatusBadRequest, recorder.Body.String())
	}
}

func TestHLSPatchConflictWithMove(t *testing.T) {
	s := newHLSTestService(t, true)
	router := hlsTestRouter(s)

	const taskID = "test-busy-move-task"
	tasksMu.Lock()
	tasks[taskID] = &Task{
		ID:     taskID,
		Kind:   "move",
		Hashes: []string{"abc"},
		Status: TASK_STATUS_RUNNING,
	}
	tasksMu.Unlock()
	t.Cleanup(func() {
		tasksMu.Lock()
		delete(tasks, taskID)
		tasksMu.Unlock()
	})

	req := httptest.NewRequest(http.MethodPost, "/hls/abc", nil)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusConflict {
		t.Fatalf("status = %d, want %d (body=%s)", recorder.Code, http.StatusConflict, recorder.Body.String())
	}

	var payload APIStandardError
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if payload.Error != "hash is being moved" {
		t.Fatalf("error = %q, want %q", payload.Error, "hash is being moved")
	}
}

func TestHLSPatchAcceptsSingleHash(t *testing.T) {
	s := newHLSTestService(t, true)
	router := hlsTestRouter(s)

	req := httptest.NewRequest(http.MethodPost, "/hls/abc", nil)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d (body=%s)", recorder.Code, http.StatusOK, recorder.Body.String())
	}

	var payload struct {
		Status bool `json:"status"`
		Data   Task `json:"data"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode body: %v (body=%s)", err, recorder.Body.String())
	}
	if !payload.Status {
		t.Fatalf("status field = false, want true (body=%s)", recorder.Body.String())
	}
	if payload.Data.Kind != "hls" {
		t.Fatalf("kind = %q, want %q", payload.Data.Kind, "hls")
	}
	if payload.Data.ID == "" {
		t.Fatal("task id is empty")
	}
	if len(payload.Data.Hashes) != 1 || payload.Data.Hashes[0] != "abc" {
		t.Fatalf("hashes = %v, want [abc]", payload.Data.Hashes)
	}
	if payload.Data.Status != TASK_STATUS_RUNNING {
		t.Fatalf("task status = %q, want %q", payload.Data.Status, TASK_STATUS_RUNNING)
	}

	// Cleanup removes the finished task from the global map, but only after the
	// background goroutine has replaced it (otherwise the goroutine would write
	// to the map after the test ended).
	taskID := payload.Data.ID
	t.Cleanup(func() {
		tasksMu.Lock()
		delete(tasks, taskID)
		tasksMu.Unlock()
	})

	deadline := time.Now().Add(5 * time.Second)
	for findBusyTask("hls", "abc") != nil {
		if time.Now().After(deadline) {
			t.Fatal("hls task did not finish within 5s")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestHLSPatchRejectsInvalidHash(t *testing.T) {
	s := newHLSTestService(t, true)
	router := hlsTestRouter(s)

	cases := map[string]string{
		"traversal": "../../etc",
		"slash":     "a/b",
		"too long":  strings.Repeat("a", 65),
		"empty":     "",
	}

	for name, hash := range cases {
		t.Run(name, func(t *testing.T) {
			body, err := json.Marshal(MultipleMediaBody{HashList: []string{hash}})
			if err != nil {
				t.Fatalf("marshal body: %v", err)
			}

			req := httptest.NewRequest(http.MethodPost, "/hls", bytes.NewReader(body))
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, req)

			if recorder.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want %d (body=%s)", recorder.Code, http.StatusBadRequest, recorder.Body.String())
			}

			var payload APIStandardError
			if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
				t.Fatalf("decode body: %v (body=%s)", err, recorder.Body.String())
			}
			if payload.Status {
				t.Fatal("status field = true, want false")
			}
			if !strings.HasPrefix(payload.Error, "invalid hash:") {
				t.Fatalf("error = %q, want the invalid hash prefix", payload.Error)
			}
			if hash != "" && findBusyTask("hls", hash) != nil {
				t.Fatalf("invalid hash %q created a task", hash)
			}
		})
	}
}

func TestHLSPatchDeduplicatesHashes(t *testing.T) {
	s := newHLSTestService(t, true)
	router := hlsTestRouter(s)

	body := strings.NewReader(`{"media":["abc","abc"]}`)
	req := httptest.NewRequest(http.MethodPost, "/hls", body)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d (body=%s)", recorder.Code, http.StatusOK, recorder.Body.String())
	}

	task := decodeTask(t, recorder)
	if len(task.Hashes) != 1 || task.Hashes[0] != "abc" {
		t.Fatalf("hashes = %v, want [abc]", task.Hashes)
	}

	waitForHLSIdle(t, "abc")
	deleteTask(t, task.ID)
}

func TestHLSPatchConflictWithHLS(t *testing.T) {
	s := newHLSTestService(t, true)
	router := hlsTestRouter(s)

	injectRunningTask(t, "test-busy-hls-task", "hls", "abc")

	req := httptest.NewRequest(http.MethodPost, "/hls/abc", nil)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusConflict {
		t.Fatalf("status = %d, want %d (body=%s)", recorder.Code, http.StatusConflict, recorder.Body.String())
	}

	var payload APIStandardError
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if payload.Error != "hash is being patched" {
		t.Fatalf("error = %q, want %q", payload.Error, "hash is being patched")
	}
}

func TestMoveConflictWithHLS(t *testing.T) {
	s := newHLSTestService(t, true)
	router := hlsMoveTestRouter(s)

	injectRunningTask(t, "test-busy-hls-task-for-move", "hls", "abc")

	req := httptest.NewRequest(http.MethodPost, "/move/abc", nil)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusConflict {
		t.Fatalf("status = %d, want %d (body=%s)", recorder.Code, http.StatusConflict, recorder.Body.String())
	}

	var payload APIStandardError
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if payload.Error != "hash is being patched" {
		t.Fatalf("error = %q, want %q", payload.Error, "hash is being patched")
	}

	if findBusyTask("move", "abc") != nil {
		t.Fatal("a rejected move request inserted a move task")
	}
}

func TestHLSPatchConcurrentRequestsCannotBothStart(t *testing.T) {
	conf := &Config{
		HLS: &HLSConf{
			Enabled:           true,
			DurationThreshold: 1200,
			SegmentTime:       6,
			WorkerLimit:       1,
			UploadConcurrency: 1,
		},
		WistiaConf: &WistiaConf{WorkerLimit: 1},
		DBConf:     &DBConfig{FilePath: filepath.Join(t.TempDir(), "t.db")},
		TempDir:    t.TempDir(),
		// A storage config (never contacted) keeps patchRendition from failing
		// before the worker slot, so the first task stays running until the
		// test releases the semaphore.
		Storage: &StorageConfig{S3: &S3Config{
			AccessKey:  "test-key",
			SecretKey:  "test-secret",
			Bucket:     "test-bucket",
			Region:     "us-east-1",
			PrefixPath: "test-prefix",
		}},
	}
	s := NewHTTP(conf)
	router := hlsTestRouter(s)

	const hash = "concurrent"
	video := &WistiaRespVideo{
		HashId:   hash,
		Duration: 2000,
		Assets: &AssetList{
			{
				Type:   "HdMp4VideoFile",
				Url:    "http://127.0.0.1:1/never-downloaded.mp4",
				Height: 720,
			},
		},
	}
	bin, err := json.Marshal(video)
	if err != nil {
		t.Fatalf("marshal video: %v", err)
	}
	if err := NewDBHelper(conf.DBConf).SaveVideoInfo(hash, bytes.NewReader(bin)); err != nil {
		t.Fatalf("seed BoltDB: %v", err)
	}

	// Hold the only worker slot: the background goroutine blocks in Acquire,
	// so the first task cannot reach a terminal state before the second request.
	if err := s.hls.Acquire(context.Background()); err != nil {
		t.Fatalf("acquire worker slot: %v", err)
	}
	released := false
	release := func() {
		if !released {
			released = true
			s.hls.Release()
		}
	}

	first := httptest.NewRecorder()
	router.ServeHTTP(first, httptest.NewRequest(http.MethodPost, "/hls/"+hash, nil))
	if first.Code != http.StatusOK {
		release()
		t.Fatalf("first status = %d, want %d (body=%s)", first.Code, http.StatusOK, first.Body.String())
	}
	task := decodeTask(t, first)

	t.Cleanup(func() {
		release()
		waitForHLSIdle(t, hash)
		deleteTask(t, task.ID)
	})

	second := httptest.NewRecorder()
	router.ServeHTTP(second, httptest.NewRequest(http.MethodPost, "/hls/"+hash, nil))
	if second.Code != http.StatusConflict {
		t.Fatalf("second status = %d, want %d (body=%s)", second.Code, http.StatusConflict, second.Body.String())
	}

	var payload APIStandardError
	if err := json.Unmarshal(second.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if payload.Error != "hash is being patched" {
		t.Fatalf("error = %q, want %q", payload.Error, "hash is being patched")
	}
}

func TestRenditionStatusFor(t *testing.T) {
	cases := []struct {
		reason string
		want   string
	}{
		{"", hlsStatusPatched},
		{hlsReasonAlreadyPatched, hlsStatusSkipped},
		{hlsReasonDurationBelowThreshold, hlsStatusSkipped},
		{hlsReasonSourceIsPlaylist, hlsStatusSkipped},
		{HLSReasonNotH264AAC, hlsStatusSkipped},
		{hlsReasonNoVideoFiles, hlsStatusSkipped},
		{HLSReasonNoVideoStream, hlsStatusSkipped},
		{HLSReasonNoAudioStream, hlsStatusSkipped},
		{HLSReasonProbeFailed, hlsStatusFailed},
		{hlsReasonDownloadFailed, hlsStatusFailed},
		{hlsReasonRemuxFailed, hlsStatusFailed},
		{hlsReasonUploadFailed, hlsStatusFailed},
		{hlsReasonSourceMissing, hlsStatusFailed},
		{hlsReasonMetadataUnavailable, hlsStatusFailed},
	}

	for _, testCase := range cases {
		name := testCase.reason
		if name == "" {
			name = "empty-reason"
		}
		t.Run(name, func(t *testing.T) {
			if got := renditionStatusFor(testCase.reason); got != testCase.want {
				t.Fatalf("renditionStatusFor(%q) = %q, want %q", testCase.reason, got, testCase.want)
			}
		})
	}
}
