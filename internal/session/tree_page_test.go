package session

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestTreeFileIndexedPagesDoNotRescanThePrefix(t *testing.T) {
	config := t.TempDir()
	log := openTestTreeLog(t, config)
	const head = 320
	lines := make([][]byte, head)
	var wantOffsets []int64
	var offset int64
	for i := range lines {
		if i%64 == 0 {
			wantOffsets = append(wantOffsets, offset)
		}
		lines[i] = treeTestLine(int64(i+1), "null")
		offset += int64(len(lines[i]))
	}
	dir, _ := seedTreeWireFiles(t, log, lines...)
	scans := 0
	scan := log.scanPrefix
	log.scanPrefix = func(ctx context.Context, file *os.File, id string, head treeHead, after int64, offsets *[]int64) (int64, error) {
		scans++
		return scan(ctx, file, id, head, after, offsets)
	}
	var skipped, candidates int
	log.onDecode = func(isSkip bool) {
		if isSkip {
			skipped++
		} else {
			candidates++
		}
	}

	for i, first := range []int64{257, 193, 128, 64, 1, 65, 129, 193, 257} {
		skipped, candidates = 0, 0
		page, err := log.ReadPage(t.Context(), testTreeID, head, first, 64)
		if err != nil || len(page) != 64 {
			t.Fatalf("page at %d: %d rows, %v", first, len(page), err)
		}
		wantSkipped := int((first - 1) % treeIndexStride)
		if skipped != wantSkipped || skipped >= treeIndexStride || candidates != 64 {
			t.Fatalf("page at %d decoded skipped=%d candidates=%d, want skipped=%d candidates=64", first, skipped, candidates, wantSkipped)
		}
		for j, row := range page {
			if row.Seq != first+int64(j) || string(row.Payload) != "null" {
				t.Fatalf("row %d of page at %d: %+v", j, first, row)
			}
		}
		if index := log.fileIndex(testTreeID); scans != 1 || index.head.Seq != head || !slices.Equal(index.offsets, wantOffsets) {
			t.Fatalf("page %d: scans=%d, index head=%d, offsets=%v, want %v", i+1, scans, index.head.Seq, index.offsets, wantOffsets)
		}
		if i == 0 {
			// A separate writer advances N without changing the requested H.
			writer := openTestTreeLog(t, config)
			appendTestTree(t, writer, testTreeID, head, "true")
			path := filepath.Join(dir, logName)
			writeTreeTestPath(t, path, append(readTestFile(t, path), []byte("uncommitted tail\n")...))
		}
	}
	if page, err := log.ReadPage(t.Context(), testTreeID, head, 1, 0); page == nil || len(page) != 0 || err != nil || scans != 1 {
		t.Fatalf("empty page = %v, %v, scans=%d", page, err, scans)
	}
}

func TestTreeFileIndexExtendsAfterSuccessfulCommit(t *testing.T) {
	log := openTestTreeLog(t, t.TempDir())
	lines := make([][]byte, 64)
	for i := range lines {
		lines[i] = treeTestLine(int64(i+1), "null")
	}
	_, end := seedTreeWireFiles(t, log, lines...)
	if err := openTestTreeReplay(t, log, testTreeID, 0).Close(); err != nil {
		t.Fatal(err)
	}
	replace := log.replaceCommit
	failed := errors.New("fixture commit replace failed")
	log.replaceCommit = func(string, string) error { return failed }
	if row, err := log.AppendEvent(t.Context(), testTreeID, 64, "example", []byte("null")); row.Seq != 0 || !errors.Is(err, failed) {
		t.Fatalf("failed append = %+v, %v", row, err)
	}
	index := log.fileIndex(testTreeID)
	if index.head != (treeHead{Seq: 64, End: end}) || !slices.Equal(index.offsets, []int64{0}) {
		t.Fatalf("failed append advanced index: %+v, %v", index.head, index.offsets)
	}
	if page, err := log.ReadPage(t.Context(), testTreeID, 65, 65, 1); page != nil || !errors.Is(err, ErrTreeCorrupt) {
		t.Fatalf("uncommitted row visible: %+v, %v", page, err)
	}

	log.replaceCommit = replace
	appendTestTree(t, log, testTreeID, 64, "true")
	if index.head.Seq != 65 || !slices.Equal(index.offsets, []int64{0, end}) {
		t.Fatalf("successful append did not index row 65: %+v, %v", index.head, index.offsets)
	}
	log.scanPrefix = func(context.Context, *os.File, string, treeHead, int64, *[]int64) (int64, error) {
		t.Fatal("page scanned the whole prefix after append")
		return 0, nil
	}
	if page, err := log.ReadPage(t.Context(), testTreeID, 65, 65, 1); err != nil || len(page) != 1 || string(page[0].Payload) != "true" {
		t.Fatalf("indexed page after commit = %+v, %v", page, err)
	}
}

func TestTreeIndexedPageFailsAsAUnit(t *testing.T) {
	log := openTestTreeLog(t, t.TempDir())
	lines := make([][]byte, 130)
	for i := range lines {
		lines[i] = treeTestLine(int64(i+1), "null")
	}
	dir, _ := seedTreeWireFiles(t, log, lines...)
	if err := openTestTreeReplay(t, log, testTreeID, 0).Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	cause := errors.New("page interrupted")
	seen := 0
	canceled := observeTreePage{ctx, func() {
		seen++
		if seen == 7 {
			cancel(cause)
		}
	}}
	if page, err := log.ReadPage(canceled, testTreeID, 130, 65, 64); page != nil || !errors.Is(err, cause) {
		t.Fatalf("cancelled page = %d rows, %v", len(page), err)
	}
	lines[69] = bytes.Replace(lines[69], []byte("null"), []byte("true"), 1)
	writeTreeTestPath(t, filepath.Join(dir, logName), bytes.Join(lines, nil))
	for _, page := range []struct {
		first int64
		count int
	}{{65, 64}, {128, 3}} {
		// Row 70 is a candidate in the first range and a locator in the second.
		if rows, err := log.ReadPage(t.Context(), testTreeID, 130, page.first, page.count); rows != nil || !errors.Is(err, ErrTreeCorrupt) {
			t.Fatalf("page at %d includes corruption: %d rows, %v", page.first, len(rows), err)
		}
	}
}
