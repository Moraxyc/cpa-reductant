package engine

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/yetone/magpie/pkg/guard"
	"github.com/yetone/magpie/pkg/redact"
)

const (
	// Binary cache magic matching Magpie's pfound02 schema: stores SHA-256 text
	// hashes and span offsets/scores/labels only (never raw plaintext).
	diskCacheMagic = "pfound02"
	saveAfter      = 2 * time.Second
)

var errBadDiskCache = errors.New("invalid model disk cache")

func diskCachePath(dir string) string {
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "found-"+guard.Rev[:12]+".bin")
}

type diskCache struct {
	mu        sync.Mutex
	loadedDir string
	dirty     bool
	timer     *time.Timer
	savingMu  sync.Mutex
	wg        sync.WaitGroup
	lastErr   string
	onError   func(error)
}

func (d *diskCache) setOnError(fn func(error)) {
	d.mu.Lock()
	d.onError = fn
	d.mu.Unlock()
}

func (d *diskCache) lastError() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastErr
}

func (d *diskCache) loadOnce(dir string, cache *textLRU) {
	if dir == "" {
		return
	}
	d.mu.Lock()
	if d.loadedDir == dir {
		d.mu.Unlock()
		return
	}
	d.loadedDir = dir
	d.mu.Unlock()

	raw, err := os.ReadFile(diskCachePath(dir))
	if err != nil {
		return
	}
	entries, err := decodeDiskCache(raw)
	if err != nil {
		return
	}
	cache.seed(entries)
}

func (d *diskCache) scheduleSave(dir string, cache *textLRU) {
	if dir == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.dirty = true
	if d.timer != nil {
		return
	}
	d.wg.Add(1)
	d.timer = time.AfterFunc(saveAfter, func() {
		defer d.wg.Done()
		d.mu.Lock()
		d.timer = nil
		targetDir := d.loadedDir
		if targetDir == "" {
			targetDir = dir
		}
		dirty := d.dirty
		d.dirty = false
		d.mu.Unlock()
		if dirty {
			d.saveAndRecord(targetDir, cache)
		}
	})
}

func (d *diskCache) saveAndRecord(dir string, cache *textLRU) {
	err := d.writeFile(dir, cache)
	d.mu.Lock()
	onError := d.onError
	if err != nil {
		d.lastErr = err.Error()
	} else {
		d.lastErr = ""
	}
	d.mu.Unlock()
	if err != nil && onError != nil {
		onError(err)
	}
}

func (d *diskCache) flush(dir string, cache *textLRU) {
	d.mu.Lock()
	if d.timer != nil {
		if d.timer.Stop() {
			d.wg.Done()
		}
		d.timer = nil
	}
	targetDir := dir
	if targetDir == "" {
		targetDir = d.loadedDir
	}
	dirty := d.dirty
	d.dirty = false
	d.mu.Unlock()

	d.wg.Wait()
	if dirty && targetDir != "" {
		d.saveAndRecord(targetDir, cache)
	}
}

func (d *diskCache) reset() {
	d.mu.Lock()
	if d.timer != nil {
		if d.timer.Stop() {
			d.wg.Done()
		}
		d.timer = nil
	}
	d.loadedDir = ""
	d.dirty = false
	d.lastErr = ""
	d.mu.Unlock()
	d.wg.Wait()
}

func (d *diskCache) writeFile(dir string, cache *textLRU) error {
	path := diskCachePath(dir)
	if path == "" {
		return nil
	}
	d.savingMu.Lock()
	defer d.savingMu.Unlock()

	entries := cache.snapshotOldestFirst()
	if len(entries) == 0 {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data := encodeDiskCache(entries)
	tmp, err := os.CreateTemp(dir, "found-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmpName, path)
	}
	if err != nil {
		_ = os.Remove(tmpName)
	}
	return err
}

func encodeDiskCache(entries []lruEntry) []byte {
	size := len(diskCacheMagic) + 4
	for _, en := range entries {
		count := min(len(en.fs), 0xffff)
		size += 34
		for _, f := range en.fs[:count] {
			size += 13 + min(len(f.Label), 255)
		}
	}
	b := make([]byte, 0, size)
	b = append(b, diskCacheMagic...)
	b = binary.LittleEndian.AppendUint32(b, uint32(len(entries)))
	for _, en := range entries {
		b = append(b, en.k[:]...)
		count := min(len(en.fs), 0xffff)
		b = binary.LittleEndian.AppendUint16(b, uint16(count))
		for _, f := range en.fs[:count] {
			label := f.Label
			if len(label) > 255 {
				label = label[:255]
			}
			b = binary.LittleEndian.AppendUint32(b, uint32(f.Start))
			b = binary.LittleEndian.AppendUint32(b, uint32(f.End))
			b = binary.LittleEndian.AppendUint32(b, math.Float32bits(float32(f.Score)))
			b = append(b, byte(len(label)))
			b = append(b, label...)
		}
	}
	return b
}

func decodeDiskCache(b []byte) ([]lruEntry, error) {
	if !bytes.HasPrefix(b, []byte(diskCacheMagic)) {
		return nil, errBadDiskCache
	}
	p := b[len(diskCacheMagic):]
	if len(p) < 4 {
		return nil, io.ErrUnexpectedEOF
	}
	n := binary.LittleEndian.Uint32(p)
	p = p[4:]
	if n > uint32(len(b)/34) {
		return nil, errBadDiskCache
	}
	const spanHeaderBytes = 12
	labels := make(map[string]string)
	out := make([]lruEntry, 0, n)
	for range n {
		if len(p) < 34 {
			return nil, io.ErrUnexpectedEOF
		}
		var e lruEntry
		copy(e.k[:], p[:32])
		spans := int(binary.LittleEndian.Uint16(p[32:]))
		p = p[34:]
		if spans > len(p)/(spanHeaderBytes+1) {
			return nil, io.ErrUnexpectedEOF
		}
		if spans > 0 {
			e.fs = make([]redact.Found, 0, spans)
		}
		for range spans {
			if len(p) < spanHeaderBytes+1 {
				return nil, io.ErrUnexpectedEOF
			}
			start := binary.LittleEndian.Uint32(p)
			end := binary.LittleEndian.Uint32(p[4:])
			score := math.Float32frombits(binary.LittleEndian.Uint32(p[8:]))
			if !(score >= 0 && score <= 1) {
				return nil, errBadDiskCache
			}
			l := int(p[spanHeaderBytes])
			p = p[spanHeaderBytes+1:]
			if len(p) < l {
				return nil, io.ErrUnexpectedEOF
			}
			name := p[:l]
			p = p[l:]
			if start >= end {
				return nil, errBadDiskCache
			}
			label, ok := labels[string(name)]
			if !ok {
				label = string(name)
				labels[label] = label
			}
			e.fs = append(e.fs, redact.Found{
				Start: int(start),
				End:   int(end),
				Label: label,
				Score: float64(score),
			})
		}
		out = append(out, e)
	}
	if len(p) > 0 {
		return nil, errBadDiskCache
	}
	return out, nil
}
