package cache

import (
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/rclone/ranges"
	"github.com/pohcee/procy-cli/drive/internal/remote"
)

// Item is one file. Its lock is held while the disk is used, but never while the device is asked. Methods whose names
// start with _ release the lock for a while.
type Item struct {
	c          *Cache
	id         string
	data, meta string

	mu      sync.Mutex
	wake    chan struct{} // closed when something changed
	info    *info
	fd      *os.File
	opens   int
	writers int
	gone    bool // removed or replaced: it lives until the last program closes it
	held    int  // see Hold

	unqueued  bool // has changes, and no save is planned as a program is still writing
	lastWrite time.Time
	lastErr   error
	told      bool // a person knows that it can't be saved
	job       *job

	streams []*stream
	changes int  // how often it changed on the device while it was read
	sawn    bool // the cache knows that a program read this version
}

// Handle is an open file.
type Handle struct {
	it     *Item
	write  bool
	once   sync.Once
	end    int64 // of the last read
	ahead  int64 // how much to read at once
	endsMu sync.Mutex
}

var (
	// ErrGone: the file was deleted on the device or replaced, and the part that is asked for was never read.
	ErrGone = errors.New("the file isn't there any more")
	// ErrClosed: the drive is being unmounted.
	ErrClosed = errors.New("the drive is closed")

	errStopped = errors.New("not needed any more")
)

func (c *Cache) newItem(id string, i *info) *Item {
	data, meta := c.files(id)
	return &Item{c: c, id: id, data: data, meta: meta, info: i, wake: make(chan struct{})}
}

func (it *Item) signal() {
	close(it.wake)
	it.wake = make(chan struct{})
}

// _wait waits until something changed.
func (it *Item) _wait(ctx context.Context) error {
	wake := it.wake
	it.mu.Unlock()
	defer it.mu.Lock()
	select {
	case <-wake:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-it.c.ctx.Done():
		return ErrClosed
	}
}

// file returns the open data.
func (it *Item) file() (*os.File, error) {
	if it.fd != nil {
		return it.fd, nil
	}
	fd, err := openData(it.data)
	if err != nil {
		return nil, err
	}
	makeSparse(fd)
	if it.gone {
		_ = os.Remove(it.data)
	}
	it.fd = fd
	return fd, nil
}

func (it *Item) closeData() {
	if it.fd != nil {
		_ = it.fd.Close()
		it.fd = nil
	}
}

// unlink removes the files of an item that isn't needed any more. On all systems an open one can still be used.
func (it *Item) unlink() {
	if it.opens == 0 && it.job == nil {
		it.closeData()
	}
	_ = patiently(func() error { return os.Remove(it.data) })
	_ = patiently(func() error { return os.Remove(it.meta) })
}

// retire ends the life of an item that no path leads to any more.
func (it *Item) retire() {
	it.mu.Lock()
	defer it.mu.Unlock()
	it._stop()
	if it.gone {
		return
	}
	it.gone = true
	it.unqueued = false
	it.c.count(it, false)
	it.stopStreams()
	it.unlink()
	it.signal()
}

// discard drops the contents that can be had again.
func (it *Item) discard() {
	it.stopStreams()
	it.info.Parts = nil
	if it.fd != nil {
		_ = it.fd.Truncate(0)
	} else {
		_ = os.Remove(it.data)
	}
	it.signal()
}

// reset makes the item the version e of the file.
func (it *Item) reset(e *remote.Entry) {
	it.discard()
	it.info.From, it.info.Size, it.info.ModTime = VersionOf(e), e.Size, e.MTime
	it.sawn = false
}

// Open opens a file. now is what the device has, and nil if there is nothing: then the file is made.
func (c *Cache) Open(name string, now *remote.Entry, write bool) (*Handle, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, ErrClosed
	}
	k := c.key(name)
	it := c.items[k]
	if it == nil {
		i := &info{Name: name, Seq: c.next()}
		it = c.newItem(newID(), i)
		c.items[k] = it
	}
	it.mu.Lock()
	it.opens++
	if write {
		it.writers++
	}
	it.info.Used = time.Now()
	h := &Handle{it: it, write: write}
	create := now == nil && !it.info.Dirty
	if now != nil && !it.info.Dirty && !it.info.From.is(now) {
		it.reset(now)
	}
	c.mu.Unlock()
	var err error
	if create {
		it.info.From = nil
		_, err = it._begin(context.Background(), true, 0)
		if err == nil {
			it.info.ModTime = c.clock()
			it.touched()
		}
	}
	it.mu.Unlock()
	if err != nil {
		h.Close()
		c.Remove(name)
		return nil, err
	}
	return h, nil
}

// clock returns the time as the storage keeps it, so that it doesn't change when a file is saved.
func (c *Cache) clock() int64 {
	t := time.Now().UnixNano()
	return t - t%int64(c.o.TimeStep)
}

// Info returns how the file is now.
func (h *Handle) Info() Local {
	h.it.mu.Lock()
	defer h.it.mu.Unlock()
	return h.it.local()
}

// Close ends the use of the handle. If it was the last that may write, the file is saved soon.
func (h *Handle) Close() {
	h.once.Do(func() {
		it := h.it
		it.mu.Lock()
		defer it.mu.Unlock()
		it.opens--
		if h.write {
			it.writers--
		}
		if it.unqueued && it.writers == 0 {
			it.queue(it.c.o.SaveAfter)
		}
		if it.opens > 0 {
			return
		}
		it.stopStreams()
		if it.gone {
			it.unlink()
			return
		}
		if !it.info.Dirty {
			if it.changes >= tooMany {
				it.discard()
				it.changes = 0
			}
			it.info.Used = time.Now()
			if err := it.info.write(it.meta, false); err != nil {
				it.c.log.Warn("notes about a file", "err", err)
			}
			it.closeData()
		}
	})
}

// Sync returns when the changes are safe on this computer, and has them saved soon.
func (h *Handle) Sync() error {
	it := h.it
	it.mu.Lock()
	defer it.mu.Unlock()
	if it.gone || !it.info.Dirty {
		return nil
	}
	if it.info.Open {
		if err := it.finish(); err != nil {
			return err
		}
	}
	if it.unqueued {
		it.queue(it.c.o.SaveAfter)
	}
	return nil
}

// finish says that the contents are whole and on the disk.
func (it *Item) finish() error {
	fd, err := it.file()
	if err == nil {
		err = fd.Sync()
	}
	if err != nil {
		return err
	}
	it.info.Open = false
	if err := it.info.write(it.meta, true); err != nil {
		it.info.Open = true
		return err
	}
	return nil
}

// touched notes a change that was just made.
func (it *Item) touched() {
	it.lastWrite = time.Now()
	if it.gone {
		return
	}
	it.unqueued = true
	it.c.count(it, true)
}

// _begin makes the item ready for a change of the contents from off on. With drop all of them are thrown away.
func (it *Item) _begin(ctx context.Context, drop bool, off int64) (*os.File, error) {
	for {
		if it.job != nil {
			it._stop()
			continue
		}
		if !it.info.Dirty && !drop && !it.info.whole() {
			if err := it._fetch(ctx, ranges.Range{Pos: 0, Size: it.info.Size}, it.info.Size, true); err != nil {
				return nil, err
			}
			continue
		}
		break
	}
	fd, err := it.file()
	if err != nil {
		return nil, err
	}
	if it.gone {
		it.info.Dirty = true // so that reads don't ask the device
		return fd, it.cut(fd, drop)
	}
	if it.info.Dirty && it.info.Open {
		return fd, it.cut(fd, drop)
	}
	before := it.info.clone()
	if !it.info.Dirty {
		it.info.Dirty, it.info.Sent, it.info.SaveAs = true, nil, ""
		it.info.Base = it.info.From
		if drop || off < it.info.Size || it.info.From == nil {
			it._base()
		}
		it.info.Seq = it.c.next()
	}
	it.info.Open = true
	it.info.Contents++
	// The notes first: else a crash would leave contents that look as if they were the device's, or complete.
	if err := it.info.write(it.meta, before.Dirty); err != nil {
		it.info = before
		return nil, err
	}
	return fd, it.cut(fd, drop)
}

func (it *Item) cut(fd *os.File, drop bool) error {
	if !drop {
		return nil
	}
	it.stopStreams()
	if err := fd.Truncate(0); err != nil {
		return err
	}
	it.info.Size, it.info.Parts = 0, nil
	return nil
}

// _base finds out what somebody who overwrites the file believes to overwrite: what was last read.
func (it *Item) _base() {
	name := it.info.Name
	it.mu.Unlock()
	it.c.mu.Lock()
	var s seen
	if p := it.c.seenOf(name); p != nil {
		s = *p
	}
	it.c.mu.Unlock()
	it.mu.Lock()
	if s.at.IsZero() || it.info.From != nil && s.version == *it.info.From {
		return
	}
	if it.info.From == nil {
		return // it was deleted, so there is nothing to lose
	}
	if s.copy != "" {
		it.info.SaveAs, it.info.Base = s.copy, s.copyIs
		return
	}
	it.info.Base = &s.version
}

// WriteAt writes.
func (h *Handle) WriteAt(ctx context.Context, b []byte, off int64) (int, error) {
	if off < 0 {
		return 0, syscall.EINVAL
	}
	it := h.it
	for try := 0; ; try++ {
		n, err := it.writeAt(ctx, b, off)
		if err == nil || try > 0 || !diskFull(err) || !it.c.tidy(true) {
			return n, err
		}
	}
}

func (it *Item) writeAt(ctx context.Context, b []byte, off int64) (int, error) {
	it.mu.Lock()
	defer it.mu.Unlock()
	fd, err := it._begin(ctx, false, off)
	if err != nil {
		return 0, err
	}
	n, err := fd.WriteAt(b, off)
	if n > 0 {
		it.info.Size = max(it.info.Size, off+int64(n))
		it.info.setWhole()
	}
	if n > 0 || err == nil {
		it.info.ModTime = it.c.clock()
	}
	it.touched()
	return n, err
}

// Truncate sets the size.
func (h *Handle) Truncate(ctx context.Context, size int64) error {
	if size < 0 {
		return syscall.EINVAL
	}
	it := h.it
	it.mu.Lock()
	defer it.mu.Unlock()
	if it.info.Size == size && (size > 0 || it.info.Dirty) {
		return nil
	}
	fd, err := it._begin(ctx, size == 0, size)
	if err != nil {
		return err
	}
	err = fd.Truncate(size)
	if err == nil {
		it.info.Size = size
		it.info.setWhole()
		it.info.ModTime = it.c.clock()
	}
	it.touched()
	return err
}

// ReadAt reads. At the end of the file it returns io.EOF.
func (h *Handle) ReadAt(ctx context.Context, b []byte, off int64) (int, error) {
	it := h.it
	h.endsMu.Lock()
	if off == h.end && h.ahead > 0 {
		h.ahead = min(h.ahead+int64(len(b)), mostAhead)
	} else {
		h.ahead = leastAhead
	}
	ahead := h.ahead
	h.endsMu.Unlock()

	it.mu.Lock()
	n, err := it._readAt(ctx, b, off, ahead)
	saw := err == nil && !it.info.Dirty && !it.sawn && !it.gone && it.info.From != nil && n > 0
	var name string
	var v Version
	if saw {
		it.sawn = true
		name, v = it.info.Name, *it.info.From
	}
	it.mu.Unlock()
	if saw {
		it.c.saw(name, v)
	}
	h.endsMu.Lock()
	h.end = off + int64(n)
	h.endsMu.Unlock()
	if err == nil && n < len(b) {
		err = io.EOF
	}
	return n, err
}

func (it *Item) _readAt(ctx context.Context, b []byte, off, ahead int64) (int, error) {
	for {
		size := it.info.Size
		if off < 0 || off >= size || len(b) == 0 {
			return 0, nil
		}
		want := ranges.Range{Pos: off, Size: min(int64(len(b)), size-off)}
		if !it.info.Dirty && !it.info.Parts.Present(want) {
			if err := it._fetch(ctx, want, ahead, false); err != nil {
				return 0, err
			}
			continue
		}
		fd, err := it.file()
		if err != nil {
			return 0, err
		}
		n, err := fd.ReadAt(b[:want.Size], off)
		if errors.Is(err, io.EOF) {
			err = nil
			if int64(n) < want.Size { // somebody cut the file in the cache
				if it.info.Dirty {
					return n, syscall.EIO
				}
				it.discard()
				continue
			}
		}
		if err == nil && !it.info.Dirty && !it.gone {
			it.prefetch(off+int64(n), ahead)
		}
		return n, err
	}
}

// Reading from the device.
const (
	wholeUpTo  = 4 << 20 // smaller files are read in one go
	leastAhead = 512 << 10
	mostAhead  = 64 << 20
	maxStreams = 4
	tooMany    = 3 // changes, for a file that is written all the time
)

// stream is one read from the device into the cache.
type stream struct {
	pos, end int64
	cancel   context.CancelFunc
	stopped  bool
	err      error
	used     time.Time
}

func (it *Item) stopStreams() {
	for _, s := range it.streams {
		s.stopped = true
		s.cancel()
	}
	it.streams = nil
}

func (it *Item) streamFor(pos int64) *stream {
	for _, s := range it.streams {
		if s.pos <= pos && pos < s.end && pos-s.pos <= wholeUpTo {
			return s
		}
	}
	return nil
}

// prefetch reads on before a program asks for what follows.
func (it *Item) prefetch(pos, ahead int64) {
	if ahead <= leastAhead || len(it.streams) >= maxStreams {
		return
	}
	end := min(pos+ahead/2, it.info.Size)
	if m := it.info.Parts.FindMissing(ranges.Range{Pos: pos, Size: end - pos}); end > pos && !m.IsEmpty() && it.streamFor(m.Pos) == nil {
		for _, s := range it.streams {
			if s.pos <= m.Pos && m.Pos < s.end {
				return
			}
		}
		it.stream(m.Pos, ahead)
	}
}

// stream starts to read from pos on, up to what is here already.
func (it *Item) stream(pos, length int64) *stream {
	size := it.info.Size
	if size <= wholeUpTo {
		length = size
	}
	m, _, _ := it.info.Parts.Find(ranges.Range{Pos: pos, Size: min(max(length, leastAhead), size-pos)})
	ctx, cancel := context.WithCancel(it.c.ctx)
	s := &stream{pos: pos, end: m.End(), cancel: cancel, used: time.Now()}
	if len(it.streams) >= maxStreams {
		old := slices.MinFunc(it.streams, func(a, b *stream) int { return a.used.Compare(b.used) })
		old.stopped = true
		old.cancel()
		it.drop(old)
	}
	it.streams = append(it.streams, s)
	var expect *remote.Expect
	if it.changes < tooMany {
		expect = it.info.From.expect()
	}
	name := it.info.Name
	it.c.work.Go(func() {
		defer cancel()
		var here int64
		_, err := it.c.r.Read(ctx, name, s.pos, s.end-s.pos, expect, func(b []byte) error {
			here += int64(len(b))
			return it.came(s, b)
		})
		if it.c.o.MaxSize > 0 && it.c.used.Add(here) > it.c.o.MaxSize {
			select {
			case it.c.full <- struct{}{}:
			default:
			}
		}
		it.mu.Lock()
		defer it.mu.Unlock()
		it.drop(s)
		if err == nil && s.pos < s.end && !s.stopped {
			// It ended early, so it is shorter now.
			err = &remote.Error{Code: remote.CodeChanged}
		}
		s.err = err
		it.signal()
	})
	return s
}

func (it *Item) drop(s *stream) {
	it.streams = slices.DeleteFunc(it.streams, func(x *stream) bool { return x == s })
}

// came writes what came from the device into the cache.
func (it *Item) came(s *stream, b []byte) error {
	for try := 0; ; try++ {
		it.mu.Lock()
		if s.stopped {
			it.mu.Unlock()
			return errStopped
		}
		fd, err := it.file()
		if err == nil {
			_, err = fd.WriteAt(b, s.pos)
		}
		if err == nil {
			it.info.Parts.Insert(ranges.Range{Pos: s.pos, Size: int64(len(b))})
			s.pos += int64(len(b))
			it.signal()
		}
		it.mu.Unlock()
		if err == nil || try > 0 || !diskFull(err) || !it.c.tidy(true) {
			return err
		}
	}
}

// _fetch waits until a part is here, or something about the file changed. all is for one that will be changed.
func (it *Item) _fetch(ctx context.Context, want ranges.Range, ahead int64, all bool) error {
	if it.gone {
		return ErrGone
	}
	if it.c.ctx.Err() != nil {
		return ErrClosed
	}
	if all && it.changes >= tooMany {
		it.changes = tooMany - 1 // a file that is changed must be one version as a whole
	}
	m := it.info.Parts.FindMissing(want)
	if m.IsEmpty() {
		return nil
	}
	s := it.streamFor(m.Pos)
	if s == nil {
		s = it.stream(m.Pos, max(ahead, m.Size))
	}
	s.used = time.Now()
	if err := it._wait(ctx); err != nil {
		return err
	}
	if s.err == nil || s.stopped {
		return nil
	}
	switch remote.Code(s.err) {
	case remote.CodeChanged, remote.CodeNotFound:
	default:
		return s.err
	}
	// The file isn't what it was.
	name, from := it.info.Name, it.info.From
	it.mu.Unlock()
	e, err := it.c.r.Stat(ctx, name)
	if it.c.o.Stale != nil {
		it.c.o.Stale(name)
	}
	it.mu.Lock()
	if it.info.Dirty || it.gone || it.info.Name != name || it.info.From != from {
		return nil // somebody else took care of it
	}
	switch {
	case remote.Code(err) == remote.CodeNotFound:
		return ErrGone
	case err != nil:
		return err
	case e.Dir:
		return syscall.EISDIR
	}
	if it.changes++; all && it.changes >= tooMany {
		it.changes = 0
		return &remote.Error{Code: remote.CodeInUse, Message: "The file changes all the time on the device."}
	}
	it.reset(e)
	return nil
}
