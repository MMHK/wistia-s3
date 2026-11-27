package pkg

import (
	"bytes"
	"encoding/json"
	"os"
	"strconv"
	"strings"
)

type Config struct {
	Listen        string         `json:"listen"`
	Webroot       string         `json:"webroot"`
	Storage       *StorageConfig `json:"storages"`
	WistiaConf    *WistiaConf    `json:"wistia"`
	DashScopeConf *DashScopeConf `json:"dashscope"`
	DBConf        *DBConfig      `json:"db"`
	HLS           *HLSConf       `json:"hls"`
	TempDir       string
}

type HLSConf struct {
	Enabled           bool    `json:"enabled"`
	DurationThreshold float64 `json:"duration_threshold"` // seconds; only videos longer than this are chunked
	SegmentTime       int     `json:"segment_time"`       // HLS segment length in seconds
	WorkerLimit       int     `json:"worker_limit"`       // concurrent ffmpeg processes
	UploadConcurrency int     `json:"upload_concurrency"` // concurrent ts uploads per video
	FFmpegPath        string  `json:"ffmpeg_path"`
	FFprobePath       string  `json:"ffprobe_path"`
}

func NewConfigFromLocal(filename string) (*Config, error) {
	conf := &Config{}
	err := conf.load(filename)
	if err == nil && len(conf.TempDir) <= 0 {
		conf.TempDir = os.TempDir()
	}
	// The config file may omit the "hls" key entirely; callers rely on a
	// non-nil HLS conf, so allocate it here as well as in MarginWithENV.
	if conf.HLS == nil {
		conf.HLS = new(HLSConf)
	}
	return conf, err
}

// MarginWithENV applies defaults, then overrides with non-empty environment
// variables. Invalid values only log a warning: HLS must never prevent the
// service from starting.
func (this *HLSConf) MarginWithENV() *HLSConf {
	if this.DurationThreshold <= 0 {
		this.DurationThreshold = 1200
	}
	if this.SegmentTime <= 0 {
		this.SegmentTime = 6
	}
	if this.WorkerLimit <= 0 {
		this.WorkerLimit = 1
	}
	if this.UploadConcurrency <= 0 {
		this.UploadConcurrency = 4
	}
	if strings.TrimSpace(this.FFmpegPath) == "" {
		this.FFmpegPath = "ffmpeg"
	}
	if strings.TrimSpace(this.FFprobePath) == "" {
		this.FFprobePath = "ffprobe"
	}

	if value := strings.TrimSpace(os.Getenv("HLS_ENABLED")); value != "" {
		enabled, ok := parseHLSBool(value)
		if !ok {
			// An unparsable value must not silently disable an explicitly
			// enabled config: keep whatever was configured and only warn.
			Log.Warn("invalid HLS config value, keeping current value", "env", "HLS_ENABLED", "value", value, "current", this.Enabled)
		} else {
			this.Enabled = enabled
		}
	}

	if value := strings.TrimSpace(os.Getenv("HLS_DURATION_THRESHOLD")); value != "" {
		threshold, err := strconv.ParseFloat(value, 64)
		if err != nil {
			Log.Warn("invalid HLS config value, keeping default", "env", "HLS_DURATION_THRESHOLD", "value", value, "default", this.DurationThreshold, "error", err)
		} else {
			this.DurationThreshold = threshold
		}
	}

	if value := strings.TrimSpace(os.Getenv("HLS_SEGMENT_TIME")); value != "" {
		segmentTime, err := strconv.Atoi(value)
		switch {
		case err != nil:
			Log.Warn("invalid HLS config value, keeping default", "env", "HLS_SEGMENT_TIME", "value", value, "default", this.SegmentTime, "error", err)
		case segmentTime < 1:
			// Out of range must fall back to the default (6s), not be clamped
			// to 1s: a 1s segment time multiplies the object count ~6x.
			Log.Warn("HLS config value out of range, keeping default", "env", "HLS_SEGMENT_TIME", "value", value, "min", 1, "default", this.SegmentTime)
		default:
			this.SegmentTime = segmentTime
		}
	}

	if value := strings.TrimSpace(os.Getenv("HLS_WORKER_LIMIT")); value != "" {
		workerLimit, err := strconv.Atoi(value)
		switch {
		case err != nil:
			Log.Warn("invalid HLS config value, keeping default", "env", "HLS_WORKER_LIMIT", "value", value, "default", this.WorkerLimit, "error", err)
		case workerLimit < 1:
			Log.Warn("HLS config value out of range, keeping default", "env", "HLS_WORKER_LIMIT", "value", value, "min", 1, "default", this.WorkerLimit)
		default:
			this.WorkerLimit = workerLimit
		}
	}

	if value := strings.TrimSpace(os.Getenv("HLS_UPLOAD_CONCURRENCY")); value != "" {
		uploadConcurrency, err := strconv.Atoi(value)
		switch {
		case err != nil:
			Log.Warn("invalid HLS config value, keeping default", "env", "HLS_UPLOAD_CONCURRENCY", "value", value, "default", this.UploadConcurrency, "error", err)
		case uploadConcurrency < 1:
			Log.Warn("HLS config value out of range, keeping default", "env", "HLS_UPLOAD_CONCURRENCY", "value", value, "min", 1, "default", this.UploadConcurrency)
		default:
			this.UploadConcurrency = uploadConcurrency
		}
	}

	if value := strings.TrimSpace(os.Getenv("FFMPEG_PATH")); value != "" {
		this.FFmpegPath = value
	}
	if value := strings.TrimSpace(os.Getenv("FFPROBE_PATH")); value != "" {
		this.FFprobePath = value
	}

	this.FFmpegPath = strings.TrimSpace(this.FFmpegPath)
	if this.FFmpegPath == "" {
		this.FFmpegPath = "ffmpeg"
	}
	this.FFprobePath = strings.TrimSpace(this.FFprobePath)
	if this.FFprobePath == "" {
		this.FFprobePath = "ffprobe"
	}

	if this.DurationThreshold <= 0 {
		this.DurationThreshold = 1200
	}
	// SegmentTime out of range falls back to the default 6s, never to 1s.
	if this.SegmentTime < 1 {
		this.SegmentTime = 6
	}
	if this.WorkerLimit < 1 {
		this.WorkerLimit = 1
	}
	if this.UploadConcurrency < 1 {
		this.UploadConcurrency = 1
	}

	return this
}

func parseHLSBool(value string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true, true
	case "0", "false", "no", "off":
		return false, true
	default:
		return false, false
	}
}

func (this *Config) MarginWithENV() {
	if this.Storage == nil || this.Storage.S3 == nil {
		this.Storage = &StorageConfig{
			S3: LoadS3ConfigWithEnv(),
		}
	}

	if len(this.TempDir) <= 0 {
		this.TempDir = os.TempDir()
	}

	if this.WistiaConf == nil || this.WistiaConf.WistiaApiKey == "" {
		conf := new(WistiaConf)
		conf.MarginWithENV()
		this.WistiaConf = conf
	}

	if this.DBConf == nil {
		this.DBConf = &DBConfig{
			FilePath: os.Getenv("DB_FILE_PATH"),
		}
	}

	if this.DashScopeConf == nil || this.DashScopeConf.ApiKey == "" {
		conf := new(DashScopeConf)
		conf.MarginWithENV()
		this.DashScopeConf = conf
	}

	if len(this.Listen) <= 0 {
		this.Listen = os.Getenv("LISTEN")
	}
	if len(this.Webroot) <= 0 {
		this.Webroot = os.Getenv("WEBROOT")
	}

	// Keep HLS always non-nil so NewHTTP/NewHLSHelper can trust it.
	if this.HLS == nil {
		this.HLS = new(HLSConf)
	}
	this.HLS.MarginWithENV()
}

func (c *Config) load(filename string) error {
	file, err := os.Open(filename)
	if err != nil {
		Log.Error("failed to open config file", "file", filename, "error", err)
		return err
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	err = decoder.Decode(c)
	if err != nil {
		Log.Error("failed to parse config file", "file", filename, "error", err)
	}
	return err
}

func (c *Config) ToJSON() (string, error) {
	jsonBin, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	var str bytes.Buffer
	_ = json.Indent(&str, jsonBin, "", "  ")
	return str.String(), nil
}

func (c *Config) Save(saveAs string) error {
	file, err := os.Create(saveAs)
	if err != nil {
		Log.Error("failed to create config file", "file", saveAs, "error", err)
		return err
	}
	defer file.Close()
	data, err := json.MarshalIndent(c, "", "    ")
	if err != nil {
		Log.Error("failed to marshal config to JSON", "error", err)
		return err
	}
	_, err = file.Write(data)
	if err != nil {
		Log.Error("failed to write config file", "file", saveAs, "error", err)
	}
	return err
}
