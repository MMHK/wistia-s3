package pkg

// Isolated HLS end-to-end suite.
//
// This test writes real objects to the configured S3 bucket, so it is opt-in
// (HLS_E2E=1). The IAM principal is scoped to S3_PREFIX, so the throwaway
// prefix is nested under that root:
//
//   - the S3Config is built here, never from LoadS3ConfigWithEnv;
//   - PrefixPath is "<root>/hls-e2e-<unixnano>" where root is
//     HLS_E2E_PREFIX_ROOT or S3_PREFIX;
//   - CloudFront is disabled, so no mirror writes and no invalidations;
//   - deletePrefix only ever lists/deletes "<prefix>/" (the created leaf);
//   - t.Cleanup deletes the leaf and fails if it cannot verify empty.
//
// Run inside the e2e image (Go 1.26.4 + static ffmpeg):
//
//	docker run --rm -v "${PWD}:/app" -w /app --env-file .env -e HLS_E2E=1 \
//	  wistia-s3:e2e go test ./pkg/ -run TestE2E_HLS -count=1 -v -timeout 30m

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/gorilla/mux"

	_ "wistia-s3/tests"
)

const (
	hlsE2EExamplePath      = "../tests/example.m4v"
	hlsE2EPlaylistType     = "application/vnd.apple.mpegurl"
	hlsE2ESegmentType      = "video/mp2t"
	hlsE2ELongDuration     = 1334.73 // tests/example.m4v, seconds
	hlsE2EShortDuration    = 300.0
	hlsE2EHeight           = 224
	hlsE2EAsyncPollEvery   = 200 * time.Millisecond
	hlsE2EAsyncPollTimeout = 10 * time.Minute
)

// hlsE2ETaskPayload mirrors the /tasks/{id} response shape used by this suite.
type hlsE2ETaskPayload struct {
	Status bool `json:"status"`
	Data   struct {
		ID     string   `json:"id"`
		Kind   string   `json:"kind"`
		Status string   `json:"status"`
		Hashes []string `json:"hashes"`
		Result []struct {
			Hash       string `json:"hash"`
			Status     string `json:"status"`
			Reason     string `json:"reason"`
			Patched    int    `json:"patched"`
			Skipped    int    `json:"skipped"`
			Renditions []struct {
				Height   int    `json:"height"`
				Status   string `json:"status"`
				Reason   string `json:"reason"`
				Segments int    `json:"segments"`
				Url      string `json:"url"`
			} `json:"renditions"`
		} `json:"result"`
	} `json:"data"`
}

type hlsE2ESuite struct {
	t       *testing.T
	conf    *S3Config
	config  *Config
	storage IStorage
	client  *s3.S3
	bucket  string
	prefix  string
	tempDir string
	dbPath  string
	svc     *HTTPService

	examplePath string
	fileSize    int
	srcHash     string
	srcKey      string
	srcURL      string
	suffix      string
}

func TestE2E_HLS(t *testing.T) {
	if os.Getenv("HLS_E2E") != "1" {
		t.Skip("set HLS_E2E=1 to run the HLS e2e suite (writes to S3)")
	}

	examplePath := hlsE2EExamplePath
	info, err := os.Stat(examplePath)
	if err != nil {
		t.Skipf("%s missing, HLS e2e needs the 22 minute fixture: %v", examplePath, err)
	}

	env := map[string]string{
		"S3_KEY":    os.Getenv("S3_KEY"),
		"S3_SECRET": os.Getenv("S3_SECRET"),
		"S3_BUCKET": os.Getenv("S3_BUCKET"),
		"S3_REGION": os.Getenv("S3_REGION"),
	}
	for name, value := range env {
		if strings.TrimSpace(value) == "" {
			t.Skipf("%s is empty, HLS e2e needs S3 credentials", name)
		}
	}

	suite := newHLSE2ESuite(t, examplePath, int(info.Size()), env)
	t.Logf("e2e suite: bucket=%s prefix=%s temp=%s", suite.bucket, suite.prefix, suite.tempDir)

	t.Run("long_video_patch", func(t *testing.T) { suite.testLongVideoPatch(t) })
	t.Run("idempotent_rerun", func(t *testing.T) { suite.testIdempotentRerun(t) })
	t.Run("short_video_skip", func(t *testing.T) { suite.testShortVideoSkip(t) })
	t.Run("ffmpeg_missing_degrades", func(t *testing.T) { suite.testFFmpegMissingDegrades(t) })
	t.Run("http_async_task", func(t *testing.T) { suite.testHTTPAsyncTask(t) })
}

// hlsE2EPrefixRoot returns the root under which the throwaway e2e prefix is
// nested. HLS_E2E_PREFIX_ROOT wins; otherwise S3_PREFIX; otherwise the suite
// skips (it must never guess a root).
func hlsE2EPrefixRoot(t *testing.T) string {
	t.Helper()

	for _, name := range []string{"HLS_E2E_PREFIX_ROOT", "S3_PREFIX"} {
		if value := strings.Trim(strings.TrimSpace(os.Getenv(name)), "/"); value != "" {
			return value
		}
	}

	t.Skip("set HLS_E2E_PREFIX_ROOT or S3_PREFIX: the e2e prefix is nested under the bucket root prefix")
	return ""
}

// newHLSE2ESuite builds the isolated S3 config, registers teardown, then (and
// only then) uploads the single 32MB fixture. The prefix is unique per run and
// nested under the configured root, because the IAM principal is scoped there.
func newHLSE2ESuite(t *testing.T, examplePath string, fileSize int, env map[string]string) *hlsE2ESuite {
	t.Helper()

	root := hlsE2EPrefixRoot(t)
	prefix := root + "/" + fmt.Sprintf("hls-e2e-%d", time.Now().UnixNano())
	t.Logf("e2e prefix: root=%q run prefix=%q", root, prefix)

	conf := &S3Config{
		AccessKey:  env["S3_KEY"],
		SecretKey:  env["S3_SECRET"],
		Bucket:     env["S3_BUCKET"],
		Region:     env["S3_REGION"],
		PrefixPath: prefix,
		// Hard-disabled: never mirror to CloudFront, never invalidate it.
		CloudFrontDomain: "",
		CloudFrontDistID: "",
	}

	storage, err := NewS3Storage(conf)
	if err != nil {
		t.Fatalf("e2e: create S3 storage: %v", err)
	}

	client := newE2ES3Client(t, conf)

	// Teardown is registered before the first upload; it runs even when a
	// subtest fails, and fails the parent test if the prefix is not empty.
	t.Cleanup(func() {
		deletePrefix(t, client, conf.Bucket, prefix)
	})

	// Teardown is only meaningful if deletes are permitted; check before the
	// first upload so a denied principal cannot leak a whole run.
	ensureDeleteAllowed(t, client, conf.Bucket, prefix)

	tempDir := t.TempDir()

	config := &Config{
		Storage:    &StorageConfig{S3: conf},
		WistiaConf: &WistiaConf{WorkerLimit: 1},
		DBConf:     &DBConfig{FilePath: filepath.Join(tempDir, "hls-e2e.db")},
		HLS: &HLSConf{
			Enabled:           true,
			DurationThreshold: 1200,
			SegmentTime:       6,
			WorkerLimit:       1,
			UploadConcurrency: 4,
			FFmpegPath:        "ffmpeg",
			FFprobePath:       "ffprobe",
		},
		TempDir: tempDir,
		Listen:  ":0",
		Webroot: "../webroot",
	}

	suite := &hlsE2ESuite{
		t:           t,
		conf:        conf,
		config:      config,
		storage:     storage,
		client:      client,
		bucket:      conf.Bucket,
		prefix:      prefix,
		tempDir:     tempDir,
		dbPath:      config.DBConf.FilePath,
		svc:         NewHTTP(config),
		examplePath: examplePath,
		fileSize:    fileSize,
		suffix:      strconv.FormatInt(time.Now().UnixNano()%1_000_000_000, 10),
		srcHash:     "hlse2esrc" + strconv.FormatInt(time.Now().UnixNano()%1_000_000_000, 10),
	}
	suite.srcKey = suite.absolute(fmt.Sprintf("media/%s/224.mp4", suite.srcHash))
	suite.srcURL = suite.publicURL(suite.srcKey)

	putFileFromDisk(t, client, conf.Bucket, suite.srcKey, examplePath, "video/mp4")

	return suite
}

func (s *hlsE2ESuite) absolute(rel string) string {
	return s.prefix + "/" + strings.TrimLeft(rel, "/")
}

func (s *hlsE2ESuite) publicURL(absoluteKey string) string {
	return fmt.Sprintf("https://s3.%s.amazonaws.com/%s/%s", s.conf.Region, s.conf.Bucket, absoluteKey)
}

func (s *hlsE2ESuite) keyFromURL(rawURL string) string {
	prefix := fmt.Sprintf("https://s3.%s.amazonaws.com/%s/", s.conf.Region, s.conf.Bucket)
	if !strings.HasPrefix(rawURL, prefix) {
		s.t.Fatalf("e2e: url %q does not start with %q", rawURL, prefix)
	}
	return strings.TrimPrefix(rawURL, prefix)
}

func (s *hlsE2ESuite) hash(label string) string {
	return "hlse2e" + label + s.suffix
}

// prepareVideo copies the already-uploaded fixture to media/<hash>/224.mp4 and
// writes a fresh index.json for hash. It returns the mp4 URL and the exact
// bytes written, so a later assertion can require a byte-identical file.
func (s *hlsE2ESuite) prepareVideo(t *testing.T, hash string, duration float64) (string, []byte) {
	t.Helper()

	dstKey := s.absolute(fmt.Sprintf("media/%s/224.mp4", hash))
	copyObject(t, s.client, s.bucket, s.srcKey, dstKey)
	mp4URL := s.publicURL(dstKey)

	before := s.writeIndexJSON(t, hash, duration, mp4URL, s.fileSize)
	return mp4URL, before
}

// writeIndexJSON stores a minimal WistiaRespVideo with a single MdMp4VideoFile
// asset and returns the exact bytes uploaded.
func (s *hlsE2ESuite) writeIndexJSON(t *testing.T, hash string, duration float64, assetURL string, fileSize int) []byte {
	t.Helper()

	assets := AssetList{
		&WistiaRespVideoAsset{
			Type:        "MdMp4VideoFile",
			Url:         assetURL,
			FileSize:    fileSize,
			ContentType: "video/mp4",
			Width:       400,
			Height:      hlsE2EHeight,
		},
	}
	video := &WistiaRespVideo{
		Name:     "hls e2e " + hash,
		Id:       1,
		HashId:   hash,
		Duration: float32(duration),
		Status:   "ready",
		Assets:   &assets,
	}

	bin, err := json.Marshal(video)
	if err != nil {
		t.Fatalf("e2e: marshal index.json for %s: %v", hash, err)
	}

	key := fmt.Sprintf("media/%s/index.json", hash)
	if _, _, err := s.storage.PutContent(string(bin), key, &UploadOptions{ContentType: "application/json", PublicRead: true}); err != nil {
		t.Fatalf("e2e: upload index.json for %s: %v", hash, err)
	}
	return bin
}

func (s *hlsE2ESuite) readIndexJSON(t *testing.T, hash string) (*WistiaRespVideo, []byte) {
	t.Helper()

	raw := getObjectBytes(t, s.client, s.bucket, s.absolute(fmt.Sprintf("media/%s/index.json", hash)))
	video := new(WistiaRespVideo)
	if err := json.Unmarshal(raw, video); err != nil {
		t.Fatalf("e2e: parse index.json for %s: %v (body=%s)", hash, err, raw)
	}
	return video, raw
}

func (s *hlsE2ESuite) listHLSKeys(t *testing.T, hash string) []string {
	t.Helper()
	return listKeys(t, s.client, s.bucket, s.absolute(fmt.Sprintf("media/%s/hls/", hash)))
}

// testLongVideoPatch is the main case: BoltDB has no entry, so patchOneVideo
// must fall back to the S3 index.json, remux the 22 minute fixture and patch
// the asset in place.
func (s *hlsE2ESuite) testLongVideoPatch(t *testing.T) {
	hash := s.hash("long")

	mp4URL, before := s.prepareVideo(t, hash, hlsE2ELongDuration)
	t.Logf("long video index.json BEFORE: %s", before)

	result := s.svc.patchOneVideo(hash, false, s.svc.hls, s.storage)
	s.logVideoResult(t, "long_video_patch", result)

	if result.Status != hlsStatusPatched {
		t.Fatalf("status = %q, want %q (reason=%q)", result.Status, hlsStatusPatched, result.Reason)
	}
	if result.Patched != 1 {
		t.Fatalf("patched = %d, want 1", result.Patched)
	}
	if len(result.Renditions) != 1 {
		t.Fatalf("renditions = %d, want 1", len(result.Renditions))
	}
	rendition := result.Renditions[0]
	if rendition.Segments < 200 || rendition.Segments > 240 {
		t.Fatalf("segments = %d, want 200..240", rendition.Segments)
	}
	if rendition.Version == "" {
		t.Fatalf("version is empty")
	}

	// --- S3 objects -------------------------------------------------------
	keys := s.listHLSKeys(t, hash)
	var playlists, segments, unknown []string
	for _, key := range keys {
		switch {
		case strings.HasSuffix(key, "/index.m3u8"):
			playlists = append(playlists, key)
		case strings.HasSuffix(key, ".ts") && strings.Contains(key, "/seg_"):
			segments = append(segments, key)
		default:
			unknown = append(unknown, key)
		}
	}
	t.Logf("long video S3 objects: %d total (%d playlist, %d segments, %d unknown)",
		len(keys), len(playlists), len(segments), len(unknown))

	if len(playlists) != 1 {
		t.Fatalf("playlist count = %d, want exactly 1 (keys=%v)", len(playlists), keys)
	}
	if len(unknown) != 0 {
		t.Fatalf("unexpected objects under hls/: %v", unknown)
	}
	if len(segments) != rendition.Segments {
		t.Fatalf("segment objects = %d, want %d (reported segments)", len(segments), rendition.Segments)
	}

	playlistKey := playlists[0]
	if want := s.keyFromURL(rendition.Url); playlistKey != want {
		t.Fatalf("playlist key = %q, want %q (from rendition url)", playlistKey, want)
	}

	contentType, playlistSize := headObject(t, s.client, s.bucket, playlistKey)
	t.Logf("playlist HEAD: key=%s contentType=%q size=%d", playlistKey, contentType, playlistSize)
	if contentType != hlsE2EPlaylistType {
		t.Fatalf("playlist content type = %q, want %q", contentType, hlsE2EPlaylistType)
	}

	segmentType, segmentSize := headObject(t, s.client, s.bucket, segments[0])
	t.Logf("segment HEAD: key=%s contentType=%q size=%d", segments[0], segmentType, segmentSize)
	if segmentType != hlsE2ESegmentType {
		t.Fatalf("segment content type = %q, want %q", segmentType, hlsE2ESegmentType)
	}

	// --- Playlist body ----------------------------------------------------
	playlist := string(getObjectBytes(t, s.client, s.bucket, playlistKey))
	for _, marker := range []string{"#EXTM3U", "#EXT-X-ENDLIST", "#EXT-X-PLAYLIST-TYPE:VOD"} {
		if !strings.Contains(playlist, marker) {
			t.Fatalf("playlist is missing %q:\n%s", marker, playlist)
		}
	}

	extinfCount, extinfSum := parseHLSPlaylistDurations(t, playlist)
	t.Logf("playlist: EXTINF count=%d sum=%.3fs", extinfCount, extinfSum)
	if extinfCount != len(segments) {
		t.Fatalf("EXTINF count = %d, want %d (segment objects)", extinfCount, len(segments))
	}
	if delta := extinfSum - hlsE2ELongDuration; delta < -2 || delta > 2 {
		t.Fatalf("EXTINF sum = %.3fs, want %.2fs ±2s", extinfSum, hlsE2ELongDuration)
	}

	// --- index.json after patch ------------------------------------------
	video, after := s.readIndexJSON(t, hash)
	t.Logf("long video index.json AFTER: %s", after)

	if len(*video.Assets) != 1 {
		t.Fatalf("assets = %d, want 1", len(*video.Assets))
	}
	asset := (*video.Assets)[0]

	if !strings.HasSuffix(asset.Url, "/index.m3u8") {
		t.Fatalf("asset url = %q, want it to end with /index.m3u8", asset.Url)
	}
	urlParts := strings.Split(asset.Url, "/hls/")
	if len(urlParts) != 2 {
		t.Fatalf("asset url = %q, want it to contain /hls/", asset.Url)
	}
	urlSegments := strings.Split(urlParts[1], "/")
	if len(urlSegments) != 3 {
		t.Fatalf("asset url = %q, want /hls/{version}/{height}/index.m3u8", asset.Url)
	}
	urlVersion := urlSegments[0]
	if urlSegments[1] != strconv.Itoa(hlsE2EHeight) {
		t.Fatalf("asset url height segment = %q, want %d", urlSegments[1], hlsE2EHeight)
	}
	if !strings.Contains(asset.Url, "/hls/"+urlVersion+"/224/") {
		t.Fatalf("asset url = %q, want /hls/%s/224/", asset.Url, urlVersion)
	}
	if asset.Mp4Url != mp4URL {
		t.Fatalf("asset mp4Url = %q, want original %q", asset.Mp4Url, mp4URL)
	}
	if asset.HlsVersion == "" {
		t.Fatalf("asset hlsVersion is empty")
	}
	if asset.HlsVersion != urlVersion {
		t.Fatalf("asset hlsVersion = %q, want url version %q", asset.HlsVersion, urlVersion)
	}
	if rendition.Version != urlVersion {
		t.Fatalf("rendition version = %q, want url version %q", rendition.Version, urlVersion)
	}
	if asset.ContentType != hlsE2EPlaylistType {
		t.Fatalf("asset contentType = %q, want %q", asset.ContentType, hlsE2EPlaylistType)
	}
	if asset.Type != "MdMp4VideoFile" {
		t.Fatalf("asset type = %q, want MdMp4VideoFile (must not change)", asset.Type)
	}
	if asset.FileSize != s.fileSize {
		t.Fatalf("asset fileSize = %d, want %d", asset.FileSize, s.fileSize)
	}
	if asset.Width != 400 || asset.Height != hlsE2EHeight {
		t.Fatalf("asset dimensions = %dx%d, want 400x%d", asset.Width, asset.Height, hlsE2EHeight)
	}
	if !bytes.Contains(after, []byte(`"type":"MdMp4VideoFile"`)) {
		t.Fatalf("index.json lost the original type: %s", after)
	}
	if !bytes.Contains(after, []byte(`"mp4Url":"`)) {
		t.Fatalf("index.json has no mp4Url: %s", after)
	}
}

func (s *hlsE2ESuite) testIdempotentRerun(t *testing.T) {
	hash := s.hash("long")

	before := s.listHLSKeys(t, hash)
	result := s.svc.patchOneVideo(hash, false, s.svc.hls, s.storage)
	s.logVideoResult(t, "idempotent_rerun", result)

	if result.Patched != 0 {
		t.Fatalf("patched = %d on rerun, want 0", result.Patched)
	}
	if result.Reason != hlsReasonAlreadyPatched {
		matched := result.Skipped == 1 && len(result.Renditions) == 1 &&
			result.Renditions[0].Reason == hlsReasonAlreadyPatched
		if !matched {
			t.Fatalf("status=%q reason=%q skipped=%d, want reason %q (or skipped=1 with that reason)",
				result.Status, result.Reason, result.Skipped, hlsReasonAlreadyPatched)
		}
	}

	after := s.listHLSKeys(t, hash)
	if !slices.Equal(before, after) {
		t.Fatalf("rerun changed the object list: before=%d after=%d", len(before), len(after))
	}
	t.Logf("idempotent rerun: object count unchanged at %d", len(after))
}

func (s *hlsE2ESuite) testShortVideoSkip(t *testing.T) {
	hash := s.hash("short")

	_, before := s.prepareVideo(t, hash, hlsE2EShortDuration)

	result := s.svc.patchOneVideo(hash, false, s.svc.hls, s.storage)
	s.logVideoResult(t, "short_video_skip", result)

	if result.Status != hlsStatusSkipped {
		t.Fatalf("status = %q, want %q", result.Status, hlsStatusSkipped)
	}
	if result.Reason != hlsReasonDurationBelowThreshold {
		t.Fatalf("reason = %q, want %q", result.Reason, hlsReasonDurationBelowThreshold)
	}

	if keys := s.listHLSKeys(t, hash); len(keys) != 0 {
		t.Fatalf("short video created %d hls objects, want 0: %v", len(keys), keys)
	}

	_, after := s.readIndexJSON(t, hash)
	if !bytes.Equal(before, after) {
		t.Fatalf("short video index.json changed:\nbefore=%s\nafter=%s", before, after)
	}
	t.Logf("short video: index.json byte-identical (%d bytes), no hls/ objects", len(after))
}

func (s *hlsE2ESuite) testFFmpegMissingDegrades(t *testing.T) {
	hash := s.hash("noffmpeg")

	_, before := s.prepareVideo(t, hash, hlsE2ELongDuration)

	brokenConfig := *s.config
	brokenHLS := *s.config.HLS
	brokenHLS.FFmpegPath = "/nonexistent/ffmpeg"
	brokenHLS.FFprobePath = "/nonexistent/ffprobe"
	brokenConfig.HLS = &brokenHLS
	brokenService := NewHTTP(&brokenConfig)

	result := brokenService.patchOneVideo(hash, false, brokenService.hls, s.storage)
	s.logVideoResult(t, "ffmpeg_missing_degrades", result)

	if result.Patched != 0 {
		t.Fatalf("patched = %d with a missing ffmpeg, want 0", result.Patched)
	}
	if result.Status == hlsStatusPatched {
		t.Fatalf("status = %q with a missing ffmpeg, want a degraded outcome", result.Status)
	}

	if keys := s.listHLSKeys(t, hash); len(keys) != 0 {
		t.Fatalf("missing ffmpeg created %d hls objects, want 0: %v", len(keys), keys)
	}

	video, after := s.readIndexJSON(t, hash)
	if !bytes.Equal(before, after) {
		t.Fatalf("index.json changed after a failed remux:\nbefore=%s\nafter=%s", before, after)
	}
	asset := (*video.Assets)[0]
	if asset.Mp4Url != "" || asset.HlsVersion != "" {
		t.Fatalf("asset gained hls fields: mp4Url=%q hlsVersion=%q", asset.Mp4Url, asset.HlsVersion)
	}
	if asset.ContentType != "video/mp4" {
		t.Fatalf("asset contentType = %q, want video/mp4", asset.ContentType)
	}
	t.Logf("ffmpeg missing: index.json byte-identical, url still %s", asset.Url)
}

func (s *hlsE2ESuite) testHTTPAsyncTask(t *testing.T) {
	hash := s.hash("async")

	// A fresh hash, so the async path really remuxes instead of short
	// circuiting on already_patched.
	s.prepareVideo(t, hash, hlsE2ELongDuration)

	router := mux.NewRouter()
	router.HandleFunc("/hls/{hash}", s.svc.PatchHLS).Methods("POST")
	router.HandleFunc("/tasks/{id}", s.svc.GetTask).Methods("GET")
	server := httptest.NewServer(router)
	defer server.Close()

	resp, err := http.Post(server.URL+"/hls/"+hash, "application/json", nil)
	if err != nil {
		t.Fatalf("POST /hls/%s: %v", hash, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /hls/%s status = %d, want 200", hash, resp.StatusCode)
	}

	start := new(hlsE2ETaskPayload)
	if err := json.NewDecoder(resp.Body).Decode(start); err != nil {
		t.Fatalf("decode POST /hls/%s response: %v", hash, err)
	}
	t.Logf("async task started: id=%s kind=%s status=%s", start.Data.ID, start.Data.Kind, start.Data.Status)

	if !start.Status {
		t.Fatalf("POST response status field = false")
	}
	if start.Data.Kind != "hls" {
		t.Fatalf("task kind = %q, want %q", start.Data.Kind, "hls")
	}
	if start.Data.ID == "" {
		t.Fatalf("task id is empty")
	}

	final := s.pollTask(t, server.URL, start.Data.ID)
	t.Logf("async task finished: status=%s hashes=%v result=%+v", final.Data.Status, final.Data.Hashes, final.Data.Result)

	if final.Data.Status != TASK_STATUS_FINISHED {
		if len(final.Data.Result) > 0 {
			t.Fatalf("task status = %q, want %q (result=%+v)", final.Data.Status, TASK_STATUS_FINISHED, final.Data.Result)
		}
		t.Fatalf("task status = %q, want %q", final.Data.Status, TASK_STATUS_FINISHED)
	}
	if !slices.Contains(final.Data.Hashes, hash) {
		t.Fatalf("task hashes = %v, want it to contain %q", final.Data.Hashes, hash)
	}
	if len(final.Data.Result) != 1 {
		t.Fatalf("task result entries = %d, want 1", len(final.Data.Result))
	}
	entry := final.Data.Result[0]
	if entry.Hash != hash {
		t.Fatalf("task result hash = %q, want %q", entry.Hash, hash)
	}
	if entry.Status != hlsStatusPatched {
		t.Fatalf("task result status = %q, want %q (reason=%q)", entry.Status, hlsStatusPatched, entry.Reason)
	}
	if len(entry.Renditions) != 1 || entry.Renditions[0].Segments < 200 {
		t.Fatalf("async rendition result looks wrong: %+v", entry.Renditions)
	}

	keys := s.listHLSKeys(t, hash)
	t.Logf("async task produced %d hls objects (segments=%d)", len(keys), entry.Renditions[0].Segments)
	if len(keys) != entry.Renditions[0].Segments+1 {
		t.Fatalf("hls objects = %d, want %d (segments + playlist)", len(keys), entry.Renditions[0].Segments+1)
	}
}

func (s *hlsE2ESuite) pollTask(t *testing.T, baseURL, taskID string) *hlsE2ETaskPayload {
	t.Helper()

	deadline := time.Now().Add(hlsE2EAsyncPollTimeout)
	for {
		resp, err := http.Get(baseURL + "/tasks/" + taskID)
		if err != nil {
			t.Fatalf("GET /tasks/%s: %v", taskID, err)
		}
		payload := new(hlsE2ETaskPayload)
		decodeErr := json.NewDecoder(resp.Body).Decode(payload)
		resp.Body.Close()
		if decodeErr != nil {
			t.Fatalf("decode GET /tasks/%s: %v", taskID, decodeErr)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /tasks/%s status = %d, want 200", taskID, resp.StatusCode)
		}

		switch payload.Data.Status {
		case TASK_STATUS_FINISHED, TASK_STATUS_ERROR:
			return payload
		}

		if time.Now().After(deadline) {
			t.Fatalf("task %s still %q after %s", taskID, payload.Data.Status, hlsE2EAsyncPollTimeout)
		}
		time.Sleep(hlsE2EAsyncPollEvery)
	}
}

func (s *hlsE2ESuite) logVideoResult(t *testing.T, label string, result *HLSVideoResult) {
	t.Helper()

	if result == nil {
		t.Logf("%s: <nil result>", label)
		return
	}
	t.Logf("%s: hash=%s status=%s reason=%q duration=%.3f patched=%d skipped=%d",
		label, result.Hash, result.Status, result.Reason, result.Duration, result.Patched, result.Skipped)
	for _, rendition := range result.Renditions {
		if rendition == nil {
			continue
		}
		t.Logf("%s:   rendition height=%d status=%s reason=%q version=%s segments=%d bytes=%d elapsedMs=%d url=%s",
			label, rendition.Height, rendition.Status, rendition.Reason, rendition.Version,
			rendition.Segments, rendition.Bytes, rendition.ElapsedMs, rendition.Url)
	}
}

// parseHLSPlaylistDurations counts #EXTINF lines and sums their durations.
func parseHLSPlaylistDurations(t *testing.T, playlist string) (count int, sum float64) {
	t.Helper()

	for _, line := range strings.Split(playlist, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "#EXTINF:") {
			continue
		}
		value := strings.TrimPrefix(line, "#EXTINF:")
		if comma := strings.Index(value, ","); comma >= 0 {
			value = value[:comma]
		}
		duration, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil {
			t.Fatalf("parse #EXTINF %q: %v", line, err)
		}
		count++
		sum += duration
	}
	return count, sum
}
