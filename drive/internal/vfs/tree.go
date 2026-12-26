// Package vfs makes a file system of a drive: the folders and files as programs see them, with changes that the device
// doesn't have yet.
package vfs

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/cache"
	"github.com/pohcee/procy-cli/drive/internal/remote"
)

// Remote is the drive on the server. *remote.Client is one.
type Remote interface {
	cache.Remote
	List(ctx context.Context, path string) ([]remote.Entry, error)
	Rename(ctx context.Context, from, to string, replace bool, expect *remote.Expect) (*remote.Entry, error)
	Space(ctx context.Context) (total, free int64, err error)
}

// Change is what a change of a path is, for Options.WriteCheck.
type Change int

// The changes.
const (
	ChangeWrite  Change = iota // new data: a file is made, opened to write, or its time set; a folder is made
	ChangeRemove               // a file or folder is deleted
	ChangeRename               // a file or folder is moved, or gets another name (asked for both paths)
)

// Options of New.
type Options struct {
	Cache cache.Options // its callbacks are called too
	// FoldLookup finds a name that is written in another case, for programs that expect this.
	FoldLookup bool
	// WindowsNames refuses names that Windows can't have at once, not only when a file is saved.
	WindowsNames bool
	ReadOnly     bool
	// WriteCheck may refuse a change of a path at once, with what programs get (such as syscall.EROFS for a folder
	// that may only be read, or syscall.ENOSPC for new data while storage is full). It is asked each time, so it may
	// change its mind.
	WriteCheck func(path string, c Change) error
	Fresh      time.Duration // how long a folder is believed to be as it was listed
	Patience   time.Duration // how long MayRemove waits for a connection
	Log        *slog.Logger
}

// clock is for tests: that of Windows stands still for up to 16 ms, so it can't tell what was first. Cache.Next can.
var clock = time.Now

// VFS is the file system.
type VFS struct {
	o    Options
	r    Remote
	c    *cache.Cache
	log  *slog.Logger
	root *Node
	ctx  context.Context
	stop context.CancelFunc

	names sync.RWMutex // held to rename a folder, and shared by all that use a path on the device
	paths locks

	mu sync.Mutex // the tree; never held while something is asked

	fresh atomic.Int64 // Options.Fresh, as SetFresh changed it

	spaceMu     sync.Mutex
	total, free int64
	spaceAt     time.Time
}

// Node is a file or a folder. It stays the same when it is renamed.
type Node struct {
	v       *VFS
	parent  *Node
	entry   remote.Entry
	at      time.Time // when that was so
	own     int64     // when we changed it here, as Cache.Next counts; a listing that began before doesn't count
	guard   string    // see VFS.Rename
	from    string    // where it was before a program moved it away
	by      string    // that program
	handles []*Handle

	kids    map[string]*Node
	listed  time.Time
	took    time.Duration // the last listing
	loading *loading
	told    bool             // why it can't be listed
	removed map[string]int64 // as own
	doubted int64            // as own: when somebody said that the listing is wrong

	// Aux is for the one who mounts the VFS.
	Aux any
}

// Attr is what programs see of a Node.
type Attr struct {
	Name     string
	Dir      bool
	Size     int64
	ModTime  time.Time
	ReadOnly bool
}

// New makes a VFS, and its cache.
func New(r Remote, o Options) (*VFS, error) {
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.Fresh <= 0 {
		o.Fresh = 30 * time.Second
	}
	if o.Patience <= 0 {
		o.Patience = 10 * time.Second
	}
	v := &VFS{o: o, r: r, log: o.Log, paths: locks{m: map[string]*lock{}}}
	v.fresh.Store(int64(o.Fresh))
	v.ctx, v.stop = context.WithCancel(context.Background())
	v.root = &Node{v: v, entry: remote.Entry{Dir: true}, kids: map[string]*Node{}, removed: map[string]int64{}}
	ready := make(chan struct{}) // the cache saves at once what an earlier run left
	saved, stale := o.Cache.Saved, o.Cache.Stale
	co := o.Cache
	co.Saved = func(path string, e *remote.Entry) {
		<-ready
		v.saved(path, e)
		if saved != nil {
			saved(path, e)
		}
	}
	co.Stale = func(path string) {
		<-ready
		v.stale(path)
		if stale != nil {
			stale(path)
		}
	}
	if co.Log == nil {
		co.Log = o.Log
	}
	c, err := cache.New(r, co)
	if err != nil {
		return nil, err
	}
	v.c = c
	close(ready)
	return v, nil
}

// Close ends the work. What isn't saved stays in the cache for the next time.
func (v *VFS) Close() {
	v.stop()
	v.c.Close()
}

// SetFresh changes how long a folder is believed to be as it was listed.
func (v *VFS) SetFresh(d time.Duration) {
	if d > 0 {
		v.fresh.Store(int64(d))
	}
}

func (v *VFS) freshFor() time.Duration { return time.Duration(v.fresh.Load()) }

// Cache returns the files that are kept on this computer.
func (v *VFS) Cache() *cache.Cache { return v.c }

// Root returns the folder that is the drive.
func (v *VFS) Root() *Node { return v.root }

func join(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

// path returns where a node is. Called with the lock.
func (n *Node) path() string {
	if n.parent == nil {
		return ""
	}
	return join(n.parent.path(), n.entry.Name)
}

// Path returns where a node is on the device.
func (n *Node) Path() string {
	n.v.mu.Lock()
	defer n.v.mu.Unlock()
	return n.path()
}

// IsDir tells whether it is a folder.
func (n *Node) IsDir() bool { return n.kids != nil }

func attrOf(e *remote.Entry) Attr {
	return Attr{Name: e.Name, Dir: e.Dir, Size: e.Size, ModTime: time.Unix(0, e.MTime), ReadOnly: e.ReadOnly}
}

func (a *Attr) local(l cache.Local) {
	a.Size, a.ModTime = l.Size, time.Unix(0, l.ModTime)
}

// here tells whether the node is in the tree. Else its file was deleted or replaced, and its path leads to another file
// or to none. Programs that have it open go on with it. Called with the lock.
func (n *Node) here() bool {
	if n.parent == nil {
		return true
	}
	if n.parent.kids[n.entry.Name] == n {
		return true
	}
	for _, k := range n.parent.kids {
		if k == n {
			return true
		}
	}
	return false
}

// opened returns an open handle of the node, if there is one: rather that of the program by, and one that may write.
// Called with the lock.
func (n *Node) opened(by string) (best *Handle) {
	points := -1
	for _, h := range n.handles {
		p := 0
		if h.write {
			p += 2
		}
		if h.by == by {
			p++
		}
		if p >= points {
			best, points = h, p
		}
	}
	return best
}

// Attr returns how the node is now.
func (n *Node) Attr() Attr {
	// First the changes: a save that ends now puts what it made into the tree before they are gone.
	l, changed := n.v.c.Changed(n.Path())
	n.v.mu.Lock()
	a := attrOf(&n.entry)
	var h *Handle
	if !a.Dir && !n.here() {
		h = n.opened("")
	}
	n.v.mu.Unlock()
	switch {
	case h != nil:
		a.local(h.Info())
	case !a.Dir && changed:
		a.local(l)
	}
	return a
}

func (n *Node) foldable() bool { return n.v.o.FoldLookup || n.v.o.Cache.FoldCase }

// find returns what a folder has under a name. Called with the lock.
func (n *Node) find(name string) *Node {
	if k := n.kids[name]; k != nil || !n.foldable() {
		return k
	}
	var found *Node
	for key, k := range n.kids {
		if strings.EqualFold(key, name) && (found == nil || key < found.entry.Name) {
			found = k
		}
	}
	return found
}

func (n *Node) newNode(e remote.Entry) *Node {
	k := &Node{v: n.v, parent: n, entry: e}
	if e.Dir {
		k.kids, k.removed = map[string]*Node{}, map[string]int64{}
	}
	return k
}

// set notes that a folder has an entry now. Called with the lock.
func (n *Node) set(e remote.Entry, own bool) *Node {
	k := n.kids[e.Name]
	if k == nil || k.IsDir() != e.Dir {
		k = n.newNode(e)
		n.kids[e.Name] = k
	}
	k.entry, k.at = e, clock()
	if own {
		k.own = n.v.c.Next()
		delete(n.removed, e.Name)
	}
	return k
}

// drop takes a node out of the tree. Called with the lock.
func (n *Node) drop(k *Node) {
	if n.kids[k.entry.Name] == k {
		delete(n.kids, k.entry.Name)
		n.removed[k.entry.Name] = n.v.c.Next()
	}
}

type loading struct {
	done chan struct{}
	err  error
}

// fresh lists a folder again if that was longer ago than max.
func (n *Node) fresh(ctx context.Context, age time.Duration) error {
	n.v.mu.Lock()
	if !n.IsDir() {
		n.v.mu.Unlock()
		return syscall.ENOTDIR
	}
	age = min(max(age, 20*n.took), 5*time.Minute)
	if !n.listed.IsZero() && clock().Sub(n.listed) < age {
		n.v.mu.Unlock()
		return nil
	}
	l := n.loading
	if l == nil {
		l = &loading{done: make(chan struct{})}
		n.loading = l
		path := n.path()
		go n.load(l, path)
	}
	before := !n.listed.IsZero()
	n.v.mu.Unlock()
	select {
	case <-l.done:
	case <-ctx.Done():
		return ctx.Err()
	}
	if l.err != nil && before && offline(l.err) {
		return nil // better old than nothing
	}
	return l.err
}

func (n *Node) load(l *loading, path string) {
	v := n.v
	begin, since := clock(), v.c.Next()
	all, err := v.r.List(v.ctx, path)
	var here []cache.Local
	changed := map[string]bool{}
	if err == nil {
		here = v.c.ChangedIn(path)
		for _, f := range here {
			changed[base(f.Name)] = true
		}
	}
	if err != nil {
		v.log.Warn("a folder can't be listed", "err", err)
	}
	v.mu.Lock()
	tell := !n.told && (remote.Code(err) == remote.CodeFailed || remote.Code(err) == remote.CodeBadRequest)
	n.told = tell || n.told && err != nil
	if tell {
		defer v.notice(cache.Notice{Kind: cache.NoticeFolder, Path: path, Err: err.Error()})
	}
	defer v.mu.Unlock()
	defer close(l.done)
	n.loading, l.err = nil, err
	if err != nil {
		if notFound(err) && n.parent != nil {
			n.parent.listed = time.Time{}
		}
		return
	}
	there := make(map[string]bool, len(all))
	for _, e := range all {
		if t, ok := n.removed[e.Name]; ok && t > since {
			continue
		}
		if len(n.removed) > 0 && v.c.Withheld(join(path, e.Name), since) {
			continue
		}
		there[e.Name] = true
		if k := n.kids[e.Name]; k != nil && k.own > since && k.IsDir() == e.Dir {
			continue
		}
		n.set(e, false).at = begin
	}
	for name, k := range n.kids {
		if !there[name] && k.own <= since && !changed[name] {
			delete(n.kids, name)
		}
	}
	for _, f := range here {
		if name := base(f.Name); n.find(name) == nil {
			if _, gone := n.removed[name]; !gone {
				n.set(remote.Entry{Name: name, Size: f.Size, MTime: f.ModTime}, false)
			}
		}
	}
	for name, t := range n.removed {
		if t < since && !v.c.Withheld(join(path, name), since) {
			delete(n.removed, name)
		}
	}
	n.listed, n.took = begin, clock().Sub(begin)
	if n.doubted > since {
		n.listed = time.Time{}
	}
}

func base(path string) string { return path[strings.LastIndexByte(path, '/')+1:] }

func dir(path string) string { return strings.TrimSuffix(path[:len(path)-len(base(path))], "/") }

// Lookup returns what a folder has under a name.
func (n *Node) Lookup(ctx context.Context, name string) (*Node, error) {
	return n.lookup(ctx, name, n.v.freshFor())
}

func (n *Node) lookup(ctx context.Context, name string, age time.Duration) (*Node, error) {
	if err := n.fresh(ctx, age); err != nil {
		return nil, err
	}
	n.v.mu.Lock()
	defer n.v.mu.Unlock()
	if k := n.find(name); k != nil {
		return k, nil
	}
	return nil, syscall.ENOENT
}

// Lookup returns the node at a path, whose parts are separated by slashes.
func (v *VFS) Lookup(ctx context.Context, path string) (*Node, error) {
	n := v.root
	for part := range strings.SplitSeq(strings.Trim(path, "/"), "/") {
		if part == "" {
			continue
		}
		var err error
		if n, err = n.Lookup(ctx, part); err != nil {
			return nil, err
		}
	}
	return n, nil
}

// List returns what is in a folder, sorted.
func (n *Node) List(ctx context.Context) ([]Attr, error) {
	if err := n.fresh(ctx, n.v.freshFor()); err != nil {
		return nil, err
	}
	local := map[string]cache.Local{}
	for _, f := range n.v.c.ChangedIn(n.Path()) {
		local[n.v.c.Key(base(f.Name))] = f
	}
	n.v.mu.Lock()
	all := make([]Attr, 0, len(n.kids))
	for _, k := range n.kids {
		all = append(all, attrOf(&k.entry))
	}
	n.v.mu.Unlock()
	if len(local) > 0 {
		for i := range all {
			if f, ok := local[n.v.c.Key(all[i].Name)]; ok && !all[i].Dir {
				all[i].local(f)
			}
		}
	}
	slices.SortFunc(all, func(a, b Attr) int { return strings.Compare(a.Name, b.Name) })
	return all, nil
}

// at returns the node at a path if the tree has it. Called with the lock.
func (v *VFS) at(path string) *Node {
	n := v.root
	if path == "" {
		return n
	}
	for part := range strings.SplitSeq(path, "/") {
		if n == nil || !n.IsDir() {
			return nil
		}
		n = n.find(part)
	}
	return n
}

// saved takes over what the device has since a save.
func (v *VFS) saved(path string, e *remote.Entry) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if d := v.at(dir(path)); d != nil && d.IsDir() {
		if k := d.find(base(path)); k != nil {
			e.Name = k.entry.Name
		} else {
			e.Name = base(path)
		}
		d.set(*e, true)
	}
	v.spaceAt = time.Time{}
}

// stale has the folder of a file listed again.
func (v *VFS) stale(path string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if d := v.at(dir(path)); d != nil && d.IsDir() {
		d.listed, d.doubted = time.Time{}, v.c.Next()
		if k := d.find(base(path)); k != nil {
			k.own, k.at = 0, time.Time{}
		}
	}
}

// Space returns the size of the storage, and what is free. It guesses if the device doesn't say.
func (v *VFS) Space(ctx context.Context) (total, free int64) {
	v.spaceMu.Lock()
	defer v.spaceMu.Unlock()
	v.mu.Lock()
	at := v.spaceAt
	v.mu.Unlock()
	if clock().Sub(at) > 30*time.Second {
		if t, f, err := v.r.Space(ctx); err == nil {
			v.total, v.free = t, f
			v.mu.Lock()
			v.spaceAt = clock()
			v.mu.Unlock()
		}
	}
	total, free = v.total, v.free
	if total <= 0 {
		total, free = 1<<50, 1<<49
	}
	return total, max(free, 0)
}

type lock struct {
	mu   sync.Mutex
	refs int
}

// locks is one lock for each path that is used now.
type locks struct {
	mu sync.Mutex
	m  map[string]*lock
}

func (l *locks) lock(keys ...string) (unlock func()) {
	slices.Sort(keys)
	keys = slices.Compact(keys)
	held := make([]*lock, 0, len(keys))
	for _, k := range keys {
		l.mu.Lock()
		x := l.m[k]
		if x == nil {
			x = &lock{}
			l.m[k] = x
		}
		x.refs++
		l.mu.Unlock()
		x.mu.Lock()
		held = append(held, x)
	}
	return func() {
		for i, x := range held {
			x.mu.Unlock()
			l.mu.Lock()
			if x.refs--; x.refs == 0 {
				delete(l.m, keys[i])
			}
			l.mu.Unlock()
		}
	}
}
