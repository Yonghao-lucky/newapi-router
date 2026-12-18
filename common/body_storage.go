package common

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// BodyStorage 请求体存储接口
type BodyStorage interface {
	io.ReadSeeker
	io.Closer
	// Bytes 获取全部内容
	Bytes() ([]byte, error)
	// Size 获取数据大小
	Size() int64
	// IsDisk 是否是磁盘存储
	IsDisk() bool
	// NewReader returns an independent reader positioned at the start of the
	// stored payload. Each call returns a reader with its own cursor, so
	// callers (e.g. http.Request.GetBody) can replay the body concurrently
	// with, or after, other readers without sharing seek state. Closing the
	// returned reader releases only that reader, never the storage itself;
	// after the storage has been closed, NewReader returns ErrStorageClosed.
	NewReader() (io.ReadCloser, error)
}

// ReplayableBody is an outbound request body that can report its byte size and
// create independent readers for transport-level retries.
type ReplayableBody interface {
	io.Reader
	Size() int64
	NewReader() (io.ReadCloser, error)
}

// ErrStorageClosed 存储已关闭错误
var ErrStorageClosed = fmt.Errorf("body storage is closed")

// memoryStorage 内存存储实现
type memoryStorage struct {
	data    []byte
	reader  io.ReadSeeker
	blocks  bodyBlocks
	size    int64
	closed  int32
	mu      sync.Mutex
	disk    *diskStorage
	onClose func()
}

func newMemoryStorage(data []byte) *memoryStorage {
	size := int64(len(data))
	IncrementMemoryBuffers(size)
	return &memoryStorage{
		data:   data,
		reader: bytes.NewReader(data),
		size:   size,
	}
}

func (m *memoryStorage) Read(p []byte) (n int, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if atomic.LoadInt32(&m.closed) == 1 {
		return 0, ErrStorageClosed
	}
	if m.disk != nil {
		return m.disk.Read(p)
	}
	return m.reader.Read(p)
}

func (m *memoryStorage) Seek(offset int64, whence int) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if atomic.LoadInt32(&m.closed) == 1 {
		return 0, ErrStorageClosed
	}
	if m.disk != nil {
		return m.disk.Seek(offset, whence)
	}
	return m.reader.Seek(offset, whence)
}

func (m *memoryStorage) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if atomic.CompareAndSwapInt32(&m.closed, 0, 1) {
		if m.disk != nil {
			_ = m.disk.Close()
			if m.onClose != nil {
				m.onClose()
			}
		} else {
			DecrementMemoryBuffers(m.size)
		}
		m.data, m.reader, m.blocks = nil, nil, nil
	}
	return nil
}

func (m *memoryStorage) Bytes() ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if atomic.LoadInt32(&m.closed) == 1 {
		return nil, ErrStorageClosed
	}
	if m.disk != nil {
		return m.disk.Bytes()
	}
	if m.blocks != nil {
		// Contiguous access is lazy. Keep the primary cursor and any
		// previously opened readers independent across materialization.
		position, err := m.reader.Seek(0, io.SeekCurrent)
		if err != nil {
			return nil, err
		}
		m.data = make([]byte, m.size)
		for _, block := range m.blocks {
			copy(m.data[block.start:], block.data)
		}
		m.blocks = nil
		m.reader = bytes.NewReader(m.data)
		_, _ = m.reader.Seek(position, io.SeekStart)
	}
	return m.data, nil
}

func (m *memoryStorage) NewReader() (io.ReadCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if atomic.LoadInt32(&m.closed) == 1 {
		return nil, ErrStorageClosed
	}
	if m.disk != nil {
		return m.disk.NewReader()
	}
	if m.blocks != nil {
		return blockReader{io.NewSectionReader(m.blocks, 0, m.size)}, nil
	}
	// A fresh bytes.Reader over the shared immutable backing array: an
	// independent cursor at zero copy cost. NopCloser keeps Close a no-op, so
	// the storage lifecycle stays owned by whoever holds the storage itself.
	return io.NopCloser(bytes.NewReader(m.data)), nil
}

func (m *memoryStorage) Size() int64 {
	return m.size
}

func (m *memoryStorage) IsDisk() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.disk != nil
}

// A cache janitor may have unlinked the original name while the descriptor
// is still open. Never follow a replacement symlink or remove another file.
func sameBodyFile(path string, opened os.FileInfo) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular() && os.SameFile(opened, info)
}

// Both spill paths transfer cleanup ownership only after the new file is ready.
func (d *diskStorage) commitSpill(opened os.FileInfo, file *os.File, path string, onClose func()) {
	if sameBodyFile(d.filePath, opened) {
		_ = os.Remove(d.filePath)
	}
	if d.file != file {
		_ = d.file.Close()
	}
	if d.onClose != nil {
		d.onClose()
	}
	d.file, d.filePath, d.onClose = file, path, onClose
}

// SpillBodyStorage moves a request to a private file without
// replacing its handle or changing its seek position. Failure leaves it intact.
// onClose transfers only on success and runs after the backing file is removed.
// Existing independent readers must be released by the caller before spilling.
func SpillBodyStorage(ctx context.Context, storage BodyStorage, directory string, onClose func()) error {
	// Existing gateway cache files also move under the caller's lifecycle. A
	// long video queue must not depend on the general cache's shorter janitor TTL.
	if disk, ok := storage.(*diskStorage); ok {
		disk.mu.Lock()
		defer disk.mu.Unlock()
		if atomic.LoadInt32(&disk.closed) == 1 {
			return ErrStorageClosed
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		opened, err := disk.file.Stat()
		if err != nil {
			return err
		}
		// Hard-link private regular files on the same filesystem. Verify
		// the new name before unlinking the old one, keeping the original
		// descriptor and cursor. Other filesystems use the copy below.
		dir, dirErr := os.Lstat(directory)
		private := dirErr == nil && dir.IsDir() && dir.Mode().Perm()&0o077 == 0
		canLink := private && opened.Mode() == 0o600 && opened.Size() == disk.size && sameBodyFile(disk.filePath, opened)
		target := filepath.Join(directory, "body-"+filepath.Base(disk.filePath))
		if canLink && os.Link(disk.filePath, target) == nil {
			if err := ctx.Err(); err != nil {
				_ = os.Remove(target)
				return err
			}
			if sameBodyFile(target, opened) {
				disk.commitSpill(opened, disk.file, target, onClose)
				return nil
			}
			_ = os.Remove(target)
		}
		file, err := os.CreateTemp(directory, "body-")
		if err != nil {
			return err
		}
		committed := false
		defer func() {
			if !committed {
				_ = file.Close()
				_ = os.Remove(file.Name())
			}
		}()
		reader := io.NewSectionReader(disk.file, 0, disk.size)
		buffer := make([]byte, 256*1024)
		for remaining := disk.size; remaining > 0; {
			if err := ctx.Err(); err != nil {
				return err
			}
			n, err := io.ReadFull(reader, buffer[:min(int64(len(buffer)), remaining)])
			if err != nil {
				return err
			}
			if _, err := file.Write(buffer[:n]); err != nil {
				return err
			}
			remaining -= int64(n)
		}
		position, err := disk.file.Seek(0, io.SeekCurrent)
		if err != nil {
			return err
		}
		if _, err := file.Seek(position, io.SeekStart); err != nil {
			return err
		}
		disk.commitSpill(opened, file, file.Name(), onClose)
		committed = true
		return nil
	}
	m, ok := storage.(*memoryStorage)
	if !ok {
		return fmt.Errorf("body storage cannot be spilled")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if atomic.LoadInt32(&m.closed) == 1 {
		return ErrStorageClosed
	}
	if m.disk != nil {
		return fmt.Errorf("body storage already spilled")
	}
	file, err := os.CreateTemp(directory, "body-")
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = file.Close()
			_ = os.Remove(file.Name())
		}
	}()
	blocks := m.blocks
	if blocks == nil {
		blocks = bodyBlocks{{data: m.data}}
	}
	for _, block := range blocks {
		for data := block.data; len(data) > 0; {
			if err := ctx.Err(); err != nil {
				return err
			}
			n := min(256*1024, len(data))
			if _, err := file.Write(data[:n]); err != nil {
				return err
			}
			data = data[n:]
		}
	}
	position, err := m.reader.Seek(0, io.SeekCurrent)
	if err != nil {
		return err
	}
	if _, err := file.Seek(position, io.SeekStart); err != nil {
		return err
	}
	m.disk = &diskStorage{file: file, filePath: file.Name(), size: m.size}
	m.data, m.reader, m.blocks = nil, nil, nil
	m.onClose = onClose
	DecrementMemoryBuffers(m.size)
	IncrementDiskFiles(m.size)
	committed = true
	return nil
}

// diskStorage 磁盘存储实现
type diskStorage struct {
	file     *os.File
	filePath string
	size     int64
	closed   int32
	mu       sync.Mutex
	onClose  func()
}

func newDiskStorage(blocks bodyBlocks) (*diskStorage, error) {
	// 使用统一的缓存目录管理
	filePath, file, err := CreateDiskCacheFile(DiskCacheTypeBody)
	if err != nil {
		return nil, err
	}

	// Write the existing blocks directly. Until the whole file is ready
	// they remain available for replay if the disk cache fails.
	var size int64
	for _, block := range blocks {
		n, err := file.Write(block.data)
		if err != nil {
			file.Close()
			os.Remove(filePath)
			return nil, fmt.Errorf("failed to write to temp file: %w", err)
		}
		size += int64(n)
	}

	// 重置文件指针
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		file.Close()
		os.Remove(filePath)
		return nil, fmt.Errorf("failed to seek temp file: %w", err)
	}

	IncrementDiskFiles(size)

	return &diskStorage{
		file:     file,
		filePath: filePath,
		size:     size,
	}, nil
}

func newDiskStorageFromReader(reader *io.LimitedReader) (*diskStorage, error) {
	// 使用统一的缓存目录管理
	filePath, file, err := CreateDiskCacheFile(DiskCacheTypeBody)
	if err != nil {
		return nil, err
	}

	// 从 reader 读取并写入文件
	written, err := io.Copy(file, reader)
	if err != nil {
		file.Close()
		os.Remove(filePath)
		return nil, fmt.Errorf("failed to write to temp file: %w", err)
	}

	if reader.N == 0 {
		file.Close()
		os.Remove(filePath)
		return nil, ErrRequestBodyTooLarge
	}

	// 重置文件指针
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		file.Close()
		os.Remove(filePath)
		return nil, fmt.Errorf("failed to seek temp file: %w", err)
	}

	IncrementDiskFiles(written)

	return &diskStorage{
		file:     file,
		filePath: filePath,
		size:     written,
	}, nil
}

func (d *diskStorage) Read(p []byte) (n int, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if atomic.LoadInt32(&d.closed) == 1 {
		return 0, ErrStorageClosed
	}
	return d.file.Read(p)
}

func (d *diskStorage) Seek(offset int64, whence int) (int64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if atomic.LoadInt32(&d.closed) == 1 {
		return 0, ErrStorageClosed
	}
	return d.file.Seek(offset, whence)
}

func (d *diskStorage) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if atomic.CompareAndSwapInt32(&d.closed, 0, 1) {
		opened, err := d.file.Stat()
		_ = d.file.Close()
		if err == nil && sameBodyFile(d.filePath, opened) {
			_ = os.Remove(d.filePath)
		}
		DecrementDiskFiles(d.size)
		if d.onClose != nil {
			d.onClose()
		}
	}
	return nil
}

func (d *diskStorage) Bytes() ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if atomic.LoadInt32(&d.closed) == 1 {
		return nil, ErrStorageClosed
	}

	// 保存当前位置
	currentPos, err := d.file.Seek(0, io.SeekCurrent)
	if err != nil {
		return nil, err
	}

	// 移动到开头
	if _, err := d.file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}

	// 读取全部内容
	data := make([]byte, d.size)
	_, err = io.ReadFull(d.file, data)
	if err != nil {
		return nil, err
	}

	// 恢复位置
	if _, err := d.file.Seek(currentPos, io.SeekStart); err != nil {
		return nil, err
	}

	return data, nil
}

func (d *diskStorage) NewReader() (io.ReadCloser, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if atomic.LoadInt32(&d.closed) == 1 {
		return nil, ErrStorageClosed
	}
	// A separate file descriptor over the same cache file: an independent
	// cursor at zero copy cost. Closing the returned reader closes only that
	// descriptor; the storage keeps owning the primary descriptor and the
	// file's lifetime. Readers opened before Close stay usable even after the
	// file is unlinked, as the descriptor keeps the inode alive.
	file, err := os.Open(d.filePath)
	if err != nil {
		return nil, fmt.Errorf("failed to open body cache file for replay: %w", err)
	}
	opened, sourceErr := d.file.Stat()
	replay, replayErr := file.Stat()
	if sourceErr != nil || replayErr != nil || !os.SameFile(opened, replay) || replay.Size() != d.size {
		_ = file.Close()
		return nil, fmt.Errorf("body cache file changed before replay")
	}
	return file, nil
}

func (d *diskStorage) Size() int64 {
	return d.size
}

func (d *diskStorage) IsDisk() bool {
	return true
}

// CreateBodyStorage 根据数据大小创建合适的存储
func CreateBodyStorage(data []byte) (BodyStorage, error) {
	if storage := cacheBodyOnDisk(int64(len(data)), bodyBlocks{{data: data}}); storage != nil {
		return storage, nil
	}
	return newMemoryStorage(data), nil
}

// Buffered requests can safely fall back to memory on a failed cache write.
// Check the actual size, including for decompressed and chunked requests.
func cacheBodyOnDisk(size int64, blocks bodyBlocks) *diskStorage {
	if !ShouldUseDiskCache(size) {
		return nil
	}
	storage, err := newDiskStorage(blocks)
	if err != nil {
		SysError(fmt.Sprintf("failed to create disk storage, falling back to memory: %v", err))
		return nil
	}
	return storage
}

// CreateBodyStorageFromReader 从 Reader 创建存储（用于大请求的流式处理）
func CreateBodyStorageFromReader(reader io.Reader, contentLength int64, maxBytes int64) (BodyStorage, error) {
	limited := &io.LimitedReader{R: reader, N: maxBytes + 1}
	if limited.N <= 0 {
		return nil, ErrRequestBodyTooLarge
	}

	// 如果启用了磁盘缓存且内容长度超过阈值，直接使用磁盘存储
	if contentLength > 0 && ShouldUseDiskCache(contentLength) {
		storage, err := newDiskStorageFromReader(limited)
		if err != nil {
			if IsRequestBodyTooLargeError(err) {
				return nil, err
			}
			// 磁盘存储失败，reader 已被消费，无法安全回退
			// 直接返回错误而非尝试回退（因为 reader 数据已丢失）
			return nil, fmt.Errorf("disk storage creation failed: %w", err)
		}
		IncrementDiskCacheHits()
		return storage, nil
	}

	// Unknown and small requests start in bounded blocks. Their actual
	// size can cross the cache threshold while the body is still arriving.
	storage, err := readBlockStorage(limited)
	if err != nil {
		return nil, err
	}
	// 如果最终使用内存存储，记录内存缓存命中
	if !storage.IsDisk() {
		IncrementMemoryCacheHits()
	} else {
		IncrementDiskCacheHits()
	}
	return storage, nil
}

type bodyBlock struct {
	start int64
	data  []byte
}

// bodyBlocks is immutable after ingestion. Independent section readers
// support both full replay and direct range reads of large media fields.
type bodyBlocks []bodyBlock

type blockReader struct{ *io.SectionReader }

func (blockReader) Close() error { return nil }

func (blocks bodyBlocks) ReadAt(dst []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("negative body offset")
	}
	i := sort.Search(len(blocks), func(i int) bool {
		return blocks[i].start+int64(len(blocks[i].data)) > off
	})
	n := 0
	for ; i < len(blocks) && n < len(dst); i++ {
		block := blocks[i]
		copied := copy(dst[n:], block.data[off-block.start:])
		off += int64(copied)
		n += copied
	}
	if n < len(dst) {
		return n, io.EOF
	}
	return n, nil
}

func readBlockStorage(src *io.LimitedReader) (BodyStorage, error) {
	var blocks bodyBlocks
	var size int64
	var disk *diskStorage
	var scratch []byte
	cache := GetDiskCacheConfig()
	tryDisk := cache.Enabled
	threshold := int64(cache.ThresholdMB) << 20
	defer func() {
		// Keep ownership here until a complete body is handed off.
		if disk != nil {
			_ = disk.Close()
		}
	}()
	for {
		// A chunked upload may be a small text request. Start at the same
		// size as io.ReadAll. Once cached, reuse one upload buffer.
		var block []byte
		if disk == nil {
			block = make([]byte, min(max(512, size), 256<<10, src.N))
		} else {
			block = scratch[:min(int64(len(scratch)), src.N)]
		}
		filled := 0
		var err error
		for filled < len(block) && err == nil {
			var n int
			n, err = src.Read(block[filled:])
			filled += n
		}
		if err != nil && err != io.EOF {
			return nil, err
		}
		if src.N == 0 {
			return nil, ErrRequestBodyTooLarge
		}
		if size == 0 && err == io.EOF {
			return CreateBodyStorage(block[:filled])
		}
		if filled > 0 && disk != nil {
			if disk.appendUpload(block[:filled]) {
				size += int64(filled)
				filled = 0
			} else {
				// Only the successfully committed prefix belongs to disk.
				// Recover it before keeping this entire block, including
				// any bytes from a partial write, exactly once in memory.
				prefix, readErr := disk.Bytes()
				if readErr != nil {
					return nil, fmt.Errorf("restore body cache prefix: %w", readErr)
				}
				_ = disk.Close()
				disk = nil
				blocks = bodyBlocks{{data: prefix}}
			}
		}
		if filled > 0 {
			blocks = append(blocks, bodyBlock{start: size, data: block[:filled]})
			size += int64(filled)
		}
		if err == io.EOF {
			break
		}
		if tryDisk && size >= threshold {
			// Try once. If the cache cannot accept the prefix, retain
			// the original blocks for the remainder of this upload.
			tryDisk = false
			if disk = cacheBodyOnDisk(size, blocks); disk != nil {
				blocks = nil
				scratch = block
				if len(scratch) < 256<<10 {
					scratch = make([]byte, min(256<<10, src.N))
				}
			}
		}
	}
	if disk != nil {
		// A cache cleanup can unlink the name during a stalled upload.
		// Restore from the original descriptor so replay never needs the
		// missing or replaced path.
		opened, err := disk.file.Stat()
		if err != nil || opened.Size() != size || !sameBodyFile(disk.filePath, opened) {
			data, err := disk.Bytes()
			if err != nil {
				return nil, fmt.Errorf("restore body cache after upload: %w", err)
			}
			return newMemoryStorage(data), nil
		}
		complete := disk
		disk = nil
		return complete, nil
	}
	if tryDisk {
		if storage := cacheBodyOnDisk(size, blocks); storage != nil {
			return storage, nil
		}
	}
	if len(blocks) == 1 {
		return newMemoryStorage(blocks[0].data), nil
	}
	IncrementMemoryBuffers(size)
	return &memoryStorage{size: size, blocks: blocks, reader: io.NewSectionReader(blocks, 0, size)}, nil
}

// appendUpload extends a private, still unpublished cache file. WriteAt
// leaves its replay cursor at zero and avoids counting a failed write.
func (d *diskStorage) appendUpload(data []byte) bool {
	if !IsDiskCacheAvailable(int64(len(data))) {
		return false
	}
	if _, err := d.file.WriteAt(data, d.size); err != nil {
		SysError(fmt.Sprintf("failed to extend disk storage, falling back to memory: %v", err))
		return false
	}
	d.size += int64(len(data))
	atomic.AddInt64(&diskCacheStats.CurrentDiskUsageBytes, int64(len(data)))
	return true
}

type replayableBodyReader struct {
	storage BodyStorage
}

func (r replayableBodyReader) Read(p []byte) (int, error) {
	return r.storage.Read(p)
}

func (r replayableBodyReader) Size() int64 {
	return r.storage.Size()
}

func (r replayableBodyReader) NewReader() (io.ReadCloser, error) {
	return r.storage.NewReader()
}

// NewReplayableBodyReader exposes the replay capabilities of storage without
// exposing io.Closer. This keeps ownership of the storage lifecycle with the
// caller instead of allowing net/http to close it as the request body.
func NewReplayableBodyReader(storage BodyStorage) ReplayableBody {
	return replayableBodyReader{storage: storage}
}

// CleanupOldCacheFiles 清理旧的缓存文件（用于启动时清理残留）
func CleanupOldCacheFiles() {
	// 使用统一的缓存管理
	CleanupOldDiskCacheFiles(5 * time.Minute)
}
