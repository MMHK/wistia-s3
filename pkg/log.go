package pkg

import (
	"log/slog"
	"os"
	"strconv"
	"strings"
)

// Log is the process-wide structured logger. It is initialized in init() so
// that every existing Log.Info(...) / Log.Error(...) call site keeps working
// unchanged.
var Log *slog.Logger

// init configures Log from the environment:
//
//	LOG_LEVEL  minimum level: DEBUG / INFO / WARN / ERROR (case-insensitive),
//	           or a numeric offset such as INFO+2. Invalid values fall back
//	           to INFO instead of panicking.
//	LOG_FORMAT handler output: "json" (default) or "text".
//	LOG_SOURCE when true, include the source file/line of each log record.
//
// Output always goes to os.Stderr.
func init() {
	// LOG_LEVEL: default INFO, parsed case-insensitively by slog itself.
	lvl := slog.LevelInfo
	if s := strings.TrimSpace(os.Getenv("LOG_LEVEL")); s != "" {
		var parsed slog.Level
		if err := parsed.UnmarshalText([]byte(s)); err != nil {
			// Keep the service running: fall back to INFO on bad input.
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
	var handler slog.Handler
	if strings.EqualFold(strings.TrimSpace(os.Getenv("LOG_FORMAT")), "text") {
		handler = slog.NewTextHandler(os.Stderr, opts)
	} else {
		handler = slog.NewJSONHandler(os.Stderr, opts)
	}

	Log = slog.New(handler)
	// Route the stdlib log package through the same handler/level.
	// Note: no package in this repo currently uses the stdlib log package, so
	// this routing is defensive only — it keeps third-party dependencies that
	// log via stdlib on the same format/level.
	slog.SetDefault(Log)
}
