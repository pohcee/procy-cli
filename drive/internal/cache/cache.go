// Package cache keeps files of a drive on this computer: parts of those that are read, and all of those that were changed,
// until the server has confirmed that they are saved.
package cache

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/rclone/diskusage"
	"github.com/pohcee/procy-cli/drive/internal/remote"
)

// Remote is the drive on the server. *remote.Client is one.
type Remote interface {
	Stat(ctx context.Context, path string) (*remote.Entry, error)
	Read(ctx context.Context, path string, off, length int64, expect *remote.Expect, each func([]byte) error) (*remote.Entry, error)
	Put(ctx context.Context, path string, size, mtime int64, expect *remote.Expect, from io.ReaderAt) (*remote.Entry, error)
	SetTime(ctx context.Context, path string, mtime int64, expect *remote.Expect) (*remote.Entry, error)
	Mkdir(ctx context.Context, path string) error
	Remove(ctx context.Context, path string, dir bool) error
	RemoveIf(ctx context.Context, path string, expect *remote.Expect) error
	WaitConnected(ctx context.Context) error
}

// Kinds of a Notice.
const (
	NoticeConflict  = "conflict"  // somebody else changed the file; ours is in Copy
	NoticeOther     = "other"     // ours has the name; what somebody else made of the file is in Copy
	NoticeRecovered = "recovered" // found half written after a crash, saved as Copy, or under its own name if that is ""
	NoticeFailed    = "failed"    // can't be saved now, and is tried again
	NoticeFolder    = "folder"    // can't be listed, for a reason that only the server's message explains
	NoticeLost      = "lost"      // notes or contents were damaged; what is left is in Copy, on this computer
)

// Notice is something that a person has to know.
type Notice struct {
	Kind string    `json:"kind"`
	Path string    `json:"path"`
	Copy string    `json:"copy,omitempty"`
	Err  string    `json:"err,omitempty"`
	At   time.Time `json:"at"`
}

// Options of New.
type Options struct {
	Dir      string
	Computer string        // in the names of conflict copies
	FoldCase bool          // names that differ only in case are the same
	TimeStep time.Duration // what the storage keeps of modification times

	SaveAfter time.Duration // how long after the last change a closed file is saved
	IdleAfter time.Duration // the same for one that stays open
	Patience  time.Duration // before a file that a save was cut off from is believed to be somebody else's
	Retry     time.Duration // the first pause after a save that was refused
	Saves     int           // at once
	MaxAge    time.Duration // how long files stay that nobody uses
	MaxSize   int64         // of files that are only kept to be read again
	MinFree   int64         // on the disk, for which those are given up
	Reserve   int64         // on the disk, which programs can't fill, so that there is room to work with what they saved
	// SaveAfter, MaxAge, MaxSize and MinFree can be changed later with SetLimits.

	// The callbacks are called without any lock. They may be nil.
	Saved   func(path string, e *remote.Entry) // a file is on the device now
	Stale   func(path string)                  // a file there isn't what we thought
	Unsaved func(files int, bytes int64)
	Notice  func(Notice)
	Log     *slog.Logger
}

// Cache is the files of one drive. Only one program at a time may use its folder.
type Cache struct {
	o    Options
	r    Remote
	dir  string
	log  *slog.Logger
	ctx  context.Context
	stop context.CancelFunc
	work sync.WaitGroup

	limits   atomic.Pointer[Limits]
	slots    chan struct{} // for saves
	settling chan *settling
	used     atomic.Int64 // bytes, about
	seq      atomic.Int64
	failures atomic.Int64 // failed saves: Flush counts those after it began (the clock of Windows is too coarse for that)
	tell     chan struct{}
	full     chan struct{} // too much is here

	mu     sync.Mutex // before that of an Item
	items  map[string]*Item
	seen   map[string]*seen
	copies map[string]string // the keys of conflict copies, with that of the file
	// withheld are the files that are there only until another one is saved.
	withheld  map[string]withheld
	unwritten map[string]struct{}      // of seen
	hurry     chan struct{}            // closed when all has to be saved at once
	changing  map[string]chan struct{} // see alone
	closed    bool

	dirtyMu sync.Mutex // after all others
	dirty   map[*Item]int64

	write   chan struct{} // there are unwritten
	seenMu  sync.Mutex    // before mu
	seenLog *os.File
	lines   int // of it
}

// New opens a cache, and saves what was left in it.
func New(r Remote, o Options) (*Cache, error) {
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.TimeStep <= 0 {
		o.TimeStep = time.Nanosecond
	}
	if o.Saves <= 0 {
		o.Saves = 8
	}
	if o.IdleAfter <= 0 {
		o.IdleAfter = 30 * time.Second
	}
	if o.Patience <= 0 {
		o.Patience = 2 * time.Second
	}
	if o.Retry <= 0 {
		o.Retry = 5 * time.Second
	}
	c := &Cache{
		o: o, r: r, dir: filepath.Join(o.Dir, "files"), log: o.Log, slots: make(chan struct{}, o.Saves), settling: make(chan *settling, maxGroup), tell: make(chan struct{}, 1), full: make(chan struct{}, 1),
		items: map[string]*Item{}, seen: map[string]*seen{}, copies: map[string]string{}, withheld: map[string]withheld{},
		unwritten: map[string]struct{}{}, hurry: make(chan struct{}), changing: map[string]chan struct{}{}, dirty: map[*Item]int64{}, write: make(chan struct{}, 1),
	}
	c.limits.Store(&Limits{SaveAfter: o.SaveAfter, MaxAge: o.MaxAge, MaxSize: o.MaxSize, MinFree: o.MinFree})
	c.ctx, c.stop = context.WithCancel(context.Background())
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return nil, err
	}
	if err := c.loadSeen(); err != nil {
		return nil, err
	}
	if err := c.load(); err != nil {
		return nil, err
	}
	if err := os.WriteFile(c.marker(), nil, 0o600); err != nil {
		return nil, err
	}
	c.work.Go(c.report)
	c.work.Go(c.keepSettling)
	c.work.Go(c.keepSeen)
	c.work.Go(c.keepTidy)
	return c, nil
}

// Limits are the options of a cache that can change while it is used.
type Limits struct {
	SaveAfter time.Duration
	MaxAge    time.Duration
	MaxSize   int64
	MinFree   int64
}

// SetLimits changes them. Files that are kept longer or are more than they allow now go soon.
func (c *Cache) SetLimits(l Limits) {
	c.limits.Store(&l)
	select {
	case c.full <- struct{}{}:
	default:
	}
}

func (c *Cache) lim() *Limits { return c.limits.Load() }

// Limits returns those in use.
func (c *Cache) Limits() Limits { return *c.lim() }

// Used returns about how many bytes the files of the cache take on the disk, as last counted.
func (c *Cache) Used() int64 { return c.used.Load() }

// Left returns how many files in a folder of a cache, which no program uses now, aren't saved.
func Left(dir string) (n int) {
	names, _ := filepath.Glob(filepath.Join(dir, "files", "*"+infoSuffix))
	for _, name := range names {
		if i, err := readInfo(name); err == nil && i.Dirty || err != nil && !exists(strings.TrimSuffix(name, infoSuffix)+cleanSuffix) {
			n++
		}
	}
	return n
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// DeleteClean deletes what a cache, which no program uses now, has only to be read again.
func DeleteClean(dir string) {
	marks, _ := filepath.Glob(filepath.Join(dir, "files", "*"+cleanSuffix))
	for _, mark := range marks {
		id := strings.TrimSuffix(mark, cleanSuffix)
		if i, err := readInfo(id + infoSuffix); err == nil && i.Dirty {
			continue
		}
		if err := os.Remove(id + dataSuffix); err == nil || errors.Is(err, os.ErrNotExist) {
			_ = os.Remove(id + infoSuffix)
			_ = os.Remove(mark)
		}
	}
}

// marker is there while a cache is open. If New finds it, the program or the computer crashed.
func (c *Cache) marker() string { return filepath.Join(c.o.Dir, "open") }

// Close ends all work. What isn't saved stays for the next New.
func (c *Cache) Close() {
	c.mu.Lock()
	c.closed = true
	items := c.all()
	aside := map[*Item]bool{} // no path leads to them
	for id, it := range c.items {
		aside[it] = id == it.id
	}
	c.mu.Unlock()
	c.stop()
	for _, it := range items { // so that all see that it stopped
		it.mu.Lock()
		it.mu.Unlock() //nolint:staticcheck // SA2001: see above
	}
	c.work.Wait()
	clean := true
	for _, it := range items {
		it.mu.Lock()
		it.stopStreams()
		if !it.gone {
			var err error
			if it.info.Dirty && it.info.Open && it.writers == 0 {
				err = it.finish()
			} else {
				err = it.jot()
			}
			clean = clean && err == nil
		}
		it.closeData()
		if aside[it] && !it.gone && !it.info.Dirty {
			it.gone = true
			it.unlink()
		}
		it.mu.Unlock()
	}
	if err := c.writeSeen(true); err != nil {
		c.log.Error("notes about what was read", "err", err)
	}
	if c.seenLog != nil {
		_ = c.seenLog.Close()
	}
	if clean {
		_ = os.Remove(c.marker())
	}
}

// keepSeen writes what programs have read soon after that.
func (c *Cache) keepSeen() {
	for {
		select {
		case <-c.write:
		case <-c.ctx.Done():
			return
		}
		if err := c.writeSeen(false); err != nil {
			c.log.Error("notes about what was read", "err", err)
		}
	}
}

// all returns the items. Called with the lock.
func (c *Cache) all() []*Item {
	items := make([]*Item, 0, len(c.items))
	for _, it := range c.items {
		items = append(items, it)
	}
	return items
}

func (c *Cache) key(name string) string {
	if c.o.FoldCase {
		return strings.ToLower(name)
	}
	return name
}

func (c *Cache) next() int64 { return c.seq.Add(1) }

// Next returns a higher number each time, to tell what was first.
func (c *Cache) Next() int64 { return c.next() }

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// load reads what an earlier run left.
func (c *Cache) load() error {
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return err
	}
	_, err = os.Stat(c.marker())
	crashed := err == nil
	// The clock may have been set back since.
	c.seq.Store(time.Now().UnixNano())
	here := map[string]bool{}
	for _, e := range entries {
		here[e.Name()] = true
	}
	for name := range here {
		id, kind := strings.TrimSuffix(name, filepath.Ext(name)), filepath.Ext(name)
		switch {
		case kind == infoSuffix:
			c.loadItem(id, crashed, here[id+cleanSuffix])
		case here[id+infoSuffix] && (kind == dataSuffix || kind == cleanSuffix):
		case kind == cleanSuffix || kind == dataSuffix && here[id+cleanSuffix]:
			c.drop(id)
		case kind == dataSuffix:
			c.setAside(id, "", errors.New("there are no notes about it"))
		default:
			_ = os.Remove(filepath.Join(c.dir, name)) // a half-written note
		}
	}
	for _, it := range c.unsavedItems() { // only now, as a save changes what is read above
		it.mu.Lock()
		it.queue(0)
		it.mu.Unlock()
	}
	return nil
}

// drop deletes the files of an item, the notes last.
func (c *Cache) drop(id string) {
	data, meta := c.files(id)
	if err := os.Remove(data); err != nil && !errors.Is(err, os.ErrNotExist) {
		c.log.Warn("a file that isn't needed any more stays", "err", err)
		return
	}
	_ = os.Remove(meta)
	_ = os.Remove(filepath.Join(c.dir, id+cleanSuffix))
}

func (c *Cache) loadItem(id string, crashed, marked bool) {
	data, meta := c.files(id)
	i, err := readInfo(meta)
	if err != nil {
		if marked {
			c.drop(id)
		} else {
			c.setAside(id, "", err)
		}
		return
	}
	c.seq.Store(max(c.seq.Load(), i.Seq, i.Contents))
	st, err := os.Stat(data)
	if err != nil {
		if i.Dirty && i.Size > 0 {
			c.setAside(id, i.Name, err)
			return
		}
		st = nil
	}
	if !i.Dirty {
		if crashed && !marked && st != nil && st.Size() > 0 {
			c.setAside(id, i.Name, errors.New("the notes about it are older than it is"))
			return
		}
		// After a power cut the contents may not be what the notes say.
		if crashed || st == nil || st.Size() != i.Size || c.lim().MaxAge > 0 && time.Since(i.Used) > c.lim().MaxAge {
			c.drop(id)
			return
		}
	} else {
		size := int64(0)
		if st != nil {
			size = st.Size()
		}
		if i.Open || size != i.Size {
			i.Open, i.Size = false, size
			i.setWhole()
			i.recover()
			if size == 0 { // it was only just opened
				c.drop(id)
				return
			}
			if err := i.write(meta, true); err != nil {
				c.log.Error("notes about a file", "err", err)
			}
		}
	}
	it := c.newItem(id, i)
	it.marked = marked
	if i.Dirty && marked {
		it.marked = false
		_ = os.Remove(it.markFile())
	} else if !i.Dirty {
		it.mark()
	}
	if old := c.items[c.key(i.Name)]; old != nil {
		newer, older := it, old
		if old.info.Seq > i.Seq {
			newer, older = old, it
		}
		c.items[c.key(i.Name)] = newer
		if older.info.Dirty {
			// It was being replaced when the program ended. Nobody can tell any more, so it isn't thrown away.
			if !older.info.Recovered {
				older.info.recover()
			}
			c.items[older.id] = older // no path has this key while it is saved
		} else {
			c.drop(older.id)
		}
	} else {
		c.items[c.key(i.Name)] = it
	}
	if i.Dirty {
		for _, a := range i.After {
			c.withheld[c.key(a.Name)] = withheld{it: it}
		}
		c.count(it, true)
	}
}

// setAside keeps what can't be understood where a person can find it.
func (c *Cache) setAside(id, name string, why error) {
	data, meta := c.files(id)
	st, err := os.Stat(data)
	if err != nil || st.Size() == 0 {
		c.drop(id)
		if name == "" || err == nil {
			return
		}
	}
	lost := filepath.Join(c.o.Dir, "lost")
	_ = os.MkdirAll(lost, 0o700)
	to := filepath.Join(lost, id+dataSuffix)
	if err == nil {
		if err := os.Rename(data, to); err != nil {
			c.log.Error("a damaged file can't be set aside", "err", err)
			return
		}
	}
	_ = os.Rename(meta, filepath.Join(lost, id+infoSuffix))
	c.log.Error("a file in the cache is damaged", "file", id, "err", why)
	c.notice(Notice{Kind: NoticeLost, Path: name, Copy: to, Err: why.Error()})
}

func (c *Cache) notice(n Notice) {
	n.At = time.Now()
	if c.o.Notice != nil {
		c.o.Notice(n)
	}
}

// count notes how much of an item isn't saved.
func (c *Cache) count(it *Item, dirty bool) {
	c.dirtyMu.Lock()
	if dirty {
		c.dirty[it] = it.info.Size
	} else {
		delete(c.dirty, it)
	}
	c.dirtyMu.Unlock()
	select {
	case c.tell <- struct{}{}:
	default:
	}
}

// Unsaved returns how much the device doesn't have yet.
func (c *Cache) Unsaved() (files int, bytes int64) {
	c.dirtyMu.Lock()
	defer c.dirtyMu.Unlock()
	for _, n := range c.dirty {
		bytes += n
	}
	return len(c.dirty), bytes
}

func (c *Cache) report() {
	for {
		select {
		case <-c.tell:
			if c.o.Unsaved != nil {
				c.o.Unsaved(c.Unsaved())
			}
		case <-c.ctx.Done():
			return
		}
	}
}

func (c *Cache) unsavedItems() []*Item {
	c.dirtyMu.Lock()
	defer c.dirtyMu.Unlock()
	items := make([]*Item, 0, len(c.dirty))
	for it := range c.dirty {
		items = append(items, it)
	}
	return items
}

// Pending is a file that isn't saved yet.
type Pending struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
	Err  string `json:"err,omitempty"` // of the last try
}

// Pending returns the files that aren't saved yet, sorted.
func (c *Cache) Pending() []Pending {
	var all []Pending
	for _, it := range c.unsavedItems() {
		it.mu.Lock()
		p := Pending{Path: it.info.target(), Size: it.info.Size}
		if it.lastErr != nil {
			p.Err = it.lastErr.Error()
		}
		it.mu.Unlock()
		all = append(all, p)
	}
	slices.SortFunc(all, func(a, b Pending) int { return strings.Compare(a.Path, b.Path) })
	return all
}

// Flush saves everything now, and waits until it is done or ctx ends. Files that programs still write to stay. If all
// that isn't saved was refused for good since Flush began, it returns ErrRefused.
func (c *Cache) Flush(ctx context.Context) error {
	c.mu.Lock()
	close(c.hurry)
	c.hurry = make(chan struct{})
	c.mu.Unlock()
	begin := c.failures.Load()
	for {
		all, refused := c.unsavedItems(), 0
		for _, it := range all {
			it.mu.Lock()
			if it.writers == 0 || !it.unqueued {
				it.queue(0)
			}
			if it.lastErr != nil && refusal(it.lastErr) && it.failedN > begin {
				refused++
			}
			it.mu.Unlock()
		}
		if n, _ := c.Unsaved(); n == 0 {
			return nil
		}
		if len(all) > 0 && refused == len(all) {
			return ErrRefused
		}
		select {
		case <-time.After(20 * time.Millisecond):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Local is a changed file as programs see it.
type Local struct {
	Name    string // the path
	Size    int64
	ModTime int64
}

func (it *Item) local() Local {
	return Local{Name: it.info.Name, Size: it.info.Size, ModTime: it.info.ModTime}
}

// Changed returns a file if it has changes that aren't on the device yet.
func (c *Cache) Changed(name string) (l Local, ok bool) {
	c.mu.Lock()
	it := c.items[c.key(name)]
	c.mu.Unlock()
	if it == nil {
		return l, false
	}
	it.mu.Lock()
	defer it.mu.Unlock()
	if !it.info.Dirty || it.gone {
		return l, false
	}
	return it.local(), true
}

// ChangedUnder tells whether a folder, or one in it, has changed files.
func (c *Cache) ChangedUnder(dir string) bool {
	for _, it := range c.unsavedItems() {
		it.mu.Lock()
		in := !it.gone && it.info.Dirty && strings.HasPrefix(c.key(it.info.Name), c.key(dir)+"/")
		it.mu.Unlock()
		if in {
			return true
		}
	}
	return false
}

// ChangedIn returns the changed files of a folder.
func (c *Cache) ChangedIn(dir string) (all []Local) {
	for _, it := range c.unsavedItems() {
		it.mu.Lock()
		if !it.gone && it.info.Dirty && c.key(parent(it.info.Name)) == c.key(dir) {
			all = append(all, it.local())
		}
		it.mu.Unlock()
	}
	return all
}

func parent(name string) string {
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		return name[:i]
	}
	return ""
}

// Key returns the same for all ways to write a path on the device.
func (c *Cache) Key(name string) string { return c.key(name) }

// Has tells whether contents of a file are here that may be out of date.
func (c *Cache) Has(name string) bool {
	c.mu.Lock()
	it := c.items[c.key(name)]
	c.mu.Unlock()
	if it == nil {
		return false
	}
	it.mu.Lock()
	defer it.mu.Unlock()
	return !it.info.Dirty && len(it.info.Parts) > 0
}

// Standing is where a file is.
type Standing int

// The standings.
const (
	OnDevice Standing = iota // the device has it, perhaps without the last changes
	OnlyHere                 // it is new, and no save of it was begun
	Unclear                  // it is new, and nobody knows what became of a save
)

// Standing tells whether the device has a file. The file should be on hold.
func (c *Cache) Standing(name string) Standing {
	c.mu.Lock()
	it := c.items[c.key(name)]
	c.mu.Unlock()
	if it == nil {
		return OnDevice
	}
	it.mu.Lock()
	defer it.mu.Unlock()
	switch {
	case !it.info.Dirty || it.info.Base != nil && it.info.SaveAs == "":
		return OnDevice
	case len(it.info.Sent) > 0:
		return Unclear
	}
	return OnlyHere
}

// Foreign tells whether now, which is what the device has, is somebody else's, and a save of the programs by would
// replace it without them knowing.
func (c *Cache) Foreign(ctx context.Context, name string, now *remote.Entry, by ...string) bool {
	if now == nil {
		return false
	}
	c.mu.Lock()
	it := c.items[c.key(name)]
	c.mu.Unlock()
	known := VersionOf(now)
	if it != nil {
		it.mu.Lock()
		i := it.info.clone()
		it.mu.Unlock()
		if i.Dirty {
			if i.Missed || i.SaveAs != "" {
				return true
			}
			if !i.Base.is(now) && !slices.ContainsFunc(i.Sent, func(s sent) bool { return s.arrived(now) }) {
				if damaged, err := c.damaged(ctx, name, now, i.Sent); err != nil || !damaged {
					return true
				}
			}
			// So the changes are based on it. Whether the programs by know it too is noted for what that was based on.
			if known = i.Over; known == nil {
				return false
			}
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.seen[c.key(name)]
	return s != nil && s.missed(*known, by...) != nil
}

// LeftBehind tells whether now is what an earlier save of ours has left under a name that the file no longer has.
func (c *Cache) LeftBehind(ctx context.Context, name string, now *remote.Entry) bool {
	var all []sent
	for _, it := range c.unsavedItems() {
		it.mu.Lock()
		for _, l := range it.info.Leftover {
			if c.key(l.Name) == c.key(name) {
				all = append(all, l.Sent...)
			}
		}
		it.mu.Unlock()
	}
	if slices.ContainsFunc(all, func(s sent) bool { return s.arrived(now) }) {
		return true
	}
	damaged, err := c.damaged(ctx, name, now, all)
	return err == nil && damaged
}

// inUse tells whether programs have changes in an item that the device doesn't have, or may still make some. Such an item
// is never given up for a save of another one: only a program that deletes or replaces the file itself can do that.
func (it *Item) inUse() bool {
	it.mu.Lock()
	defer it.mu.Unlock()
	return !it.gone && (it.info.Dirty || it.writers > 0)
}

// giveUp has an item make room for a save of another one under its name, which no program asked for. It returns false if
// the item has changes. A handle that could still make some gets an error then.
func (it *Item) giveUp() bool {
	it.mu.Lock()
	defer it.mu.Unlock()
	if it.info.Dirty && !it.gone {
		return false
	}
	it.replaced = true
	return true
}

// InUse tells whether a file here has changes that the device doesn't have, or is open to make some.
func (c *Cache) InUse(name string) bool {
	c.mu.Lock()
	it := c.items[c.key(name)]
	c.mu.Unlock()
	return it != nil && it.inUse()
}

// Hold stops the saves of a file, and of all in it if it is a folder, until release is called.
func (c *Cache) Hold(names ...string) (release func()) {
	var held []*Item
	c.mu.Lock()
	for k, it := range c.items {
		for _, name := range names {
			if key := c.key(name); k == key || strings.HasPrefix(k, key+"/") {
				held = append(held, it)
				break
			}
		}
	}
	c.mu.Unlock()
	for _, it := range held {
		it.mu.Lock()
		it.held++
		it._stop()
		it.mu.Unlock()
	}
	return func() {
		for _, it := range held {
			it.mu.Lock()
			if it.held--; it.held == 0 && it.info.Dirty && !it.unqueued {
				it.queue(c.lim().SaveAfter)
			}
			it.mu.Unlock()
		}
	}
}

// Remove forgets a file that was deleted, with its changes. v is what it was on the device, if that is known.
func (c *Cache) Remove(name string, v *Version) {
	c.mu.Lock()
	it := c.items[c.key(name)]
	delete(c.items, c.key(name))
	if it != nil && v != nil {
		it.mu.Lock()
		if it.info.Dirty { // what the device had may be a save of ours that had no answer yet
			v = it.known()
		}
		it.mu.Unlock()
	}
	if it != nil && v == nil {
		it.mu.Lock()
		if it.onlyOurs() {
			c.seenUnsaved(name, it.info, it.info.programs()...)
		}
		it.mu.Unlock()
	}
	c.seenRemoved(name, v)
	c.mu.Unlock()
	if it != nil {
		it.retire()
	}
}

// Renamed is what a rename did on the device.
type Renamed struct {
	// Now is what the file is there after it. Nil: the device didn't have it yet, so it will be saved with the new name.
	Now *remote.Entry
	// Replaced is what the device has, or had, under the new name. Nil: nothing.
	Replaced *remote.Entry
	By       []string // the programs whose file it is
	Ours     bool     // Now isn't what somebody else made of the file; Replaced never is
	Beside   bool     // no program asked for this name: it is that of the conflict copy
}

// landed notes what the device has of a file with changes, if it is ours: perhaps a save that had no answer yet.
func (c *Cache) landed(name string, it *Item, now *remote.Entry) {
	if it == nil {
		return
	}
	it.mu.Lock()
	i := it.info.clone()
	it.mu.Unlock()
	if i.Dirty && !i.Missed && i.SaveAs == "" {
		c.seenSaved(name, i.Over, *VersionOf(now), i.programs()...)
		it.mu.Lock() // the changes are based on that save now, as the notes about versions say too
		it.info.Base, it.info.Over = VersionOf(now), VersionOf(now)
		it.mu.Unlock()
	}
}

// onlyOurs tells whether the programs that made the file know of none that the device has under its name.
func (it *Item) onlyOurs() bool {
	return it.info.Dirty && it.info.Over == nil && !it.info.Missed && it.info.SaveAs == ""
}

// Rename gives a file another path. The one that had it is forgotten, or, if it has changes that this one isn't based on,
// saved first.
func (c *Cache) Rename(from, to string, r Renamed) {
	c.mu.Lock()
	it, old := c.items[c.key(from)], c.items[c.key(to)]
	if old == it {
		old = nil
	}
	i := info{Base: VersionOf(r.Replaced), Over: VersionOf(r.Replaced)}
	detach := false
	if r.Now == nil {
		replaced := VersionOf(r.Replaced)
		if old != nil {
			old.mu.Lock()
			if o := old.info; o.Dirty { // ours replaces our own changes, so it needs what they needed
				i = info{Base: o.Base, Over: o.Over, Missed: o.Missed, Sent: slices.Clone(o.Sent), SaveAs: o.SaveAs, After: o.After}
				if replaced = o.Over; o.Missed || o.SaveAs != "" {
					replaced = nil
				}
				detach = true
			}
			old.mu.Unlock()
		}
		if replaced != nil {
			if b := c.basisOf(to, *replaced, r.By...); b != nil {
				i = info{Base: b.version, Over: i.Over, SaveAs: b.saveAs, Missed: true}
			} else {
				detach = false
			}
		} else {
			detach = false
		}
	}
	if r.Beside && old != nil {
		detach = !old.giveUp()
	}
	delete(c.items, c.key(to))
	delete(c.items, c.key(from))
	if detach {
		c.items[old.id] = old // no path has this key while it is saved
	}
	if r.Now != nil && r.Ours {
		c.landed(from, it, r.Now)
	}
	if it != nil {
		c.items[c.key(to)] = it
		it.mu.Lock()
		if r.Now == nil && it.onlyOurs() && c.key(from) != c.key(to) {
			c.seenUnsaved(from, it.info, append(it.info.programs(), r.By...)...)
		}
		if r.Now == nil && it.info.Dirty {
			if len(it.info.Sent) > 0 {
				it.info.Leftover = append(it.info.Leftover, leftover{Name: it.info.target(), Sent: it.info.Sent})
			}
			it.info.Base, it.info.Over, it.info.Missed, it.info.Sent, it.info.SaveAs = i.Base, i.Over, i.Missed, i.Sent, i.SaveAs
			for _, a := range i.After {
				it.info.After = append(it.info.After, a)
				c.withheld[c.key(a.Name)] = withheld{it: it}
			}
		}
		it.info.Name = to
		it.info.Seq = c.next()
		c.renamed(it)
		it.mu.Unlock()
	}
	if r.Now != nil {
		if r.Replaced != nil && !r.Beside {
			c.landed(to, old, r.Replaced)
		}
		c.seenRenamed(from, to, *VersionOf(r.Now), VersionOf(r.Replaced))
	}
	c.mu.Unlock()
	if old != nil && !detach {
		old.retire()
	}
}

func (c *Cache) renamed(it *Item) {
	write := it.jot
	if it.info.Dirty {
		write = it.store
	}
	if err := write(); err != nil {
		c.log.Error("rename", "err", err)
	}
}

// RenameDir gives a folder another path.
func (c *Cache) RenameDir(from, to string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	prefix := c.key(from) + "/"
	in := func(name string) bool { return strings.HasPrefix(c.key(name), prefix) }
	for k, it := range c.items {
		it.mu.Lock()
		moved := false
		for n := range it.info.After {
			if a := &it.info.After[n]; in(a.Name) {
				delete(c.withheld, c.key(a.Name))
				a.Name = to + a.Name[len(from):]
				c.withheld[c.key(a.Name)] = withheld{it: it}
				moved = true
			}
		}
		if in(it.info.Name) {
			moved = true
			it.info.Name = to + it.info.Name[len(from):]
			if it.info.SaveAs != "" {
				it.info.SaveAs = to + it.info.SaveAs[len(from):]
			}
			it.info.Seq = c.next()
			if k != it.id {
				delete(c.items, k)
				c.items[c.key(it.info.Name)] = it
			}
		}
		if moved {
			c.renamed(it)
		}
		it.mu.Unlock()
	}
	c.seenRenamedDir(from, to)
}

// SetTime sets the modification time of a changed file, which is saved with it. It is false if there is none.
func (c *Cache) SetTime(name string, t int64) bool {
	c.mu.Lock()
	it := c.items[c.key(name)]
	c.mu.Unlock()
	if it == nil {
		return false
	}
	it.mu.Lock()
	defer it.mu.Unlock()
	return !it.gone && it.setTime(t)
}

// Sync returns when the changes of a file are safe on this computer, and has them saved soon.
func (c *Cache) Sync(name string) error {
	c.mu.Lock()
	it := c.items[c.key(name)]
	c.mu.Unlock()
	if it == nil {
		return nil
	}
	return (&Handle{it: it}).Sync()
}

// keepTidy throws away what is old or too much, and saves files that stay open.
func (c *Cache) keepTidy() {
	t := time.NewTicker(min(10*time.Second, c.o.IdleAfter))
	defer t.Stop()
	for round := 0; ; round++ {
		if round%6 == 0 {
			c.tidy(false)
			c.tidyNotes()
		}
		select {
		case <-t.C:
		case <-c.full:
			c.tidy(false)
			continue
		case <-c.ctx.Done():
			return
		}
		for _, it := range c.unsavedItems() {
			it.mu.Lock()
			if it.unqueued && time.Since(it.lastWrite) >= c.o.IdleAfter {
				it.queue(0)
			}
			it.mu.Unlock()
		}
	}
}

// tidyNotes sees to it that what is known about versions is on the disk.
func (c *Cache) tidyNotes() {
	c.mu.Lock()
	for k, w := range c.withheld {
		if w.over != 0 && time.Since(w.at) > 10*time.Minute {
			delete(c.withheld, k)
		}
	}
	c.mu.Unlock()
	if err := c.writeSeen(true); err != nil {
		c.log.Error("notes about what was read", "err", err)
	}
}

// diskFree returns how much is free on the disk of a folder. Tests change it.
var diskFree = func(dir string) int64 {
	u, err := diskusage.New(dir)
	if err != nil {
		return 1 << 62
	}
	return int64(min(u.Available, 1<<62)) //nolint:gosec // G115: cut
}

// room tells whether something fits on the disk beside a reserve.
func (c *Cache) room(need, reserve int64) bool {
	return reserve <= 0 || diskFree(c.dir)-need >= reserve
}

// tidy frees space. hard is for a full disk: then nothing is kept that can be had again.
func (c *Cache) tidy(hard bool) (freed bool) {
	c.mu.Lock()
	items := c.all()
	c.mu.Unlock()
	type clean struct {
		it   *Item
		used time.Time
		size int64
	}
	var all []clean
	var sum int64
	for _, it := range items {
		it.mu.Lock()
		size := it.info.Parts.Size()
		sum += size
		if !it.info.Dirty {
			all = append(all, clean{it, it.info.Used, size})
		}
		it.mu.Unlock()
	}
	c.used.Store(sum)
	slices.SortFunc(all, func(a, b clean) int { return a.used.Compare(b.used) })
	free := diskFree(c.dir)
	l := c.lim()
	for _, x := range all {
		old := l.MaxAge > 0 && time.Since(x.used) > l.MaxAge
		if !hard && !old && (l.MaxSize <= 0 || sum <= l.MaxSize) && free >= l.MinFree {
			break
		}
		if x.size == 0 && !old {
			continue
		}
		if c.evict(x.it) {
			sum -= x.size
			free += x.size
			freed = true
		}
	}
	c.used.Store(sum)
	return freed
}

// evict drops the contents of a file that can be had again.
func (c *Cache) evict(it *Item) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	it.mu.Lock()
	defer it.mu.Unlock()
	if it.info.Dirty || it.gone {
		return false
	}
	if it.opens > 0 {
		it.discard()
		return true
	}
	if k := c.key(it.info.Name); c.items[k] == it {
		delete(c.items, k)
	}
	c.dropAside(it)
	return true
}

// dropAside ends an item that isn't open and has no changes. Called with both locks.
func (c *Cache) dropAside(it *Item) {
	if c.items[it.id] == it {
		delete(c.items, it.id)
	}
	it.gone = true
	it.unlink()
}

// comeBack has the path of a file lead again to changes of it that had to wait while another item had the path. Called
// with the lock.
func (c *Cache) comeBack(name string) {
	k := c.key(name)
	if c.items[k] != nil {
		return
	}
	var last *Item
	var seq int64
	for id, it := range c.items {
		if id != it.id {
			continue
		}
		it.mu.Lock()
		if c.key(it.info.Name) == k && !it.info.Recovered && !it.gone && (last == nil || it.info.Seq > seq) {
			last, seq = it, it.info.Seq
		}
		it.mu.Unlock()
	}
	if last != nil {
		delete(c.items, last.id)
		c.items[k] = last
	}
}

// copyName returns the name of a copy of a file beside it: "report (conflict, office-pc, 2026-12-16 14.30).docx".
func (c *Cache) copyName(name, kind string, n int) string {
	dir, file := path.Split(name)
	ext := path.Ext(file)
	if ext == file || len(ext) > 20 || strings.ContainsAny(ext, " )") { // .bashrc, or the time in the name of a copy
		ext = ""
	}
	stem := strings.TrimSuffix(file, ext)
	computer := strings.Map(func(r rune) rune {
		if r < ' ' || strings.ContainsRune(`/\:*?"<>|(),`, r) {
			return '-'
		}
		return r
	}, c.o.Computer)
	if len(computer) > 40 {
		computer = strings.ToValidUTF8(computer[:40], "")
	}
	mark := " (" + kind
	if computer != "" {
		mark += ", " + computer
	}
	mark += ", " + time.Now().Format("2006-01-02 15.04")
	if n > 1 {
		mark += ", " + strconv.Itoa(n)
	}
	mark += ")"
	if room := 250 - len(mark) - len(ext); len(stem) > room {
		stem = strings.ToValidUTF8(stem[:max(room, 1)], "")
	}
	return dir + stem + mark + ext
}

// FreeName returns the name for a copy of a file beside it which nothing has yet.
func (c *Cache) FreeName(ctx context.Context, name, kind string) (string, error) {
	for n := 1; n < 1000; n++ {
		try := c.copyName(name, kind, n)
		c.mu.Lock()
		here := c.items[c.key(try)] != nil
		c.mu.Unlock()
		if here { // the device may not have it yet
			continue
		}
		_, err := c.r.Stat(ctx, try)
		if remote.Code(err) == remote.CodeNotFound {
			return try, nil
		}
		if err != nil {
			return "", err
		}
	}
	return "", fs.ErrExist
}
