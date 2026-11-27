package pkg

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// HLS_GENERATOR_VERSION identifies the ffmpeg build + muxer parameters that
// produced a rendition. It is part of the version fingerprint (HLSVersion), so
// bumping it invalidates every previously generated playlist/segment URL and
// lets the PWA Service Worker treat the new segments as fresh content.
const HLS_GENERATOR_VERSION = "ffmpeg8.1.3-hls1"

// Fixed reason strings returned by HLSHelper.Validate. They are part of the
// public API surface (task result JSON) and are asserted by tests, so they must
// not change without updating the docs.
const (
	HLSReasonProbeFailed   = "ffprobe_failed"
	HLSReasonNoVideoStream = "no_video_stream"
	HLSReasonNotH264AAC    = "source_not_h264_aac"
	// HLSReasonNoAudioStream is currently unreachable by design: a rendition
	// without any audio stream is valid (silent video), and an audio stream
	// whose codec is not aac is reported as HLSReasonNotH264AAC. The constant
	// is kept because the API contract and docs (plan 1.7) reserve this
	// reason for a defensive "audio streams exist but all were excluded" case,
	// which only makes sense if a future filter stage is added.
	HLSReasonNoAudioStream = "no_audio_stream"
)

const (
	// hlsProbeTimeout bounds a single ffprobe invocation. It is derived from
	// the caller context so cancellation still propagates.
	hlsProbeTimeout = 60 * time.Second
	// hlsRemuxTimeout bounds a single ffmpeg invocation: a 20 minute 4K source
	// remuxes far below this, the limit only guards against a stuck process.
	hlsRemuxTimeout = 30 * time.Minute
	// hlsStderrTailBytes is how much ffmpeg/ffprobe stderr is retained for
	// error reporting. Long runs must not accumulate unbounded output.
	hlsStderrTailBytes = 8 * 1024
	// hlsDownloadProgressBytes is the progress logging granularity.
	hlsDownloadProgressBytes = 64 * 1024 * 1024
	// hlsPlaylistName is the variant playlist written by ffmpeg.
	hlsPlaylistName = "index.m3u8"
)

// HLSProbeResult is the subset of ffprobe output the HLS gate cares about.
type HLSProbeResult struct {
	FormatName  string
	Duration    float64
	VideoCodec  string
	AudioCodecs []string
}

// HLSRemuxResult describes the artifacts produced by Remux.
type HLSRemuxResult struct {
	Segments     int
	Bytes        int64
	PlaylistPath string
	Elapsed      time.Duration
}

// HLSHelper runs the local ffmpeg/ffprobe work for the HLS patch flow. It owns
// no storage and no HTTP routing: callers download the source, probe it, remux
// it locally, then upload the result themselves.
type HLSHelper struct {
	Conf   *HLSConf
	queue  chan bool
	client *http.Client
}

// NewHLSHelper builds a helper whose semaphore allows Conf.WorkerLimit
// concurrent ffmpeg runs (at least one).
func NewHLSHelper(conf *HLSConf) *HLSHelper {
	if conf == nil {
		conf = &HLSConf{}
	}
	limit := conf.WorkerLimit
	if limit < 1 {
		limit = 1
	}
	return &HLSHelper{
		Conf:  conf,
		queue: make(chan bool, limit),
		// One shared client for every rendition download so connection pools
		// and TLS sessions are reused. No overall Timeout: long videos must
		// not be cut off; cancellation comes from the request context.
		client: &http.Client{
			Transport: &http.Transport{
				ResponseHeaderTimeout: 30 * time.Second,
				TLSHandshakeTimeout:   15 * time.Second,
				IdleConnTimeout:       90 * time.Second,
			},
		},
	}
}

// Acquire takes a worker slot, blocking until one is free or ctx is done.
func (this *HLSHelper) Acquire(ctx context.Context) error {
	// A nil ctx would panic in select; treat it as Background so misbehaving
	// callers degrade to the old blocking behaviour instead of crashing.
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case this.queue <- true:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Release returns a worker slot. It never blocks, so a double Release cannot
// deadlock the caller.
func (this *HLSHelper) Release() {
	select {
	case <-this.queue:
	default:
	}
}

func (this *HLSHelper) ffmpegPath() string {
	if this.Conf != nil && strings.TrimSpace(this.Conf.FFmpegPath) != "" {
		return strings.TrimSpace(this.Conf.FFmpegPath)
	}
	return "ffmpeg"
}

func (this *HLSHelper) ffprobePath() string {
	if this.Conf != nil && strings.TrimSpace(this.Conf.FFprobePath) != "" {
		return strings.TrimSpace(this.Conf.FFprobePath)
	}
	return "ffprobe"
}

// Probe runs ffprobe against path and extracts the format name, duration and
// the video/audio codec names. Any execution failure, timeout or JSON parse
// error is returned to the caller (the gate then reports ffprobe_failed).
func (this *HLSHelper) Probe(ctx context.Context, path string) (*HLSProbeResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, hlsProbeTimeout)
	defer cancel()

	cmd := exec.CommandContext(probeCtx, this.ffprobePath(),
		"-v", "error",
		"-show_entries", "format=format_name,duration",
		"-show_entries", "stream=index,codec_type,codec_name",
		"-of", "json",
		path,
	)
	stderr := &tailBuffer{max: hlsStderrTailBytes}
	cmd.Stderr = stderr

	out, err := cmd.Output()
	if err != nil {
		if probeCtx.Err() != nil {
			return nil, fmt.Errorf("ffprobe %s: %w (stderr: %s)", path, probeCtx.Err(), stderr.String())
		}
		return nil, fmt.Errorf("ffprobe %s: %w (stderr: %s)", path, err, stderr.String())
	}

	var parsed struct {
		Format struct {
			FormatName string `json:"format_name"`
			Duration   string `json:"duration"`
		} `json:"format"`
		Streams []struct {
			Index     int    `json:"index"`
			CodecType string `json:"codec_type"`
			CodecName string `json:"codec_name"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return nil, fmt.Errorf("ffprobe %s: parse output: %w", path, err)
	}

	result := &HLSProbeResult{
		FormatName:  strings.TrimSpace(parsed.Format.FormatName),
		AudioCodecs: make([]string, 0, 1),
	}
	if duration := strings.TrimSpace(parsed.Format.Duration); duration != "" {
		value, err := strconv.ParseFloat(duration, 64)
		if err != nil {
			return nil, fmt.Errorf("ffprobe %s: parse duration %q: %w", path, duration, err)
		}
		result.Duration = value
	}

	for _, stream := range parsed.Streams {
		switch stream.CodecType {
		case "video":
			// Only the first video stream is used; the remux maps 0:v:0.
			if result.VideoCodec == "" {
				result.VideoCodec = strings.TrimSpace(stream.CodecName)
			}
		case "audio":
			result.AudioCodecs = append(result.AudioCodecs, strings.TrimSpace(stream.CodecName))
		}
	}

	return result, nil
}

// Validate is a pure gate over Probe output. It returns "" when the source can
// be remuxed to HLS with -c copy, otherwise one of the HLSReason* constants.
//
// A source without audio streams is accepted: HLS plays silent video fine and
// -map 0:a:0? makes the audio mapping optional. HLSReasonNoAudioStream is
// therefore reserved for a defensive future case (see the constant docs).
func (this *HLSHelper) Validate(p *HLSProbeResult) string {
	if p == nil || strings.TrimSpace(p.VideoCodec) == "" {
		return HLSReasonNoVideoStream
	}
	if !strings.EqualFold(strings.TrimSpace(p.VideoCodec), "h264") {
		return HLSReasonNotH264AAC
	}
	for _, codec := range p.AudioCodecs {
		if !strings.EqualFold(strings.TrimSpace(codec), "aac") {
			return HLSReasonNotH264AAC
		}
	}
	return ""
}

// Download streams url into dstPath. There is deliberately no overall client
// timeout: long videos must not be cut off. Cancellation comes from ctx.
func (this *HLSHelper) Download(ctx context.Context, url, dstPath string) (int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, fmt.Errorf("hls download %s: build request: %w", url, err)
	}

	client := this.client
	if client == nil {
		client = http.DefaultClient
	}

	started := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("hls download %s: %w", url, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, fmt.Errorf("hls download %s: unexpected status %d", url, resp.StatusCode)
	}

	if dir := filepath.Dir(dstPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return 0, fmt.Errorf("hls download %s: create dir %s: %w", url, dir, err)
		}
	}

	file, err := os.Create(dstPath)
	if err != nil {
		return 0, fmt.Errorf("hls download %s: create %s: %w", url, dstPath, err)
	}

	progress := &hlsProgressWriter{
		writer: file,
		url:    url,
		next:   hlsDownloadProgressBytes,
	}
	written64, copyErr := io.Copy(progress, resp.Body)
	closeErr := file.Close()
	if copyErr != nil {
		return written64, fmt.Errorf("hls download %s: write %s: %w", url, dstPath, copyErr)
	}
	if closeErr != nil {
		return written64, fmt.Errorf("hls download %s: close %s: %w", url, dstPath, closeErr)
	}
	// Fail closed on a truncated body: a partial mp4 would otherwise be handed
	// to ffmpeg and produce a broken (but plausible looking) HLS output.
	if resp.ContentLength > 0 && written64 != resp.ContentLength {
		return written64, fmt.Errorf("hls download %s: truncated body: got %d of %d bytes", url, written64, resp.ContentLength)
	}

	Log.Info("hls download completed",
		"url", url,
		"path", dstPath,
		"bytes", written64,
		"elapsed", time.Since(started).Round(time.Millisecond).String(),
	)
	return written64, nil
}

// hlsProgressWriter logs a coarse progress line every hlsDownloadProgressBytes.
type hlsProgressWriter struct {
	writer io.Writer
	url    string
	total  int64
	next   int64
}

func (this *hlsProgressWriter) Write(p []byte) (int, error) {
	n, err := this.writer.Write(p)
	this.total += int64(n)
	for this.total >= this.next {
		Log.Info("hls download progress", "bytes", this.total, "url", this.url)
		this.next += hlsDownloadProgressBytes
	}
	return n, err
}

// hlsThrottleArgs resolves the process-niceness wrappers. It returns the
// arguments to prepend to the ffmpeg command (e.g. nice -n 19 ionice -c 3) or
// nil when neither tool exists (Windows, minimal containers).
//
// lookPath is injected so the selection logic can be tested without touching
// the host PATH.
func hlsThrottleArgs(lookPath func(string) (string, error)) []string {
	nicePath, err := lookPath("nice")
	if err != nil || nicePath == "" {
		return nil
	}
	args := []string{nicePath, "-n", "19"}
	if ionicePath, err := lookPath("ionice"); err == nil && ionicePath != "" {
		args = append(args, ionicePath, "-c", "3")
	}
	return args
}

// hlsRemuxCommand folds the optional nice/ionice prefix into the executable.
// exec.Cmd has no shell, so a wrapper chain cannot simply be "prepended" to
// ffmpeg's arguments: the first wrapper must be the executable and ffmpeg
// becomes its last argument. Without wrappers the command is plain ffmpeg.
func hlsRemuxCommand(throttle []string, ffmpegPath string, ffmpegArgs []string) (string, []string) {
	chain := make([]string, 0, len(throttle)+1+len(ffmpegArgs))
	chain = append(chain, throttle...)
	chain = append(chain, ffmpegPath)
	chain = append(chain, ffmpegArgs...)
	return chain[0], chain[1:]
}

// Remux runs ffmpeg -c copy over srcPath and writes a VOD playlist plus
// segments into outDir. It never transcodes.
func (this *HLSHelper) Remux(ctx context.Context, srcPath, outDir string, segmentTime int) (*HLSRemuxResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if segmentTime < 1 {
		segmentTime = 1
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, fmt.Errorf("hls remux: create out dir %s: %w", outDir, err)
	}

	playlistPath := filepath.Join(outDir, hlsPlaylistName)
	segmentPattern := filepath.Join(outDir, "seg_%05d.ts")

	remuxCtx, cancel := context.WithTimeout(ctx, hlsRemuxTimeout)
	defer cancel()

	ffmpegArgs := []string{
		"-hide_banner", "-loglevel", "error", "-nostdin",
		"-i", srcPath,
		"-map", "0:v:0", "-map", "0:a:0?", "-c", "copy",
		"-f", "hls",
		"-hls_time", strconv.Itoa(segmentTime),
		"-hls_playlist_type", "vod",
		"-hls_list_size", "0",
		"-hls_flags", "independent_segments",
		"-hls_segment_filename", segmentPattern,
		playlistPath,
	}

	throttle := hlsThrottleArgs(exec.LookPath)
	executable, args := hlsRemuxCommand(throttle, this.ffmpegPath(), ffmpegArgs)

	cmd := exec.CommandContext(remuxCtx, executable, args...)
	stderr := &tailBuffer{max: hlsStderrTailBytes}
	cmd.Stderr = stderr
	cmd.Stdout = io.Discard

	Log.Debug("hls remux starting",
		"src", srcPath,
		"out", outDir,
		"segmentTime", segmentTime,
		"throttled", len(throttle) > 0,
		"exe", executable,
		"args", args,
	)

	started := time.Now()
	runErr := cmd.Run()
	elapsed := time.Since(started)

	if runErr != nil {
		if remuxCtx.Err() != nil {
			return nil, fmt.Errorf("ffmpeg remux %s: %w (stderr: %s)", srcPath, remuxCtx.Err(), stderr.String())
		}
		return &HLSRemuxResult{Elapsed: elapsed}, fmt.Errorf("ffmpeg remux %s: %w (stderr: %s)", srcPath, runErr, stderr.String())
	}

	playlist, err := os.ReadFile(playlistPath)
	if err != nil {
		return nil, fmt.Errorf("ffmpeg remux %s: read playlist: %w (stderr: %s)", srcPath, err, stderr.String())
	}
	if !strings.Contains(string(playlist), "#EXT-X-ENDLIST") {
		return nil, fmt.Errorf("ffmpeg remux %s: playlist %s is missing #EXT-X-ENDLIST (stderr: %s)", srcPath, playlistPath, stderr.String())
	}

	segments, err := filepath.Glob(filepath.Join(outDir, "seg_*.ts"))
	if err != nil {
		return nil, fmt.Errorf("ffmpeg remux %s: glob segments: %w", srcPath, err)
	}
	if len(segments) == 0 {
		return nil, fmt.Errorf("ffmpeg remux %s: no segments written to %s (stderr: %s)", srcPath, outDir, stderr.String())
	}

	var totalBytes int64
	for _, segment := range segments {
		info, err := os.Stat(segment)
		if err != nil {
			return nil, fmt.Errorf("ffmpeg remux %s: stat segment %s: %w", srcPath, segment, err)
		}
		totalBytes += info.Size()
	}

	return &HLSRemuxResult{
		Segments:     len(segments),
		Bytes:        totalBytes,
		PlaylistPath: playlistPath,
		Elapsed:      elapsed,
	}, nil
}

// KeyframeGap reports the largest distance between two consecutive keyframes
// within the first maxSeconds of the video. It is advisory only: callers log a
// warning when the gap exceeds their threshold but must ignore the error and
// still remux.
//
// Packets (not frames) are inspected because the minimal ffmpeg build ships no
// decoders.
func (this *HLSHelper) KeyframeGap(ctx context.Context, path string, maxSeconds float64) (time.Duration, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, hlsProbeTimeout)
	defer cancel()

	readInterval := ""
	if maxSeconds > 0 {
		readInterval = "%+" + strconv.FormatFloat(maxSeconds, 'f', -1, 64)
	}

	args := []string{
		"-v", "error",
		"-select_streams", "v:0",
		"-show_entries", "packet=pts_time,flags",
	}
	if readInterval != "" {
		args = append(args, "-read_intervals", readInterval)
	}
	args = append(args, "-of", "csv=p=0", path)

	cmd := exec.CommandContext(probeCtx, this.ffprobePath(), args...)
	stderr := &tailBuffer{max: hlsStderrTailBytes}
	cmd.Stderr = stderr

	out, err := cmd.Output()
	if err != nil {
		if probeCtx.Err() != nil {
			return 0, fmt.Errorf("ffprobe keyframes %s: %w (stderr: %s)", path, probeCtx.Err(), stderr.String())
		}
		return 0, fmt.Errorf("ffprobe keyframes %s: %w (stderr: %s)", path, err, stderr.String())
	}

	var keyframes []float64
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		pts, flags, ok := parseKeyframeCSV(line)
		if !ok || !strings.Contains(flags, "K") {
			continue
		}
		keyframes = append(keyframes, pts)
	}

	if len(keyframes) < 2 {
		return 0, nil
	}

	var maxGap float64
	for i := 1; i < len(keyframes); i++ {
		gap := keyframes[i] - keyframes[i-1]
		if gap > maxGap {
			maxGap = gap
		}
	}
	return time.Duration(maxGap * float64(time.Second)), nil
}

// parseKeyframeCSV accepts the "pts_time,flags" line produced by
// -of csv=p=0. Field order is normally pts_time first, but the parser tolerates
// a swapped order so a different ffprobe build cannot silently disable the
// advisory check.
func parseKeyframeCSV(line string) (float64, string, bool) {
	fields := strings.Split(line, ",")
	if len(fields) < 2 {
		return 0, "", false
	}
	first := strings.TrimSpace(fields[0])
	second := strings.TrimSpace(fields[1])

	if pts, err := strconv.ParseFloat(first, 64); err == nil {
		return pts, second, true
	}
	if pts, err := strconv.ParseFloat(second, 64); err == nil {
		return pts, first, true
	}
	return 0, "", false
}

// tailBuffer keeps only the last max bytes written to it. It is not safe for
// concurrent writers, which matches exec.Cmd stderr usage.
type tailBuffer struct {
	max  int
	data []byte
}

func (this *tailBuffer) Write(p []byte) (int, error) {
	if this.max <= 0 {
		return len(p), nil
	}
	this.data = append(this.data, p...)
	if len(this.data) > this.max {
		this.data = append(this.data[:0], this.data[len(this.data)-this.max:]...)
	}
	return len(p), nil
}

func (this *tailBuffer) String() string {
	return strings.TrimSpace(string(this.data))
}

// HLSVersion is the content fingerprint used in the HLS object path:
//
//	sha1("v1|" + HLS_GENERATOR_VERSION + "|" + fileSize + "|" +
//	     "%.3f" duration + "|" + height + "|" + mp4Url)[:8]
//
// Same source + same generator parameters ⇒ same version ⇒ the retry
// overwrites the same keys (idempotent) and the Service Worker cache stays
// valid. A new source or a bumped generator constant changes the version, so
// stale segments are never served.
func HLSVersion(asset *WistiaRespVideoAsset, duration float64, mp4Url string) string {
	if asset == nil {
		return ""
	}
	payload := fmt.Sprintf("v1|%s|%d|%.3f|%d|%s",
		HLS_GENERATOR_VERSION, asset.FileSize, duration, asset.Height, mp4Url)
	sum := sha1.Sum([]byte(payload))
	return hex.EncodeToString(sum[:])[:8]
}
