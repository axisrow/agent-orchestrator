// Package zodchi ports the writer-edits contract of Зодчий 1.0.15
// (https://github.com/Inkasor/zodchi, MIT License, portions copyright
// (c) 2026 Petr Tsap) to Go for the native in-AO mode
// (fork issue axisrow/agent-orchestrator#523, phase 1: Codex).
//
// The contract is the "apply the proposed edit" step of the Зодчий loop:
// the writer model answers with a plain-text %%edits program, the answer is
// validated against the sources sent to it, and admitted edits are applied
// in memory without touching any worktree. Behavior mirrors
// engine/src/run.rs (apply_writer, writer_sources, writer_path) of the
// upstream source, including refusal wording and the admitted payload
// format:
//
//	+N M
//	%%file PATH BYTELEN
//	TEXT
//
// where N is the number of admitted edits, M the number of files whose
// content changed, and blocks are sorted by path. Paths in refusal messages
// are escaped for display using Go's Unicode tables.
package zodchi

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ErrCorrupt reports a malformed request envelope; upstream maps these to
// its internal "journal: corrupt" marker because a corrupt envelope can
// only come from AO itself, not from the model.
var ErrCorrupt = errors.New("corrupt request")

// Refusal reasons returned to the writer, mirroring apply_writer wording.
var (
	ErrInvalidAnswer = errors.New("invalid answer format")
	ErrNoEdits       = errors.New("no edits")
	ErrNoChanges     = errors.New("no changes")
)

// ParseSources mirrors writer_sources: it reads the request envelope after
// its prompt part ("\n\n%%brief ") into the path→content map that was sent
// to the writer. The envelope is a %%brief block, then %%file PATH LEN
// blocks, then optional %%case cases/base/ID.case LEN blocks, terminated by
// %%end. Lengths are byte counts; every block body is LF-terminated. File
// paths must pass WriterPath and be unique case-insensitively; a case block
// may only follow at least one file. At least one file is required.
func ParseSources(request string) (map[string]string, error) {
	_, rest, ok := strings.Cut(request, "\n\n%%brief ")
	if !ok {
		return nil, ErrCorrupt
	}
	length, body, ok := strings.Cut(rest, "\n")
	if !ok {
		return nil, ErrCorrupt
	}
	_, rest, ok = cutBody(body, length)
	if !ok {
		return nil, ErrCorrupt
	}
	sources := map[string]string{}
	seen := map[string]bool{}
	cases := false
	for rest != "%%end\n" {
		header, body, ok := strings.Cut(rest, "\n")
		if !ok {
			return nil, ErrCorrupt
		}
		rest = body
		fields := strings.Split(header, " ")
		if len(fields) != 3 {
			return nil, ErrCorrupt
		}
		kind, path, size := fields[0], fields[1], fields[2]
		switch kind {
		case "%%file":
			lower := strings.ToLower(path)
			if cases || !WriterPath(path) || seen[lower] {
				return nil, ErrCorrupt
			}
			text, tail, ok := cutBody(rest, size)
			if !ok {
				return nil, ErrCorrupt
			}
			seen[lower] = true
			sources[path] = text
			rest = tail
		case "%%case":
			if len(sources) == 0 || !caseID(path) {
				return nil, ErrCorrupt
			}
			_, tail, ok := cutBody(rest, size)
			if !ok {
				return nil, ErrCorrupt
			}
			cases = true
			rest = tail
		default:
			return nil, ErrCorrupt
		}
	}
	if len(sources) == 0 {
		return nil, ErrCorrupt
	}
	return sources, nil
}

// WriterPath mirrors writer_path: a project-relative path whose every
// slash-separated part is non-empty, not "." or "..", consists of ASCII
// letters, digits, dot, underscore or hyphen, has no leading or trailing
// dot, and carries no Windows-reserved stem (CON, PRN, AUX, NUL, COM1-9,
// LPT1-9, case-insensitive).
func WriterPath(path string) bool {
	if !projectPath(path) {
		return false
	}
	for _, part := range strings.Split(path, "/") {
		if strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".") {
			return false
		}
		stem := asciiUpper(stemOf(part))
		switch stem {
		case "CON", "PRN", "AUX", "NUL":
			return false
		}
		if len(stem) == 4 && (stem[:3] == "COM" || stem[:3] == "LPT") &&
			stem[3] >= '0' && stem[3] <= '9' {
			return false
		}
	}
	return true
}

// Apply mirrors apply_writer. The answer must be a single %%edits program:
// a sequence of %%edit PATH / %%find / find text / %%replace / replacement
// text blocks terminated by a final %%done line with nothing after it. Find
// and replacement text are consecutive lines each prefixed with "|"; the
// prefixes are stripped and the lines joined with LF, so a final bare "|"
// line preserves a trailing LF and an empty text is no lines.
//
// Every path must be one of the sources; an empty find is refused outright,
// exactly as in upstream apply_writer (declaring brand-new files is a
// separate flow that is not part of this slice). Each nonempty find must
// occur exactly
// once in the current content of its file, counting overlapping starts;
// edits apply in answer order, so a later edit sees the result of an
// earlier one. Refuses with ErrNoEdits when the program has no edits and
// ErrNoChanges when no file ends up different, so a no-op answer never
// yields a patch.
func Apply(sources map[string]string, answer string) (string, error) {
	lines := splitTerminator(answer)
	if len(lines) == 0 || lines[0] != "%%edits" {
		return "", ErrInvalidAnswer
	}
	pos := 1
	next := func() (string, bool) {
		if pos >= len(lines) {
			return "", false
		}
		line := lines[pos]
		pos++
		return line, true
	}
	peek := func() (string, bool) {
		if pos >= len(lines) {
			return "", false
		}
		return lines[pos], true
	}
	touched := map[string]string{}
	edits := 0
	for {
		line, ok := next()
		if !ok {
			return "", ErrInvalidAnswer
		}
		if line == "%%done" {
			if _, more := peek(); more {
				return "", ErrInvalidAnswer
			}
			break
		}
		path, ok := strings.CutPrefix(line, "%%edit ")
		if !ok || path == "" {
			return "", ErrInvalidAnswer
		}
		if line, ok := next(); !ok || line != "%%find" {
			return "", ErrInvalidAnswer
		}
		find := editText(lines, &pos)
		if line, ok := next(); !ok || line != "%%replace" {
			return "", ErrInvalidAnswer
		}
		replace := editText(lines, &pos)
		if line, ok := peek(); !ok || (line != "%%done" && !strings.HasPrefix(line, "%%edit ")) {
			return "", ErrInvalidAnswer
		}
		original, sent := sources[path]
		if !sent {
			return "", fmt.Errorf("path not sent: %s", refusalPath(path))
		}
		if find == "" {
			return "", fmt.Errorf("empty find for existing file: %s", refusalPath(path))
		}
		current, ok := touched[path]
		if !ok {
			current = original
		}
		count, at := countOnce(current, find)
		if count != 1 {
			return "", fmt.Errorf("find in %s occurs %d times", refusalPath(path), count)
		}
		current = current[:at] + replace + current[at+len(find):]
		touched[path] = current
		edits++
	}
	if edits == 0 {
		return "", ErrNoEdits
	}
	changed := make([]string, 0, len(touched))
	for path, text := range touched {
		if sources[path] != text {
			changed = append(changed, path)
		}
	}
	if len(changed) == 0 {
		return "", ErrNoChanges
	}
	sort.Strings(changed)
	var sb strings.Builder
	sb.WriteString("+" + strconv.Itoa(edits) + " " + strconv.Itoa(len(changed)) + "\n")
	for _, path := range changed {
		sb.WriteString("%%file " + path + " " + strconv.Itoa(len(touched[path])) + "\n")
		sb.WriteString(touched[path])
		sb.WriteString("\n")
	}
	return sb.String(), nil
}

// refusalPath follows Rust str::escape_debug. An unsent path comes directly
// from the answer and may contain terminal controls or invisible characters.
func refusalPath(path string) string {
	var out strings.Builder
	for i, r := range path {
		switch r {
		case 0:
			out.WriteString("\\0")
		case '\t':
			out.WriteString("\\t")
		case '\r':
			out.WriteString("\\r")
		case '\n':
			out.WriteString("\\n")
		case '\\', '\'', '"':
			out.WriteByte('\\')
			out.WriteRune(r)
		default:
			// Rust escapes grapheme extenders only at the start of a string.
			if !unicode.IsPrint(r) || (i == 0 && unicode.In(r, unicode.Mn, unicode.Me, unicode.Other_Grapheme_Extend)) {
				fmt.Fprintf(&out, "\\u{%x}", r)
			} else {
				out.WriteRune(r)
			}
		}
	}
	return out.String()
}

// editText consumes the "|"-prefixed lines at pos, stripping one prefix per
// line and joining the remainders with LF.
func editText(lines []string, pos *int) string {
	var sb strings.Builder
	first := true
	for *pos < len(lines) && strings.HasPrefix(lines[*pos], "|") {
		if !first {
			sb.WriteByte('\n')
		}
		first = false
		sb.WriteString(lines[*pos][1:])
		*pos++
	}
	return sb.String()
}

// countOnce counts occurrences of find in text the way apply_writer does:
// every starting position counts, including overlapping ones, and position
// reports the last start seen.
func countOnce(text, find string) (count, position int) {
	offset := 0
	for {
		hit := strings.Index(text[offset:], find)
		if hit < 0 {
			return count, position
		}
		at := offset + hit
		position = at
		count++
		_, size := utf8.DecodeRuneInString(text[at:])
		if size == 0 {
			size = 1
		}
		offset = at + size
	}
}

// splitTerminator mirrors Rust str::split_terminator('\n').
func splitTerminator(s string) []string {
	return strings.Split(strings.TrimSuffix(s, "\n"), "\n")
}

// cutBody mirrors writer_body: consume exactly size bytes as the body, then
// one LF. The size is a decimal byte count without a leading zero, as in
// upstream decimal(); a cut must not split a UTF-8 sequence.
func cutBody(rest, size string) (body, tail string, ok bool) {
	if size == "" || (len(size) > 1 && size[0] == '0') ||
		strings.IndexFunc(size, func(r rune) bool { return r < '0' || r > '9' }) >= 0 {
		return "", "", false
	}
	n, err := strconv.Atoi(size)
	if err != nil || n > len(rest) {
		return "", "", false
	}
	if n < len(rest) && !utf8.RuneStart(rest[n]) {
		return "", "", false
	}
	if !strings.HasPrefix(rest[n:], "\n") {
		return "", "", false
	}
	return rest[:n], rest[n+1:], true
}

// caseID mirrors case_id: "cases/base/ID.case" with a non-empty ID of
// lowercase ASCII letters, digits, hyphens or underscores.
func caseID(path string) bool {
	id, ok := strings.CutPrefix(path, "cases/base/")
	if !ok {
		return false
	}
	id, ok = strings.CutSuffix(id, ".case")
	if !ok || id == "" {
		return false
	}
	for i := 0; i < len(id); i++ {
		b := id[i]
		if b >= 'a' && b <= 'z' || b >= '0' && b <= '9' || b == '-' || b == '_' {
			continue
		}
		return false
	}
	return true
}

// projectPath mirrors project_path.
func projectPath(path string) bool {
	for _, part := range strings.Split(path, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
		for i := 0; i < len(part); i++ {
			b := part[i]
			if b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' ||
				b == '.' || b == '_' || b == '-' {
				continue
			}
			return false
		}
	}
	return true
}

// stemOf returns the part before the first dot.
func stemOf(part string) string {
	if i := strings.IndexByte(part, '.'); i >= 0 {
		return part[:i]
	}
	return part
}

// asciiUpper uppercases ASCII letters only, like Rust to_ascii_uppercase.
func asciiUpper(s string) string {
	b := []byte(s)
	for i := range b {
		if b[i] >= 'a' && b[i] <= 'z' {
			b[i] -= 'a' - 'A'
		}
	}
	return string(b)
}
