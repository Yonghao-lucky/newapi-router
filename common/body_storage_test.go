package common

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLargeRequestBodyUsesActualLengthAndPreservesErrors(t *testing.T) {
	previous := GetDiskCacheConfig()
	SetDiskCacheConfig(DiskCacheConfig{})
	t.Cleanup(func() { SetDiskCacheConfig(previous) })
	const limit = 2 << 20
	payload := bytes.Repeat([]byte("abcd"), limit/4+1)
	for _, tc := range []struct {
		name         string
		hint, actual int
	}{
		{"exact limit", limit, limit},
		{"short first block", limit, 19},
		{"short second half", limit, limit - 1234},
		{"expanded after decompression", 1 << 20, limit},
		{"oversized declaration", limit + 1, 32},
		{"empty chunked", -1, 0},
		{"small chunked", -1, 84},
		{"chunked boundary", -1, 512},
		{"chunked partial block", -1, 513},
		{"unknown length", -1, limit},
		{"chunked above limit", -1, limit + 1},
		{"extra byte above limit", limit, limit + 1},
		{"understated above limit", 1 << 20, limit + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := payload[:tc.actual]
			storage, err := CreateBodyStorageFromReader(iotest.HalfReader(bytes.NewReader(data)), int64(tc.hint), limit)
			if tc.actual > limit {
				require.ErrorIs(t, err, ErrRequestBodyTooLarge)
				assert.Nil(t, storage)
				return
			}
			require.NoError(t, err)
			defer storage.Close()
			assert.EqualValues(t, len(data), storage.Size())
			replay, err := storage.NewReader()
			require.NoError(t, err)
			defer replay.Close()
			got, err := io.ReadAll(replay)
			require.NoError(t, err)
			assert.True(t, bytes.Equal(data, got))
		})
	}
	for _, size := range []int{4096, limit / 2, limit} {
		// A non-EOF error delivered with the last bytes must never be
		// swallowed, even when the declared length has just been reached.
		src := iotest.DataErrReader(io.MultiReader(bytes.NewReader(payload[:size]), iotest.ErrReader(io.ErrUnexpectedEOF)))
		storage, err := CreateBodyStorageFromReader(src, limit, limit)
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		assert.Nil(t, storage)
	}
}

func TestBufferedUploadsRespectDiskPolicyAndRemainReplayable(t *testing.T) {
	previous := GetDiskCacheConfig()
	t.Cleanup(func() { SetDiskCacheConfig(previous) })
	const mb = 1 << 20
	payload := bytes.Repeat([]byte("video"), mb/2)
	for _, tc := range []struct {
		name              string
		hint, size        int
		unavailable, disk bool
	}{
		{"below threshold", -1, mb - 1, false, false},
		{"chunked at threshold", -1, mb, false, true},
		{"expanded after decompression", 120, 2 * mb, false, true},
		{"overstated size", 3 * mb, mb, false, true},
		{"capacity exceeded", -1, 2*mb + 1, false, false},
		{"cache creation failed", -1, mb + 1, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DiskCacheConfig{Enabled: true, ThresholdMB: 1, MaxSizeMB: 2, Path: t.TempDir()}
			if tc.unavailable {
				cfg.Path = filepath.Join(cfg.Path, "regular-file")
				require.NoError(t, os.WriteFile(cfg.Path, nil, 0600))
			}
			SetDiskCacheConfig(cfg)
			want := GetDiskCacheStats()
			data := payload[:tc.size]
			storage, err := CreateBodyStorageFromReader(bytes.NewReader(data), int64(tc.hint), 3*mb)
			require.NoError(t, err)
			defer storage.Close()
			require.Equal(t, tc.disk, storage.IsDisk())
			assert.EqualValues(t, tc.size, storage.Size())
			if tc.disk {
				want.DiskCacheHits++
			} else {
				want.MemoryCacheHits++
			}
			active := want
			if tc.disk {
				active.ActiveDiskFiles++
				active.CurrentDiskUsageBytes += int64(tc.size)
			} else {
				active.ActiveMemoryBuffers++
				active.CurrentMemoryUsageBytes += int64(tc.size)
			}
			assert.Equal(t, active, GetDiskCacheStats())
			_, err = storage.Seek(513, io.SeekStart)
			require.NoError(t, err)
			replay, err := storage.NewReader()
			require.NoError(t, err)
			defer replay.Close()
			got, err := io.ReadAll(replay)
			require.NoError(t, err)
			assert.True(t, bytes.Equal(data, got))
			position, err := storage.Seek(0, io.SeekCurrent)
			require.NoError(t, err)
			assert.EqualValues(t, 513, position)
			require.NoError(t, storage.Close())
			assert.Equal(t, want, GetDiskCacheStats())
		})
	}

	SetDiskCacheConfig(DiskCacheConfig{Enabled: true, ThresholdMB: 1, MaxSizeMB: 2, Path: t.TempDir()})
	before := GetDiskCacheStats()
	for _, hint := range []int64{-1, mb} {
		src := iotest.DataErrReader(io.MultiReader(bytes.NewReader(payload[:mb]), iotest.ErrReader(context.Canceled)))
		storage, err := CreateBodyStorageFromReader(src, hint, mb)
		require.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, storage)
		storage, err = CreateBodyStorageFromReader(bytes.NewReader(payload[:mb+1]), hint, mb)
		require.ErrorIs(t, err, ErrRequestBodyTooLarge)
		assert.Nil(t, storage)
	}
	assert.Equal(t, before, GetDiskCacheStats())
	files, _, err := GetDiskCacheInfo()
	require.NoError(t, err)
	assert.Zero(t, files)
}

func TestChunkedBodySpillsBeforeEOFAndReleasesPartialFiles(t *testing.T) {
	previous := GetDiskCacheConfig()
	t.Cleanup(func() { SetDiskCacheConfig(previous) })
	const mb = 1 << 20
	payload := bytes.Repeat([]byte("0123456789abcdefghi"), 120000)
	for _, tc := range []struct {
		name   string
		size   int
		unlink bool
		err    error
	}{
		{"stored", mb + 333333, false, nil},
		{"cache capacity reached", 2*mb + 71, false, nil},
		{"cache removed mid-upload", mb + 333333, true, nil},
		{"client disconnected", mb + 1, false, context.Canceled},
		{"body too large", 2*mb + 101, false, ErrRequestBodyTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			SetDiskCacheConfig(DiskCacheConfig{Enabled: true, ThresholdMB: 1, MaxSizeMB: 2, Path: t.TempDir()})
			before := GetDiskCacheStats()
			r, w := io.Pipe()
			defer w.Close()
			var storage BodyStorage
			var err error
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer r.Close()
				storage, err = CreateBodyStorageFromReader(r, -1, 2*mb+100)
			}()
			// The final byte forces the reader to start the next block.
			// The cache must own the prefix while the sender is still open.
			_, writeErr := w.Write(payload[:mb+1])
			require.NoError(t, writeErr)
			active := GetDiskCacheStats()
			assert.Equal(t, before.ActiveDiskFiles+1, active.ActiveDiskFiles)
			assert.Equal(t, before.CurrentDiskUsageBytes+mb, active.CurrentDiskUsageBytes)
			if tc.unlink {
				files, err := os.ReadDir(GetDiskCacheDir())
				require.NoError(t, err)
				require.Len(t, files, 1)
				require.NoError(t, os.Remove(filepath.Join(GetDiskCacheDir(), files[0].Name())))
			}
			if tc.err == context.Canceled {
				require.NoError(t, w.CloseWithError(tc.err))
			} else {
				_, writeErr = w.Write(payload[mb+1 : tc.size])
				require.NoError(t, writeErr)
				require.NoError(t, w.Close())
			}
			<-done
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
				assert.Nil(t, storage)
			} else {
				require.NoError(t, err)
				defer storage.Close()
				assert.Equal(t, !tc.unlink && tc.size <= 2*mb, storage.IsDisk())
				replay, err := storage.NewReader()
				require.NoError(t, err)
				got, err := io.ReadAll(replay)
				require.NoError(t, replay.Close())
				require.NoError(t, err)
				assert.True(t, bytes.Equal(payload[:tc.size], got))
				require.NoError(t, storage.Close())
			}
			after := GetDiskCacheStats()
			assert.Equal(t, before.ActiveDiskFiles, after.ActiveDiskFiles)
			assert.Equal(t, before.CurrentDiskUsageBytes, after.CurrentDiskUsageBytes)
			files, _, err := GetDiskCacheInfo()
			require.NoError(t, err)
			assert.Zero(t, files)
		})
	}
}

func TestLargeBodyReplaySurvivesMaterializationAndSpill(t *testing.T) {
	previous := GetDiskCacheConfig()
	SetDiskCacheConfig(DiskCacheConfig{})
	t.Cleanup(func() { SetDiskCacheConfig(previous) })
	payload := bytes.Repeat([]byte("test-contents"), 100000)
	for _, tc := range []struct {
		hint  int64
		spill bool
	}{
		{int64(len(payload)), false},
		{int64(len(payload)), true},
		{-1, false},
		{-1, true},
	} {
		storage, err := CreateBodyStorageFromReader(bytes.NewReader(payload), tc.hint, 2<<20)
		require.NoError(t, err)
		const offset = 4093
		_, err = storage.Seek(offset, io.SeekStart)
		require.NoError(t, err)
		replay, err := storage.NewReader()
		require.NoError(t, err)
		if tc.spill {
			require.NoError(t, replay.Close())
			require.NoError(t, SpillBodyStorage(t.Context(), storage, t.TempDir(), nil))
			replay, err = storage.NewReader()
			require.NoError(t, err)
		}
		full, err := storage.Bytes()
		require.NoError(t, err)
		assert.True(t, bytes.Equal(payload, full))
		tail, err := io.ReadAll(storage)
		require.NoError(t, err)
		assert.True(t, bytes.Equal(payload[offset:], tail))
		require.NoError(t, storage.Close())
		data, err := io.ReadAll(replay)
		require.NoError(t, err)
		require.NoError(t, replay.Close())
		assert.True(t, bytes.Equal(payload, data))
		_, err = storage.NewReader()
		assert.ErrorIs(t, err, ErrStorageClosed)
	}
}

func TestNewReplayableBodyReaderKeepsStorageLifecycleWithCaller(t *testing.T) {
	payload := []byte(`{"model":"test-model","input":"hello"}`)
	storage, err := CreateBodyStorage(payload)
	require.NoError(t, err)
	defer storage.Close()

	body := NewReplayableBodyReader(storage)
	assert.EqualValues(t, len(payload), body.Size())
	_, exposesCloser := any(body).(io.Closer)
	assert.False(t, exposesCloser, "the request body must not expose the storage closer")

	req, err := http.NewRequest(http.MethodPost, "https://example.com", body)
	require.NoError(t, err)
	require.NoError(t, req.Body.Close())

	replayBody, err := body.NewReader()
	require.NoError(t, err, "closing the HTTP request body must not close the storage")
	replay, err := io.ReadAll(replayBody)
	require.NoError(t, err)
	require.NoError(t, replayBody.Close())
	assert.Equal(t, payload, replay)

	require.NoError(t, storage.Close())
	_, err = body.NewReader()
	require.ErrorIs(t, err, ErrStorageClosed)
}

func TestSpilledBodyStoragePreservesCursorReplayAndFailureOwnership(t *testing.T) {
	payload := []byte("0123456789")
	for _, tc := range []struct{ canceled, disk bool }{{false, false}, {true, false}, {false, true}, {true, true}} {
		canceled := tc.canceled
		t.Run(fmt.Sprint(tc), func(t *testing.T) {
			var storage BodyStorage = newMemoryStorage(payload)
			if tc.disk {
				require.NoError(t, storage.Close())
				file, err := os.CreateTemp(t.TempDir(), "original-")
				require.NoError(t, err)
				_, err = file.Write(payload)
				require.NoError(t, err)
				IncrementDiskFiles(int64(len(payload)))
				storage = &diskStorage{file: file, filePath: file.Name(), size: int64(len(payload))}
			}
			defer storage.Close()
			_, err := storage.Seek(3, io.SeekStart)
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if canceled {
				cancel()
			}
			closed := 0
			root := t.TempDir()
			err = SpillBodyStorage(ctx, storage, root, func() { closed++ })
			if canceled {
				require.ErrorIs(t, err, context.Canceled)
				assert.Equal(t, tc.disk, storage.IsDisk())
			} else {
				require.NoError(t, err)
				assert.True(t, storage.IsDisk())
			}
			rest, err := io.ReadAll(storage)
			require.NoError(t, err)
			assert.Equal(t, "3456789", string(rest))
			reader, err := storage.NewReader()
			require.NoError(t, err)
			replay, err := io.ReadAll(reader)
			require.NoError(t, err)
			require.NoError(t, reader.Close())
			assert.Equal(t, payload, replay)
			require.NoError(t, storage.Close())
			require.NoError(t, storage.Close())
			if canceled {
				assert.Zero(t, closed)
			} else {
				assert.Equal(t, 1, closed)
			}
			entries, err := os.ReadDir(root)
			require.NoError(t, err)
			assert.Empty(t, entries)
		})
	}
}

func TestSpillDiskBodyUsesOnlyTheOpenedFile(t *testing.T) {
	const payload = "original"
	for _, name := range []string{"private", "loose permissions", "unlinked", "replaced", "replaced before close", "symlink"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "workspace")
			require.NoError(t, os.Mkdir(dir, 0o700))
			file, err := os.CreateTemp(root, "cache-")
			require.NoError(t, err)
			source := file.Name()
			oldClosed, newClosed := 0, 0
			disk := &diskStorage{file: file, filePath: source, size: int64(len(payload)), onClose: func() { oldClosed++ }}
			IncrementDiskFiles(disk.size)
			defer disk.Close()
			_, err = file.WriteString(payload)
			require.NoError(t, err)
			_, err = disk.Seek(2, io.SeekStart)
			require.NoError(t, err)
			original, err := file.Stat()
			require.NoError(t, err)
			switch name {
			case "loose permissions":
				require.NoError(t, file.Chmod(0o644))
			case "unlinked":
				require.NoError(t, os.Remove(source))
			case "replaced", "replaced before close":
				require.NoError(t, os.Remove(source))
				require.NoError(t, os.WriteFile(source, []byte("unrelated"), 0o600))
				reader, err := disk.NewReader()
				require.Error(t, err)
				assert.Nil(t, reader)
				if name == "replaced before close" {
					require.NoError(t, disk.Close())
					data, err := os.ReadFile(source)
					require.NoError(t, err)
					assert.Equal(t, "unrelated", string(data))
					assert.Equal(t, 1, oldClosed)
					return
				}
			case "symlink":
				require.NoError(t, os.Rename(source, source+".saved"))
				require.NoError(t, os.Symlink(source+".saved", source))
			}

			require.NoError(t, SpillBodyStorage(t.Context(), disk, dir, func() { newClosed++ }))
			assert.Equal(t, 1, oldClosed)
			assert.Zero(t, newClosed)
			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Len(t, entries, 1)
			moved, err := entries[0].Info()
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0o600), moved.Mode())
			assert.Equal(t, name == "private", os.SameFile(original, moved))
			switch name {
			case "replaced":
				data, err := os.ReadFile(source)
				require.NoError(t, err)
				assert.Equal(t, "unrelated", string(data))
			case "symlink":
				link, err := os.Readlink(source)
				require.NoError(t, err)
				assert.Equal(t, source+".saved", link)
			default:
				assert.NoFileExists(t, source)
			}
			rest, err := io.ReadAll(disk)
			require.NoError(t, err)
			assert.Equal(t, payload[2:], string(rest))
			replay, err := disk.NewReader()
			require.NoError(t, err)
			data, err := io.ReadAll(replay)
			require.NoError(t, err)
			require.NoError(t, replay.Close())
			assert.Equal(t, payload, string(data))
			require.NoError(t, disk.Close())
			assert.Equal(t, 1, newClosed)
			entries, err = os.ReadDir(dir)
			require.NoError(t, err)
			assert.Empty(t, entries)
		})
	}
}
