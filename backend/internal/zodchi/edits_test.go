package zodchi

import (
	"errors"
	"testing"
)

// The ParseSources fixture mirrors the request envelope recorded in the
// zodchi case journal (cases/base/writer-edits-ordered.case): byte-counted
// brief, file and case blocks, LF-terminated.
const fixtureRequest = "P\n\nLevel: working\n\n%%brief 6\nWrite.\n" +
	"%%file z 14\nλ\r\n%%done\n|a\n\n%%file a 7\naaaa\nx\n\n" +
	"%%case cases/base/x.case 18\n%%file hidden 1\nh\n\n%%end\n"

func TestParseSourcesFixture(t *testing.T) {
	sources, err := ParseSources(fixtureRequest)
	if err != nil {
		t.Fatalf("ParseSources: %v", err)
	}
	want := map[string]string{
		"z": "λ\r\n%%done\n|a\n",
		"a": "aaaa\nx\n",
	}
	if len(sources) != len(want) {
		t.Fatalf("sources = %v, want %v", sources, want)
	}
	for path, text := range want {
		if sources[path] != text {
			t.Errorf("sources[%q] = %q, want %q", path, sources[path], text)
		}
	}
}

func TestParseSourcesCorrupt(t *testing.T) {
	cases := []struct {
		name    string
		request string
	}{
		{"no brief", "P\n\nLevel: working\n%%file a 1\nx\n\n%%end\n"},
		{"empty brief needs LF", "x\n\n%%brief 0\n%%end\n"},
		{"header arity", "x\n\n%%brief 2\nhi\n%%file a\nx\n\n%%end\n"},
		{"duplicate case-insensitive", "x\n\n%%brief 2\nhi\n%%file A.go 1\nx\n\n%%file a.go 1\ny\n\n%%end\n"},
		{"case before file", "x\n\n%%brief 2\nhi\n%%case cases/base/ok.case 2\nab\n\n%%end\n"},
		{"case id outside base", "x\n\n%%brief 2\nhi\n%%file a 1\nx\n\n%%case other/ok.case 2\nab\n\n%%end\n"},
		{"case id uppercase", "x\n\n%%brief 2\nhi\n%%file a 1\nx\n\n%%case cases/base/UP.case 2\nab\n\n%%end\n"},
		{"bad file path", "x\n\n%%brief 2\nhi\n%%file ../x 1\ny\n\n%%end\n"},
		{"body short", "x\n\n%%brief 5\nhi\n%%end\n"},
		{"body unterminated", "x\n\n%%brief 2\nhiX\n%%end\n"},
		{"negative size", "x\n\n%%brief 2\nhi\n%%file a -1\nx\n\n%%end\n"},
		{"leading zero brief size", "x\n\n%%brief 06\nhi\n%%end\n"},
		{"leading zero file size", "x\n\n%%brief 2\nhi\n%%file a 007\nxxxxxxx\n\n%%end\n"},
		{"no end", "x\n\n%%brief 2\nhi\n%%file a 1\nx\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseSources(tc.request); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("ParseSources err = %v, want ErrCorrupt", err)
			}
		})
	}
}

func TestWriterPath(t *testing.T) {
	valid := []string{"main.go", "src/main.go", "a/b_c-d.txt", "COM10.go"}
	invalid := []string{
		"", "../x", "a//b", "/x", "x/", ".hidden", "trailing.", "sp ace.go",
		"файл.go", "CON", "con.txt", "COM1", "com9.go", "lpt1", "aux", "NUL.zip",
	}
	for _, path := range valid {
		if !WriterPath(path) {
			t.Errorf("WriterPath(%q) = false, want true", path)
		}
	}
	for _, path := range invalid {
		if WriterPath(path) {
			t.Errorf("WriterPath(%q) = true, want false", path)
		}
	}
}

func TestApplyAdmitted(t *testing.T) {
	sources := map[string]string{"a": "aaaa\nx\n", "b": "bee\nsea\n"}
	answer := "%%edits\n" +
		"%%edit a\n%%find\n|x\n%%replace\n|y\n" +
		"%%edit b\n%%find\n|b\n%%replace\n" +
		"%%edit b\n%%find\n|sea\n%%replace\n|SEA\n" +
		"%%done"
	want := "+3 2\n%%file a 7\naaaa\ny\n\n%%file b 7\nee\nSEA\n\n"
	got, err := Apply(sources, answer)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if got != want {
		t.Fatalf("Apply payload:\n%q\nwant:\n%q", got, want)
	}
	if sources["a"] != "aaaa\nx\n" || sources["b"] != "bee\nsea\n" {
		t.Errorf("Apply mutated sources: %v", sources)
	}
}

func TestApplySequentialSameFile(t *testing.T) {
	sources := map[string]string{"a": "aaaa\nx\n"}
	answer := "%%edits\n%%edit a\n%%find\n|x\n%%replace\n|y\n" +
		"%%edit a\n%%find\n|y\n%%replace\n|y\n|z\n|\n%%done"
	want := "+2 1\n%%file a 10\naaaa\ny\nz\n\n\n"
	if got, err := Apply(sources, answer); err != nil || got != want {
		t.Fatalf("Apply = %q, %v; want %q", got, err, want)
	}
}

func TestApplyTrailingLFPreserved(t *testing.T) {
	sources := map[string]string{"a": "aaaa\nx\n"}
	// Replacement lines "|y" and "|" join to "y\n": the final bare "|" line
	// keeps the trailing LF.
	answer := "%%edits\n%%edit a\n%%find\n|x\n%%replace\n|y\n|\n%%done"
	want := "+1 1\n%%file a 8\naaaa\ny\n\n\n"
	if got, err := Apply(sources, answer); err != nil || got != want {
		t.Fatalf("Apply = %q, %v; want %q", got, err, want)
	}
}

func TestApplyUnicode(t *testing.T) {
	sources := map[string]string{"z": "λλ\n"}
	if _, err := Apply(sources, "%%edits\n%%edit z\n%%find\n|λ\n%%replace\n|μ\n%%done"); err == nil ||
		err.Error() != "find in z occurs 2 times" {
		t.Fatalf("overlap scan err = %v, want two overlapping λ starts", err)
	}
	got, err := Apply(sources, "%%edits\n%%edit z\n%%find\n|λλ\n%%replace\n|μμ\n%%done")
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	// μμ is 4 bytes, so the header reports 5, not 3.
	if want := "+1 1\n%%file z 5\nμμ\n\n"; got != want {
		t.Fatalf("Apply = %q, want %q", got, want)
	}
}

// Refusals ported one to one from cases/base/writer-edits-*.case.
func TestApplyRefusals(t *testing.T) {
	sources := func() map[string]string {
		return map[string]string{"a": "aaaa\nx\n"}
	}
	cases := []struct {
		name  string
		files map[string]string
		// answer starts after the leading "%%edits\n"
		program string
		want    string
	}{
		{"find occurs 3 times", sources(), "%%edit a\n%%find\n|aa\n%%replace\n|b\n%%done",
			"find in a occurs 3 times"},
		{"find occurs 0 times", sources(), "%%edit a\n%%find\n|z\n%%replace\n|b\n%%done",
			"find in a occurs 0 times"},
		{"path not sent", sources(), "%%edit hidden\n%%find\n|h\n%%replace\n|y\n%%done",
			"path not sent: hidden"},
		{"unsent control characters", sources(), "%%edit a\r\t\x00\x1b[31m\u202e.go\n%%find\n|x\n%%replace\n|y\n%%done",
			`path not sent: a\r\t\0\u{1b}[31m\u{202e}.go`},
		{"unsent punctuation", sources(), "%%edit файл\\'\".go\n%%find\n|x\n%%replace\n|y\n%%done",
			`path not sent: файл\\\'\".go`},
		{"unsent combining marks", sources(), "%%edit \u0301e\u0301.go\n%%find\n|x\n%%replace\n|y\n%%done",
			"path not sent: \\u{301}e\u0301.go"},
		{"empty find", sources(), "%%edit a\n%%find\n%%replace\n|new\n%%done",
			"empty find for existing file: a"},
		{"line without pipe prefix", sources(), "%%edit a\n%%find\nno prefix\n%%replace\n|y\n%%done",
			"invalid answer format"},
		{"no edits", sources(), "%%done", "no edits"},
		{"swap back changes nothing", sources(),
			"%%edit a\n%%find\n|x\n%%replace\n|y\n%%edit a\n%%find\n|y\n%%replace\n|x\n%%done",
			"no changes"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Apply(tc.files, "%%edits\n"+tc.program)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("Apply err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestApplyInvalidFormats(t *testing.T) {
	sources := map[string]string{"a": "aaaa\nx\n"}
	answers := []string{
		"",
		"%%edit a\n%%find\n|x\n%%replace\n|y\n%%done",
		"%%edits",
		"%%edits\n%%done\nextra",
		"%%edits\n%%edit a\n%%find\n|x\n%%replace\n|y",
		"%%edits\n%%edit a\n%%find\n|x\n%%replace\n|y\n%%end",
		"%%edits\n%%edit a\n%%find\n|x\n|%%replace\n|y\n%%done",
	}
	for _, answer := range answers {
		if _, err := Apply(sources, answer); !errors.Is(err, ErrInvalidAnswer) {
			t.Errorf("Apply(%q) err = %v, want ErrInvalidAnswer", answer, err)
		}
	}
}

func TestApplyTrailingNewlineAllowed(t *testing.T) {
	sources := map[string]string{"a": "aaaa\nx\n"}
	got, err := Apply(sources, "%%edits\n%%edit a\n%%find\n|x\n%%replace\n|y\n%%done\n")
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if want := "+1 1\n%%file a 7\naaaa\ny\n\n"; got != want {
		t.Fatalf("Apply = %q, want %q", got, want)
	}
}
