package pkg

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/mux"
)

// HLS rendition / video level statuses returned by the patch flow.
const (
	hlsStatusPatched = "patched"
	hlsStatusSkipped = "skipped"
	hlsStatusFailed  = "failed"
)

// Fixed reason strings for the cases the HLSHelper gate cannot report itself.
// They are part of the task result contract (see docs/plans/hls-ts-chunking-plan.md 1.5).
const (
	hlsReasonDurationBelowThreshold = "duration_below_threshold"
	hlsReasonAlreadyPatched         = "already_patched"
	hlsReasonSourceIsPlaylist       = "source_is_playlist"
	hlsReasonSourceMissing          = "source_missing"
	hlsReasonDownloadFailed         = "download_failed"
	hlsReasonRemuxFailed            = "remux_failed"
	hlsReasonUploadFailed           = "upload_failed"
	hlsReasonNoVideoFiles           = "no_video_files"
	hlsReasonMetadataUnavailable    = "metadata_unavailable"
)

// hlsMetadataTimeout bounds the index.json fetch used when BoltDB has no entry
// for the hash.
const hlsMetadataTimeout = 30 * time.Second

// hlsHashPattern constrains the hash ids accepted by the patch API. A hash is
// interpolated into filepath.Join(TempDir, ...) and into S3 keys, so a value
// like "../../etc" or "a/b" would escape the temp dir and the media prefix.
// Only the Wistia hash alphabet is allowed.
var hlsHashPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// normalizeHLSHashes validates every hash and removes duplicates while keeping
// the original order. Invalid input is reported as the offending value.
func normalizeHLSHashes(raw []string) (hashes []string, invalid string) {
	seen := make(map[string]struct{}, len(raw))
	hashes = make([]string, 0, len(raw))
	for _, hash := range raw {
		if !hlsHashPattern.MatchString(hash) {
			return nil, hash
		}
		if _, ok := seen[hash]; ok {
			continue
		}
		seen[hash] = struct{}{}
		hashes = append(hashes, hash)
	}
	return hashes, ""
}

// renditionStatusFor maps a rendition reason to its outcome. "skipped" is a
// policy decision (nothing to do, or the source is out of scope); "failed"
// means the patch was attempted and broke. The empty reason means success.
func renditionStatusFor(reason string) string {
	switch reason {
	case "":
		return hlsStatusPatched
	case hlsReasonAlreadyPatched,
		hlsReasonDurationBelowThreshold,
		hlsReasonSourceIsPlaylist,
		HLSReasonNotH264AAC,
		hlsReasonNoVideoFiles,
		HLSReasonNoVideoStream,
		// Reserved by plan 1.7 as a policy skip; unreachable today.
		HLSReasonNoAudioStream:
		return hlsStatusSkipped
	default:
		// ffprobe_failed, download_failed, remux_failed, upload_failed and an
		// empty source URL (data corruption, not policy) are failures.
		return hlsStatusFailed
	}
}

// HLSRenditionResult is the per-rendition outcome of a patch run.
type HLSRenditionResult struct {
	Height    int    `json:"height"`
	Status    string `json:"status"` // "patched" | "skipped" | "failed"
	Reason    string `json:"reason,omitempty"`
	Version   string `json:"version,omitempty"`
	Segments  int    `json:"segments,omitempty"`
	Bytes     int64  `json:"bytes,omitempty"`
	ElapsedMs int64  `json:"elapsedMs,omitempty"`
	Url       string `json:"url,omitempty"`
	Mp4Url    string `json:"mp4Url,omitempty"`
}

// HLSVideoResult is the per-video outcome of a patch run.
type HLSVideoResult struct {
	Hash       string                `json:"hash"`
	Status     string                `json:"status"` // "patched" | "skipped" | "failed"
	Reason     string                `json:"reason,omitempty"`
	Duration   float64               `json:"duration,omitempty"`
	Patched    int                   `json:"patched"`
	Skipped    int                   `json:"skipped"`
	Renditions []*HLSRenditionResult `json:"renditions,omitempty"`
}

// PatchHLS is the HTTP entry point of the HLS patch flow. It validates the
// request, refuses to run while a move task owns one of the hashes, creates a
// task and returns immediately: all ffmpeg work happens in a goroutine.
func (s *HTTPService) PatchHLS(w http.ResponseWriter, r *http.Request) {
	if s.config.HLS == nil || !s.config.HLS.Enabled {
		s.ResponseJSONError(&APIStandardError{
			Status:     false,
			Error:      "hls is disabled (set HLS_ENABLED=true)",
			HttpStatus: http.StatusBadRequest,
		}, w)
		return
	}

	list := &MultipleMediaBody{
		HashList: []string{},
	}
	if hash := mux.Vars(r)["hash"]; len(hash) > 0 {
		list.HashList = append(list.HashList, hash)
	} else {
		if err := json.NewDecoder(r.Body).Decode(list); err != nil {
			s.ResponseJSONError(&APIStandardError{
				Status:     false,
				Error:      err.Error(),
				HttpStatus: http.StatusBadRequest,
			}, w)
			return
		}
	}

	if len(list.HashList) == 0 {
		s.ResponseJSONError(&APIStandardError{
			Status:     false,
			Error:      "media list is empty",
			HttpStatus: http.StatusBadRequest,
		}, w)
		return
	}

	hashes, invalid := normalizeHLSHashes(list.HashList)
	// The hash becomes part of a temp path and of S3 keys; reject anything that
	// could escape either. Duplicates collapse to one task entry.
	if len(hashes) == 0 {
		Log.Warn("refused to start hls patch: invalid hash", "hash", invalid)
		s.ResponseJSONError(&APIStandardError{
			Status:     false,
			Error:      fmt.Sprintf("invalid hash: %s", invalid),
			HttpStatus: http.StatusBadRequest,
		}, w)
		return
	}
	list.HashList = hashes

	force := r.URL.Query().Get("forceRefresh") == "true"

	taskID := generateID()
	task := &Task{
		ID:     taskID,
		Kind:   "hls",
		Hashes: list.HashList,
		Status: TASK_STATUS_RUNNING,
	}

	if conflictHash, conflict := reserveTask("hls", list.HashList, task); conflict != nil {
		if conflict.Kind == "move" {
			Log.Warn("refused to start hls patch: hash is being moved", "hash", conflictHash)
			s.ResponseJSONError(&APIStandardError{
				Status:     false,
				Error:      "hash is being moved",
				HttpStatus: http.StatusConflict,
			}, w)
			return
		}
		Log.Warn("refused to start hls patch: hash is being patched", "hash", conflictHash, "conflict_kind", conflict.Kind)
		s.ResponseJSONError(&APIStandardError{
			Status:     false,
			Error:      "hash is being patched",
			HttpStatus: http.StatusConflict,
		}, w)
		return
	}

	go s.patchHLSVideos(list, taskID, force)

	s.ResponseJSON(task, w)
}

// patchHLSVideos runs patchOneVideo for every hash concurrently. A single
// storage client and a single HLSHelper are shared: the helper's internal
// semaphore enforces HLS_WORKER_LIMIT across the whole batch.
func (s *HTTPService) patchHLSVideos(source *MultipleMediaBody, taskID string, force bool) {
	storage, err := s.newStorage()
	if err != nil {
		// Keep going: patchOneVideo degrades to a failure with a reason instead
		// of panicking, and the task result reports it per video.
		Log.Error("hls patch: failed to initialize storage", "task_id", taskID, "error", err)
	}

	helper := s.hls
	if helper == nil {
		helper = NewHLSHelper(s.config.HLS)
	}

	results := make([]*HLSVideoResult, len(source.HashList))
	wg := sync.WaitGroup{}
	for i, hashId := range source.HashList {
		wg.Add(1)
		go func(hashId string, index int) {
			defer wg.Done()
			result := s.patchOneVideo(hashId, force, helper, storage)
			if result == nil {
				result = &HLSVideoResult{Hash: hashId, Status: hlsStatusFailed}
			}
			results[index] = result
		}(hashId, i)
	}
	wg.Wait()

	status := TASK_STATUS_FINISHED
	if len(results) > 0 {
		allFailed := true
		for _, result := range results {
			if result == nil || result.Status != hlsStatusFailed {
				allFailed = false
				break
			}
		}
		if allFailed {
			status = TASK_STATUS_ERROR
		}
	}

	tasksMu.Lock()
	tasks[taskID] = &Task{
		ID:     taskID,
		Kind:   "hls",
		Hashes: source.HashList,
		Status: status,
		Result: results,
	}
	tasksMu.Unlock()
}

// patchOneVideo patches every VideoFile rendition of a single video. It never
// panics: an unexpected panic is recovered and reported as a failed result.
func (s *HTTPService) patchOneVideo(hashId string, force bool, helper *HLSHelper, storage IStorage) (result *HLSVideoResult) {
	result = &HLSVideoResult{
		Hash:   hashId,
		Status: hlsStatusFailed,
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			Log.Error("hls patch panicked", "hash", hashId, "panic", recovered)
			result.Status = hlsStatusFailed
			if result.Reason == "" {
				result.Reason = hlsReasonMetadataUnavailable
			}
		}
	}()

	if helper == nil {
		helper = NewHLSHelper(s.config.HLS)
	}
	conf := s.config.HLS

	dbHelper := NewDBHelper(s.config.DBConf)
	video, err := dbHelper.FindVideoInfo(hashId)
	if err != nil {
		video, err = s.loadVideoInfoFromS3(hashId, dbHelper)
		if err != nil {
			Log.Error("hls patch: metadata unavailable", "hash", hashId, "error", err)
			result.Reason = hlsReasonMetadataUnavailable
			return result
		}
	}
	if video == nil {
		Log.Error("hls patch: metadata unavailable", "hash", hashId, "error", "empty video info")
		result.Reason = hlsReasonMetadataUnavailable
		return result
	}
	result.Duration = float64(video.Duration)

	if conf != nil && float64(video.Duration) <= conf.DurationThreshold && !force {
		Log.Info("hls patch: duration below threshold, skipping", "hash", hashId, "duration", video.Duration, "threshold", conf.DurationThreshold)
		result.Status = hlsStatusSkipped
		result.Reason = hlsReasonDurationBelowThreshold
		return result
	}

	var files []*WistiaRespVideoAsset
	if video.Assets != nil {
		files = video.Assets.GetVideoFiles()
	}
	if len(files) == 0 {
		Log.Warn("hls patch: video has no video files", "hash", hashId)
		result.Status = hlsStatusSkipped
		result.Reason = hlsReasonNoVideoFiles
		return result
	}

	tempDir := filepath.Join(s.config.TempDir, fmt.Sprintf("hls-%s-%d", hashId, time.Now().UnixNano()))
	defer func() {
		if err := os.RemoveAll(tempDir); err != nil {
			Log.Warn("hls patch: failed to clean temp dir", "hash", hashId, "dir", tempDir, "error", err)
		}
	}()

	for i, asset := range files {
		rendition := s.patchRendition(hashId, video, asset, i, force, helper, storage, tempDir)
		if rendition == nil {
			continue
		}
		result.Renditions = append(result.Renditions, rendition)
		switch rendition.Status {
		case hlsStatusPatched:
			result.Patched++
		case hlsStatusSkipped:
			result.Skipped++
		}
	}

	if result.Patched == 0 {
		// No rendition succeeded: index.json must stay untouched. The video is
		// only "skipped" when every rendition was skipped for a benign policy
		// reason; otherwise it failed (at least one rendition failed).
		allSkipped := len(result.Renditions) > 0
		for _, rendition := range result.Renditions {
			if rendition == nil {
				allSkipped = false
				continue
			}
			if result.Reason == "" && rendition.Reason != "" {
				result.Reason = rendition.Reason
			}
			if rendition.Status != hlsStatusSkipped {
				allSkipped = false
			}
		}
		if allSkipped {
			result.Status = hlsStatusSkipped
		} else {
			result.Status = hlsStatusFailed
		}
		Log.Info("hls patch: nothing to patch", "hash", hashId, "status", result.Status, "reason", result.Reason)
		return result
	}

	// Write the S3 index.json once, from the mutated (successfully patched)
	// video. This must happen before the CloudFront copy is built.
	bin, err := json.Marshal(video)
	if err != nil {
		Log.Error("hls patch: failed to marshal index.json", "hash", hashId, "error", err)
		result.Status = hlsStatusFailed
		result.Reason = hlsReasonUploadFailed
		return result
	}

	if storage == nil {
		Log.Error("hls patch: storage is not configured", "hash", hashId)
		result.Status = hlsStatusFailed
		result.Reason = hlsReasonUploadFailed
		return result
	}

	indexKey := fmt.Sprintf("media/%s/index.json", hashId)
	if _, _, err := storage.PutContent(string(bin), indexKey, &UploadOptions{ContentType: "application/json", PublicRead: true}); err != nil {
		Log.Error("hls patch: failed to upload index.json", "hash", hashId, "key", indexKey, "error", err)
		result.Status = hlsStatusFailed
		result.Reason = hlsReasonUploadFailed
		return result
	}

	s.uploadCloudFrontIndex(storage, hashId, video)

	if err := dbHelper.SaveVideoInfo(hashId, bytes.NewReader(bin)); err != nil {
		Log.Warn("hls patch: failed to persist video info to BoltDB", "hash", hashId, "error", err)
	}

	result.Status = hlsStatusPatched
	Log.Info("hls patch finished", "hash", hashId, "patched", result.Patched, "skipped", result.Skipped)
	return result
}

// patchRendition produces the HLS objects for one asset. The asset struct is
// only mutated after every upload succeeded, so a failure keeps the original
// mp4 URL in place (natural degradation).
//
// index is the position of the asset in the video's file list; it makes the
// temp directory unique per rendition because two assets of the same height
// would otherwise share out/ and count each other's segments.
func (s *HTTPService) patchRendition(hashId string, video *WistiaRespVideo, asset *WistiaRespVideoAsset, index int, force bool, helper *HLSHelper, storage IStorage, tempDir string) *HLSRenditionResult {
	if asset == nil {
		return (&HLSRenditionResult{}).reject(hlsReasonSourceMissing)
	}

	result := &HLSRenditionResult{
		Height: asset.Height,
	}

	src := asset.Mp4Url
	if src == "" {
		src = asset.Url
	}
	result.Mp4Url = src

	if src == "" {
		Log.Warn("hls patch: rendition has no source url", "hash", hashId, "height", asset.Height)
		return result.reject(hlsReasonSourceMissing)
	}
	if strings.HasSuffix(strings.ToLower(src), ".m3u8") {
		Log.Warn("hls patch: refusing to use a playlist as source", "hash", hashId, "height", asset.Height, "url", src)
		return result.reject(hlsReasonSourceIsPlaylist)
	}

	version := HLSVersion(asset, float64(video.Duration), src)
	result.Version = version
	// An already-patched asset is reported as such without re-checking that its
	// S3 objects still exist (plan 1.6-4b wins over 1.9's copy-404 idea). The
	// repair path for missing objects is a fresh run with forceRefresh=true.
	if asset.HlsVersion == version && !force {
		return result.reject(hlsReasonAlreadyPatched)
	}

	if storage == nil {
		Log.Error("hls patch: storage is not configured", "hash", hashId, "height", asset.Height)
		return result.reject(hlsReasonUploadFailed)
	}

	ctx := context.Background()
	if err := helper.Acquire(ctx); err != nil {
		Log.Error("hls patch: failed to acquire worker slot", "hash", hashId, "height", asset.Height, "error", err)
		return result.reject(hlsReasonRemuxFailed)
	}
	defer helper.Release()

	renditionDir := filepath.Join(tempDir, fmt.Sprintf("%d-%d", index, asset.Height))
	srcPath := filepath.Join(renditionDir, "src.mp4")

	started := time.Now()
	if _, err := helper.Download(ctx, src, srcPath); err != nil {
		Log.Error("hls patch: download failed", "hash", hashId, "height", asset.Height, "url", src, "error", err)
		return result.reject(hlsReasonDownloadFailed)
	}

	probe, err := helper.Probe(ctx, srcPath)
	if err != nil {
		Log.Warn("hls patch: ffprobe failed", "hash", hashId, "height", asset.Height, "error", err)
		return result.reject(HLSReasonProbeFailed)
	}
	if reason := helper.Validate(probe); reason != "" {
		Log.Info("hls patch: source rejected by gate", "hash", hashId, "height", asset.Height, "reason", reason, "videoCodec", probe.VideoCodec, "audioCodecs", probe.AudioCodecs)
		return result.reject(reason)
	}
	if probe.Duration > 0 {
		wistiaDuration := float64(video.Duration)
		if wistiaDuration > 0 && absFloat(probe.Duration-wistiaDuration)/wistiaDuration > 0.05 {
			Log.Warn("hls patch: ffprobe duration differs from Wistia metadata", "hash", hashId, "height", asset.Height, "probeDuration", probe.Duration, "wistiaDuration", wistiaDuration)
		}
	}

	// Advisory only: a large GOP makes segments longer but still playable.
	if gap, err := helper.KeyframeGap(ctx, srcPath, 120); err == nil && gap > 10*time.Second {
		Log.Warn("hls keyframe gap is large", "hash", hashId, "height", asset.Height, "gap", gap.String())
	}

	outDir := filepath.Join(renditionDir, "out")
	segmentTime := 6
	if s.config.HLS != nil && s.config.HLS.SegmentTime > 0 {
		segmentTime = s.config.HLS.SegmentTime
	}

	// Remove any stale output first: a retry must never upload segments or a
	// playlist left behind by a previous run.
	if err := os.RemoveAll(outDir); err != nil {
		Log.Warn("hls patch: failed to clear stale out dir", "hash", hashId, "height", asset.Height, "dir", outDir, "error", err)
	}

	remux, err := helper.Remux(ctx, srcPath, outDir, segmentTime)
	if remux != nil {
		result.Segments = remux.Segments
		result.Bytes = remux.Bytes
	}
	if err != nil {
		Log.Error("hls patch: remux failed", "hash", hashId, "height", asset.Height, "error", err)
		return result.reject(hlsReasonRemuxFailed)
	}
	result.ElapsedMs = time.Since(started).Milliseconds()

	m3u8Key, m3u8Url, err := s.uploadRendition(storage, hashId, version, asset.Height, remux, outDir)
	if err != nil {
		Log.Error("hls patch: upload failed", "hash", hashId, "height", asset.Height, "error", err)
		return result.reject(hlsReasonUploadFailed)
	}

	// Only now is the asset allowed to change.
	asset.Url = m3u8Url
	asset.Mp4Url = src
	asset.HlsVersion = version
	asset.ContentType = "application/vnd.apple.mpegurl"
	asset.S3Key = m3u8Key

	result.Status = hlsStatusPatched
	result.Url = m3u8Url
	result.Mp4Url = src
	result.Segments = remux.Segments
	result.Bytes = remux.Bytes

	Log.Info("hls rendition patched",
		"hash", hashId,
		"height", asset.Height,
		"version", version,
		"segments", remux.Segments,
		"bytes", remux.Bytes,
		"elapsedMs", result.ElapsedMs,
	)
	return result
}

// reject marks the rendition failed or skipped depending on the reason and
// returns it so callers can `return result.reject(...)`.
func (result *HLSRenditionResult) reject(reason string) *HLSRenditionResult {
	result.Reason = reason
	result.Status = renditionStatusFor(reason)
	return result
}

// uploadRendition uploads every segment first and the playlist last, so a
// playlist never points at a missing segment. Segments use a bounded worker
// pool; the first error cancels the remaining work.
//
// The CloudFront distribution's origin is the bucket itself, so
// https://<cf>/{prefix}/media/.../hls/... resolves straight to these S3 objects:
// there is no cloudfront/ mirror to maintain here (plan 1.9).
func (s *HTTPService) uploadRendition(storage IStorage, hashId, version string, height int, remux *HLSRemuxResult, outDir string) (m3u8Key, m3u8Url string, err error) {
	if storage == nil {
		return "", "", errors.New("storage is not configured")
	}
	if remux == nil {
		return "", "", errors.New("remux result is nil")
	}

	keyBase := fmt.Sprintf("media/%s/hls/%s/%d", hashId, version, height)

	segments, err := filepath.Glob(filepath.Join(outDir, "seg_*.ts"))
	if err != nil {
		return "", "", fmt.Errorf("glob segments in %s: %w", outDir, err)
	}
	if len(segments) == 0 {
		return "", "", fmt.Errorf("no segments found in %s", outDir)
	}

	concurrency := 4
	if s.config.HLS != nil && s.config.HLS.UploadConcurrency > 0 {
		concurrency = s.config.HLS.UploadConcurrency
	}

	if err := runHLSWorkerPool(context.Background(), concurrency, segments, func(_ context.Context, localPath string) error {
		file, err := os.Open(localPath)
		if err != nil {
			return fmt.Errorf("open segment %s: %w", localPath, err)
		}
		defer file.Close()

		key := keyBase + "/" + filepath.Base(localPath)
		if _, _, err := storage.PutStream(file, key, &UploadOptions{ContentType: "video/mp2t", PublicRead: true}); err != nil {
			return fmt.Errorf("upload segment %s: %w", key, err)
		}
		return nil
	}); err != nil {
		return "", "", err
	}

	playlistPath := remux.PlaylistPath
	if playlistPath == "" {
		playlistPath = filepath.Join(outDir, hlsPlaylistName)
	}
	playlistKey := keyBase + "/" + hlsPlaylistName

	playlist, err := os.Open(playlistPath)
	if err != nil {
		return "", "", fmt.Errorf("open playlist %s: %w", playlistPath, err)
	}
	defer playlist.Close()

	path, publicURL, err := storage.PutStream(playlist, playlistKey, &UploadOptions{ContentType: "application/vnd.apple.mpegurl", PublicRead: true})
	if err != nil {
		return "", "", fmt.Errorf("upload playlist %s: %w", playlistKey, err)
	}

	return path, publicURL, nil
}

// uploadCloudFrontIndex mirrors index.json to the cloudfront prefix, rewriting
// every asset URL to the CloudFront domain. A copy of the video is used so the
// S3 version (already uploaded) is never mutated here.
func (s *HTTPService) uploadCloudFrontIndex(storage IStorage, hashId string, video *WistiaRespVideo) {
	conf := s.s3StorageConf()
	if conf == nil || !conf.UseCloudFront() {
		return
	}
	if storage == nil {
		Log.Warn("hls patch: storage is not configured for cloudfront index", "hash", hashId)
		return
	}

	cloudFrontVideo := cloneVideoForCloudFront(video, conf)
	bin, err := json.Marshal(cloudFrontVideo)
	if err != nil {
		Log.Warn("hls patch: failed to marshal cloudfront index.json", "hash", hashId, "error", err)
		return
	}

	remoteKey := fmt.Sprintf("cloudfront/media/%s/index.json", hashId)
	if _, _, err := storage.PutContent(string(bin), remoteKey, &UploadOptions{ContentType: "application/json", PublicRead: true}); err != nil {
		Log.Warn("hls patch: failed to upload cloudfront index.json", "hash", hashId, "key", remoteKey, "error", err)
		return
	}

	if helper := NewCloudFrontHelper(conf); helper != nil {
		paths := []string{fmt.Sprintf("/%s/cloudfront/media/%s/*", conf.PrefixPath, hashId)}
		if err := helper.InvalidatePaths(paths); err != nil {
			Log.Warn("hls patch: cloudfront invalidation failed", "hash", hashId, "error", err)
		}
	}
}

// cloneVideoForCloudFront returns a shallow copy of video with a copied asset
// list whose Url/Mp4Url point at the CloudFront domain. S3Key is the
// authoritative key when present (patched renditions); otherwise the key is
// derived from the existing S3 URL. Unrecognised URLs are left untouched so a
// bogus "https://<domain>/" URL is never produced.
func cloneVideoForCloudFront(video *WistiaRespVideo, conf *S3Config) *WistiaRespVideo {
	clone := *video
	if video.Assets == nil {
		return &clone
	}

	assets := make(AssetList, 0, len(*video.Assets))
	for _, asset := range *video.Assets {
		if asset == nil {
			assets = append(assets, nil)
			continue
		}
		copied := *asset

		key := copied.S3Key
		if key == "" {
			key = s3KeyFromURL(copied.Url, conf.PrefixPath)
		}
		if key != "" {
			copied.Url = fmt.Sprintf("https://%s/%s", conf.CloudFrontDomain, strings.TrimLeft(key, "/"))
		}
		copied.Mp4Url = CloudFrontURL(copied.Mp4Url, conf)

		assets = append(assets, &copied)
	}
	clone.Assets = &assets
	return &clone
}

// s3KeyFromURL extracts the prefix-relative-ish key (keeping the prefix) from
// an S3 URL: https://<host>/<bucket>/<prefix>/media/... -> <prefix>/media/...
func s3KeyFromURL(rawURL string, prefix string) string {
	if rawURL == "" {
		return ""
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	path := parsed.Path
	prefix = strings.Trim(prefix, "/")
	if prefix == "" {
		return strings.TrimPrefix(path, "/")
	}
	marker := "/" + prefix + "/"
	index := strings.Index(path, marker)
	if index < 0 {
		return ""
	}
	return path[index+1:]
}

// loadVideoInfoFromS3 reads index.json straight from S3 (never CloudFront) and
// backfills BoltDB. It is only used when BoltDB has no entry for the hash.
func (s *HTTPService) loadVideoInfoFromS3(hashId string, dbHelper *DBHelper) (*WistiaRespVideo, error) {
	conf := s.s3StorageConf()
	if conf == nil {
		return nil, errors.New("s3 storage is not configured")
	}

	wistiaConf := s.config.WistiaConf
	if wistiaConf == nil {
		wistiaConf = &WistiaConf{}
	}
	_, s3Url := NewWistiaHelper(wistiaConf).GenerateVideoInfoURL(hashId, conf)

	client := &http.Client{Timeout: hlsMetadataTimeout}
	resp, err := client.Get(s3Url)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", s3Url, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("fetch %s: unexpected status %d", s3Url, resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", s3Url, err)
	}

	var video WistiaRespVideo
	if err := json.Unmarshal(body, &video); err != nil {
		return nil, fmt.Errorf("parse %s: %w", s3Url, err)
	}

	if err := dbHelper.SaveVideoInfo(hashId, bytes.NewReader(body)); err != nil {
		Log.Warn("hls patch: failed to cache fetched video info", "hash", hashId, "error", err)
	}

	return &video, nil
}

// s3StorageConf returns the S3 config, or nil when storage is not configured.
// It keeps the patch flow nil-safe for httptest services.
func (s *HTTPService) s3StorageConf() *S3Config {
	if s.config == nil || s.config.Storage == nil {
		return nil
	}
	return s.config.Storage.S3
}

// newStorage builds the S3 client, or returns an error when S3 is not configured.
func (s *HTTPService) newStorage() (IStorage, error) {
	conf := s.s3StorageConf()
	if conf == nil {
		return nil, errors.New("s3 storage is not configured")
	}
	return NewS3Storage(conf)
}

// useCloudFront reports whether the CloudFront mirror is enabled.
func (s *HTTPService) useCloudFront() bool {
	conf := s.s3StorageConf()
	return conf != nil && conf.UseCloudFront()
}

// runHLSWorkerPool applies fn to every item with at most workers goroutines. The
// first error cancels the remaining items and is returned once the pool drains.
func runHLSWorkerPool(ctx context.Context, workers int, items []string, fn func(context.Context, string) error) error {
	if workers < 1 {
		workers = 1
	}
	if ctx == nil {
		ctx = context.Background()
	}

	poolCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	jobs := make(chan string)
	var wg sync.WaitGroup
	var once sync.Once
	var firstErr error

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for item := range jobs {
				if poolCtx.Err() != nil {
					continue
				}
				if err := fn(poolCtx, item); err != nil {
					once.Do(func() {
						firstErr = err
						cancel()
					})
				}
			}
		}()
	}

dispatch:
	for _, item := range items {
		select {
		case jobs <- item:
		case <-poolCtx.Done():
			break dispatch
		}
	}
	close(jobs)
	wg.Wait()

	if firstErr != nil {
		return firstErr
	}
	return nil
}

func absFloat(value float64) float64 {
	if value < 0 {
		return -value
	}
	return value
}
