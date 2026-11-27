package pkg

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHLSValidateTable(t *testing.T) {
	helper := NewHLSHelper(&HLSConf{})

	tests := []struct {
		name  string
		probe *HLSProbeResult
		want  string
	}{
		{
			name:  "h264 and aac is accepted",
			probe: &HLSProbeResult{VideoCodec: "h264", AudioCodecs: []string{"aac"}},
			want:  "",
		},
		{
			name:  "h264 without audio is accepted (silent video)",
			probe: &HLSProbeResult{VideoCodec: "h264", AudioCodecs: nil},
			want:  "",
		},
		{
			name:  "h264 with multiple aac tracks is accepted",
			probe: &HLSProbeResult{VideoCodec: "h264", AudioCodecs: []string{"aac", "aac"}},
			want:  "",
		},
		{
			name:  "nil probe means no video stream",
			probe: nil,
			want:  HLSReasonNoVideoStream,
		},
		{
			name:  "empty video codec means no video stream",
			probe: &HLSProbeResult{VideoCodec: "", AudioCodecs: []string{"aac"}},
			want:  HLSReasonNoVideoStream,
		},
		{
			name:  "hevc is rejected",
			probe: &HLSProbeResult{VideoCodec: "hevc", AudioCodecs: []string{"aac"}},
			want:  HLSReasonNotH264AAC,
		},
		{
			name:  "mpeg4 part 2 is rejected",
			probe: &HLSProbeResult{VideoCodec: "mpeg4", AudioCodecs: []string{"aac"}},
			want:  HLSReasonNotH264AAC,
		},
		{
			name:  "mp3 audio is rejected",
			probe: &HLSProbeResult{VideoCodec: "h264", AudioCodecs: []string{"mp3"}},
			want:  HLSReasonNotH264AAC,
		},
		{
			name:  "one non-aac track among aac tracks is rejected",
			probe: &HLSProbeResult{VideoCodec: "h264", AudioCodecs: []string{"aac", "ac3"}},
			want:  HLSReasonNotH264AAC,
		},
		{
			name:  "uppercase codec names are normalised",
			probe: &HLSProbeResult{VideoCodec: "H264", AudioCodecs: []string{"AAC"}},
			want:  "",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := helper.Validate(test.probe); got != test.want {
				t.Fatalf("Validate(%+v) = %q, want %q", test.probe, got, test.want)
			}
		})
	}
}

func TestHLSVersionStable(t *testing.T) {
	if HLS_GENERATOR_VERSION == "" {
		t.Fatal("HLS_GENERATOR_VERSION must not be empty")
	}

	asset := &WistiaRespVideoAsset{FileSize: 102595003, Height: 720}
	const duration = 1334.73
	const mp4Url = "https://example.com/media/yohn02neog/720.mp4"

	first := HLSVersion(asset, duration, mp4Url)
	second := HLSVersion(asset, duration, mp4Url)
	if first != second {
		t.Fatalf("HLSVersion is not stable: %q != %q", first, second)
	}
	if len(first) != 8 {
		t.Fatalf("HLSVersion length = %d, want 8 (%q)", len(first), first)
	}

	// Two independent but identical structs must hash identically.
	clone := *asset
	if got := HLSVersion(&clone, duration, mp4Url); got != first {
		t.Fatalf("identical asset copy produced %q, want %q", got, first)
	}

	// Every hash input must influence the output.
	changes := map[string]*WistiaRespVideoAsset{
		"fileSize": {FileSize: asset.FileSize + 1, Height: asset.Height},
		"height":   {FileSize: asset.FileSize, Height: asset.Height + 1},
	}
	for name, changed := range changes {
		if got := HLSVersion(changed, duration, mp4Url); got == first {
			t.Fatalf("changing %s did not change the version (%q)", name, got)
		}
	}
	if got := HLSVersion(asset, duration+0.001, mp4Url); got == first {
		t.Fatalf("changing duration did not change the version (%q)", got)
	}
	if got := HLSVersion(asset, duration, mp4Url+"?v=2"); got == first {
		t.Fatalf("changing mp4Url did not change the version (%q)", got)
	}
	if got := HLSVersion(nil, duration, mp4Url); got != "" {
		t.Fatalf("nil asset version = %q, want empty", got)
	}
}

func TestHLSThrottleArgs(t *testing.T) {
	none := func(string) (string, error) { return "", exec.ErrNotFound }
	if got := hlsThrottleArgs(none); got != nil {
		t.Fatalf("without nice: got %v, want nil", got)
	}

	niceOnly := func(name string) (string, error) {
		if name == "nice" {
			return "/usr/bin/nice", nil
		}
		return "", exec.ErrNotFound
	}
	if got := hlsThrottleArgs(niceOnly); strings.Join(got, " ") != "/usr/bin/nice -n 19" {
		t.Fatalf("nice only: got %v", got)
	}

	both := func(name string) (string, error) {
		switch name {
		case "nice":
			return "/usr/bin/nice", nil
		case "ionice":
			return "/usr/bin/ionice", nil
		}
		return "", exec.ErrNotFound
	}
	if got := hlsThrottleArgs(both); strings.Join(got, " ") != "/usr/bin/nice -n 19 /usr/bin/ionice -c 3" {
		t.Fatalf("nice+ionice: got %v", got)
	}

	// The wrappers must become the executable chain, not ffmpeg arguments.
	if exe, args := hlsRemuxCommand(nil, "ffmpeg", []string{"-i", "in.mp4"}); exe != "ffmpeg" || strings.Join(args, " ") != "-i in.mp4" {
		t.Fatalf("no throttle: exe=%q args=%v", exe, args)
	}
	exe, args := hlsRemuxCommand(hlsThrottleArgs(both), "ffmpeg", []string{"-i", "in.mp4"})
	if exe != "/usr/bin/nice" {
		t.Fatalf("throttled exe = %q, want the first wrapper", exe)
	}
	if strings.Join(args, " ") != "-n 19 /usr/bin/ionice -c 3 ffmpeg -i in.mp4" {
		t.Fatalf("throttled args = %v", args)
	}
}

// TestHLSDownloadLocal exercises Download against an in-process HTTP server:
// no S3, no .env, no external network.
func TestHLSDownloadLocal(t *testing.T) {
	helper := NewHLSHelper(&HLSConf{})
	payload := strings.Repeat("ts-segment-payload\n", 1024)

	mux := http.NewServeMux()
	mux.HandleFunc("/ok.mp4", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(payload))
	})
	mux.HandleFunc("/missing.mp4", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusNotFound)
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	dst := filepath.Join(t.TempDir(), "nested", "dir", "src.mp4")
	n, err := helper.Download(context.Background(), server.URL+"/ok.mp4", dst)
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	if n != int64(len(payload)) {
		t.Fatalf("downloaded %d bytes, want %d", n, len(payload))
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("read downloaded file: %v", err)
	}
	if string(got) != payload {
		t.Fatalf("downloaded content mismatch")
	}

	if _, err := helper.Download(context.Background(), server.URL+"/missing.mp4", filepath.Join(t.TempDir(), "x.mp4")); err == nil {
		t.Fatal("Download of a 404 must return an error")
	}
}

// TestHLSKeyframeGapAndRemuxLocal exercises the real ffmpeg/ffprobe binaries
// against tests/example.m4v (22m14s, h264 400x224 + aac, 32MB). It never touches
// S3 or .env.
func TestHLSKeyframeGapAndRemuxLocal(t *testing.T) {
	const source = "../tests/example.m4v"
	if _, err := os.Stat(source); err != nil {
		t.Skip("tests/example.m4v missing")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffmpeg not available")
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}

	helper := NewHLSHelper(&HLSConf{
		SegmentTime: 6,
		WorkerLimit: 1,
		FFmpegPath:  "ffmpeg",
		FFprobePath: "ffprobe",
	})
	ctx := context.Background()

	if err := helper.Acquire(ctx); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer helper.Release()

	probe, err := helper.Probe(ctx, source)
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	t.Logf("probe: format=%s duration=%.3f video=%s audio=%v",
		probe.FormatName, probe.Duration, probe.VideoCodec, probe.AudioCodecs)
	if probe.Duration < 1334.2 || probe.Duration > 1335.2 {
		t.Fatalf("probe duration = %.3f, want 1334.7 ± 0.5", probe.Duration)
	}
	if reason := helper.Validate(probe); reason != "" {
		t.Fatalf("Validate = %q, want empty", reason)
	}

	outDir := t.TempDir()
	remux, err := helper.Remux(ctx, source, outDir, 6)
	if err != nil {
		t.Fatalf("Remux: %v", err)
	}
	t.Logf("remux: segments=%d bytes=%d elapsed=%s playlist=%s",
		remux.Segments, remux.Bytes, remux.Elapsed, remux.PlaylistPath)

	if remux.Segments < 210 || remux.Segments > 236 {
		t.Fatalf("segments = %d, want 210..236", remux.Segments)
	}
	if remux.Bytes <= 30*1024*1024 {
		t.Fatalf("bytes = %d, want > 30MB", remux.Bytes)
	}
	if remux.Elapsed >= 60*time.Second {
		t.Fatalf("elapsed = %s, want < 60s", remux.Elapsed)
	}
	if remux.PlaylistPath != filepath.Join(outDir, "index.m3u8") {
		t.Fatalf("playlist path = %q", remux.PlaylistPath)
	}

	playlist, err := os.ReadFile(remux.PlaylistPath)
	if err != nil {
		t.Fatalf("read playlist: %v", err)
	}
	content := string(playlist)
	if !strings.Contains(content, "#EXT-X-ENDLIST") {
		t.Fatalf("playlist missing #EXT-X-ENDLIST")
	}
	if !strings.Contains(content, "#EXT-X-PLAYLIST-TYPE:VOD") {
		t.Fatalf("playlist missing #EXT-X-PLAYLIST-TYPE:VOD")
	}

	segments, err := filepath.Glob(filepath.Join(outDir, "seg_*.ts"))
	if err != nil {
		t.Fatalf("glob segments: %v", err)
	}
	if len(segments) != remux.Segments {
		t.Fatalf("globbed %d segments, result reported %d", len(segments), remux.Segments)
	}

	gap, err := helper.KeyframeGap(ctx, source, 120)
	if err != nil {
		t.Fatalf("KeyframeGap: %v", err)
	}
	t.Logf("max keyframe gap in first 120s: %s", gap)
}
