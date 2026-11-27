package tests

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/joho/godotenv"
)

var log *slog.Logger

// preload config in testing
func init() {
	// LOG_LEVEL: default INFO, parsed case-insensitively by slog itself.
	lvl := slog.LevelInfo
	if s := strings.TrimSpace(os.Getenv("LOG_LEVEL")); s != "" {
		var parsed slog.Level
		if err := parsed.UnmarshalText([]byte(s)); err != nil {
			// Keep tests running: fall back to INFO on bad input.
			lvl = slog.LevelInfo
		} else {
			lvl = parsed
		}
	}

	// LOG_SOURCE: opt-in source location, default false.
	addSource := false
	if s := strings.TrimSpace(os.Getenv("LOG_SOURCE")); s != "" {
		if b, err := strconv.ParseBool(s); err == nil {
			addSource = b
		}
	}

	opts := &slog.HandlerOptions{
		Level:     lvl,
		AddSource: addSource,
	}

	// LOG_FORMAT: "text" opts into human-readable output, anything else
	// (including the default) keeps the existing JSON output.
	if strings.EqualFold(strings.TrimSpace(os.Getenv("LOG_FORMAT")), "text") {
		log = slog.New(slog.NewTextHandler(os.Stderr, opts))
	} else {
		log = slog.New(slog.NewJSONHandler(os.Stderr, opts))
	}

	err := godotenv.Load(GetLocalPath("../.env"))
	if err != nil {
		log.Error("Error loading environment", "error", err)
	}
}

func GetLocalPath(file string) string {
	_, filename, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(filename), file)
}

func ToJSON(target interface{}) string {
	str := new(bytes.Buffer)
	encoder := json.NewEncoder(str)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "    ")
	err := encoder.Encode(target)
	if err != nil {
		return err.Error()
	}

	return str.String()
}
