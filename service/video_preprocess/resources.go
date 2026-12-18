package video_preprocess

import (
	"context"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"

	"github.com/QuantumNous/new-api/common"
)

// Downloading jobs retain their admission leases, but neither a transfer nor
// a wait for a download slot competes for a decoder. Snapshot both counts
// together. A command already in flight keeps its threads until it exits.
func (p *Processor) decoderThreads(ceiling int) int {
	if ceiling <= 1 {
		return 1
	}
	p.queue.mu.Lock()
	jobs := p.queue.running - int(p.downloadJobs.Load())
	p.queue.mu.Unlock()
	if jobs <= 1 {
		return ceiling
	}
	// Avoid losing a whole thread on slight oversubscription.
	share := (runtime.GOMAXPROCS(0) + jobs/2) / jobs
	return min(ceiling, max(1, share))
}

// acquireDownload bounds all HEAD/Range/GET activity for this processor. Tasks
// already own a preprocessing lease, so download waiters cannot form an
// unbounded second queue. A request retains its configuration snapshot.
func (p *Processor) acquireDownload(ctx context.Context, limit int) (func(), error) {
	if limit < 1 {
		return nil, invalidConfig("remote download concurrency must be positive")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// Keep waiters counted across wakeups. On success, the release
	// callback takes ownership until the transfer finishes.
	p.downloadJobs.Add(1)
	acquired := false
	defer func() {
		if !acquired {
			p.downloadJobs.Add(-1)
		}
	}()
	for {
		if err := timeoutOrCancel(ctx); err != nil {
			return nil, err
		}
		p.downloadMu.Lock()
		if p.activeDownloads < limit {
			p.activeDownloads++
			p.downloadMu.Unlock()
			acquired = true
			return sync.OnceFunc(func() {
				p.downloadMu.Lock()
				defer p.downloadMu.Unlock()
				p.activeDownloads--
				p.downloadJobs.Add(-1)
				if p.downloadChanged != nil {
					close(p.downloadChanged)
					p.downloadChanged = nil
				}
			}), nil
		}
		if p.downloadChanged == nil {
			p.downloadChanged = make(chan struct{})
		}
		changed := p.downloadChanged
		p.downloadMu.Unlock()
		select {
		case <-ctx.Done():
			return nil, timeoutOrCancel(ctx)
		case <-changed:
		}
	}
}

// Large video requests that must wait spill even if the gateway cache is off.
// Ordinary text/image requests never reach this path.
const videoBodyMemoryLimit = 8 << 20

// reserveStorage covers the maximum additional files of a stage, not just its
// current usage. Counting existing files as well as outstanding reservations is
// deliberately conservative: concurrent writes and abandoned workspaces cannot
// overcommit the business cap. ENOSPC from unrelated writers still propagates.
func (p *Processor) reserveStorage(ctx context.Context, cfg EngineConfig, bytes int64) (func(), error) {
	if err := timeoutOrCancel(ctx); err != nil {
		return nil, err
	}
	p.resourceMu.Lock()
	defer p.resourceMu.Unlock()
	if err := timeoutOrCancel(ctx); err != nil {
		return nil, err
	}
	capacity := cfg.Admission.TempStorageCapacity
	if bytes < 0 || bytes > math.MaxInt64-p.reservedStorageBytes {
		return nil, newError(CodeStorageExhausted, "temporary storage reservation exceeds its limit")
	}
	reserved := p.reservedStorageBytes + bytes
	if capacity > 0 && reserved > capacity {
		return nil, newError(CodeStorageExhausted, "temporary storage reservation exceeds its limit")
	}
	if err := os.MkdirAll(cfg.Media.TempRoot, 0700); err != nil {
		return nil, wrapError(CodeStorageFailed, "temporary storage unavailable", err)
	}
	if capacity > 0 {
		if _, err := scanTempBytes(ctx, cfg.Media.TempRoot, capacity-reserved); err != nil {
			return nil, err
		}
	}
	var disk syscall.Statfs_t
	if err := syscall.Statfs(cfg.Media.TempRoot, &disk); err != nil {
		return nil, wrapError(CodeStorageFailed, "temporary storage unavailable", err)
	}
	if err := timeoutOrCancel(ctx); err != nil {
		return nil, err
	}
	// Compare in blocks to avoid overflowing the reported free byte count.
	// Leave a small margin for metadata and concurrent system work.
	required := uint64(reserved) + (16 << 20)
	if disk.Bsize <= 0 || (required-1)/uint64(disk.Bsize) >= disk.Bavail {
		return nil, newError(CodeDiskStorageExhausted, "insufficient free temporary storage")
	}
	p.reservedStorageBytes = reserved
	return sync.OnceFunc(func() {
		p.resourceMu.Lock()
		p.reservedStorageBytes -= bytes
		p.resourceMu.Unlock()
	}), nil
}

func (p *Processor) actualTempBytes(root string) int64 {
	total, _ := scanTempBytes(context.Background(), root, math.MaxInt64)
	return total
}

// Scan live, queued and abandoned workspaces, including those of other
// processes sharing this mount. Reservations need only the first overage.
func scanTempBytes(ctx context.Context, root string, limit int64) (int64, error) {
	dir, err := os.Open(root)
	if err != nil {
		return 0, wrapError(CodeStorageFailed, "temporary storage unavailable", err)
	}
	defer dir.Close()
	var total int64
	for {
		if err := timeoutOrCancel(ctx); err != nil {
			return total, err
		}
		entries, err := dir.ReadDir(128)
		for _, entry := range entries {
			if !entry.IsDir() || !strings.HasPrefix(entry.Name(), workspacePrefix) {
				continue
			}
			ws := workspace{dir: filepath.Join(root, entry.Name())}
			size, err := ws.bytesOnDisk(ctx, limit-total)
			total += size
			if err != nil {
				return total, err
			}
		}
		if err == io.EOF {
			return total, nil
		}
		if err != nil {
			return total, wrapError(CodeStorageFailed, "temporary storage unavailable", err)
		}
	}
}

func (p *Processor) spoolVideoBody(ctx context.Context, cfg EngineConfig, storage common.BodyStorage) error {
	if storage.Size() < videoBodyMemoryLimit && !storage.IsDisk() {
		return nil
	}
	release, err := p.reserveStorage(ctx, cfg, storage.Size())
	if err != nil {
		return err
	}
	var ws *workspace
	cleanup := func() { _ = ws.Cleanup(); release() }
	transferred := false
	defer func() {
		if !transferred {
			cleanup()
		}
	}()
	ws, err = newWorkspace(cfg.Media.TempRoot)
	if err != nil {
		return err
	}
	if err := common.SpillBodyStorage(ctx, storage, ws.dir, cleanup); err != nil {
		if ctxErr := timeoutOrCancel(ctx); ctxErr != nil {
			return ctxErr
		}
		return wrapError(CodeStorageFailed, "failed to spool video request", err)
	}
	transferred = true
	return nil
}
