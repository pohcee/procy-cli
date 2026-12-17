package cache

import (
	"errors"
	"os"
	"sync"
)

// Files that programs have written are made safe from a power cut in groups: all that were closed while the group before
// was on its way. A sync is slow on Windows, and whatever else makes or renames files there has to wait meanwhile. So a
// sync for each file would hold up the programs that write them.

// settling is a file that waits for this.
type settling struct {
	it    *Item
	j     *job
	notes int    // how often they were written when it was flushed
	tmp   string // the next ones; "": none
	err   error
	done  chan struct{}
}

const maxGroup = 16 // none of them is safe, or sent, before all are on the disk

// settle finishes the file of a save.
func (it *Item) settle(j *job) error {
	it.mu.Lock()
	if !it.info.Open || it.info.Size > wholeUpTo { // a large one would let others wait
		defer it.mu.Unlock()
		defer it.rest()
		if it.info.Open {
			return it.finish()
		}
		return nil
	}
	it.mu.Unlock()
	s := &settling{it: it, j: j, done: make(chan struct{})}
	select {
	case it.c.settling <- s:
	case <-j.ctx.Done():
		return nil
	}
	select {
	case <-s.done:
		return s.err
	case <-j.ctx.Done(): // then the file is left alone
		return nil
	}
}

func (c *Cache) keepSettling() {
	for {
		var group []*settling
		select {
		case s := <-c.settling:
			group = append(group, s)
		case <-c.ctx.Done():
			return
		}
		for more := true; more && len(group) < maxGroup; {
			select {
			case s := <-c.settling:
				group = append(group, s)
			default:
				more = false
			}
		}
		c.settleAll(group)
	}
}

// settleAll flushes the contents of files with their next notes, and only then gives these their names: notes must never
// say that contents are whole that a power cut may still damage.
func (c *Cache) settleAll(group []*settling) {
	var wg sync.WaitGroup
	turns := make(chan struct{}, flushesAtOnce)
	for _, s := range group {
		turns <- struct{}{}
		wg.Go(func() {
			s.flush()
			<-turns
		})
	}
	wg.Wait()
	last := ""
	for _, s := range group {
		if s.tmp != "" {
			last = s.tmp
		}
	}
	err := syncDisk(last)
	last = ""
	for _, s := range group {
		if s.finish(err) {
			last = s.it.meta
		}
	}
	// If a power cut comes before this, the files are there with notes that say less of them.
	if err := syncDisk(last); err != nil {
		c.log.Warn("notes about files", "err", err)
	}
	syncDir(c.dir)
	for _, s := range group {
		close(s.done)
	}
}

// wanted tells whether the file is still to be saved as it was: a change of the contents ends the job first.
func (s *settling) wanted() bool {
	return s.it.job == s.j && s.j.ctx.Err() == nil && s.it.info.Open && !s.it.gone
}

// flush writes the contents and the next notes to the disk.
func (s *settling) flush() {
	it := s.it
	it.mu.Lock()
	defer it.mu.Unlock()
	if !s.wanted() || it.marked {
		return
	}
	err := it.syncData(flushFile)
	tmp := it.meta + ".next"
	if err == nil {
		next := it.info.clone()
		next.Open = false
		err = next.writeTo(tmp, flushFile)
	}
	if s.err = err; err != nil {
		return
	}
	s.tmp, s.notes = tmp, it.notes
}

// finish makes the next notes those of the file. If the notes have changed since, it starts again with this file.
func (s *settling) finish(err error) bool {
	it := s.it
	it.mu.Lock()
	defer it.mu.Unlock()
	if !s.wanted() { // a newer save may be using the file
		if s.tmp != "" {
			_ = os.Remove(s.tmp)
		}
		return false
	}
	defer it.rest()
	if op := (*os.PathError)(nil); err != nil && s.tmp != "" && !(errors.As(err, &op) && op.Op == "open") {
		it.unsafe = true // the disk itself refused what was flushed to it
	}
	if s.tmp != "" && it.notes == s.notes && err == nil {
		if err = patiently(func() error { return replaceFile(s.tmp, it.meta, false) }); err == nil {
			it.info.Open = false
			it.notes++
			return true
		}
	}
	if s.tmp != "" {
		_ = os.Remove(s.tmp)
	}
	s.err = it.finish() // also if the notes couldn't be written: there may be more space now
	return false
}
