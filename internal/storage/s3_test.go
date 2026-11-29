package storage_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	"veloria/internal/config"
	"veloria/internal/storage"
	typespb "veloria/internal/types"
)

const testBucket = "results"

// fakeS3 serves objects from memory over loopback. When gate is set, every
// object request waits on it, and the peak number of requests in progress is
// recorded.
type fakeS3 struct {
	mu      sync.Mutex
	objects map[string][]byte
	gate    chan struct{}

	inFlight atomic.Int64
	peak     atomic.Int64
	gets     atomic.Int64
}

func (f *fakeS3) put(key string, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects["/"+testBucket+"/"+key] = data
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	data, ok := f.objects[r.URL.Path]
	f.mu.Unlock()
	if !ok {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchKey</Code><Message>missing</Message></Error>`))
		return
	}

	f.gets.Add(1)
	n := f.inFlight.Add(1)
	defer f.inFlight.Add(-1)
	for {
		p := f.peak.Load()
		if n <= p || f.peak.CompareAndSwap(p, n) {
			break
		}
	}
	if f.gate != nil {
		select {
		case <-f.gate:
		case <-r.Context().Done():
			return
		}
	}

	w.Header().Set("ETag", `"etag"`)
	http.ServeContent(w, r, "", time.Unix(1700000000, 0), bytes.NewReader(data))
}

func newTestClient(t *testing.T, f *fakeS3) *storage.S3Client {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)

	c, err := storage.NewS3Client(&config.Config{
		S3Endpoint:  strings.TrimPrefix(srv.URL, "http://"),
		S3Bucket:    testBucket,
		S3AccessKey: "key",
		S3SecretKey: "secret",
		S3Region:    "us-east-1",
	}, zap.NewNop())
	require.NoError(t, err)
	return c
}

func newFakeS3() *fakeS3 {
	return &fakeS3{objects: map[string][]byte{}}
}

func zstdAll(t *testing.T, raw []byte) []byte {
	t.Helper()
	enc, err := zstd.NewWriter(nil)
	require.NoError(t, err)
	defer func() { _ = enc.Close() }()
	return enc.EncodeAll(raw, nil)
}

// zstdStream encodes raw as a streamed frame, which does not declare its
// decoded size up front.
func zstdStream(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc, err := zstd.NewWriter(&buf)
	require.NoError(t, err)
	_, err = enc.Write(raw)
	require.NoError(t, err)
	require.NoError(t, enc.Close())
	return buf.Bytes()
}

func gzipAll(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, err := zw.Write(raw)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

func encodedResult(t *testing.T, padding int) []byte {
	t.Helper()
	raw, err := proto.Marshal(&typespb.SearchResponse{
		Total: 1,
		Results: []*typespb.SearchResult{{
			Slug: "akismet",
			Name: strings.Repeat("a", padding),
		}},
	})
	require.NoError(t, err)
	return raw
}

func TestDownloadResult_WithinLimits(t *testing.T) {
	f := newFakeS3()
	c := newTestClient(t, f)
	storage.SetResultLimits(c, 64<<10, 64<<10)

	f.put("searches/ok.pb.zst", zstdAll(t, encodedResult(t, 1000)))

	var got typespb.SearchResponse
	require.NoError(t, c.DownloadResult(context.Background(), "ok", &got))
	require.Len(t, got.Results, 1)
	assert.Equal(t, "akismet", got.Results[0].Slug)
}

func TestDownloadResult_RefusesOversizedResults(t *testing.T) {
	const limit = 64 << 10

	tests := []struct {
		name   string
		key    string
		object func(t *testing.T) []byte
	}{
		{
			name:   "stored object above the size limit",
			key:    "searches/big.pb.zst",
			object: func(t *testing.T) []byte { return bytes.Repeat([]byte{0xff}, limit+1) },
		},
		{
			name:   "frame declaring a decoded size above the limit",
			key:    "searches/big.pb.zst",
			object: func(t *testing.T) []byte { return zstdAll(t, encodedResult(t, 4*limit)) },
		},
		{
			name:   "streamed frame decoding above the limit",
			key:    "searches/big.pb.zst",
			object: func(t *testing.T) []byte { return zstdStream(t, encodedResult(t, 4*limit)) },
		},
		{
			name:   "legacy gzip object decoding above the limit",
			key:    "searches/big.pb.gz",
			object: func(t *testing.T) []byte { return gzipAll(t, encodedResult(t, 4*limit)) },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeS3()
			c := newTestClient(t, f)
			storage.SetResultLimits(c, limit, limit)

			object := tt.object(t)
			require.LessOrEqual(t, len(object), limit+1)
			f.put(tt.key, object)

			var got typespb.SearchResponse
			err := c.DownloadResult(context.Background(), "big", &got)
			require.ErrorIs(t, err, storage.ErrResultTooLarge)
			assert.Empty(t, got.Results)
		})
	}
}

// However many reads arrive at once, only a few results are downloaded and
// decoded at the same time.
func TestDownloadResult_LimitsConcurrentDecodes(t *testing.T) {
	f := newFakeS3()
	f.gate = make(chan struct{})
	c := newTestClient(t, f)

	const readers = 12
	for i := range readers {
		f.put("searches/r"+string(rune('a'+i))+".pb.zst", zstdAll(t, encodedResult(t, 100)))
	}

	var wg sync.WaitGroup
	errs := make([]error, readers)
	for i := range readers {
		wg.Go(func() {
			var got typespb.SearchResponse
			errs[i] = c.DownloadResult(context.Background(), "r"+string(rune('a'+i)), &got)
		})
	}

	require.Eventually(t, func() bool { return f.inFlight.Load() >= 4 }, 5*time.Second, time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	peak := f.peak.Load()
	close(f.gate)
	wg.Wait()

	for i, err := range errs {
		assert.NoError(t, err, "reader %d", i)
	}
	assert.LessOrEqual(t, peak, int64(4), "result downloads in progress at once")
}

// A read waiting for a decode slot gives up when its context ends.
func TestDownloadResult_WaitingReadHonoursContext(t *testing.T) {
	f := newFakeS3()
	f.gate = make(chan struct{})
	defer close(f.gate)
	c := newTestClient(t, f)
	f.put("searches/slow.pb.zst", zstdAll(t, encodedResult(t, 100)))

	for range 4 {
		go func() {
			var got typespb.SearchResponse
			_ = c.DownloadResult(context.Background(), "slow", &got)
		}()
	}
	require.Eventually(t, func() bool { return f.inFlight.Load() == 4 }, 5*time.Second, time.Millisecond)
	gets := f.gets.Load()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	var got typespb.SearchResponse
	err := c.DownloadResult(ctx, "slow", &got)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, gets, f.gets.Load(), "the waiting read must not reach the object store")
}
