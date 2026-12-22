package logmine

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Levels a line can have. Unknown means nothing in the line says.
const (
	LevelUnknown = ""
	LevelDebug   = "debug"
	LevelInfo    = "info"
	LevelWarn    = "warn"
	LevelError   = "error"
)

// Line is a log line reduced to what templates are built from.
type Line struct {
	// Message is the line's message with variables masked.
	Message string
	// Level comes from a level field in JSON or logfmt, or a level word at the start of the message.
	Level string
}

// messageKeys and levelKeys are the field names structured loggers commonly use.
var (
	messageKeys = []string{"msg", "message", "MESSAGE", "log", "Message", "error", "err"}
	levelKeys   = []string{"level", "lvl", "severity", "loglevel", "log.level", "LEVEL", "Level", "levelname"}
)

// pathMask stands for a path of two segments or more.
const pathMask = "<PATH>"

// masks replace variable parts of a message with a placeholder. Order matters: longer patterns go first.
var masks = []struct {
	re   *regexp.Regexp
	with string
}{
	{regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:?\d{2})?\b`), "<TS>"},
	{regexp.MustCompile(`\b\d{2}:\d{2}:\d{2}(\.\d+)?\b`), "<TS>"},
	{regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`), "<UUID>"},
	{regexp.MustCompile(`\b[A-Za-z][A-Za-z0-9+.-]*://[^\s"'<>]+`), "<URL>"},
	{regexp.MustCompile(`[\w.+-]+@[\w-]+\.[\w.-]+`), "<EMAIL>"},
	{regexp.MustCompile(`\b(\d{1,3}\.){3}\d{1,3}(:\d+)?\b`), "<IP>"},
	{regexp.MustCompile(`(?i)\b([0-9a-f]{1,4}:){2,7}[0-9a-f]{1,4}\b`), "<IP>"},
	{regexp.MustCompile(`(?i)\b(0x)?[0-9a-f]*[0-9][0-9a-f]*[a-f][0-9a-f]*\b|\b(0x)?[0-9a-f]*[a-f][0-9a-f]*[0-9][0-9a-f]*\b`), "<HEX>"},
	{regexp.MustCompile(`(/[\w.-]+){2,}`), pathMask},
	{regexp.MustCompile(`[-+]?\b\d+(\.\d+)?(ms|s|m|h|µs|us|ns|[kKMGT]i?B|%)?\b`), "<NUM>"},
}

// hexMin is the shortest hex-looking token masked as an ID; shorter ones are often words like "add" or "bad".
const hexMin = 6

var levelWordRE = regexp.MustCompile(`(?i)^\W*(trace|debug|dbug|info|inf|notice|warn|warning|wrn|error|err|eror|crit|critical|fatal|panic|emerg|alert)\b\W*`)

// Prepare reduces a raw log line to its message and level, and masks the message's variables. NUL bytes and invalid
// UTF-8 become U+FFFD first, as the store would make of them, so a template reads the same in memory and stored.
func Prepare(raw string) Line {
	if !utf8.ValidString(raw) || strings.Contains(raw, "\x00") {
		raw = strings.ToValidUTF8(strings.ReplaceAll(raw, "\x00", string(utf8.RuneError)), string(utf8.RuneError))
	}
	msg, level := extract(strings.TrimSpace(raw))
	if level == LevelUnknown {
		if m := levelWordRE.FindStringSubmatch(msg); m != nil {
			level = normaliseLevel(m[1])
		}
	}
	return Line{Message: Mask(msg), Level: level}
}

// Mask replaces numbers, IDs, addresses, paths and the like with placeholders.
func Mask(s string) string { return mask(s, false) }

// MaskInPaths is Mask, but keeps a path's segments, masking only what varies in them: for text whose path says what
// it's about, such as a request's route, rather than which file.
func MaskInPaths(s string) string { return mask(s, true) }

func mask(s string, keepPaths bool) string {
	for _, m := range masks {
		if keepPaths && m.with == pathMask {
			continue
		}
		if m.with == "<HEX>" {
			s = m.re.ReplaceAllStringFunc(s, func(tok string) string {
				if len(strings.TrimPrefix(tok, "0x")) < hexMin {
					return tok
				}
				return "<HEX>"
			})
			continue
		}
		s = m.re.ReplaceAllString(s, m.with)
	}
	return s
}

// extract pulls the message and level out of a JSON or logfmt line. Other lines are their own message.
func extract(line string) (msg, level string) {
	if strings.HasPrefix(line, "{") {
		var obj map[string]any
		if json.Unmarshal([]byte(line), &obj) == nil {
			msg = firstString(obj, messageKeys)
			level = normaliseLevel(firstString(obj, levelKeys))
			if msg == "" {
				msg = line
			}
			return msg, level
		}
	}
	if fields := logfmt(line); len(fields) >= 2 {
		for _, k := range levelKeys {
			if v := fields[k]; v != "" {
				level = normaliseLevel(v)
				break
			}
		}
		for _, k := range []string{"msg", "message"} {
			if m, ok := fields[k]; ok {
				return m, level
			}
		}
		// A line with a level but no message field is its own message, at that level.
		return line, level
	}
	return line, LevelUnknown
}

func firstString(obj map[string]any, keys []string) string {
	for _, k := range keys {
		if s, ok := obj[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

var logfmtRE = regexp.MustCompile(`([\w.]+)=("(?:[^"\\]|\\.)*"|\S*)`)

func logfmt(line string) map[string]string {
	ms := logfmtRE.FindAllStringSubmatch(line, -1)
	if len(ms) < 2 {
		return nil
	}
	out := make(map[string]string, len(ms))
	for _, m := range ms {
		v := m[2]
		if strings.HasPrefix(v, `"`) {
			if u, err := unquote(v); err == nil {
				v = u
			}
		}
		out[m[1]] = v
	}
	return out
}

func unquote(s string) (string, error) {
	var out string
	err := json.Unmarshal([]byte(s), &out)
	return out, err
}

func normaliseLevel(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "trace", "debug", "dbug", "d", "7":
		return LevelDebug
	case "info", "inf", "information", "notice", "i", "6", "5":
		return LevelInfo
	case "warn", "warning", "wrn", "w", "4":
		return LevelWarn
	case "error", "err", "eror", "e", "crit", "critical", "fatal", "panic", "emerg", "emergency", "alert", "3", "2", "1", "0":
		return LevelError
	}
	return LevelUnknown
}

// fieldRE is a logfmt field at the start of a line or after a space. Keys may hold hyphens, as dockerd's client-addr
// does; logfmtRE, which preparing lines uses, is left as it was, as changing it would change templates.
var fieldRE = regexp.MustCompile(`(?:^|\s)([A-Za-z_][\w.\-]*)=("(?:[^"\\]|\\.)*"|\S*)`)

// Fields returns the fields of a structured line: a JSON object's top-level text, number and boolean values, or a
// logfmt line's key=value pairs, quoted values unquoted. A line with fewer than two fields has none.
func Fields(line string) map[string]string {
	line = strings.TrimSpace(line)
	if strings.HasPrefix(line, "{") {
		var obj map[string]any
		if json.Unmarshal([]byte(line), &obj) != nil {
			return nil
		}
		out := map[string]string{}
		for k, v := range obj {
			switch v := v.(type) {
			case string:
				out[k] = v
			case float64:
				out[k] = strconv.FormatFloat(v, 'g', -1, 64)
			case bool:
				out[k] = strconv.FormatBool(v)
			}
		}
		if len(out) < 2 {
			return nil
		}
		return out
	}
	ms := fieldRE.FindAllStringSubmatch(line, -1)
	if len(ms) < 2 {
		return nil
	}
	out := make(map[string]string, len(ms))
	for _, m := range ms {
		v := m[2]
		if strings.HasPrefix(v, `"`) {
			if u, err := unquote(v); err == nil {
				v = u
			}
		}
		out[m[1]] = v
	}
	return out
}
