package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestReadLinePageCompatibility(t *testing.T) {
	r := New()
	env := Env{Workspace: t.TempDir(), ReadOnly: true}
	path := filepath.Join(env.Workspace, "text")
	for _, test := range []struct {
		name, raw     string
		offset, limit int
	}{
		{name: "empty"},
		{name: "empty with distant offset", offset: math.MaxInt, limit: 2},
		{name: "only newline", raw: "\n"},
		{name: "first empty line", raw: "\n", offset: 1, limit: 1},
		{name: "trailing newline", raw: "one\n"},
		{name: "trailing empty line", raw: "one\r\n", offset: 2, limit: 1},
		{name: "only BOM", raw: "\ufeff"},
		{name: "strip BOM just once", raw: "\ufeff\ufeffexpected"},
		{name: "CRLF and lone CR", raw: "one\r\ntwo\rthree\r\n"},
		{name: "mixed range", raw: "\ufeffa\r\nb\nc\r\nd\ufffd\n", offset: 2, limit: 2},
		{name: "clamp line limit", raw: strings.Repeat("a\n", readLineLimit+1), limit: math.MaxInt},
	} {
		t.Run(test.name, func(t *testing.T) {
			writeFileFixture(t, path, test.raw)
			args := struct {
				Path   string `json:"path"`
				Offset int    `json:"offset,omitempty"`
				Limit  int    `json:"limit,omitempty"`
			}{"text", test.offset, test.limit}
			raw, _ := json.Marshal(args)
			page := executeReadPage(t, r, env, string(raw))
			lines := strings.Split(normalizeReadFixture(test.raw), "\n")
			offset, limit := max(test.offset, 1), test.limit
			if limit == 0 || limit > readLineLimit {
				limit = readLineLimit
			}
			start := min(offset-1, len(lines))
			end := min(start+limit, len(lines))
			next := 0
			if end < len(lines) {
				next = end + 1
			}
			content := strings.Join(lines[start:end], "\n")
			if page.Path != path || page.SHA256 != fileFixtureHash(test.raw) || page.TotalLines != len(lines) ||
				page.Offset != offset || page.Content != content || page.NextOffset != next ||
				page.PageOnly || page.NextOffsetBytes != nil || page.EOF != nil {
				t.Fatalf("line page has content length %d, offset %d, next %d, lines %d and SHA %q, want %d, %d, %d, %d and %q",
					len(page.Content), page.Offset, page.NextOffset, page.TotalLines, page.SHA256,
					len(content), offset, next, len(lines), fileFixtureHash(test.raw))
			}
		})
	}
}

func TestReadFastPageStopsAndSeeks(t *testing.T) {
	raw := strings.Repeat("abc\n", readBufferSize)
	lineReader := &countedReadSource{Reader: strings.NewReader(raw)}
	page, err := scanFilePage(t.Context(), lineReader, int64(len(raw)), "text",
		readArgs{offset: 4, limit: 1, pageOnly: true}, readPageLimit)
	if err != nil {
		t.Fatal(err)
	}
	checkFastReadPage(t, page, "abc\n", 16, false)
	if lineReader.bytesRead > readBufferSize || lineReader.bytesRead == 0 || len(lineReader.seeks) != 0 {
		t.Fatalf("line page read %d of %d bytes, seeks %v", lineReader.bytesRead, len(raw), lineReader.seeks)
	}

	raw = "\xff" + raw[1:] // A byte cursor can bypass an invalid prefix.
	byteReader := &countedReadSource{Reader: strings.NewReader(raw)}
	cursor := int64(len(raw) / 2)
	args := readArgs{offset: 1, limit: 1, pageOnly: true, offsetBytes: &cursor}
	page, err = scanFilePage(t.Context(), byteReader, int64(len(raw)), "text", args, readPageLimit)
	if err != nil {
		t.Fatal(err)
	}
	checkFastReadPage(t, page, "abc\n", cursor+4, false)
	if byteReader.bytesRead > readBufferSize || byteReader.bytesRead == 0 ||
		!slices.Equal(byteReader.seeks, []int64{cursor}) || len(byteReader.probes) != 0 {
		t.Fatalf("byte page read %d bytes, seeks %v, ReadAt probes %v", byteReader.bytesRead, byteReader.seeks, byteReader.probes)
	}

	cursor = int64(len(raw))
	byteReader = &countedReadSource{Reader: strings.NewReader(raw)}
	page, err = scanFilePage(t.Context(), byteReader, int64(len(raw)), "text", args, readPageLimit)
	if err != nil {
		t.Fatal(err)
	}
	checkFastReadPage(t, page, "", cursor, true)
	if byteReader.bytesRead != 0 || !slices.Equal(byteReader.seeks, []int64{cursor}) ||
		!slices.Equal(byteReader.probes, []int64{cursor - 1}) {
		t.Fatalf("EOF page read %d bytes, seeks %v, ReadAt probes %v", byteReader.bytesRead, byteReader.seeks, byteReader.probes)
	}
}

func TestReadByteCursorUsesStreamEnd(t *testing.T) {
	const raw = "1048576\n"
	const smallBudget = 81
	for _, test := range []struct {
		name   string
		reader readSource
	}{
		{"positive offsets", strings.NewReader(raw)},
		{"zero offset only", &zeroOffsetReadSource{strings.NewReader(raw)}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var cursor int64
			args := readArgs{offset: 1, limit: readLineLimit, pageOnly: true, offsetBytes: &cursor}
			read := func(budget int) readPage {
				t.Helper()
				page, err := scanFilePage(t.Context(), test.reader, 0, "/x", args, budget)
				if err != nil {
					t.Fatalf("read at %d: %v", cursor, err)
				}
				if size := readPageSize(page); size > budget {
					t.Fatalf("read JSON length = %d, budget = %d", size, budget)
				}
				return page
			}

			checkFastReadPage(t, read(readPageLimit), raw, 8, true)
			first := read(smallBudget)
			checkFastReadPage(t, first, "1048", 4, false)
			cursor = *first.NextOffsetBytes
			second := read(smallBudget)
			checkFastReadPage(t, second, "576\n", 8, true)
			if first.Content+second.Content != raw {
				t.Fatal("byte pages did not reconstruct the file")
			}

			cursor = 1
			checkFastReadPage(t, read(readPageLimit), "048576\n", 8, true)
			cursor = 8
			checkFastReadPage(t, read(smallBudget), "", 8, true)
			cursor = 9
			if _, err := scanFilePage(t.Context(), test.reader, 0, "/x", args, smallBudget); err == nil || err.Error() != "offset_bytes exceeds file size" {
				t.Fatalf("read beyond stream end = %v", err)
			}
		})
	}
}

func TestReadByteCursorRescanBoundaries(t *testing.T) {
	reader := &zeroOffsetReadSource{strings.NewReader("\ufeffa\r\nb")}
	var cursor int64
	args := readArgs{offset: 1, limit: readLineLimit, pageOnly: true, offsetBytes: &cursor}
	for _, test := range []struct {
		cursor int64
		want   string
	}{
		{1, "offset_bytes points inside a UTF-8 character or BOM"},
		{5, "offset_bytes points inside CRLF"},
	} {
		cursor = test.cursor
		if _, err := scanFilePage(t.Context(), reader, 0, "/x", args, readPageLimit); err == nil || err.Error() != test.want {
			t.Fatalf("read at %d = %v, want %q", cursor, err, test.want)
		}
	}

	cursor = 4
	page, err := scanFilePage(t.Context(), reader, 0, "/x", args, readPageLimit)
	if err != nil {
		t.Fatal(err)
	}
	checkFastReadPage(t, page, "\nb", 7, true)
}

func TestReadByteCursorRescanLimit(t *testing.T) {
	reader := &countedReadSource{Reader: strings.NewReader(strings.Repeat("x", fileSizeLimit+1))}
	cursor := int64(math.MaxInt64)
	args := readArgs{offset: 1, limit: readLineLimit, pageOnly: true, offsetBytes: &cursor}
	if _, err := scanFilePage(t.Context(), reader, 0, "/x", args, readPageLimit); !errors.Is(err, errReadGrew) {
		t.Fatalf("read after exceeding the rescan limit = %v, want %v", err, errReadGrew)
	}
	if reader.bytesRead != fileSizeLimit+1 || !slices.Equal(reader.seeks, []int64{cursor, 0}) {
		t.Fatalf("rescan read %d bytes, seeks %v", reader.bytesRead, reader.seeks)
	}
}

func TestReadSizeBoundary(t *testing.T) {
	var versions FileVersions
	r := NewWithFileVersions(&versions)
	env := Env{Workspace: t.TempDir(), SessionID: "full"}
	path := filepath.Join(env.Workspace, "text")
	const firstLine = "first\r\n"
	exact := firstLine + strings.Repeat("a", fileSizeLimit-len(firstLine))
	writeFileFixture(t, path, exact)
	page := executeReadPage(t, r, env, `{"path":"text","limit":1}`)
	if page.PageOnly || page.SHA256 != fileFixtureHash(exact) || page.TotalLines != 2 ||
		page.Content != "first" || page.NextOffset != 2 {
		t.Fatalf("full page at the size limit = %+v", page)
	}
	checkReadProof(t, &versions, env, path, page.SHA256)

	writeFileFixture(t, path, exact+"!")
	env.SessionID = "fast"
	for _, args := range []string{
		`{"path":"text","limit":1}`,
		`{"path":"text","offset":1,"limit":1}`,
		`{"path":"text","page_only":true,"limit":1}`,
	} {
		page := executeReadPage(t, r, env, args)
		checkFastReadPage(t, page, "first\n", int64(len(firstLine)), false)
	}
	for _, args := range []string{
		`{"path":"text","offset":2}`,
		`{"path":"text","offset":2,"page_only":true}`,
	} {
		callFileTool(t, r, env, "read", args, "offset_bytes: 0")
	}
	page = executeReadPage(t, r, env, fmt.Sprintf(`{"path":"text","offset_bytes":%d}`, fileSizeLimit-2))
	checkFastReadPage(t, page, "aa!", fileSizeLimit+1, true)
	checkReadProof(t, &versions, env, path, "")
}

func TestReadGrowthDropsFullProof(t *testing.T) {
	var versions FileVersions
	r := NewWithFileVersions(&versions)
	env := Env{Workspace: t.TempDir(), SessionID: "growing"}
	path := filepath.Join(env.Workspace, "text")
	const firstLine = "first\r\n"
	initial := firstLine + strings.Repeat("a", fileSizeLimit-len(firstLine))
	for _, test := range []struct {
		name, args string
		wantErr    error
	}{
		{"default offset", `{"path":"text","limit":1}`, nil},
		{"line offset above one", `{"path":"text","offset":2}`, errReadByBytes},
	} {
		t.Run(test.name, func(t *testing.T) {
			writeFileFixture(t, path, initial)
			var grew bool
			ctx := fileCheckContext{Context: t.Context(), check: func() {
				if grew {
					return
				}
				f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				_, err = f.WriteString("!")
				if err := errors.Join(err, f.Close()); err != nil {
					t.Fatal(err)
				}
				grew = true
			}}
			value, err := r.tools["read"].Handler(ctx, env, json.RawMessage(test.args))
			if !grew || !errors.Is(err, test.wantErr) {
				t.Fatalf("grew = %t, read error = %v, want %v", grew, err, test.wantErr)
			}
			if err == nil {
				checkFastReadPage(t, value.(readPage), "first\n", int64(len(firstLine)), false)
			} else if !strings.Contains(err.Error(), "offset_bytes: 0") {
				t.Fatalf("missing byte continuation hint: %v", err)
			}
			checkReadProof(t, &versions, env, path, "")
			if len(versions.inFlight) != 0 {
				t.Fatal("growth left a full-read ticket")
			}
		})
	}

	// A rune can straddle the growth boundary. The full scan must switch to
	// the already collected page without probing any more of the new tail.
	straddled := initial[:len(initial)-1] + "🙂" + strings.Repeat("b", readBufferSize)
	reader := &countedReadSource{Reader: strings.NewReader(straddled)}
	page, err := scanFilePage(t.Context(), reader, fileSizeLimit, path, readArgs{offset: 1, limit: 1}, readPageLimit)
	if err != nil {
		t.Fatal(err)
	}
	checkFastReadPage(t, page, "first\n", int64(len(firstLine)), false)
	if reader.bytesRead != fileSizeLimit+1 || len(reader.seeks) != 0 {
		t.Fatalf("growing file read %d bytes, seeks %v", reader.bytesRead, reader.seeks)
	}
}

func TestReadBytePagesAreLosslessWithinJSONBudget(t *testing.T) {
	r := New()
	env := Env{Workspace: t.TempDir()}
	path := filepath.Join(env.Workspace, "text")
	raw := "\ufeff" + strings.Repeat("中文한국語🙂\"\\<>&\x00\u2028\u2029", 2500) + "\r\n\nlast\r\n\ufeff\r"
	writeFileFixture(t, path, raw)
	for _, maxOutput := range []int{64000, 2048} {
		t.Run(fmt.Sprint(maxOutput), func(t *testing.T) {
			r.MaxOutput = maxOutput
			got := readBytePages(t, r, env, 0, int64(len(raw)))
			if want := normalizeReadFixture(raw); got != want {
				t.Fatalf("joined pages differ from normalized text, got %d bytes, want %d", len(got), len(want))
			}
		})
	}

	// Budget the default page including its proof. Its byte continuation
	// starts at the first character the default page could not return.
	r.MaxOutput = 360
	page := executeReadPage(t, r, env, `{"path":"text"}`)
	if page.PageOnly || page.SHA256 != fileFixtureHash(raw) || page.NextOffset != 0 ||
		page.NextOffsetBytes == nil || *page.NextOffsetBytes <= 3 || page.Content == "" {
		t.Fatalf("default page did not return an in-line continuation: %+v", page)
	}
	if got := page.Content + readBytePages(t, r, env, *page.NextOffsetBytes, int64(len(raw))); got != normalizeReadFixture(raw) {
		t.Fatal("default page and byte continuations did not reconstruct the file")
	}
}

func TestReadBudgetReturnsLineContinuationAtBoundary(t *testing.T) {
	r := New()
	env := Env{Workspace: t.TempDir()}
	path := filepath.Join(env.Workspace, "text")
	raw := "first\r\n" + strings.Repeat("🙂", 100)
	writeFileFixture(t, path, raw)
	want := readPage{Path: path, Content: "first", SHA256: fileFixtureHash(raw), TotalLines: 2, Offset: 1, NextOffset: 2}
	encoded, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	r.MaxOutput = len(encoded)
	if page := executeReadPage(t, r, env, `{"path":"text"}`); page != want {
		t.Fatalf("line continuation = %+v, want %+v", page, want)
	}
}

func TestReadBudgetCanAdvancePastEmptyLine(t *testing.T) {
	r := New()
	env := Env{Workspace: t.TempDir()}
	path := filepath.Join(env.Workspace, "text")
	raw := "\nsecond\n" + strings.Repeat("x", 32)
	writeFileFixture(t, path, raw)
	want := readPage{Path: path, SHA256: fileFixtureHash(raw), TotalLines: 3, Offset: 1, NextOffset: 2}
	// The second line fits on its own page. The leading newline makes the two lines together too large.
	r.MaxOutput = readPageSize(want) + len("second")
	first := executeReadPage(t, r, env, `{"path":"text"}`)
	if first != want {
		t.Fatalf("empty line page = %+v, want %+v", first, want)
	}

	second := executeReadPage(t, r, env, fmt.Sprintf(`{"path":"text","offset":%d,"limit":1}`, first.NextOffset))
	if second.Content != "second" || second.Offset != 2 || second.NextOffset != 3 {
		t.Fatalf("line continuation = %+v, want second line and next offset 3", second)
	}
}

func TestReadBudgetCannotStall(t *testing.T) {
	r := New()
	env := Env{Workspace: t.TempDir()}
	path := filepath.Join(env.Workspace, "text")
	const args = `{"path":"text","offset_bytes":0}`
	cursor, eof := int64(0), false
	empty := readPage{Path: path, PageOnly: true, NextOffsetBytes: &cursor, EOF: &eof}
	for _, raw := range []string{"🙂tail", "\r\nnext", "\x00tail"} {
		writeFileFixture(t, path, raw)
		r.MaxOutput = readPageSize(empty) + 1
		callFileTool(t, r, env, "read", args, "page budget")
	}

	// An EOF page has one more byte of content space than a nonterminal page.
	writeFileFixture(t, path, "a")
	cursor, eof = 1, true
	empty.Content = "a"
	r.MaxOutput = readPageSize(empty)
	checkFastReadPage(t, executeReadPage(t, r, env, args), "a", 1, true)

	// The last rune can take two raw bytes while using the terminal budget.
	writeFileFixture(t, path, "a\r\n")
	cursor, empty.Content = 3, "a\n"
	r.MaxOutput = readPageSize(empty)
	checkFastReadPage(t, executeReadPage(t, r, env, args), "a\n", 3, true)

	// Prefetching can see the invalid bytes after an exactly full page, but
	// it should not validate bytes the page cannot consume.
	cursor, eof = 9, false
	empty.Content = "123456789"
	r.MaxOutput = readPageSize(empty)
	writeFileFixture(t, path, "123456789\xfftail")
	checkFastReadPage(t, executeReadPage(t, r, env, args), "123456789", 9, false)

	reader := &countedReadSource{Reader: strings.NewReader("a")}
	_, err := scanFilePage(t.Context(), reader, 1, strings.Repeat("\\", readPageLimit),
		readArgs{offset: 1, limit: 1, pageOnly: true}, readPageLimit)
	if !errors.Is(err, errReadBudget) {
		t.Fatalf("path with oversized JSON metadata: %v", err)
	}
}

func TestReadBytePageSkipsMalformedRuneOutsideBudget(t *testing.T) {
	const raw = "A\xf0\x9f\x99\x41"
	const budget = 79
	reader := &countedReadSource{Reader: strings.NewReader(raw)}
	var cursor int64
	args := readArgs{offset: 1, limit: readLineLimit, pageOnly: true, offsetBytes: &cursor}
	page, err := scanFilePage(t.Context(), reader, int64(len(raw)), "/x", args, budget)
	if err != nil {
		t.Fatal(err)
	}
	checkFastReadPage(t, page, "A", 1, false)
	if size := readPageSize(page); size != 78 {
		t.Fatalf("read JSON length = %d, want 78", size)
	}

	cursor = *page.NextOffsetBytes
	if _, err := scanFilePage(t.Context(), reader, int64(len(raw)), "/x", args, budget); !errors.Is(err, errReadUTF8) {
		t.Fatalf("read at malformed rune = %v, want %v", err, errReadUTF8)
	}
}

func TestReadRejectsNonPositiveOutputBudget(t *testing.T) {
	var versions FileVersions
	r := NewWithFileVersions(&versions)
	env := Env{Workspace: t.TempDir(), SessionID: "empty-budget"}
	path := filepath.Join(env.Workspace, "text")
	writeFileFixture(t, path, "text")
	for _, budget := range []int{0, -1} {
		t.Run(fmt.Sprint(budget), func(t *testing.T) {
			r.MaxOutput = budget
			for _, args := range []string{
				`{"path":"text"}`,
				`{"path":"text","offset_bytes":0}`,
				`{"path":"missing"}`,
				`{"path":"missing","offset_bytes":0}`,
			} {
				if _, err := r.Execute(t.Context(), env, "read", json.RawMessage(args)); !errors.Is(err, errReadBudget) {
					t.Fatalf("read %s = %v, want %v", args, err, errReadBudget)
				}
			}
			checkReadProof(t, &versions, env, path, "")
			if len(versions.inFlight) != 0 {
				t.Fatal("rejected budget left a full-read ticket")
			}
		})
	}
}

func TestReadRejectsInvalidArgumentsBeforeOpen(t *testing.T) {
	r := New()
	env := Env{Workspace: t.TempDir()}
	for _, test := range []struct{ args, want string }{
		{`{}`, "path is required"},
		{`{"path":""}`, "path is required"},
		{`{"path":"   "}`, "path is required"},
		{`null`, "JSON object"},
		{`{"path":null}`, "cannot be null"},
		{`{"path":42}`, "path"},
		{`{"path":"missing","Offset":1}`, "unknown argument"},
		{`{"path":"missing","extra":true}`, "unknown argument"},
		{`{"path":"missing","offset":null}`, "cannot be null"},
		{`{"path":"missing","limit":null}`, "cannot be null"},
		{`{"path":"missing","offset_bytes":null}`, "cannot be null"},
		{`{"path":"missing","page_only":null}`, "cannot be null"},
		{`{"path":"missing","offset":null,"offset":1}`, "cannot be null"},
		{`{"path":"missing","offset":1,"offset":2}`, "duplicate argument"},
		{`{"path":"missing","offset":0}`, "offset must be at least 1"},
		{`{"path":"missing","limit":-1}`, "limit must be at least 1"},
		{`{"path":"missing","offset_bytes":-1}`, "nonnegative"},
		{`{"path":"missing","limit":1.0}`, "cannot unmarshal"},
		{`{"path":"missing","offset":1e0}`, "cannot unmarshal"},
		{`{"path":"missing","offset_bytes":0.0}`, "cannot unmarshal"},
		{`{"path":"missing","offset":"1"}`, "cannot unmarshal"},
		{`{"path":"missing","page_only":1}`, "cannot unmarshal"},
		{`{"path":"missing","offset":9223372036854775808}`, "cannot unmarshal"},
		{`{"path":"missing","limit":9223372036854775808}`, "cannot unmarshal"},
		{`{"path":"missing","offset_bytes":9223372036854775808}`, "cannot unmarshal"},
		{`{"path":"missing","offset":1,"offset_bytes":0}`, "mutually exclusive"},
		{`{"path":"missing","offset_bytes":0,"page_only":false}`, "requires page_only"},
	} {
		t.Run(test.args, func(t *testing.T) {
			_, err := r.Execute(t.Context(), env, "read", json.RawMessage(test.args))
			if err == nil || errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("read = %v, want validation error %q", err, test.want)
			}
			_, err = r.tools["read"].Handler(t.Context(), env, json.RawMessage(test.args))
			if err == nil || errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("handler = %v, want validation error %q", err, test.want)
			}
		})
	}
}

func TestReadByteCursorBoundaries(t *testing.T) {
	r := New()
	env := Env{Workspace: t.TempDir()}
	// BOM at 0–2, A at 3, CRLF at 4–5, emoji at 6–9, LF at 10.
	const raw = "\ufeffA\r\n🙂\n"
	writeFileFixture(t, filepath.Join(env.Workspace, "text"), raw)
	for _, test := range []struct {
		cursor int
		want   string
	}{
		{1, "BOM"}, {2, "BOM"}, {5, "CRLF"}, {7, "UTF-8"}, {8, "UTF-8"}, {9, "UTF-8"}, {12, "exceeds file size"},
	} {
		args := fmt.Sprintf(`{"path":"text","offset_bytes":%d}`, test.cursor)
		callFileTool(t, r, env, "read", args, test.want)
	}
	for _, test := range []struct {
		raw    string
		cursor int
		want   string
	}{
		{raw, 0, "A\n🙂\n"},
		{raw, 3, "A\n🙂\n"},
		{raw, 4, "\n🙂\n"},
		{raw, 6, "🙂\n"},
		{raw, 10, "\n"},
		{raw, 11, ""},
		{"a\rb", 2, "b"},
	} {
		writeFileFixture(t, filepath.Join(env.Workspace, "text"), test.raw)
		args := fmt.Sprintf(`{"path":"text","offset_bytes":%d,"page_only":true}`, test.cursor)
		checkFastReadPage(t, executeReadPage(t, r, env, args), test.want, int64(len(test.raw)), true)
	}

	writeFileFixture(t, filepath.Join(env.Workspace, "text"), "")
	checkFastReadPage(t, executeReadPage(t, r, env, `{"path":"text","offset_bytes":0}`), "", 0, true)
	callFileTool(t, r, env, "read", `{"path":"text","offset_bytes":1}`, "offset_bytes exceeds file size")
}

func TestReadNormalizesAcrossBufferBoundary(t *testing.T) {
	// Split a four-byte rune and CRLF between chunks on separate passes.
	for _, unit := range []string{"🙂", "\r\n"} {
		raw := strings.Repeat("x", readBufferSize-1) + unit + "tail\r"
		reader := &countedReadSource{Reader: strings.NewReader(raw)}
		page, err := scanFilePage(t.Context(), reader, int64(len(raw)), "text",
			readArgs{offset: 1, limit: readLineLimit}, readPageLimit)
		if err != nil || page.SHA256 != fileFixtureHash(raw) || page.TotalLines != strings.Count(raw, "\n")+1 {
			t.Fatalf("full read at split %q: %+v, %v", unit, page, err)
		}
		cursor := int64(readBufferSize - 1)
		page, err = scanFilePage(t.Context(), reader, int64(len(raw)), "text",
			readArgs{offset: 1, limit: readLineLimit, pageOnly: true, offsetBytes: &cursor}, readPageLimit)
		if err != nil {
			t.Fatal(err)
		}
		checkFastReadPage(t, page, normalizeReadFixture(unit+"tail\r"), int64(len(raw)), true)
	}
}

func TestReadFastAndFailedPagesDoNotPublishProof(t *testing.T) {
	var versions FileVersions
	r := NewWithFileVersions(&versions)
	env := Env{Workspace: t.TempDir(), SessionID: "one"}
	path := filepath.Join(env.Workspace, "text")
	const fullArgs = `{"path":"text","limit":1}`
	const writeArgs = `{"path":"text","content":"changed"}`

	invalidTail := "visible\r\n" + strings.Repeat("x", readBufferSize) + "\xf0\x9f"
	writeFileFixture(t, path, invalidTail)
	callFileTool(t, r, env, "read", fullArgs, "not UTF-8 text")
	page := executeReadPage(t, r, env, `{"path":"text","page_only":true,"limit":1}`)
	checkFastReadPage(t, page, "visible\n", int64(len("visible\r\n")), false)
	callFileTool(t, r, env, "read", fmt.Sprintf(`{"path":"text","offset_bytes":%d}`, len(invalidTail)-2), "not UTF-8 text")
	checkReadProof(t, &versions, env, path, "")
	callFileTool(t, r, env, "write", writeArgs, "already exists")

	writeFileFixture(t, path, "visible\n"+strings.Repeat("z", 3*readBufferSize))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	chunks := 0
	interrupted := fileCheckContext{Context: ctx, check: func() {
		chunks++
		if chunks == 2 {
			cancel()
		}
	}}
	if _, err := r.tools["read"].Handler(interrupted, env, json.RawMessage(fullArgs)); !errors.Is(err, context.Canceled) {
		t.Fatalf("mid-read cancel = %v after %d checks", err, chunks)
	}
	checkReadProof(t, &versions, env, path, "")
	callFileTool(t, r, env, "write", writeArgs, "already exists")
	if len(versions.inFlight) != 0 {
		t.Fatal("failed read left a full-read ticket")
	}

	writeFileFixture(t, path, "before")
	page = executeReadPage(t, r, env, fullArgs)
	checkReadProof(t, &versions, env, path, fileFixtureHash("before"))
	writeFileFixture(t, path, "after\r\nlast")
	for _, session := range []string{"one", "two"} {
		env.SessionID = session
		page = executeReadPage(t, r, env, `{"path":"text","page_only":true,"limit":1}`)
		checkFastReadPage(t, page, "after\n", 7, false)
		page = executeReadPage(t, r, env, `{"path":"text","offset_bytes":7,"limit":1}`)
		checkFastReadPage(t, page, "last", 11, true)
		if session == "one" {
			checkReadProof(t, &versions, env, path, fileFixtureHash("before"))
			callFileTool(t, r, env, "write", writeArgs, "changed since read")
		} else {
			checkReadProof(t, &versions, env, path, "")
			callFileTool(t, r, env, "write", writeArgs, "already exists")
		}
	}
}

type countedReadSource struct {
	*strings.Reader
	bytesRead     int
	seeks, probes []int64
}

func (r *countedReadSource) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.bytesRead += n
	return n, err
}

func (r *countedReadSource) Seek(offset int64, whence int) (int64, error) {
	if whence != io.SeekStart {
		return 0, fmt.Errorf("expected SeekStart, got %d", whence)
	}
	r.seeks = append(r.seeks, offset)
	return r.Reader.Seek(offset, whence)
}

func (r *countedReadSource) ReadAt(p []byte, offset int64) (int, error) {
	r.probes = append(r.probes, offset)
	return r.Reader.ReadAt(p, offset)
}

// zeroOffsetReadSource models sysctl reads when stat reports zero size.
type zeroOffsetReadSource struct{ *strings.Reader }

func (r *zeroOffsetReadSource) Read(p []byte) (int, error) {
	if int64(r.Len()) != r.Size() {
		return 0, io.EOF
	}
	return r.Reader.Read(p)
}

func (r *zeroOffsetReadSource) ReadAt(p []byte, offset int64) (int, error) {
	if offset > 0 {
		return 0, io.EOF
	}
	return r.Reader.ReadAt(p, offset)
}

func executeReadPage(t *testing.T, r *Registry, env Env, args string) readPage {
	t.Helper()
	result, err := r.Execute(t.Context(), env, "read", json.RawMessage(args))
	if err != nil || result.Failed {
		t.Fatalf("read %s = %v, failed=%t", args, err, result.Failed)
	}
	budget := min(r.MaxOutput, readPageLimit)
	if len(result.Text) > budget {
		t.Fatalf("read JSON length = %d, budget = %d", len(result.Text), budget)
	}
	var page readPage
	if err := json.Unmarshal([]byte(result.Text), &page); err != nil || page.Path == "" {
		t.Fatalf("read response is not a page: %s, %v", result.Text, err)
	}
	if page.PageOnly && (strings.Contains(result.Text, `"sha256":`) || strings.Contains(result.Text, `"total_lines":`)) {
		t.Fatal("fast page serialized full-read metadata")
	}
	return page
}

func checkFastReadPage(t *testing.T, page readPage, content string, next int64, eof bool) {
	t.Helper()
	if !page.PageOnly || page.SHA256 != "" || page.TotalLines != 0 || page.Content != content ||
		page.NextOffsetBytes == nil || *page.NextOffsetBytes != next || page.EOF == nil || *page.EOF != eof {
		t.Fatalf("fast page = %+v, want %q, next %d, eof %t", page, content, next, eof)
	}
}

func readBytePages(t *testing.T, r *Registry, env Env, start, size int64) string {
	t.Helper()
	var joined strings.Builder
	for {
		page := executeReadPage(t, r, env, fmt.Sprintf(`{"path":"text","offset_bytes":%d,"limit":1}`, start))
		if !page.PageOnly || page.NextOffsetBytes == nil || page.EOF == nil {
			t.Fatalf("missing byte-page metadata at %d", start)
		}
		joined.WriteString(page.Content)
		next := *page.NextOffsetBytes
		if *page.EOF {
			if next != size {
				t.Fatalf("EOF offset = %d, file size = %d", next, size)
			}
			return joined.String()
		}
		if next <= start || next > size {
			t.Fatalf("next byte offset %d after %d, file size %d", next, start, size)
		}
		start = next
	}
}

func normalizeReadFixture(raw string) string {
	return strings.ReplaceAll(strings.TrimPrefix(raw, "\ufeff"), "\r\n", "\n")
}

func checkReadProof(t *testing.T, versions *FileVersions, env Env, path, want string) {
	t.Helper()
	target, err := snapshotFileTarget(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := versions.lookupExisting(env.SessionID, target); got != want {
		t.Fatalf("proof in %s = %q, want %q", env.SessionID, got, want)
	}
}
