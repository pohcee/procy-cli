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
	SetTime(ctx context.Context, path string, mtime int64) (*remote.Entry, error)
	Mkdir(ctx context.Context, path string) error
	Remove(ctx context.Context, path string, dir bool) error
	WaitConnected(ctx context.Context) error
}

// Kinds of a Notice.
const (
	NoticeConflict  = "conflict"  // somebody else changed the file; ours is in Copy
	NoticeOther     = "other"     // ours has the name; what somebody else made of the file is in Copy
	NoticeRecovered = "recovered" // found half written after a crash, saved as Copy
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
	MinFree   int64         // on the disk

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

	slots chan struct{} // for saves
	used  atomic.Int64  // bytes, about
	seq   atomic.Int64
	tell  chan struct{}
	full  chan struct{} // too much is here

	mu     sync.Mutex // before that of an Item
	items  map[string]*Item
	seen   map[string]*seen
	hurry  chan struct{} // closed when all has to be saved at once
	closed bool

	dirtyMu sync.Mutex // after all others
	dirty   map[*Item]int64
}

// seen is the last version of a file that a program read. Somebody who saves a file has seen this one, however new the
// one on the device is.
type seen struct {
	version Version
	at      time.Time
	// copy is where our changes went after a conflict, so that the next save goes there too.
	copy   string
	copyIs *Version
}

const (
	seenFor = 24 * time.Hour
	seenMax = 20000
)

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
		o: o, r: r, dir: filepath.Join(o.Dir, "files"), log: o.Log, slots: make(chan struct{}, o.Saves), tell: make(chan struct{}, 1), full: make(chan struct{}, 1),
		items: map[string]*Item{}, seen: map[string]*seen{}, hurry: make(chan struct{}), dirty: map[*Item]int64{},
	}
	c.ctx, c.stop = context.WithCancel(context.Background())
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return nil, err
	}
	if err := c.load(); err != nil {
		return nil, err
	}
	if err := os.WriteFile(c.marker(), nil, 0o600); err != nil {
		return nil, err
	}
	c.work.Go(c.report)
	c.work.Go(c.keepTidy)
	return c, nil
}

// Left returns how many files in a folder of a cache, which no program uses now, aren't saved.
func Left(dir string) (n int) {
	names, _ := filepath.Glob(filepath.Join(dir, "files", "*"+infoSuffix))
	for _, name := range names {
		if i, err := readInfo(name); err != nil || i.Dirty {
			n++
		}
	}
	return n
}

// marker is there while a cache is open. If New finds it, the program or the computer crashed.
func (c *Cache) marker() string { return filepath.Join(c.o.Dir, "open") }

// Close ends all work. What isn't saved stays for the next New.
func (c *Cache) Close() {
	c.mu.Lock()
	c.closed = true
	items := c.all()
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
				err = it.info.write(it.meta, false)
			}
			clean = clean && err == nil
		}
		it.closeData()
		it.mu.Unlock()
	}
	if clean {
		_ = os.Remove(c.marker())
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
	c.seq.Store(time.Now().UnixNano())
	here := map[string]bool{}
	for _, e := range entries {
		here[e.Name()] = true
	}
	for name := range here {
		id, isInfo := strings.CutSuffix(name, infoSuffix)
		switch {
		case isInfo:
			c.loadItem(id, crashed)
		case strings.HasSuffix(name, dataSuffix):
			id := strings.TrimSuffix(name, dataSuffix)
			if !here[id+infoSuffix] {
				c.setAside(id, "", errors.New("there are no notes about it"))
			}
		default:
			_ = os.Remove(filepath.Join(c.dir, name)) // a half-written note
		}
	}
	return nil
}

func (c *Cache) loadItem(id string, crashed bool) {
	data, meta := c.files(id)
	i, err := readInfo(meta)
	if err != nil {
		c.setAside(id, "", err)
		return
	}
	st, err := os.Stat(data)
	if err != nil {
		if i.Dirty && i.Size > 0 {
			c.setAside(id, i.Name, err)
			return
		}
		st = nil
	}
	if !i.Dirty {
		// After a power cut the contents may not be what the notes say.
		if crashed || st == nil || st.Size() != i.Size || c.o.MaxAge > 0 && time.Since(i.Used) > c.o.MaxAge {
			_ = os.Remove(data)
			_ = os.Remove(meta)
			return
		}
	} else {
		size := int64(0)
		if st != nil {
			size = st.Size()
		}
		if i.Open || size != i.Size {
			i.Open, i.Recovered, i.Size = false, true, size
			i.setWhole()
			if size == 0 { // it was only just opened
				_ = os.Remove(data)
				_ = os.Remove(meta)
				return
			}
			if err := i.write(meta, true); err != nil {
				c.log.Error("notes about a file", "err", err)
			}
		}
	}
	it := c.newItem(id, i)
	if old := c.items[c.key(i.Name)]; old != nil {
		newer, older := it, old
		if old.info.Seq > i.Seq {
			newer, older = old, it
		}
		c.items[c.key(i.Name)] = newer
		if !older.info.Dirty {
			_ = os.Remove(older.data)
			_ = os.Remove(older.meta)
			return
		}
		// It was being replaced when the program ended. Nobody can tell any more, so it isn't thrown away.
		older.info.Recovered = true
		c.items[older.id] = older // no path has this key while it is saved
	} else {
		c.items[c.key(i.Name)] = it
	}
	if i.Dirty {
		it.mu.Lock()
		c.count(it, true)
		it.queue(0)
		it.mu.Unlock()
	}
}

// setAside keeps what can't be understood where a person can find it.
func (c *Cache) setAside(id, name string, why error) {
	data, meta := c.files(id)
	st, err := os.Stat(data)
	if err != nil || st.Size() == 0 {
		_ = os.Remove(data)
		_ = os.Remove(meta)
		if name == "" {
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

// Flush saves everything now, and waits until it is done or ctx ends. Files that programs still write to stay.
func (c *Cache) Flush(ctx context.Context) error {
	c.mu.Lock()
	close(c.hurry)
	c.hurry = make(chan struct{})
	c.mu.Unlock()
	for {
		for _, it := range c.unsavedItems() {
			it.mu.Lock()
			if it.writers == 0 || !it.unqueued {
				it.queue(0)
			}
			it.mu.Unlock()
		}
		if n, _ := c.Unsaved(); n == 0 {
			return nil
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

// saw notes which version of a file a program has read.
func (c *Cache) saw(name string, v Version) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sawLocked(name, v)
}

func (c *Cache) sawLocked(name string, v Version) {
	if len(c.seen) >= seenMax {
		for k, s := range c.seen {
			if time.Since(s.at) > time.Hour || len(c.seen) >= seenMax {
				delete(c.seen, k)
			}
		}
	}
	c.seen[c.key(name)] = &seen{version: v, at: time.Now()}
}

// seenOf returns what a program has last seen of a file, or nil. Called with the lock.
func (c *Cache) seenOf(name string) *seen {
	s := c.seen[c.key(name)]
	if s != nil && time.Since(s.at) > seenFor {
		delete(c.seen, c.key(name))
		return nil
	}
	return s
}

// Key returns the same for all ways to write a path on the device.
func (c *Cache) Key(name string) string { return c.key(name) }

// Seen tells whether the cache knows which version of a file programs have seen.
func (c *Cache) Seen(name string) bool {
	c.mu.Lock()
	s, it := c.seenOf(name), c.items[c.key(name)]
	c.mu.Unlock()
	if s != nil || it == nil {
		return s != nil
	}
	it.mu.Lock()
	defer it.mu.Unlock()
	return it.info.Dirty
}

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

// CopyOf returns the conflict copy of a file that a program has been saving to, and what it was then.
func (c *Cache) CopyOf(name string) (string, *Version) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s := c.seenOf(name); s != nil {
		return s.copy, s.copyIs
	}
	return "", nil
}

// Copied says that a program's version of a file was put in a copy.
func (c *Cache) Copied(name, to string, e *remote.Entry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s := c.seen[c.key(name)]; s != nil {
		s.copy, s.copyIs = to, VersionOf(e)
	}
}

// Foreign tells whether now, which is what the device has, is a version that no program on this computer has seen,
// although one has seen another one. So somebody else changed it.
func (c *Cache) Foreign(ctx context.Context, name string, now *remote.Entry) bool {
	if now == nil {
		return false
	}
	c.mu.Lock()
	s := c.seenOf(name)
	it := c.items[c.key(name)]
	c.mu.Unlock()
	if it != nil {
		it.mu.Lock()
		i := it.info.clone()
		it.mu.Unlock()
		if i.Dirty {
			if i.Base.is(now) || slices.ContainsFunc(i.Sent, func(s sent) bool { return s.arrived(now) }) {
				return false
			}
			damaged, err := c.damaged(ctx, name, now, i.Sent)
			return err != nil || !damaged
		}
	}
	return s != nil && !s.version.is(now)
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
				it.queue(c.o.SaveAfter)
			}
			it.mu.Unlock()
		}
	}
}

// Remove forgets a file that was deleted, with its changes.
func (c *Cache) Remove(name string) {
	c.mu.Lock()
	it := c.items[c.key(name)]
	delete(c.items, c.key(name))
	delete(c.seen, c.key(name))
	c.mu.Unlock()
	if it != nil {
		it.retire()
	}
}

// Rename gives a file another path, and forgets the one that had it. If the file wasn't on the device yet, onDevice is
// false, and replaced is what the device has under the new path; nil is nothing.
func (c *Cache) Rename(from, to string, onDevice bool, replaced *remote.Entry) {
	c.mu.Lock()
	it, old := c.items[c.key(from)], c.items[c.key(to)]
	if old == it {
		old = nil
	}
	var base *Version
	var sentBefore []sent
	var saveAs string
	if !onDevice {
		base = VersionOf(replaced)
		if s := c.seenOf(to); s != nil && replaced != nil && !s.version.is(replaced) {
			base = &s.version
			if s.copy != "" {
				base, saveAs = s.copyIs, s.copy
			}
		}
		if old != nil {
			old.mu.Lock()
			if old.info.Dirty { // ours replaces our own changes, so it needs what they needed
				base, sentBefore, saveAs = old.info.Base, slices.Clone(old.info.Sent), old.info.SaveAs
			}
			old.mu.Unlock()
		}
	}
	delete(c.items, c.key(to))
	delete(c.items, c.key(from))
	if it != nil {
		c.items[c.key(to)] = it
		it.mu.Lock()
		if !onDevice && it.info.Dirty {
			if len(it.info.Sent) > 0 {
				it.info.Leftover = append(it.info.Leftover, leftover{Name: it.info.target(), Sent: it.info.Sent})
			}
			it.info.Base, it.info.Sent, it.info.SaveAs = base, sentBefore, saveAs
		}
		it.info.Name = to
		it.info.Seq = c.next()
		if err := it.info.write(it.meta, it.info.Dirty); err != nil {
			c.log.Error("rename", "err", err)
		}
		it.mu.Unlock()
	}
	if s := c.seen[c.key(from)]; s != nil {
		delete(c.seen, c.key(from))
		c.seen[c.key(to)] = s
	} else if onDevice || it == nil {
		delete(c.seen, c.key(to))
	}
	c.mu.Unlock()
	if old != nil {
		old.retire()
	}
}

// RenameDir gives a folder another path.
func (c *Cache) RenameDir(from, to string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	prefix := c.key(from) + "/"
	for k, it := range c.items {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		it.mu.Lock()
		name := to + it.info.Name[len(from):]
		it.info.Name = name
		if it.info.SaveAs != "" {
			it.info.SaveAs = to + it.info.SaveAs[len(from):]
		}
		it.info.Seq = c.next()
		if err := it.info.write(it.meta, it.info.Dirty); err != nil {
			c.log.Error("rename", "err", err)
		}
		it.mu.Unlock()
		delete(c.items, k)
		c.items[c.key(name)] = it
	}
	for k, s := range c.seen {
		if strings.HasPrefix(k, prefix) {
			delete(c.seen, k)
			c.seen[c.key(to)+k[len(prefix)-1:]] = s
		}
	}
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
	if it.gone || !it.info.Dirty {
		return false
	}
	it.info.ModTime = t - t%int64(c.o.TimeStep)
	if err := it.info.write(it.meta, false); err != nil {
		c.log.Error("time", "err", err)
	}
	return true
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

// Same says that e is the same contents as was, after its time was set.
func (c *Cache) Same(name string, was, e *remote.Entry) {
	c.mu.Lock()
	it := c.items[c.key(name)]
	if s := c.seen[c.key(name)]; s != nil && s.version.is(was) {
		s.version = *VersionOf(e)
	}
	c.mu.Unlock()
	if it == nil {
		return
	}
	it.mu.Lock()
	defer it.mu.Unlock()
	if it.info.From.is(was) {
		it.info.From, it.info.ModTime = VersionOf(e), e.MTime
	}
	if it.info.Dirty && it.info.Base.is(was) {
		it.info.Base = VersionOf(e)
	}
	_ = it.info.write(it.meta, it.info.Dirty)
}

// keepTidy throws away what is old or too much, and saves files that stay open.
func (c *Cache) keepTidy() {
	t := time.NewTicker(min(10*time.Second, c.o.IdleAfter))
	defer t.Stop()
	for round := 0; ; round++ {
		if round%6 == 0 {
			c.tidy(false)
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
	free := int64(1 << 62)
	if u, err := diskusage.New(c.dir); err == nil {
		free = int64(min(u.Available, 1<<62)) //nolint:gosec // G115: cut
	}
	for _, x := range all {
		old := c.o.MaxAge > 0 && time.Since(x.used) > c.o.MaxAge
		if !hard && !old && (c.o.MaxSize <= 0 || sum <= c.o.MaxSize) && free >= c.o.MinFree {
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
	it.gone = true
	it.unlink()
	return true
}

// copyName returns the name of a copy of a file beside it: "report (conflict, office-pc, 2026-12-16 14.30).docx".
func (c *Cache) copyName(name, kind string, n int) string {
	dir, file := path.Split(name)
	ext := path.Ext(file)
	if ext == file || len(ext) > 20 { // .bashrc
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
