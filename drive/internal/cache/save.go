package cache

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/remote"
)

// job is one save, from the moment it is planned.
type job struct {
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	now    chan struct{} // closed if it shouldn't wait
	isNow  bool
}

// queue plans a save. The contents don't change while there is a job: a change ends it first.
func (it *Item) queue(delay time.Duration) {
	it.unqueued = false
	if it.held > 0 || it.gone || !it.info.Dirty || it.c.ctx.Err() != nil {
		return
	}
	if it.job != nil {
		if delay == 0 && !it.job.isNow {
			it.job.isNow = true
			close(it.job.now)
		}
		return
	}
	j := &job{done: make(chan struct{}), now: make(chan struct{})}
	j.ctx, j.cancel = context.WithCancel(it.c.ctx)
	it.job = j
	it.c.work.Go(func() {
		it.save(j, delay)
		j.cancel()
		it.mu.Lock()
		it.job = nil
		if it.opens == 0 && (it.gone || !it.info.Dirty) {
			it.closeData()
		}
		close(j.done)
		it.mu.Unlock()
	})
}

// _stop ends a save and waits for it. It may still have succeeded.
func (it *Item) _stop() {
	for it.job != nil {
		j := it.job
		j.cancel()
		it.mu.Unlock()
		<-j.done
		it.mu.Lock()
	}
}

// pause waits, and returns false if the save isn't wanted any more.
func (it *Item) pause(j *job, d time.Duration, now <-chan struct{}) bool {
	it.c.mu.Lock()
	hurry := it.c.hurry
	it.c.mu.Unlock()
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-now:
	case <-hurry:
	case <-j.ctx.Done():
	}
	return j.ctx.Err() == nil
}

const lastRetry = 5 * time.Minute

func (it *Item) save(j *job, delay time.Duration) {
	it.mu.Lock()
	var err error
	if it.info.Open {
		err = it.finish()
	}
	it.rest()
	it.mu.Unlock()
	if err != nil {
		it.failed(err)
	}
	if !it.pause(j, delay, j.now) {
		return
	}
	for wait := it.c.o.Retry; ; wait = min(wait*2, lastRetry) {
		if it.c.r.WaitConnected(j.ctx) != nil {
			return
		}
		select {
		case it.c.slots <- struct{}{}:
		case <-j.ctx.Done():
			return
		}
		err := it.send(j.ctx)
		<-it.c.slots
		if err == nil || j.ctx.Err() != nil {
			return
		}
		it.failed(err)
		if passes(err) {
			wait = min(wait, it.c.o.Retry)
		}
		it.mu.Lock()
		it.rest()
		it.mu.Unlock()
		if !it.pause(j, wait, nil) {
			return
		}
	}
}

// rest closes the data of a file that nobody has open: thousands may wait for a connection.
func (it *Item) rest() {
	if it.opens == 0 {
		it.closeData()
	}
}

// passes tells whether an error is one of the connection, which nobody has to be told.
func passes(err error) bool {
	return errors.Is(err, remote.ErrOffline) || errors.Is(err, remote.ErrUnknown) || errors.Is(err, remote.ErrLost) || errors.Is(err, remote.ErrTimeout)
}

func (it *Item) failed(err error) {
	it.mu.Lock()
	it.lastErr = err
	tell := !it.told && !passes(err)
	it.told = it.told || tell
	path := it.info.target()
	it.mu.Unlock()
	it.c.log.Warn("a file can't be saved now", "err", err)
	if tell {
		it.c.notice(Notice{Kind: NoticeFailed, Path: path, Err: err.Error()})
	}
}

// note changes the notes, and writes them.
func (it *Item) note(change func(i *info)) (*info, error) {
	it.mu.Lock()
	defer it.mu.Unlock()
	change(it.info)
	if err := it.info.write(it.meta, false); err != nil {
		return nil, err
	}
	return it.info.clone(), nil
}

const maxRounds = 10

// send saves the file, or a copy beside it if somebody else changed it. Until the device has confirmed that, nothing here
// is given up. What was sent is noted before it is sent: after a break that tells our own file from somebody else's.
func (it *Item) send(ctx context.Context) error {
	i, err := it.note(func(*info) {})
	if err != nil {
		return err
	}
	if len(i.Leftover) > 0 {
		if i, err = it.clean(ctx, i); err != nil {
			return err
		}
	}
	if i.Recovered && i.SaveAs == "" {
		if i, err = it.recovered(ctx, i); err != nil {
			return err
		}
	}
	fd := it.fdNow()
	if fd == nil {
		return errors.New("the file in the cache can't be read")
	}
	ask, asked, waited, madeDirs := len(i.Sent) > 0, false, 0, false
	for range maxRounds {
		if ask {
			if asked { // the server may still be busy with a save that was cut off
				select {
				case <-time.After(it.c.o.Patience):
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			asked = true
			now, err := it.c.r.Stat(ctx, i.target())
			if err != nil && remote.Code(err) != remote.CodeNotFound {
				return err
			}
			if err != nil {
				now = nil
			}
			next, done, err := it.judge(ctx, i, now, waited)
			if done || err != nil {
				return err
			}
			if next == nil { // what is there may be our own file, that the server is still giving up
				waited++
				continue
			}
			i, ask = next, false
		}
		mtime := i.ModTime
		for i.ambiguous(mtime) {
			mtime += int64(2 * time.Second)
		}
		added := false
		if i, err = it.note(func(n *info) {
			s := sent{Version{i.Size, mtime}, i.Contents}
			if added = !slices.Contains(n.Sent, s); added {
				n.Sent = append(n.Sent, s)
			}
		}); err != nil {
			return err
		}
		e, err := it.c.r.Put(ctx, i.target(), i.Size, mtime, i.Base.expect(), fd)
		code := remote.Code(err)
		switch {
		case err == nil && e.Size == i.Size:
			return it.saved(ctx, i, e)
		case err == nil:
			return fmt.Errorf("the device saved %d bytes of %d", e.Size, i.Size)
		case errors.Is(err, remote.ErrUnknown):
			if ctx.Err() != nil {
				return err
			}
			if err := it.c.r.WaitConnected(ctx); err != nil {
				return err
			}
			ask = true
			continue
		case code == remote.CodeIncomplete:
			ask = true
			continue
		}
		// Nothing of it was written for sure. Without the note, a file that somebody else saved in the same second can't be
		// taken for ours.
		var noteErr error
		if i, noteErr = it.note(func(n *info) {
			if added && len(n.Sent) > 0 {
				n.Sent = n.Sent[:len(n.Sent)-1]
			}
		}); noteErr != nil {
			return err
		}
		if code == remote.CodeChanged || code == remote.CodeExists || code == remote.CodeIsDir {
			ask = true
			continue
		}
		if code == remote.CodeNotFound && !madeDirs {
			madeDirs = true
			if err := it.c.mkdirs(ctx, parent(i.target())); err != nil {
				return err
			}
			continue
		}
		return err
	}
	return errors.New("the file changes all the time on the device")
}

// ambiguous tells whether a file of our size with this time couldn't be told from one that is or may be on the device.
func (i *info) ambiguous(mtime int64) bool {
	like := func(v Version) bool {
		return v.Size == i.Size && (sameTime(mtime, v.MTime) || sameTime(v.MTime, mtime))
	}
	if i.Base != nil && like(*i.Base) {
		return true
	}
	return slices.ContainsFunc(i.Sent, func(s sent) bool { return s.Contents != i.Contents && like(s.Version) })
}

// judge finds out what the file on the device is after a save that went wrong. It returns the notes for the next try, or
// nil if it is too early to tell.
func (it *Item) judge(ctx context.Context, i *info, now *remote.Entry, waited int) (_ *info, done bool, err error) {
	// What was sent stays in the notes: the server may finish a save after the connection is gone.
	again := func(base *Version) (*info, bool, error) {
		i, err := it.note(func(n *info) { n.Base = base })
		return i, false, err
	}
	if now == nil {
		return again(nil)
	}
	if !now.Dir {
		for _, s := range slices.Backward(i.Sent) {
			if !s.arrived(now) {
				continue
			}
			if s.Contents == i.Contents {
				return nil, true, it.saved(ctx, i, now)
			}
			return again(VersionOf(now)) // an older save of ours
		}
		if i.Base.is(now) {
			return again(i.Base)
		}
		damaged, err := it.c.damaged(ctx, i.target(), now, i.Sent)
		switch {
		case err != nil && remote.Code(err) != remote.CodeChanged && remote.Code(err) != remote.CodeNotFound:
			return nil, false, err
		case damaged:
			return again(VersionOf(now))
		}
	}
	if len(i.Sent) > 0 && waited < 2 {
		return nil, false, nil
	}
	copyName, err := it.c.FreeName(ctx, i.Name, "conflict")
	if err != nil {
		return nil, false, err
	}
	it.c.log.Info("somebody else changed a file too")
	if it.c.o.Stale != nil {
		it.c.o.Stale(i.Name)
	}
	next, err := it.note(func(n *info) { n.SaveAs, n.NewCopy, n.Base, n.Sent = copyName, true, nil, nil })
	return next, false, err
}

// arrived tells whether what the device has is the file that was sent.
func (s *sent) arrived(now *remote.Entry) bool {
	return !now.Dir && s.Size == now.Size && sameTime(s.MTime, now.MTime)
}

// damaged tells whether a save of ours that broke off left a file as it is now. The server gives a file that it rewrites
// in place one byte more than was announced, a zero, until everything is there. Its time can be any.
func (c *Cache) damaged(ctx context.Context, name string, now *remote.Entry, all []sent) (bool, error) {
	if now.Dir || !slices.ContainsFunc(all, func(s sent) bool { return now.Size == s.Size+1 }) {
		return false, nil
	}
	var last []byte
	_, err := c.r.Read(ctx, name, now.Size-1, 1, VersionOf(now).expect(), func(b []byte) error {
		last = append(last, b...)
		return nil
	})
	return err == nil && len(last) == 1 && last[0] == 0, err
}

// recovered finds a name for a file that was perhaps only half written.
func (it *Item) recovered(ctx context.Context, i *info) (*info, error) {
	_, err := it.c.r.Stat(ctx, i.Name)
	if remote.Code(err) == remote.CodeNotFound && len(i.Sent) == 0 {
		return it.note(func(n *info) { n.Base, n.Recovered = nil, false })
	}
	if err != nil && remote.Code(err) != remote.CodeNotFound {
		return nil, err
	}
	name, err := it.c.FreeName(ctx, i.Name, "recovered")
	if err != nil {
		return nil, err
	}
	return it.note(func(n *info) { n.SaveAs, n.Base, n.Sent = name, nil, nil })
}

// clean removes what earlier saves may have left under a name that the file no longer has.
func (it *Item) clean(ctx context.Context, i *info) (*info, error) {
	for _, l := range i.Leftover {
		now, err := it.c.r.Stat(ctx, l.Name)
		if remote.Code(err) == remote.CodeNotFound {
			continue
		}
		if err != nil {
			return nil, err
		}
		ours := slices.ContainsFunc(l.Sent, func(s sent) bool { return s.arrived(now) })
		if !ours {
			if ours, err = it.c.damaged(ctx, l.Name, now, l.Sent); err != nil {
				return nil, err
			}
		}
		if ours {
			if err := it.c.r.Remove(ctx, l.Name, false); err != nil && remote.Code(err) != remote.CodeNotFound {
				return nil, err
			}
		}
		if it.c.o.Stale != nil {
			it.c.o.Stale(l.Name)
		}
	}
	return it.note(func(n *info) { n.Leftover = nil })
}

func (c *Cache) mkdirs(ctx context.Context, dir string) error {
	if dir == "" {
		return nil
	}
	e, err := c.r.Stat(ctx, dir)
	switch {
	case err == nil && e.Dir:
		return nil
	case err == nil:
		return &remote.Error{Code: remote.CodeNotDir, Message: "The folder of the file isn't there any more."}
	case remote.Code(err) != remote.CodeNotFound:
		return err
	}
	if err := c.mkdirs(ctx, parent(dir)); err != nil {
		return err
	}
	if err := c.r.Mkdir(ctx, dir); err != nil && remote.Code(err) != remote.CodeExists {
		return err
	}
	if c.o.Stale != nil {
		c.o.Stale(dir)
	}
	return nil
}

func (it *Item) fdNow() (fd interface {
	ReadAt([]byte, int64) (int, error)
}) {
	it.mu.Lock()
	defer it.mu.Unlock()
	f, err := it.file()
	if err != nil {
		return nil
	}
	return f
}

// saved notes that the device has the file: i, as e.
func (it *Item) saved(ctx context.Context, i *info, e *remote.Entry) error {
	c := it.c
	v := *VersionOf(e)
	name := i.target()
	c.mu.Lock()
	it.mu.Lock()
	it.info.From, it.info.Base, it.info.Sent = VersionOf(e), nil, nil
	it.info.Dirty, it.info.Open, it.info.Recovered, it.info.SaveAs = false, false, false, ""
	it.info.NewCopy = false
	it.lastErr, it.told, it.sawn, it.changes = nil, false, true, 0
	wantTime := it.info.ModTime
	it.info.ModTime = e.MTime
	c.count(it, false)
	for _, k := range []string{c.key(i.Name), it.id} {
		if c.items[k] == it {
			delete(c.items, k)
		}
	}
	var other *Item
	if old := c.items[c.key(name)]; old != nil {
		other = old
	}
	it.info.Name = name
	if i.SaveAs != "" && !i.Recovered {
		// Who still has the old version open saves it to the same copy again.
		if s := c.seen[c.key(i.Name)]; s != nil {
			s.copy, s.copyIs = name, VersionOf(e)
		} else {
			c.seen[c.key(i.Name)] = &seen{at: time.Now(), copy: name, copyIs: VersionOf(e)}
		}
	}
	c.sawLocked(name, v)
	keep := other == nil || !other.lockedDirty()
	if keep {
		c.items[c.key(name)] = it
	} else {
		it.gone = true
		other = nil
	}
	err := it.info.write(it.meta, false)
	if !keep {
		it.unlink()
	}
	it.signal()
	it.mu.Unlock()
	c.mu.Unlock()
	if other != nil {
		other.retire()
	}
	if err != nil { // the old notes would save it again, which harms nothing
		c.log.Error("notes about a saved file", "err", err)
	}
	if wantTime != i.ModTime {
		if e2, err := c.r.SetTime(ctx, name, wantTime); err == nil {
			c.Same(name, e, e2)
			e = e2
		}
	}
	if c.o.Saved != nil {
		c.o.Saved(name, e)
	}
	switch {
	case i.Recovered && i.SaveAs != "":
		c.notice(Notice{Kind: NoticeRecovered, Path: i.Name, Copy: name})
	case i.NewCopy:
		c.notice(Notice{Kind: NoticeConflict, Path: i.Name, Copy: name})
	}
	return nil
}

func (it *Item) lockedDirty() bool {
	it.mu.Lock()
	defer it.mu.Unlock()
	return it.info.Dirty
}
