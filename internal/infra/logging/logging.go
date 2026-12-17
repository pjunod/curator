// Package logging builds the process-wide slog logger from config.
package logging

import (
	"io"
	"log/slog"
	"strconv"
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

// SafeInt renders a number that came from a request for a log entry. It
// cannot carry a line break, but routing it through Safe keeps every
// request-supplied log value on one audited path.
// It exists for the static analyser (CodeQL's log-injection query), which
// flags request-supplied numbers too; it changes no output.
func SafeInt(v int64) string { return Safe(strconv.FormatInt(v, 10)) }

// SafeErr is Safe for an error's text; nil logs as "".
func SafeErr(err error) string {
	if err == nil {
		return ""
	}
	return Safe(err.Error())
}
