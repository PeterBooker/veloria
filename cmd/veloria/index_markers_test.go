package main

import (
	"bytes"
	"strings"
	"testing"

	"veloria/internal/index"
)

// The server keeps only the tail of the child's stdout, and EXTRACT_STATS
// carries archive-controlled paths, so INDEX_READY must be the last line.
func TestWriteIndexMarkersEndsWithIndexReady(t *testing.T) {
	stats := &index.ExtractStats{FileCount: 100}
	for i := range 100 {
		stats.LargestFiles = append(stats.LargestFiles, &index.FileStat{Path: strings.Repeat("d/", 2000) + string(rune('a'+i%26)), Size: int64(i)})
	}

	var out bytes.Buffer
	writeIndexMarkers(&out, "/data/plugins/index/akismet", stats)

	if out.Len() <= 64<<10 {
		t.Fatalf("stats line is %d bytes, want one larger than the server's 64 KiB stdout limit", out.Len())
	}
	if !bytes.HasSuffix(out.Bytes(), []byte("\nINDEX_READY:/data/plugins/index/akismet\n")) {
		end := out.Bytes()[max(0, out.Len()-80):]
		t.Errorf("stdout does not end with the INDEX_READY line; it ends with %q", end)
	}
	if !bytes.HasPrefix(out.Bytes(), []byte("EXTRACT_STATS:{")) {
		t.Errorf("stdout does not start with the EXTRACT_STATS line")
	}
}
