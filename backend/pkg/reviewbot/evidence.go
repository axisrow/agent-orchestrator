package reviewbot

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

var (
	hunk      = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? [+](\d+)(?:,(\d+))? @@`)
	sensitive = regexp.MustCompile("(?i)(gh[pousr]_[a-z0-9]{12,}|github_pat_|sk-[a-zA-Z0-9_-]{16,}|-----BEGIN [A-Z ]*PRIVATE KEY|authorization: *bearer [a-z0-9._-]{8,}|xox[baprs]-[a-z0-9]{8,})")
	secret    = regexp.MustCompile(`(?i)(gh[pousr]_[a-z0-9]{12,}|github_pat_|sk-[a-zA-Z0-9_-]{16,}|-----BEGIN [A-Z ]*PRIVATE KEY|authorization: *bearer |xox[baprs]-|<!--|<img|!\[)`)
	// ErrEvidence indicates that a result cannot be supported by the exact diff.
	ErrEvidence = errors.New("review bot: invalid result or unsupported evidence")
)

func safePath(p string) bool {
	return p != "" && p != "." && p != ".." && !strings.HasPrefix(p, "../") && !strings.HasPrefix(p, "-") && !path.IsAbs(p) && !strings.Contains(p, "\\") && path.Clean(p) == p && strings.IndexFunc(p, unicode.IsControl) < 0
}

// SafeInput rejects obvious credential material even when it comes from
// repository data or a linked issue, before invoking the account or model.
func SafeInput(data []byte) bool { return len(data) <= 1024<<10 && !sensitive.Match(data) }

// AddedLines validates every hunk's two counters and the provider's total,
// even for files with no findings. A truncated patch can never pass as clean.
func AddedLines(f File) (map[int]string, error) {
	if !safePath(f.Filename) || (f.Previous != "" && !safePath(f.Previous)) || f.Changes <= 0 || len(f.Patch) > 256<<10 {
		return nil, ErrIncomplete
	}
	out := map[int]string{}
	var old, newLine, left, right, total int
	started := false
	for line := range strings.SplitSeq(strings.TrimSuffix(f.Patch, "\n"), "\n") {
		if m := hunk.FindStringSubmatch(line); m != nil {
			if left != 0 || right != 0 {
				return nil, ErrIncomplete
			}
			vals := [4]int{0, 1, 0, 1}
			for i, v := range m[1:] {
				if v != "" {
					n, err := strconv.ParseUint(v, 10, 31)
					if err != nil {
						return nil, ErrIncomplete
					}
					vals[i] = int(n)
				}
			}
			if started && (vals[0] < old || vals[2] < newLine) {
				return nil, ErrIncomplete
			}
			old, left, newLine, right = vals[0], vals[1], vals[2], vals[3]
			started = true
			continue
		}
		if !started || line == "" {
			return nil, ErrIncomplete
		}
		if line == "\\ No newline at end of file" {
			continue
		}
		switch line[0] {
		case '+':
			if newLine < 1 {
				return nil, ErrIncomplete
			}
			out[newLine] = line[1:]
			newLine++
			right--
			total++
		case '-':
			old++
			left--
			total++
		case ' ':
			old++
			newLine++
			left--
			right--
		default:
			return nil, ErrIncomplete
		}
		if left < 0 || right < 0 {
			return nil, ErrIncomplete
		}
	}
	if !started || left != 0 || right != 0 || total != f.Changes {
		return nil, ErrIncomplete
	}
	return out, nil
}

// Index verifies completeness and maps each changed path to its added lines.
func (s Snapshot) Index() (map[string]map[int]string, error) {
	if !sha.MatchString(s.MergeBase) || len(s.Files) == 0 || len(s.Files) >= 300 {
		return nil, ErrIncomplete
	}
	index := map[string]map[int]string{}
	size := 0
	for _, f := range s.Files {
		size += len(f.Patch)
		if size > 256<<10 || index[f.Filename] != nil {
			return nil, ErrIncomplete
		}
		lines, err := AddedLines(f)
		if err != nil {
			return nil, err
		}
		index[f.Filename] = lines
	}
	return index, nil
}

func safeText(s string) bool {
	return len(s) <= 4096 && clean(s)
}

func clean(s string) bool {
	return strings.TrimSpace(s) != "" && !secret.MatchString(s) && strings.IndexFunc(s, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' || unicode.Is(unicode.Cf, r) }) < 0
}

// Fingerprint identifies a repeated finding even when its line number shifts.
func (f Finding) Fingerprint() string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(f.Path+"\x00"+strings.TrimSpace(f.Evidence)+"\x00"+strings.Join(strings.Fields(strings.ToLower(f.Body)), " "))))
}

// Validate checks the verdict, coverage and line evidence before publication.
func Validate(raw []byte, snap Snapshot) (Result, error) {
	var r Result
	if len(raw) > 64<<10 {
		return r, ErrEvidence
	}
	d := json.NewDecoder(strings.NewReader(string(raw)))
	d.DisallowUnknownFields()
	if d.Decode(&r) != nil || d.Decode(new(any)) != io.EOF || !safeText(r.Body) || r.Coverage != "complete" || r.Findings == nil || len(r.Findings) > 50 {
		return Result{}, ErrEvidence
	}
	if (r.Verdict != "approved" && r.Verdict != "changes_requested") || (r.Verdict == "approved") != (len(r.Findings) == 0) {
		return Result{}, ErrEvidence
	}
	index, err := snap.Index()
	if err != nil {
		return Result{}, err
	}
	seen := map[string]bool{}
	findings := make([]Finding, 0, len(r.Findings))
	for _, f := range r.Findings {
		text, ok := index[f.Path][f.Line]
		if !ok || !safeText(f.Evidence) || text != f.Evidence || !safeText(f.Body) || strings.ContainsAny(f.Body, "\n\r") || len(f.Body) > 1024 || !safeText(f.Path) || strings.Contains(f.Path, "@") {
			return Result{}, ErrEvidence
		}
		switch f.Severity {
		case "critical", "high", "medium":
		default:
			return Result{}, ErrEvidence
		}
		f.Body = strings.ReplaceAll(f.Body, "@", "＠")
		key := f.Fingerprint()
		if !seen[key] {
			findings = append(findings, f)
			seen[key] = true
		}
	}
	r.Body = strings.ReplaceAll(r.Body, "@", "＠")
	r.Findings = findings
	return r, nil
}

// Valid enforces the only public write shape allowed by the gateway.
func (p Publication) Valid() bool {
	if p.Event != "APPROVE" && p.Event != "REQUEST_CHANGES" || p.Event == "APPROVE" && len(p.Findings) > 0 || len(p.Findings) > 10 || len(p.Body) > 60000 || !clean(p.Body) || strings.Contains(p.Body, "@") {
		return false
	}
	for _, f := range p.Findings {
		if !safePath(f.Path) || f.Line <= 0 || !safeText(f.Body) || strings.Contains(f.Body, "@") || strings.ContainsAny(f.Body, "\r\n") {
			return false
		}
	}
	return true
}
