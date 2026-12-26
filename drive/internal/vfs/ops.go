package vfs

import (
	"context"
	"errors"
	"slices"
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

type programKey struct{}

// As returns a context for what a program asks, named as by the package program. It matters for changes: a program may
// replace what it has read itself.
func As(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, programKey{}, name)
}

func asker(ctx context.Context) string {
	name, _ := ctx.Value(programKey{}).(string)
	return name
}

// Handle is an open file.
type Handle struct {
	*cache.Handle
	node  *Node
	end   bool // write at the end only
	write bool
	by    string // the program
}

func (n *Node) handle(ctx context.Context, h *cache.Handle, m Mode) *Handle {
	x := &Handle{Handle: h, node: n, end: m.End, write: m.Write, by: asker(ctx)}
	n.v.mu.Lock()
	n.handles = append(n.handles, x)
	n.v.mu.Unlock()
	return x
}

// Close ends the use of the handle.
func (h *Handle) Close() {
	h.node.v.mu.Lock()
	h.node.handles = slices.DeleteFunc(h.node.handles, func(x *Handle) bool { return x == h })
	h.node.v.mu.Unlock()
	h.Handle.Close()
}

// Attr returns how the open file is now.
func (h *Handle) Attr() Attr {
	h.node.v.mu.Lock()
	here := h.node.here()
	h.node.v.mu.Unlock()
	a := h.node.Attr()
	if !here {
		a.local(h.Info())
	}
	return a
}

// SetTime sets when the open file was changed.
func (h *Handle) SetTime(ctx context.Context, t time.Time) error {
	if err := h.node.v.refuse(h.node.Path(), ChangeWrite); err != nil {
		return err
	}
	if h.Handle.SetTime(t.UnixNano()) {
		return nil
	}
	return h.node.SetTime(ctx, t)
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

// refuse is the error for a change of path that may not be made, or nil.
func (v *VFS) refuse(path string, c Change) error {
	if v.o.ReadOnly {
		return syscall.EROFS
	}
	if v.o.WriteCheck != nil {
		return v.o.WriteCheck(path, c)
	}
	return nil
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
	if clock().Sub(at) < age {
		return &e, nil
	}
	since := v.c.Next()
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
	if n.own > since { // a save of ours has ended meanwhile
		e = n.entry
		now = &e
	} else if now.Dir == n.IsDir() {
		now.Name = n.entry.Name
		n.entry, n.at = *now, clock()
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
	path, unlock := n.use()
	defer unlock()
	if m.Write {
		if err := v.refuse(path, ChangeWrite); err != nil {
			return nil, err
		}
	}
	return n.open(ctx, path, m)
}

func (n *Node) open(ctx context.Context, path string, m Mode) (*Handle, error) {
	v := n.v
	asOf := v.c.Next()
	h, err := v.c.OpenChanged(path, m.Write, asker(ctx))
	if errors.Is(err, cache.ErrSaved) { // so the tree has what the device has since: see VFS.saved
		age := v.freshFor()
		if m.Write {
			age = freshToWrite
		} else if v.c.Has(path) {
			age = freshToRead
		}
		now, err2 := n.now(ctx, path, age)
		if err2 != nil {
			return nil, err2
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
		h, err = v.c.OpenAsOf(path, now, asOf, m.Write, asker(ctx))
	}
	if err != nil {
		return nil, err
	}
	if m.Write && m.Cut {
		if err := h.Truncate(ctx, 0); err != nil {
			h.Close()
			return nil, err
		}
	}
	return n.handle(ctx, h, m), nil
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
	if err := v.refuse(path, ChangeWrite); err != nil {
		return nil, err
	}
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
	var now *remote.Entry
	if old := v.c.Release(path); old != nil { // a program has deleted it, and the device has it still
		now = &remote.Entry{Name: name, Size: old.Size, MTime: old.MTime}
	}
	h, err := v.c.Open(path, now, true, asker(ctx))
	if err != nil {
		return nil, err
	}
	if now != nil {
		if err := h.Truncate(ctx, 0); err != nil {
			h.Close()
			return nil, err
		}
	}
	l := h.Info()
	v.mu.Lock()
	k = n.set(remote.Entry{Name: name, MTime: l.ModTime}, true)
	v.mu.Unlock()
	return k.handle(ctx, h, m), nil
}

// TruncateOpen is Truncate for a program that has the file open.
func (n *Node) TruncateOpen(ctx context.Context, size int64) error {
	n.v.mu.Lock()
	h := n.opened(asker(ctx))
	n.v.mu.Unlock()
	if h != nil && h.write {
		return h.Truncate(ctx, size)
	}
	return n.Truncate(ctx, size)
}

// Truncate sets the size of a file.
func (n *Node) Truncate(ctx context.Context, size int64) error {
	n.v.mu.Lock()
	here, open := n.here(), n.opened(asker(ctx))
	n.v.mu.Unlock()
	if !here {
		if open == nil || !open.write {
			return syscall.ESTALE
		}
		return open.Truncate(ctx, size)
	}
	h, err := n.Open(ctx, Mode{Write: true, Cut: size == 0})
	if err != nil {
		return err
	}
	defer h.Close()
	return h.Truncate(ctx, size)
}

// Sync returns when the changes of a file are safe on this computer.
func (n *Node) Sync() error {
	n.v.mu.Lock()
	open := slices.Clone(n.handles)
	n.v.mu.Unlock()
	if len(open) == 0 {
		return n.v.c.Sync(n.Path())
	}
	errs := make([]error, 0, len(open))
	for _, h := range open {
		errs = append(errs, h.Sync())
	}
	return errors.Join(errs...)
}

// SetTime sets when the node was changed.
func (n *Node) SetTime(ctx context.Context, t time.Time) error {
	v := n.v
	if err := v.refuse(n.Path(), ChangeWrite); err != nil {
		return err
	}
	v.mu.Lock()
	here, open := n.here(), n.opened(asker(ctx))
	v.mu.Unlock()
	if !here {
		if open == nil {
			return syscall.ESTALE
		}
		open.Handle.SetTime(t.UnixNano())
		return nil
	}
	path, unlock := n.use()
	defer unlock()
	if !n.IsDir() && v.c.SetTime(path, t.UnixNano()) {
		return nil
	}
	var was, e *remote.Entry
	var err error
	for age := freshToWrite; ; age = 0 {
		// The answer is the file as it is then. Without knowing what it was before, it could be taken for the one that was
		// read here, also if somebody else has changed it since.
		var expect *remote.Expect
		if !n.IsDir() {
			if was, err = n.now(ctx, path, age); err != nil {
				return err
			}
			if was == nil {
				return syscall.ENOENT
			}
			expect = was.Expected()
		}
		e, err = v.r.SetTime(ctx, path, t.UnixNano(), expect)
		if remote.Code(err) != remote.CodeChanged || age == 0 {
			break
		}
	}
	if remote.Code(err) == remote.CodeUnsupported || err != nil && n.IsDir() && remote.Code(err) != "" && !notFound(err) {
		return nil // no program is worse off without the time of a folder
	}
	if err != nil {
		return err
	}
	v.mu.Lock()
	e.Name = n.entry.Name
	n.entry, n.at, n.own = *e, clock(), v.c.Next()
	v.mu.Unlock()
	if was != nil {
		v.c.Same(path, was, e)
	}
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
	if err := v.refuse(paths[0], ChangeWrite); err != nil {
		return nil, err
	}
	if _, ok := v.c.Changed(paths[0]); ok {
		return nil, syscall.EEXIST
	}
	if v.c.Release(paths[0]) != nil {
		if err := v.r.Remove(ctx, paths[0], false); err != nil && !notFound(err) {
			return nil, err
		}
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
	k := n.set(remote.Entry{Name: name, Dir: true, MTime: clock().UnixNano()}, true)
	k.listed = clock()
	return k, nil
}

// MayRemove tells whether Remove can work now. Windows asks this, and doesn't tell a program what comes of it later.
func (v *VFS) MayRemove(ctx context.Context, path string) error {
	if err := v.refuse(strings.Trim(path, "/"), ChangeRemove); err != nil {
		return err
	}
	n, err := v.Lookup(ctx, path)
	if err != nil {
		return err
	}
	if !n.IsDir() && v.c.Standing(n.Path()) == cache.OnlyHere {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, v.o.Patience)
	defer cancel()
	if v.r.WaitConnected(ctx) != nil {
		return syscall.ETIMEDOUT
	}
	return nil
}

// Remove deletes a file, or an empty folder.
func (n *Node) Remove(ctx context.Context, name string) error {
	v := n.v
	if err := v.refuse(join(n.Path(), name), ChangeRemove); err != nil {
		return err
	}
	k, err := n.lookup(ctx, name, v.freshFor())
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
	v.mu.Lock()
	was := cache.VersionOf(&k.entry)
	v.mu.Unlock()
	if v.c.Standing(path) == cache.OnlyHere {
		was = nil
	} else {
		if kept, err := v.keepOther(ctx, k, path); err != nil {
			return err
		} else if !kept {
			if was, err = v.removeThere(ctx, k, path, was); err != nil {
				return err
			}
		}
	}
	after := v.c.ReleaseIn(path)
	v.c.Remove(path, was)
	v.mu.Lock()
	k.parent.drop(k)
	v.spaceAt = time.Time{}
	v.mu.Unlock()
	return v.removeNow(ctx, after)
}

// removeThere deletes a file on the device. If a program has moved it away there to write a new one, and the device doesn't
// have that yet, it is deleted after it: the device must always have one of them.
func (v *VFS) removeThere(ctx context.Context, k *Node, path string, was *cache.Version) (*cache.Version, error) {
	v.mu.Lock()
	from := k.from
	v.mu.Unlock()
	if _, changed := v.c.Changed(from); from != "" && changed {
		now, err := v.r.Stat(ctx, path)
		if notFound(err) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if was = cache.VersionOf(now); v.c.Withhold(path, was, from) {
			return was, nil
		}
	}
	if err := v.r.Remove(ctx, path, false); err != nil && !notFound(err) {
		return nil, err
	}
	return was, nil
}

// removeNow deletes files that the device has kept for one that won't come now.
func (v *VFS) removeNow(ctx context.Context, all []cache.Kept) error {
	for _, k := range all {
		err := v.r.RemoveIf(ctx, k.Name, k.Expected())
		if err != nil && !notFound(err) {
			v.stale(k.Name)
			if remote.Code(err) != remote.CodeChanged { // else it is somebody else's now
				return err
			}
		}
	}
	return nil
}

func (n *Node) removeDir(ctx context.Context, k *Node) error {
	v := n.v
	v.names.Lock()
	defer v.names.Unlock()
	path := k.Path()
	if v.c.ChangedUnder(path) {
		return syscall.ENOTEMPTY
	}
	if err := v.removeNow(ctx, v.c.ReleaseIn(path)); err != nil {
		return err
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
	name, by := k.guard, k.by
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
	if !v.c.Foreign(ctx, path, now, by) {
		return false, nil // the program opened it there, so it knows it
	}
	to, err := v.c.FreeName(ctx, name, "other version")
	if err != nil {
		return false, err
	}
	e, err := v.r.Rename(ctx, path, to, false, nil)
	if err != nil {
		return false, err
	}
	// What another program here makes of it goes with it. Changes of the one that replaces it are replaced too.
	if _, changed := v.c.Changed(path); changed && v.c.Writer(path) != by || !changed && v.c.InUse(path) {
		v.c.Rename(path, to, cache.Renamed{Now: e, By: []string{by}})
	}
	v.saved(to, e)
	v.c.Parted(name)
	v.notice(cache.Notice{Kind: cache.NoticeOther, Path: name, Copy: to})
	return true, nil
}

func (v *VFS) notice(n cache.Notice) {
	n.At = clock()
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
	if err := v.refuse(join(n.Path(), name), ChangeRename); err != nil {
		return err
	}
	if err := v.refuse(join(to.Path(), newName), ChangeRename); err != nil {
		return err
	}
	if err := v.goodName(newName); err != nil {
		return err
	}
	k, err := n.lookup(ctx, name, v.freshFor())
	if err != nil {
		return err
	}
	if err := to.fresh(ctx, v.freshFor()); err != nil {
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
	by := []string{asker(ctx)}
	if w := v.c.Writer(from); w != by[0] {
		by = append(by, w)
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
		return v.renameHere(ctx, k, from, to, newName, dest, target, replace, by)
	}
	err = v.renameThere(ctx, k, from, to, newName, dest, target, replace, by)
	if _, changed := v.c.Changed(from); changed && notFound(err) { // it was deleted there, but not what we make of it
		if _, gone := v.r.Stat(ctx, from); notFound(gone) {
			return v.renameHere(ctx, k, from, to, newName, dest, target, replace, by)
		}
	}
	return err
}

// renameHere renames a file that the device doesn't have yet. So there is nothing to do there: it is saved as dest.
func (v *VFS) renameHere(ctx context.Context, k *Node, from string, to *Node, newName, dest string, target *Node, replace bool, by []string) error {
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
	freed := v.c.Release(dest)
	if target == nil && !freed.Is(now) {
		now = nil // nobody here knew of it, so the save must find it
	}
	v.c.Rename(from, dest, cache.Renamed{Replaced: now, By: by})
	v.move(k, from, to, newName, target)
	return nil
}

// unknown looks at a file that the device has, but the tree hasn't: whether it is somebody else's, or else what to replace.
func (v *VFS) unknown(ctx context.Context, path string) (expect *remote.Expect, theirs bool, _ error) {
	now, err := v.r.Stat(ctx, path)
	switch {
	case notFound(err):
		return &remote.Expect{Absent: true}, false, nil
	case err != nil:
		return nil, false, err
	case now.Dir:
		return nil, false, syscall.EISDIR
	}
	return now.Expected(), !v.c.LeftBehind(ctx, path, now), nil
}

func (v *VFS) renameThere(ctx context.Context, k *Node, from string, to *Node, newName, dest string, target *Node, replace bool, by []string) error {
	guard, ours := "", false
	if v.c.Seen(from) {
		now, err := v.r.Stat(ctx, from)
		if notFound(err) {
			v.stale(from)
		}
		if err != nil {
			return err
		}
		if v.c.Foreign(ctx, from, now, by...) {
			guard = from
		}
		ours = guard == ""
	}
	var e, replaced *remote.Entry
	var freed *cache.Version // what the device still has there, though a program has deleted it
	unknown := false         // there is a file that the tree doesn't have
	var err error
	for try := 1; ; try++ {
		replaced = nil
		var expect *remote.Expect
		switch {
		case unknown:
			var theirs bool
			if expect, theirs, err = v.unknown(ctx, dest); err != nil {
				return err
			}
			if theirs {
				return v.renameBeside(ctx, k, from, dest, by)
			}
		case target != nil:
			kept, err := v.keepOther(ctx, target, dest)
			if err != nil {
				return err
			}
			if kept {
				expect = &remote.Expect{Absent: true}
			} else if v.c.Seen(dest) {
				now, err := v.r.Stat(ctx, dest)
				switch {
				case notFound(err):
					expect = &remote.Expect{Absent: true}
				case err != nil:
					return err
				case v.c.Foreign(ctx, dest, now, by...):
					return v.renameBeside(ctx, k, from, dest, by)
				default:
					replaced, expect = now, now.Expected()
				}
			}
		case freed != nil: // so it isn't that any more: it was deleted just now, or is somebody else's
			now, err := v.r.Stat(ctx, dest)
			if err != nil && !notFound(err) {
				return err
			}
			if err == nil && !freed.Is(now) {
				return v.renameBeside(ctx, k, from, dest, by)
			}
			if expect = freed.Expected(); err != nil {
				expect = &remote.Expect{Absent: true}
			}
		}
		if freed == nil {
			if freed = v.c.Release(dest); freed != nil && expect == nil {
				expect = freed.Expected()
			}
		}
		e, err = v.r.Rename(ctx, from, dest, freed != nil || target != nil || unknown, expect)
		code := remote.Code(err)
		unknown = unknown || code == remote.CodeExists && replace && target == nil
		if code != remote.CodeChanged && (code != remote.CodeExists || !unknown) || try == maxTries {
			break
		}
	}
	if err != nil {
		if remote.Code(err) == remote.CodeExists || notFound(err) {
			v.stale(dest)
			v.stale(from)
		}
		return err
	}
	// What was to be deleted after the file that this one replaces. The device has this one already.
	after := v.c.ReleaseIn(dest)
	v.c.Rename(from, dest, cache.Renamed{Now: e, Replaced: replaced, By: by, Ours: ours})
	v.mu.Lock()
	k.entry, k.at = *e, clock()
	if guard != "" {
		k.guard = guard
	}
	k.by = by[0]
	v.mu.Unlock()
	v.move(k, from, to, newName, target)
	if err := v.removeNow(ctx, after); err != nil {
		v.log.Warn("a deleted file stays on the device", "err", err)
	}
	return nil
}

const maxTries = 5 // of a rename, if others change the file all the time

// renameBeside is for a file that was to replace one that somebody else changed meanwhile. The program is told that it
// worked: it has saved its file, only under another name, which the person is told.
func (v *VFS) renameBeside(ctx context.Context, k *Node, from, dest string, by []string) error {
	to, was := v.c.CopyOf(dest)
	again := false
	if to != "" && !v.c.InUse(to) { // else somebody works on the copy here
		now, err := v.r.Stat(ctx, to)
		if err != nil && !notFound(err) {
			return err
		}
		again = err == nil && was.Is(now)
	}
	var e *remote.Entry
	for try := 1; ; try++ {
		var expect *remote.Expect
		var err error
		if again {
			expect = was.Expected()
		} else if to, err = v.c.FreeName(ctx, dest, "conflict"); err != nil {
			return err
		}
		e, err = v.r.Rename(ctx, from, to, again, expect)
		if err == nil {
			break
		}
		if code := remote.Code(err); code != remote.CodeChanged && code != remote.CodeExists || try == maxTries {
			return err
		}
		again = false
	}
	var replaced *remote.Entry
	if again {
		replaced = &remote.Entry{Size: was.Size, MTime: was.MTime}
	}
	v.c.Rename(from, to, cache.Renamed{Now: e, Replaced: replaced, By: by, Beside: true})
	v.c.Copied(dest, to, e, by[0])
	v.mu.Lock()
	d := v.at(dir(to))
	var old *Node
	if d != nil {
		old = d.kids[base(to)]
	}
	k.entry, k.at = *e, clock()
	v.mu.Unlock()
	if d != nil {
		v.move(k, from, d, base(to), old)
	}
	v.stale(dest)
	if !again {
		v.notice(cache.Notice{Kind: cache.NoticeConflict, Path: dest, Copy: to})
	}
	return nil
}

// move gives a node another place in the tree.
func (v *VFS) move(k *Node, from string, to *Node, name string, target *Node) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if target != nil && target != k {
		target.parent.drop(target)
	}
	// drop needs the name under which the node is kept, which an answer of the device may have changed.
	for key, x := range k.parent.kids {
		if x == k {
			delete(k.parent.kids, key)
			k.parent.removed[key] = v.c.Next()
		}
	}
	if k.from == "" {
		k.from = from
	}
	k.parent, k.entry.Name = to, name
	if k.from == k.path() {
		k.from = ""
	}
	k.own = v.c.Next()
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
		if v.c.ChangedUnder(dest) {
			return syscall.ENOTEMPTY
		}
		if err := v.removeNow(ctx, v.c.ReleaseIn(dest)); err != nil {
			return err
		}
		if err := v.r.Remove(ctx, dest, true); err != nil && !notFound(err) {
			return err
		}
	}
	release := v.c.Hold(from)
	defer release()
	e, err := v.r.Rename(ctx, from, dest, false, nil)
	if err != nil {
		return err
	}
	v.c.RenameDir(from, dest)
	v.mu.Lock()
	n.entry, n.at = *e, clock()
	v.mu.Unlock()
	v.move(n, from, to, newName, target)
	return nil
}
