// Package human writes values as people read them: how long ago something was,
// how big it is, where it is, and the one line of a message that matters.
package human

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ashtonian/gitstead/internal/repourl"
)

// Ago says how long ago something was, coarsely: 12s, 4m, 3h, 2d.
func Ago(d time.Duration) string {
	switch {
	case d < 0:
		return "now"
	case d < time.Minute:
		ago := strconv.Itoa(int(d.Seconds())) + "s ago"
		return ago
	case d < time.Hour:
		ago := strconv.Itoa(int(d.Minutes())) + "m ago"
		return ago
	case d < 48*time.Hour:
		ago := strconv.Itoa(int(d.Hours())) + "h ago"
		return ago
	default:
		ago := strconv.Itoa(int(d.Hours()/24)) + "d ago"
		return ago
	}
}

// Bytes is n bytes as people read a size: 3.2 GiB, 12.5 MiB, 900 bytes.
func Bytes(n int64) string {
	const mib, gib = 1 << 20, 1 << 30
	switch {
	case n >= gib:
		size := fmt.Sprintf("%.1f GiB", float64(n)/gib)
		return size
	case n >= mib:
		size := fmt.Sprintf("%.1f MiB", float64(n)/mib)
		return size
	}
	size := fmt.Sprintf("%d bytes", n)
	return size
}

// Interval writes an interval as people do: 15m, 2h.
func Interval(d time.Duration) string {
	text := strings.TrimSuffix(strings.TrimSuffix(d.String(), "0s"), "0m")
	return text
}

// Plural is one for a count of 1, else many.
func Plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// Tildify prepares text for display: credentials in URLs hidden, paths under
// home shortened. An empty home shortens nothing.
func Tildify(text, home string) string {
	text = repourl.Redact(text)
	if home == "" {
		return text
	}
	separator := string(filepath.Separator)
	short := strings.ReplaceAll(text, filepath.Clean(home)+separator, "~"+separator)
	return short
}

// FirstLine is the first line of text, its surrounding space aside.
func FirstLine(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	return line
}

// LastLine is the last line of text, its surrounding space aside.
func LastLine(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	last := lines[len(lines)-1]
	return last
}

// ErrText is err's message, "" for none.
func ErrText(err error) string {
	if err == nil {
		return ""
	}
	message := err.Error()
	return message
}
