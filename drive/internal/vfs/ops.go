package vfs

import (
	"context"
	"strings"
	"syscall"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/cache"
	"github.com/pohcee/procy-cli/drive/internal/remote"
)

// How old what is known may be. The device checks each save anyway; this is only so that a change that somebody made
// before a file was opened isn't taken for a conflict.
const (
	freshToWrite  = time.Second
	freshToRead   = 5 * time.Second
	freshToCreate = 5 * time.Second
)

// Handle is an open file.
type Handle struct {
	*cache.Handle
	node *Node
	end  bool // write at the end only
}

// Node returns the file.
func (h *Handle) Node() *Node { return h.node }

// WriteAt writes, at the end if the file was opened so.
func (h *Handle) WriteAt(ctx context.Context, b []byte, off int64) (int, error) {
	if h.end {
		off = h.Info().Size
	}
	return h.Handle.WriteAt(ctx, b, off)
}

// Mode is how to open a file.
type Mode struct {
	Write bool
	Cut   bool // drop the contents
	End   bool // write at the end only
	New   bool // for Create: fail if it is there already
}

// use locks a file's path against a rename, and returns it.
func (n *Node) use() (path string, unlock func()) {
	v := n.v
	v.names.RLock()
	for {
		path = n.Path()
		free := v.paths.lock(v.c.Key(path))
		if n.Path() == path {
			return path, func() { free(); v.names.RUnlock() }
		}
		free()
	}
}

// in locks names in folders, and returns their paths. A folder keeps its path until unlock.
func (v *VFS) in(dirs []*Node, names ...string) (paths []string, unlock func()) {
	v.names.RLock()
	keys := make([]string, 0, len(dirs))
	for i, d := range dirs {
		p := join(d.Path(), names[i])
		paths = append(paths, p)
		keys = append(keys, v.c.Key(p))
	}
	free := v.paths.lock(keys...)
	return paths, func() { free(); v.names.RUnlock() }
}

// now asks the device for a file if what is known is older than age, and returns nil if it isn't there.
func (n *Node) now(ctx context.Context, path string, age time.Duration) (*remote.Entry, error) {
	v := n.v
	v.mu.Lock()
	e, at := n.entry, n.at
	v.mu.Unlock()
	if time.Since(at) <= age {
		return &e, nil
	}
	now, err := v.r.Stat(ctx, path)
	switch {
	case notFound(err):
		return nil, nil
	case offline(err) && !at.IsZero():
		return &e, nil
	case err != nil:
		return nil, err
	}
	v.mu.Lock()
	if now.Dir == n.IsDir() {
		now.Name = n.entry.Name
		n.entry, n.at = *now, time.Now()
	}
	v.mu.Unlock()
	return now, nil
}

// Open opens a file.
func (n *Node) Open(ctx context.Context, m Mode) (*Handle, error) {
	v := n.v
	if n.IsDir() {
		return nil, syscall.EISDIR
	}
	if m.Write && v.o.ReadOnly {
		return nil, syscall.EROFS
	}
	path, unlock := n.use()
	defer unlock()
	return n.open(ctx, path, m)
}

func (n *Node) open(ctx context.Context, path string, m Mode) (*Handle, error) {
	v := n.v
	var now *remote.Entry
	if _, changed := v.c.Changed(path); changed {
		v.mu.Lock()
		e := n.entry
		v.mu.Unlock()
		now = &e // it isn't used
	} else {
		age := v.o.Fresh
		if m.Write {
			age = freshToWrite
		} else if v.c.Has(path) {
			age = freshToRead
		}
		var err error
		if now, err = n.now(ctx, path, age); err != nil {
			return nil, err
		}
		if now == nil {
			v.mu.Lock()
			if n.parent != nil {
				n.parent.drop(n)
			}
			v.mu.Unlock()
			return nil, syscall.ENOENT
		}
		if now.Dir {
			return nil, syscall.EISDIR
		}
		if m.Write && now.ReadOnly {
			return nil, syscall.EACCES
		}
	}
	h, err := v.c.Open(path, now, m.Write)
	if err != nil {
		return nil, err
	}
	if m.Write && m.Cut {
		if err := h.Truncate(ctx, 0); err != nil {
			h.Close()
			return nil, err
		}
	}
	return &Handle{Handle: h, node: n, end: m.End}, nil
}

func (v *VFS) goodName(name string) error {
	if !remote.GoodName(name) {
		return syscall.EINVAL
	}
	if len(name) > 255 {
		return syscall.ENAMETOOLONG
	}
	if v.o.WindowsNames && (strings.ContainsAny(name, `\:*?"<>|`) || strings.IndexFunc(name, func(r rune) bool { return r < ' ' }) >= 0 ||
		strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ")) {
		return syscall.EINVAL
	}
	return nil
}

// Create opens a file in the folder, and makes it if it isn't there.
func (n *Node) Create(ctx context.Context, name string, m Mode) (*Handle, error) {
	v := n.v
	if v.o.ReadOnly {
		return nil, syscall.EROFS
	}
	if err := v.goodName(name); err != nil {
		return nil, err
	}
	paths, unlock := v.in([]*Node{n}, name)
	defer unlock()
	path := paths[0]
	k, err := n.lookup(ctx, name, freshToCreate)
	m.Write = true
	if err == nil {
		switch {
		case m.New:
			return nil, syscall.EEXIST
		case k.IsDir():
			return nil, syscall.EISDIR
		}
		h, err := k.open(ctx, k.Path(), m)
		if err != syscall.ENOENT { //nolint:errorlint // it is that itself
			return h, err
		}
	} else if err != syscall.ENOENT { //nolint:errorlint // it is that itself
		return nil, err
	}
	h, err := v.c.Open(path, nil, true)
	if err != nil {
		return nil, err
	}
	l := h.Info()
	v.mu.Lock()
	k = n.set(remote.Entry{Name: name, MTime: l.ModTime}, true)
	v.mu.Unlock()
	return &Handle{Handle: h, node: k, end: m.End}, nil
}

// Truncate sets the size of a file that isn't open.
func (n *Node) Truncate(ctx context.Context, size int64) error {
	h, err := n.Open(ctx, Mode{Write: true, Cut: size == 0})
	if err != nil {
		return err
	}
	defer h.Close()
	return h.Truncate(ctx, size)
}

// Sync returns when the changes of a file are safe on this computer.
func (n *Node) Sync() error { return n.v.c.Sync(n.Path()) }

// SetTime sets when the node was changed.
func (n *Node) SetTime(ctx context.Context, t time.Time) error {
	v := n.v
	if v.o.ReadOnly {
		return syscall.EROFS
	}
	path, unlock := n.use()
	defer unlock()
	if !n.IsDir() && v.c.SetTime(path, t.UnixNano()) {
		return nil
	}
	v.mu.Lock()
	was := n.entry
	v.mu.Unlock()
	e, err := v.r.SetTime(ctx, path, t.UnixNano())
	if remote.Code(err) == remote.CodeUnsupported || err != nil && n.IsDir() && remote.Code(err) != "" && !notFound(err) {
		return nil // no program is worse off without the time of a folder
	}
	if err != nil {
		return err
	}
	v.mu.Lock()
	e.Name = n.entry.Name
	n.entry, n.at, n.own = *e, time.Now(), time.Now()
	v.mu.Unlock()
	v.c.Same(path, &was, e)
	return nil
}

// Mkdir makes a folder.
func (n *Node) Mkdir(ctx context.Context, name string) (*Node, error) {
	v := n.v
	if v.o.ReadOnly {
		return nil, syscall.EROFS
	}
	if err := v.goodName(name); err != nil {
		return nil, err
	}
	paths, unlock := v.in([]*Node{n}, name)
	defer unlock()
	if _, ok := v.c.Changed(paths[0]); ok {
		return nil, syscall.EEXIST
	}
	if err := v.r.Mkdir(ctx, paths[0]); err != nil {
		if remote.Code(err) == remote.CodeExists {
			v.stale(paths[0])
		}
		return nil, err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if old := n.kids[name]; old != nil {
		n.drop(old)
	}
	k := n.set(remote.Entry{Name: name, Dir: true, MTime: time.Now().UnixNano()}, true)
	k.listed = time.Now()
	return k, nil
}

// Remove deletes a file, or an empty folder.
func (n *Node) Remove(ctx context.Context, name string) error {
	v := n.v
	if v.o.ReadOnly {
		return syscall.EROFS
	}
	k, err := n.lookup(ctx, name, v.o.Fresh)
	if err != nil {
		return err
	}
	if k.IsDir() {
		return n.removeDir(ctx, k)
	}
	path, unlock := k.use()
	defer unlock()
	release := v.c.Hold(path)
	defer release()
	if v.c.Standing(path) != cache.OnlyHere {
		if kept, err := v.keepOther(ctx, k, path); err != nil {
			return err
		} else if !kept {
			if err := v.r.Remove(ctx, path, false); err != nil && !notFound(err) {
				return err
			}
		}
	}
	v.c.Remove(path)
	v.mu.Lock()
	k.parent.drop(k)
	v.spaceAt = time.Time{}
	v.mu.Unlock()
	return nil
}

func (n *Node) removeDir(ctx context.Context, k *Node) error {
	v := n.v
	v.names.Lock()
	defer v.names.Unlock()
	path := k.Path()
	if len(v.c.ChangedIn(path)) > 0 {
		return syscall.ENOTEMPTY
	}
	if err := v.r.Remove(ctx, path, true); err != nil && !notFound(err) {
		if remote.Code(err) == remote.CodeNotEmpty {
			v.mu.Lock()
			k.listed = time.Time{}
			v.mu.Unlock()
		}
		return err
	}
	v.mu.Lock()
	k.parent.drop(k)
	v.mu.Unlock()
	return nil
}

// keepOther saves from deletion what somebody else made of a file that one of our programs moved out of the way to save
// its own: it gets a name beside ours.
func (v *VFS) keepOther(ctx context.Context, k *Node, path string) (kept bool, _ error) {
	v.mu.Lock()
	name := k.guard
	v.mu.Unlock()
	if name == "" {
		return false, nil
	}
	now, err := v.r.Stat(ctx, path)
	if notFound(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if !v.c.Foreign(ctx, path, now) {
		return false, nil // the program opened it there, so it knows it
	}
	to, err := v.c.FreeName(ctx, name, "other version")
	if err != nil {
		return false, err
	}
	e, err := v.r.Rename(ctx, path, to, false)
	if err != nil {
		return false, err
	}
	v.saved(to, e)
	v.notice(cache.Notice{Kind: cache.NoticeOther, Path: name, Copy: to})
	return true, nil
}

func (v *VFS) notice(n cache.Notice) {
	n.At = time.Now()
	if v.o.Cache.Notice != nil {
		v.o.Cache.Notice(n)
	}
}

// Rename gives what is under a name another one, perhaps in another folder. replace is for a file that is there.
//
// Most programs save by writing a new file, and then giving it the name of the old one. So this has to see to it, as a
// save does, that nothing is lost that somebody else wrote: if the file that is replaced isn't the one that was read here,
// ours goes beside it.
func (n *Node) Rename(ctx context.Context, name string, to *Node, newName string, replace bool) error {
	v := n.v
	if v.o.ReadOnly {
		return syscall.EROFS
	}
	if err := v.goodName(newName); err != nil {
		return err
	}
	k, err := n.lookup(ctx, name, v.o.Fresh)
	if err != nil {
		return err
	}
	if err := to.fresh(ctx, v.o.Fresh); err != nil {
		return err
	}
	if k.IsDir() {
		return k.renameDir(ctx, to, newName)
	}
	paths, unlock := v.in([]*Node{n, to}, name, newName)
	defer unlock()
	from, dest := k.Path(), paths[1]
	if from == dest {
		return nil
	}
	v.mu.Lock()
	target := to.find(newName)
	if target == k {
		target = nil // only the case changes
	}
	if target != nil {
		dest = target.path()
	}
	v.mu.Unlock()
	if target != nil && target.IsDir() {
		return syscall.EISDIR
	}
	if target != nil && !replace {
		return syscall.EEXIST
	}
	release := v.c.Hold(from, dest)
	defer release()

	standing := v.c.Standing(from)
	if standing == cache.Unclear {
		standing = cache.OnDevice
		if _, err := v.r.Stat(ctx, from); notFound(err) {
			standing = cache.OnlyHere
		} else if err != nil {
			return err
		}
	}
	if standing == cache.OnlyHere {
		return v.renameHere(ctx, k, from, to, newName, dest, target, replace)
	}
	return v.renameThere(ctx, k, from, to, newName, dest, target)
}

// renameHere renames a file that the device doesn't have yet. So there is nothing to do there: it is saved as dest.
func (v *VFS) renameHere(ctx context.Context, k *Node, from string, to *Node, newName, dest string, target *Node, replace bool) error {
	if target != nil {
		if _, err := v.keepOther(ctx, target, dest); err != nil && !offline(err) {
			return err
		}
	}
	now, err := v.r.Stat(ctx, dest)
	switch {
	case notFound(err):
		now = nil
	case offline(err):
		if now = nil; target != nil {
			v.mu.Lock()
			e := target.entry
			v.mu.Unlock()
			now = &e
		}
	case err != nil:
		return err
	}
	if now != nil && now.Dir {
		return syscall.EISDIR
	}
	if now != nil && !replace {
		return syscall.EEXIST
	}
	if now != nil && now.ReadOnly {
		return syscall.EACCES
	}
	v.c.Rename(from, dest, false, now)
	v.move(k, to, newName, target)
	return nil
}

func (v *VFS) renameThere(ctx context.Context, k *Node, from string, to *Node, newName, dest string, target *Node) error {
	guard := ""
	if v.c.Seen(from) {
		now, err := v.r.Stat(ctx, from)
		if notFound(err) {
			v.stale(from)
		}
		if err != nil {
			return err
		}
		if v.c.Foreign(ctx, from, now) {
			guard = from
		}
	}
	if target != nil {
		if kept, err := v.keepOther(ctx, target, dest); err != nil {
			return err
		} else if !kept && v.c.Seen(dest) {
			now, err := v.r.Stat(ctx, dest)
			if err != nil && !notFound(err) {
				return err
			}
			if err == nil && v.c.Foreign(ctx, dest, now) {
				return v.renameBeside(ctx, k, from, dest)
			}
		}
	}
	e, err := v.r.Rename(ctx, from, dest, target != nil)
	if err != nil {
		if remote.Code(err) == remote.CodeExists || notFound(err) {
			v.stale(dest)
			v.stale(from)
		}
		return err
	}
	v.c.Rename(from, dest, true, nil)
	v.mu.Lock()
	k.entry, k.at = *e, time.Now()
	if guard != "" {
		k.guard = guard
	}
	v.mu.Unlock()
	v.move(k, to, newName, target)
	return nil
}

// renameBeside is for a file that was to replace one that somebody else changed meanwhile. The program is told that it
// worked: it has saved its file, only under another name, which the person is told.
func (v *VFS) renameBeside(ctx context.Context, k *Node, from, dest string) error {
	to, was := v.c.CopyOf(dest)
	again := false
	if to != "" {
		now, err := v.r.Stat(ctx, to)
		if err != nil && !notFound(err) {
			return err
		}
		again = err == nil && was.Is(now)
	}
	if !again {
		var err error
		if to, err = v.c.FreeName(ctx, dest, "conflict"); err != nil {
			return err
		}
	}
	e, err := v.r.Rename(ctx, from, to, again)
	if err != nil {
		return err
	}
	v.c.Rename(from, to, true, nil)
	v.c.Copied(dest, to, e)
	v.mu.Lock()
	d := v.at(dir(to))
	var old *Node
	if d != nil {
		old = d.kids[base(to)]
	}
	k.entry, k.at = *e, time.Now()
	v.mu.Unlock()
	if d != nil {
		v.move(k, d, base(to), old)
	}
	v.stale(dest)
	if !again {
		v.notice(cache.Notice{Kind: cache.NoticeConflict, Path: dest, Copy: to})
	}
	return nil
}

// move gives a node another place in the tree.
func (v *VFS) move(k, to *Node, name string, target *Node) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if target != nil && target != k {
		target.parent.drop(target)
	}
	// drop needs the name under which the node is kept, which an answer of the device may have changed.
	for key, x := range k.parent.kids {
		if x == k {
			delete(k.parent.kids, key)
			k.parent.removed[key] = time.Now()
		}
	}
	k.parent, k.entry.Name = to, name
	k.own = time.Now()
	to.kids[name] = k
	delete(to.removed, name)
}

func (n *Node) renameDir(ctx context.Context, to *Node, newName string) error {
	v := n.v
	v.names.Lock()
	defer v.names.Unlock()
	v.mu.Lock()
	from, dest, target := n.path(), join(to.path(), newName), to.find(newName)
	if target == n {
		target = nil
	}
	v.mu.Unlock()
	if from == dest {
		return nil
	}
	if strings.HasPrefix(v.c.Key(dest)+"/", v.c.Key(from)+"/") && v.c.Key(dest) != v.c.Key(from) {
		return syscall.EINVAL
	}
	if target != nil {
		if !target.IsDir() {
			return syscall.ENOTDIR
		}
		if err := v.r.Remove(ctx, dest, true); err != nil && !notFound(err) {
			return err
		}
	}
	release := v.c.Hold(from)
	defer release()
	e, err := v.r.Rename(ctx, from, dest, false)
	if err != nil {
		return err
	}
	v.c.RenameDir(from, dest)
	v.mu.Lock()
	n.entry, n.at = *e, time.Now()
	v.mu.Unlock()
	v.move(n, to, newName, target)
	return nil
}
