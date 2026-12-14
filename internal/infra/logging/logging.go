// Package logging builds the process-wide slog logger from config.
package logging

import (
	"io"
	"log/slog"
	"strings"

	"github.com/pjunod/monarr/internal/infra/config"
)

// New returns a slog.Logger writing to w per the config's level and format.
func New(w io.Writer, cfg config.Config) *slog.Logger {
	level, err := cfg.SlogLevel()
	if err != nil {
		// Config was validated at load; fall back defensively anyway.
		level = slog.LevelInfo
	}
	opts := &slog.HandlerOptions{Level: level}

	var h slog.Handler
	if cfg.LogFormat == "json" {
		h = slog.NewJSONHandler(w, opts)
	} else {
		h = slog.NewTextHandler(w, opts)
	}
	return slog.New(h)
}

// Safe strips line breaks from a value that came from a request or a person
// (a name, an issuer, an event, an error carrying either) before it is
// logged, so a crafted value cannot forge extra log lines.
func Safe(v string) string {
	return strings.ReplaceAll(strings.ReplaceAll(v, "\r", " "), "\n", " ")
}

// SafeErr is Safe for an error's text; nil logs as "".
func SafeErr(err error) string {
	if err == nil {
		return ""
	}
	return Safe(err.Error())
}
