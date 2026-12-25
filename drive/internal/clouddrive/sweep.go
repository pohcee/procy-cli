//go:build (linux && (amd64 || arm64)) || windows

package clouddrive

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/pohcee/procy-server/share/storage"
	"github.com/pohcee/procy-server/share/storage/gcs"

	"github.com/pohcee/procy-cli/drive/internal/cache"
	"github.com/pohcee/procy-cli/drive/internal/gcsremote"
	"github.com/pohcee/procy-cli/drive/internal/vfs"
)

// A drive's cache folder (rport's, one per drive) has a folder for each place in a bucket that the drive was at
// (cacheFolder), with a place.json that tells which. When the drive's place changes, files that weren't uploaded yet
// stay in the old place's folder. At each mount the helper looks at those folders: the files of a place of the same
// location (bucket, folder and access) are uploaded there with the drive's access; those of another location stay,
// and the status tells of them, until the drive is at that location again; folders that have nothing to upload go.

// placeFile is the name of a place's description in its cache folder.
const placeFile = "place.json"

// place is where the files of a cache folder belong.
type place struct {
	Bucket         string `json:"bucket"`
	LocationID     string `json:"location_id,omitempty"`
	LocationPrefix string `json:"location_prefix"`
	DrivePrefix    string `json:"drive_prefix"`
	Access         string `json:"access"`
	Credentials    string `json:"credentials,omitempty"` // the device's credentials file, for device access
}

func placeOf(c *config) place {
	return place{
		Bucket: c.location.Bucket, LocationID: c.location.ID, LocationPrefix: c.location.Prefix, DrivePrefix: c.drive.Prefix,
		Access: c.location.Access, Credentials: c.credentials,
	}
}

// folder is the place's folder in the bucket.
func (p place) folder() string {
	c := config{location: storage.Location{Prefix: p.LocationPrefix}, drive: storage.Drive{Prefix: p.DrivePrefix}}
	return c.folder()
}

// sameLocation tells whether the drive's access can upload to the place: it is in the same bucket and location
// folder, with the same kind of access (a token of a location is for its folder only), and the drive may write.
func (p place) sameLocation(c *config) bool {
	return p.Bucket == c.location.Bucket && p.LocationPrefix == c.location.Prefix && p.Access == c.location.Access &&
		(p.Access != storage.AccessDevice || p.Credentials == c.credentials) && !c.drive.ReadOnly
}

func writePlace(dir string, p place) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, placeFile+".new")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, placeFile))
}

func readPlace(dir string) (place, error) {
	var p place
	b, err := os.ReadFile(filepath.Join(dir, placeFile))
	if err == nil {
		err = json.Unmarshal(b, &p)
	}
	if err == nil && p.Bucket == "" {
		err = fmt.Errorf("%s has no bucket", placeFile)
	}
	return p, err
}

// isPlaceFolder tells whether a name in a drive's cache folder is that of a place (as cacheFolder names them).
func isPlaceFolder(name string) bool {
	_, err := hex.DecodeString(name)
	return len(name) == 16 && err == nil && strings.ToLower(name) == name
}

// Messages of the status about old places.
const msgUploadingOld = "uploading files saved before the drive moved"

// sweep is the work on the folders of old places, while the drive is mounted.
type sweep struct {
	cancel context.CancelFunc
	done   chan struct{}

	mu      sync.Mutex // the fields below; after helper.mu
	left    int64      // files of other locations that stay
	message string
	r       *gcsremote.Remote // of the old place whose files are uploaded now
	v       *vfs.VFS
}

// status adds what waits in old places to a status.
func (sw *sweep) status(st *storage.DriveStatus) {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	st.UnsavedN += sw.left
	if sw.v != nil {
		n, b := sw.v.Cache().Unsaved()
		st.UnsavedN, st.UnsavedB = st.UnsavedN+int64(n), st.UnsavedB+b
		up, down := sw.r.Transferred()
		st.UploadedB += up
		st.DownloadedB += down
	}
	if sw.message != "" {
		if st.Message != "" {
			st.Message += "; "
		}
		st.Message += sw.message
	}
}

func (sw *sweep) set(left int64, message string) {
	sw.mu.Lock()
	sw.left, sw.message = left, message
	sw.mu.Unlock()
}

// startSweep starts the work on the old places of a drive that was just mounted at c, whose cache folder is current.
func (h *helper) startSweep(c *config, client *gcs.Client, current string) {
	ctx, cancel := context.WithCancel(context.Background()) // stop gives it its deadline
	sw := &sweep{cancel: cancel, done: make(chan struct{})}
	h.stopSweep()
	h.mu.Lock()
	h.sweep = sw
	h.mu.Unlock()
	go func() {
		defer close(sw.done)
		defer cancel()
		h.runSweep(ctx, sw, c, client, current)
	}()
}

// stopSweep ends the work on old places, and waits for it. What it shows in the status goes.
func (h *helper) stopSweep() {
	h.mu.Lock()
	sw := h.sweep
	h.sweep = nil
	h.mu.Unlock()
	if sw != nil {
		sw.cancel()
		<-sw.done
		h.touch()
	}
}

// cancelSweep ends the work on old places; waitSweep waits until it ended. What it shows in the status stays.
func (h *helper) cancelSweep() {
	h.mu.Lock()
	sw := h.sweep
	h.mu.Unlock()
	if sw != nil {
		sw.cancel()
	}
}

func (h *helper) waitSweep() {
	h.mu.Lock()
	sw := h.sweep
	h.mu.Unlock()
	if sw != nil {
		<-sw.done
	}
}

func (h *helper) runSweep(ctx context.Context, sw *sweep, c *config, client *gcs.Client, current string) {
	for {
		if !h.sweepOnce(ctx, sw, c, client, current) {
			return
		}
		select { // files of the same location that couldn't be uploaded yet: again later
		case <-time.After(h.env.RetryEvery):
		case <-ctx.Done():
			return
		}
	}
}

// sweepOnce goes through the old places once. It tells whether files of the same location still wait.
func (h *helper) sweepOnce(ctx context.Context, sw *sweep, c *config, client *gcs.Client, current string) (again bool) {
	entries, err := os.ReadDir(c.cacheDir)
	if err != nil {
		h.log.Warn("the cache folder can't be read", "err", err)
		return false
	}
	var same []string
	var left int64
	var others []string
	for _, e := range entries {
		dir := filepath.Join(c.cacheDir, e.Name())
		if !e.IsDir() || !isPlaceFolder(e.Name()) || filepath.Clean(dir) == filepath.Clean(current) {
			continue
		}
		n := waiting(dir)
		if n == 0 {
			if err := os.RemoveAll(dir); err != nil {
				h.log.Warn("the cache folder of an old place can't be deleted", "dir", dir, "err", err)
			}
			continue
		}
		p, err := readPlace(dir)
		if err == nil && p.sameLocation(c) {
			same = append(same, dir)
			continue
		}
		left += int64(n)
		where := "a place that isn't known"
		if err == nil {
			where = "gs://" + p.Bucket + "/" + p.folder()
		}
		others = append(others, where)
		h.log.Warn("files of another location wait in the cache", "files", n, "place", where)
	}
	message := ""
	if left > 0 {
		message = fmt.Sprintf("%d files are waiting for access to the old location (%s); they stay on this computer",
			left, strings.Join(others, ", "))
	}
	var notYet int64 // files of the same location that still wait
	for _, dir := range same {
		sw.set(left+notYet, join(join(msgUploadingOld, waitMessage(notYet)), message))
		h.touch()
		if err := h.uploadOld(ctx, sw, c, client, dir); err != nil {
			h.log.Warn("the files of an old place aren't uploaded yet", "dir", dir, "err", err)
			notYet += int64(max(waiting(dir), 1))
		}
		if ctx.Err() != nil {
			break
		}
	}
	sw.set(left+notYet, join(waitMessage(notYet), message))
	h.touch()
	return notYet > 0
}

func waitMessage(n int64) string {
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("%d files saved before the drive moved wait to be uploaded", n)
}

// waiting is how many files wait for an upload in the cache folder of a place, which no program uses now. A cache
// that was open when the program or the computer stopped counts as one at least: its next opening may find files
// that were written then.
func waiting(dir string) int {
	n := cache.Left(filepath.Join(dir, "cache"))
	if _, err := os.Stat(filepath.Join(dir, "cache", "open")); n == 0 && err == nil {
		n = 1
	}
	return n
}

// uploadOld uploads the files of an old place of the same location, and deletes its folder then.
func (h *helper) uploadOld(ctx context.Context, sw *sweep, c *config, client *gcs.Client, dir string) error {
	p, err := readPlace(dir)
	if err != nil {
		return err
	}
	h.log.Info("files saved before the drive moved are uploaded", "folder", p.folder())
	r, v, err := h.open(client, c, p.folder(), dir)
	if err != nil {
		return err
	}
	sw.mu.Lock()
	sw.r, sw.v = r, v
	sw.mu.Unlock()
	fctx, cancel := context.WithTimeout(ctx, h.env.MoveWait) // a file that can't be uploaded doesn't hold up the others
	err = v.Cache().Flush(fctx)
	cancel()
	v.Close()
	up, down := r.Transferred()
	h.mu.Lock()
	h.up += up
	h.down += down
	sw.mu.Lock()
	sw.r, sw.v = nil, nil
	sw.mu.Unlock()
	h.mu.Unlock()
	if err != nil {
		return err
	}
	if n := waiting(dir); n > 0 {
		return fmt.Errorf("%d files are still there", n)
	}
	return os.RemoveAll(dir)
}

func join(a, b string) string {
	if a == "" || b == "" {
		return a + b
	}
	return a + "; " + b
}
