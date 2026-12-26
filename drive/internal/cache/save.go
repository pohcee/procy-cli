package cache

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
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
	if err := it.settle(j); err != nil { // a full disk, perhaps; then it is all the more needed on the device
		it.c.log.Warn("a file isn't safe from a power cut", "err", err)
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

// refusal tells whether an error is the device's refusal that waiting doesn't end: the person may not change the file.
func refusal(err error) bool {
	code := remote.Code(err)
	return code == remote.CodeReadOnly || code == remote.CodeDenied
}

// passes tells whether an error is one of the connection, which nobody has to be told.
func passes(err error) bool {
	return errors.Is(err, remote.ErrOffline) || errors.Is(err, remote.ErrUnknown) || errors.Is(err, remote.ErrLost) || errors.Is(err, remote.ErrTimeout)
}

func (it *Item) failed(err error) {
	it.mu.Lock()
	it.lastErr, it.failedN = err, it.c.failures.Add(1)
	tell := !it.told && !passes(err)
	it.told = it.told || tell
	path := it.info.target()
	it.mu.Unlock()
	it.c.log.Warn("a file can't be saved now", "err", err)
	if tell {
		it.c.notice(Notice{Kind: NoticeFailed, Path: path, Err: err.Error()})
	}
}

// note changes the notes about a save, and writes them. On a full disk it goes on without: a save is the way out of that.
// If the program crashed then, there would be a conflict copy more, and nothing lost.
func (it *Item) note(change func(i *info)) *info {
	it.mu.Lock()
	defer it.mu.Unlock()
	change(it.info)
	if err := it.jot(); err != nil {
		it.c.log.Warn("notes about a save", "err", err)
	}
	return it.info.clone()
}

const maxRounds = 10

// send saves the file, or a copy beside it if somebody else changed it. Until the device has confirmed that, nothing here
// is given up. What was sent is noted before it is sent: after a break that tells our own file from somebody else's.
func (it *Item) send(ctx context.Context) error {
	it.mu.Lock()
	i := it.info.clone()
	it.mu.Unlock()
	i, err := it.clean(ctx, i)
	if err != nil {
		return err
	}
	if i.Recovered && i.SaveAs == "" {
		if i, err = it.recovered(ctx, i); err != nil {
			return err
		}
	}
	if i, err = it.spareCopy(ctx, i); err != nil {
		return err
	}
	fd := it.fdNow()
	if fd == nil {
		return errors.New("the file in the cache can't be read")
	}
	ask, asked, waited, madeDirs := len(i.Sent) > 0 || i.Base != nil && *i.Base == never, false, 0, false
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
		i = it.note(func(n *info) {
			s := sent{Version{i.Size, mtime}, i.Contents}
			if added = !slices.Contains(n.Sent, s); added {
				n.Sent = append(n.Sent, s)
			}
		})
		release, err := it.c.alone(ctx, i.target())
		if err != nil {
			return err
		}
		e, err := it.c.r.Put(ctx, i.target(), i.Size, mtime, i.Base.expect(), fd)
		release()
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
		if code == "" || code == remote.CodeCanceled { // a new change stopped it: the device may have all of it, or a part
			return err
		}
		// Nothing of it was written for sure. Without the note, a file that somebody else saved in the same second can't be
		// taken for ours.
		i = it.note(func(n *info) {
			if added && len(n.Sent) > 0 {
				n.Sent = n.Sent[:len(n.Sent)-1]
			}
		})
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
		return v.Size == i.Size && (remote.SameTime(mtime, v.MTime) || remote.SameTime(v.MTime, mtime))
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
	again := func(base *Version) (*info, bool, error) { //nolint:unparam // as judge returns it
		return it.note(func(n *info) { n.Base = base }), false, nil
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
		case err != nil:
			return nil, false, err
		case damaged:
			return again(VersionOf(now))
		}
	}
	if it.c.LeftBehind(ctx, i.target(), now) { // else it would be deleted soon
		return again(VersionOf(now))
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
	return it.note(func(n *info) { n.SaveAs, n.NewCopy, n.Base, n.Sent = copyName, true, nil, nil }), false, nil
}

// arrived tells whether what the device has is the file that was sent.
func (s *sent) arrived(now *remote.Entry) bool {
	return !now.Dir && s.Size == now.Size && remote.SameTime(s.MTime, now.MTime)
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
	if remote.Code(err) == remote.CodeChanged || remote.Code(err) == remote.CodeNotFound {
		return false, nil // so it is being used
	}
	return err == nil && len(last) == 1 && last[0] == 0, err
}

// recovered finds a name for a file that was perhaps only half written.
func (it *Item) recovered(ctx context.Context, i *info) (*info, error) {
	_, err := it.c.r.Stat(ctx, i.Name)
	if remote.Code(err) == remote.CodeNotFound && len(i.Sent) == 0 {
		return it.note(func(n *info) { n.Base, n.Recovered, n.Half = nil, false, true }), nil
	}
	if err != nil && remote.Code(err) != remote.CodeNotFound {
		return nil, err
	}
	name, err := it.c.FreeName(ctx, i.Name, "recovered")
	if err != nil {
		return nil, err
	}
	return it.note(func(n *info) { n.SaveAs, n.Base, n.Sent = name, nil, nil }), nil
}

// spareCopy finds another name for a file if a program here works on the conflict copy that it would replace.
func (it *Item) spareCopy(ctx context.Context, i *info) (*info, error) {
	if i.SaveAs == "" || i.Recovered || len(i.Sent) > 0 || !it.c.InUse(i.SaveAs) {
		return i, nil
	}
	name, err := it.c.FreeName(ctx, i.Name, "conflict")
	if err != nil {
		return nil, err
	}
	return it.note(func(n *info) { n.SaveAs, n.NewCopy, n.Base = name, true, nil }), nil
}

// clean removes what earlier saves may have left under a name that the file no longer has.
func (it *Item) clean(ctx context.Context, i *info) (*info, error) {
	if len(i.Leftover) == 0 {
		return i, nil
	}
	for _, l := range i.Leftover {
		if err := it.c.cleanOne(ctx, l); err != nil {
			return nil, err
		}
	}
	return it.note(func(n *info) { n.Leftover = nil }), nil
}

func (c *Cache) cleanOne(ctx context.Context, l leftover) error {
	// Another file may have the name now, and its save mustn't arrive between the look and the deletion.
	release, err := c.alone(ctx, l.Name)
	if err != nil {
		return err
	}
	defer release()
	now, err := c.r.Stat(ctx, l.Name)
	if remote.Code(err) == remote.CodeNotFound {
		return nil
	}
	if err != nil {
		return err
	}
	if c.wanted(l.Name, now) {
		return nil
	}
	ours := slices.ContainsFunc(l.Sent, func(s sent) bool { return s.arrived(now) })
	if !ours {
		if ours, err = c.damaged(ctx, l.Name, now, l.Sent); err != nil {
			return err
		}
	}
	if ours {
		// If somebody else has just replaced it, it stays.
		err := c.r.RemoveIf(ctx, l.Name, now.Expected())
		if code := remote.Code(err); err != nil && code != remote.CodeNotFound && code != remote.CodeChanged {
			return err
		}
	}
	if c.o.Stale != nil {
		c.o.Stale(l.Name)
	}
	return nil
}

// wanted tells whether what the device has under a name is a file of ours that has this name now, or one that a program
// has seen there. It may look like what an earlier save left: a copy made twice has the same size and time.
func (c *Cache) wanted(name string, now *remote.Entry) bool {
	v := *VersionOf(now)
	c.mu.Lock()
	defer c.mu.Unlock()
	if s := c.seen[c.key(name)]; s != nil && (s.Gone == nil || *s.Gone != v) &&
		slices.ContainsFunc(s.Sights, func(x *sight) bool { return x.Version == v }) {
		return true
	}
	it := c.items[c.key(name)]
	if it == nil {
		return false
	}
	it.mu.Lock()
	defer it.mu.Unlock()
	if !it.info.Dirty {
		return it.info.From.is(now)
	}
	return it.info.SaveAs == "" && (it.info.Base.is(now) || slices.ContainsFunc(it.info.Sent, func(s sent) bool { return s.arrived(now) }))
}

// alone waits until no other save changes a name on the device.
func (c *Cache) alone(ctx context.Context, name string) (release func(), _ error) {
	k := c.key(name)
	for {
		c.mu.Lock()
		other := c.changing[k]
		if other == nil {
			mine := make(chan struct{})
			c.changing[k] = mine
			c.mu.Unlock()
			return func() {
				c.mu.Lock()
				delete(c.changing, k)
				c.mu.Unlock()
				close(mine)
			}, nil
		}
		c.mu.Unlock()
		select {
		case <-other:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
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

// Withhold has the device keep a file that a program deletes until another one is saved, which the device doesn't have
// now. It returns false if there is no such other one.
func (c *Cache) Withhold(name string, v *Version, until string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	it := c.items[c.key(until)]
	if it == nil || v == nil {
		return false
	}
	it.mu.Lock()
	defer it.mu.Unlock()
	if it.gone || !it.info.Dirty || it.info.Base != nil || it.info.SaveAs != "" {
		return false
	}
	it.info.After = append(it.info.After, after{name, *v})
	if err := it.jot(); err != nil {
		c.log.Warn("notes about a file", "err", err)
	}
	c.withheld[c.key(name)] = withheld{it: it}
	return true
}

type withheld struct {
	it   *Item
	over int64 // when it was deleted on the device, as Next counts
	at   time.Time
}

// Withheld tells whether the device had a file only because of Withhold since the moment that Next gave a number for.
func (c *Cache) Withheld(name string, since int64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	w, ok := c.withheld[c.key(name)]
	return ok && (w.over == 0 || w.over > since)
}

// Release ends a Withhold, as the name is used again, and returns what the device has under it. Nil: there was none.
func (c *Cache) Release(name string) *Version {
	c.mu.Lock()
	defer c.mu.Unlock()
	w, ok := c.withheld[c.key(name)]
	if !ok || w.over != 0 {
		return nil
	}
	delete(c.withheld, c.key(name))
	w.it.mu.Lock()
	defer w.it.mu.Unlock()
	var v *Version
	w.it.info.After = slices.DeleteFunc(w.it.info.After, func(a after) bool {
		if c.key(a.Name) == c.key(name) {
			v = &a.Version
			return true
		}
		return false
	})
	if err := w.it.jot(); err != nil {
		c.log.Warn("notes about a file", "err", err)
	}
	return v
}

// Kept is a file that a program has deleted, and that the device still has.
type Kept struct {
	Name string
	Version
}

// ReleaseIn ends all Withholds in a folder, and those until a file that is saved, and returns them.
func (c *Cache) ReleaseIn(name string) (all []Kept) {
	c.mu.Lock()
	for k, w := range c.withheld {
		if w.over != 0 {
			continue
		}
		w.it.mu.Lock()
		if strings.HasPrefix(k, c.key(name)+"/") || c.key(w.it.info.Name) == c.key(name) {
			for _, a := range w.it.info.After {
				if c.key(a.Name) == k {
					all = append(all, Kept(a))
				}
			}
		}
		w.it.mu.Unlock()
	}
	c.mu.Unlock()
	for _, k := range all {
		c.Release(k.Name)
	}
	return all
}

// deleteAfter deletes what the device has kept until the file was saved.
func (it *Item) deleteAfter(ctx context.Context) error {
	c := it.c
	for {
		it.mu.Lock()
		all := slices.Clone(it.info.After)
		it.mu.Unlock()
		if len(all) == 0 {
			return nil
		}
		a := all[0]
		now, err := c.r.Stat(ctx, a.Name)
		if err == nil && a.Version == *VersionOf(now) && !now.Dir {
			err = c.r.RemoveIf(ctx, a.Name, now.Expected())
		}
		if err != nil && remote.Code(err) == "" { // of the connection
			return err
		}
		if err != nil && remote.Code(err) != remote.CodeNotFound {
			c.log.Warn("a deleted file stays on the device", "err", err)
		}
		c.mu.Lock()
		if c.withheld[c.key(a.Name)].it == it {
			c.withheld[c.key(a.Name)] = withheld{over: c.next(), at: time.Now()}
		}
		c.mu.Unlock()
		it.note(func(n *info) { n.After = slices.DeleteFunc(n.After, func(b after) bool { return a == b }) })
		if c.o.Stale != nil && err != nil && remote.Code(err) != remote.CodeNotFound {
			c.mu.Lock()
			delete(c.withheld, c.key(a.Name))
			c.mu.Unlock()
			c.o.Stale(a.Name)
		}
	}
}

// saved notes that the device has the file: i, as e.
func (it *Item) saved(ctx context.Context, i *info, e *remote.Entry) error {
	c := it.c
	v := *VersionOf(e)
	name := i.target()
	// Who looks at the file sees our changes until they are gone here, and then what this leaves.
	if c.o.Saved != nil {
		c.o.Saved(name, e)
	}
	if i.SaveAs != "" && c.o.Stale != nil {
		c.o.Stale(i.Name) // it is somebody else's, so it doesn't look as this one did until now
	}
	for told := false; ; {
		if err := it.deleteAfter(ctx); err != nil {
			return err
		}
		if !told { // before the notes say that all is saved: after a crash, better twice than never
			told = true
			switch {
			case i.Recovered && i.SaveAs != "":
				c.notice(Notice{Kind: NoticeRecovered, Path: i.Name, Copy: name})
			case i.Half:
				c.notice(Notice{Kind: NoticeRecovered, Path: name})
			case i.NewCopy:
				c.notice(Notice{Kind: NoticeConflict, Path: i.Name, Copy: name})
			}
		}
		c.mu.Lock()
		it.mu.Lock()
		if len(it.info.After) == 0 {
			break
		}
		it.mu.Unlock()
		c.mu.Unlock()
	}
	over, by := it.info.Over, it.info.programs()
	it.info.From, it.info.Base, it.info.Sent, it.info.Over = VersionOf(e), nil, nil, nil
	it.info.Dirty, it.info.Open, it.info.Recovered, it.info.SaveAs = false, false, false, ""
	it.info.NewCopy, it.info.Missed, it.info.Half = false, false, false
	it.lastErr, it.told, it.changes = nil, false, 0
	wantTime := it.info.ModTime
	it.info.ModTime = e.MTime
	c.count(it, false)
	for _, k := range []string{c.key(i.Name), it.id} {
		if c.items[k] == it {
			delete(c.items, k)
		}
	}
	if i.SaveAs != "" {
		c.comeBack(i.Name)
	}
	other := c.items[c.key(name)]
	it.info.Name = name
	it.savedAt = c.next()
	if i.SaveAs == "" {
		c.seenSaved(name, over, v, by...)
	} else {
		if !i.Recovered {
			c.seenCopied(i.Name, name, v, by...)
		}
		c.seenSaved(name, nil, v, by...)
	}
	keep := true
	switch {
	case other == nil || other.giveUp():
		c.items[c.key(name)] = it
	case it.writers > 0: // the programs go on with it, though the path leads to the changes of others
		c.items[it.id] = it
		other = nil
	default:
		keep, other = false, nil
		it.gone = true
	}
	if it.unsafe && keep { // the device has them, if anything has
		it.discard()
		it.unsafe = false
	}
	it.mark()
	err := it.jot()
	if !keep || err != nil && it.opens == 0 {
		// The old notes would save it again, and say that somebody else had changed it. The device has it, so it can go.
		if keep {
			for _, k := range []string{c.key(name), it.id} {
				if c.items[k] == it {
					delete(c.items, k)
				}
			}
			it.gone = true
		}
		it.unlink()
	}
	it.signal()
	it.mu.Unlock()
	c.mu.Unlock()
	if other != nil {
		other.retire()
	}
	if err != nil {
		c.log.Error("notes about a saved file", "err", err)
	}
	if wantTime != i.ModTime {
		e2, err := c.r.SetTime(ctx, name, wantTime, e.Expected())
		switch {
		case err == nil:
			c.Same(name, e, e2)
			if c.o.Saved != nil {
				c.o.Saved(name, e2)
			}
		case remote.Code(err) == remote.CodeChanged && c.o.Stale != nil:
			c.o.Stale(name)
		}
	}
	return nil
}
