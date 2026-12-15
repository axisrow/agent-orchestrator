package conpty

import (
	"bytes"
	"strings"
	"sync"
)

// MaxOutputLines is the rolling line-buffer cap, matching MAX_OUTPUT_LINES in pty-host.ts.
const MaxOutputLines = 1000

// MaxOutputBytes bounds the ring's retained bytes, including the unterminated
// fragment. A line cap alone never triggers on full-screen TUIs: they repaint
// with carriage returns and cursor-control sequences instead of newlines, so
// output accumulates in the partial line forever (issue #455: ~568 MiB of
// loopback traffic per 30 bytes in, on one long-running terminal — every
// status probe and attach was handed the whole fragment). 1 MiB keeps replay
// a bounded, once-per-attach cost.
const MaxOutputBytes = 1 << 20

// Ring is a bounded rolling buffer of terminal output lines, ANSI codes preserved.
// It mirrors the appendOutput state machine from pty-host.ts.
// Concurrent Append and Snapshot/Tail calls are safe.
type Ring struct {
	mu sync.Mutex
	// lines each hold one completed line including its "\n" (or bare text on
	// FlushPartial); partial holds the not-yet-newline-terminated fragment.
	// bytes counts every retained byte across both.
	lines   []string
	partial []byte
	bytes   int
}

// NewRing returns an empty Ring.
func NewRing() *Ring {
	return &Ring{}
}

// Append stores one PTY chunk. Only the chunk itself is scanned for newlines:
// the unterminated fragment grows by extending partial (amortized O(chunk)),
// never by re-concatenating and re-splitting the whole prefix — a no-LF flood
// used to cost a full prefix copy per chunk, quadratic over the stream
// (issue #455). When the retained total passes MaxOutputBytes the oldest
// completed lines are dropped, then the fragment's head — oldest bytes leave
// first, as scrollback always has.
func (r *Ring) Append(raw []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()

	rest := raw
	for {
		i := bytes.IndexByte(rest, '\n')
		if i < 0 {
			break
		}
		r.partial = append(r.partial, rest[:i+1]...)
		r.lines = append(r.lines, string(r.partial))
		// The fragment's bytes were already counted; only the fresh tail is new.
		r.bytes += i + 1
		r.partial = r.partial[:0]
		rest = rest[i+1:]
	}
	if len(rest) > 0 {
		r.partial = append(r.partial, rest...)
		r.bytes += len(rest)
	}
	r.trimLocked()
}

// trimLocked drops the oldest retained bytes until both caps hold: no more
// than MaxOutputLines completed lines and no more than MaxOutputBytes total,
// whole lines first, then the fragment's head. Cutting to half the byte cap
// (not the cap) bounds the trim's copy cost to O(1) per retained byte.
func (r *Ring) trimLocked() {
	if len(r.lines) > MaxOutputLines {
		drop := len(r.lines) - MaxOutputLines
		freed := 0
		for i := 0; i < drop; i++ {
			freed += len(r.lines[i])
		}
		r.lines = r.lines[drop:]
		r.bytes -= freed
	}
	if r.bytes <= MaxOutputBytes {
		return
	}
	drop := 0
	freed := 0
	for drop < len(r.lines) && r.bytes-freed > MaxOutputBytes/2 {
		freed += len(r.lines[drop])
		drop++
	}
	r.lines = r.lines[drop:]
	r.bytes -= freed
	if excess := r.bytes - MaxOutputBytes/2; excess > 0 && len(r.partial) > 0 {
		if excess >= len(r.partial) {
			r.bytes -= len(r.partial)
			r.partial = r.partial[:0]
		} else {
			copy(r.partial, r.partial[excess:])
			r.bytes -= excess
			r.partial = r.partial[:len(r.partial)-excess]
		}
	}
}

// FlushPartial pushes any in-progress partial line as a final entry.
// Called on PTY exit to mirror the pty-host.ts onExit handler.
func (r *Ring) FlushPartial() {
	r.mu.Lock()
	defer r.mu.Unlock()

	if len(r.partial) == 0 {
		return
	}
	// bytes unchanged: the fragment's bytes move from partial into lines.
	r.lines = append(r.lines, string(r.partial))
	r.partial = r.partial[:0]
}

// Snapshot returns all stored lines concatenated as raw bytes for scrollback replay.
// The in-progress partialLine is NOT included (matches TS outputBuffer.join("")).
func (r *Ring) Snapshot() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()

	return []byte(strings.Join(r.lines, ""))
}

// Replay returns the complete terminal byte stream retained for a newly
// attached viewer, including the current non-newline-terminated fragment.
// Full-screen TUIs commonly repaint with cursor-control sequences and carriage
// returns instead of newlines, so excluding partialLine can otherwise replay an
// empty screen even though the process has already drawn its UI.
func (r *Ring) Replay() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()

	out := make([]byte, 0, r.bytes)
	for _, line := range r.lines {
		out = append(out, line...)
	}
	return append(out, r.partial...)
}

// Tail returns the last n stored lines joined as a string.
// Mirrors the MSG_GET_OUTPUT_REQ handler: start = max(0, len-lines).
// n <= 0 returns "".
func (r *Ring) Tail(n int) string {
	r.mu.Lock()
	defer r.mu.Unlock()

	if n <= 0 {
		return ""
	}
	start := len(r.lines) - n
	if start < 0 {
		start = 0
	}
	return strings.Join(r.lines[start:], "")
}
