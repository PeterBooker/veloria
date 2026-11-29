package repo

import (
	"bytes"
	"math/rand/v2"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An index child that floods stderr (one line per unreadable directory in the
// archive) must not grow the server's memory or the task error with it.
func TestRunIndexerCommandBoundsStderr(t *testing.T) {
	const flood = 32 << 20
	cmd := exec.Command("sh", "-c",
		"yes '/data/plugins/source/evil.staging/d: open /data/plugins/source/evil.staging/d: permission denied' | head -c 33554432 >&2; "+
			"echo 'veloria: error: failed to compress source files' >&2; exit 1")

	_, err := runIndexerCommand(cmd)
	require.Error(t, err)

	msg := err.Error()
	assert.LessOrEqual(t, len(msg), indexerOutputLimit, "a %d byte stderr must not become the task error", flood)
	assert.True(t, strings.HasSuffix(msg, "veloria: error: failed to compress source files"), "the child's final error line must be kept")
	for line := range strings.SplitSeq(msg, "\n") {
		if !strings.HasPrefix(line, "veloria: error:") {
			assert.True(t, strings.HasPrefix(line, "/data/plugins/source/evil.staging/d: open "), "kept stderr starts mid-line: %q", line)
		}
	}
}

func TestRunIndexerCommandKeepsMarkersAfterLargeStdout(t *testing.T) {
	cmd := exec.Command("sh", "-c",
		"yes 'INDEX_READY:/wrong progress line' | head -c 1048577; echo; "+
			`printf 'INDEX_READY:/data/plugins/index/akismet\nEXTRACT_STATS:{"file_count":3,"total_size":42}\n'`)

	result, err := runIndexerCommand(cmd)
	require.NoError(t, err)
	assert.Equal(t, "/data/plugins/index/akismet", result.IndexPath)
	require.NotNil(t, result.Stats)
	assert.Equal(t, 3, result.Stats.FileCount)
	assert.Equal(t, int64(42), result.Stats.TotalSize)
}

func TestRunIndexerCommandMissingMarker(t *testing.T) {
	_, err := runIndexerCommand(exec.Command("sh", "-c", "echo progress"))
	assert.ErrorIs(t, err, ErrIndexNotReady)
}

// wantTail is what tailBuffer must return for the whole output written to it.
func wantTail(out []byte, limit int) []byte {
	if len(out) <= limit {
		return out
	}
	b := out[len(out)-limit:]
	if out[len(out)-limit-1] != '\n' {
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			b = b[i+1:]
		}
	}
	return b
}

func TestTailBufferKeepsWholeLinesOfTheTail(t *testing.T) {
	const limit = 64
	rng := rand.New(rand.NewPCG(1, 2))
	for range 2000 {
		tb := newTailBuffer(limit)
		var all []byte
		for range rng.IntN(20) {
			p := make([]byte, rng.IntN(3*limit))
			for i := range p {
				p[i] = "ab\n"[rng.IntN(3)]
			}
			n, err := tb.Write(p)
			require.NoError(t, err)
			require.Equal(t, len(p), n)
			all = append(all, p...)

			require.LessOrEqual(t, cap(tb.buf), 4*limit, "buffer grew past its bound")
		}
		require.Equal(t, string(wantTail(all, limit)), string(tb.Bytes()), "output %q", all)
	}
}

func TestTailBufferCutOnLineBoundary(t *testing.T) {
	tb := newTailBuffer(8)
	_, _ = tb.Write([]byte("dropped\n"))
	_, _ = tb.Write([]byte("kept1\nk2"))
	assert.Equal(t, "kept1\nk2", string(tb.Bytes()))

	tb = newTailBuffer(8)
	_, _ = tb.Write([]byte("droppedX"))
	_, _ = tb.Write([]byte("cut1\nk2\n"))
	assert.Equal(t, "k2\n", string(tb.Bytes()))
}

// EXTRACT_STATS lists the largest file paths from the archive, so it can be
// longer than the kept stdout; the cut line must be skipped and INDEX_READY
// still read.
func TestRunIndexerCommandSkipsOversizedStats(t *testing.T) {
	cmd := exec.Command("sh", "-c",
		`printf 'EXTRACT_STATS:{"file_count":1,"largest_files":[{"path":"'; yes d/ | head -c 200000 | tr -d '\n'; printf '","size":1}]}\nINDEX_READY:/data/plugins/index/akismet\n'`)

	result, err := runIndexerCommand(cmd)
	require.NoError(t, err)
	assert.Equal(t, "/data/plugins/index/akismet", result.IndexPath)
	assert.Nil(t, result.Stats, "a cut EXTRACT_STATS line must be ignored")
}

func TestRunIndexerCommandReadsStatsNearTheLimit(t *testing.T) {
	cmd := exec.Command("sh", "-c",
		`printf 'EXTRACT_STATS:{"file_count":7,"largest_files":[{"path":"'; yes d/ | head -c 65400 | tr -d '\n'; printf '","size":1}]}\nINDEX_READY:/i\n'`)

	result, err := runIndexerCommand(cmd)
	require.NoError(t, err)
	assert.Equal(t, "/i", result.IndexPath)
	require.NotNil(t, result.Stats)
	assert.Equal(t, 7, result.Stats.FileCount)
}
