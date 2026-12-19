//go:build linux || windows

package drive

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/cache"
	"github.com/pohcee/procy-cli/drive/internal/remote"
	"github.com/pohcee/procy-cli/drive/internal/secret"
)

// A drive has a cache for each account that it was signed in to the device with: the same path may be another folder for
// another account, as the home folder is, and what one didn't save must not go there.

const cachePrefix = "cache-"

// sameAccount returns an account as it is compared.
func sameAccount(kind, account string) string {
	if kind == remote.KindSMB {
		return strings.ToLower(account)
	}
	return account
}

func cacheName(kind, account string) string {
	sum := sha256.Sum256([]byte(sameAccount(kind, account)))
	return cachePrefix + hex.EncodeToString(sum[:6])
}

// openCache returns the folder of the cache of an account.
func openCache(key string, spec *Spec, account string) (string, error) {
	dir, err := Dir(key)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, cacheName(spec.Target.Kind, account))
	if _, err := os.Stat(path); err != nil {
		adopt(key, spec, path)
	}
	if err := os.MkdirAll(path, 0o700); err != nil {
		return "", err
	}
	return path, secret.WritePlain(filepath.Join(path, "account"), []byte(remote.Plain(account)))
}

// adopt takes over what another drive has for the same folder and account. The drives differ only in that one was told the
// account by name, and the other got it from the server.
func adopt(key string, spec *Spec, path string) {
	all, err := All()
	if err != nil {
		return
	}
	for _, k := range all {
		dir, err := Dir(k.Key)
		if err != nil || k.Key == key || k.Spec.folder() != spec.folder() {
			continue
		}
		old := filepath.Join(dir, filepath.Base(path))
		if _, err := os.Stat(old); err != nil {
			continue
		}
		unlock, err := secret.Lock(filepath.Join(dir, "lock"), false)
		if err != nil || unlock == nil {
			continue // it runs
		}
		err = os.Rename(old, path)
		unlock()
		if err == nil {
			return
		}
	}
}

func caches(dir string) []string {
	all, _ := filepath.Glob(filepath.Join(dir, cachePrefix+"*"))
	return all
}

// leftIn returns what the caches of a drive have that isn't saved, except for that of one account, which may be in use.
func leftIn(dir, but string) (all []AccountLeft, files int) {
	for _, path := range caches(dir) {
		if filepath.Base(path) == but {
			continue
		}
		if n := cache.Left(path); n > 0 {
			account, _ := os.ReadFile(filepath.Join(path, "account")) //nolint:gosec // G304: our own folder
			all = append(all, AccountLeft{string(account), n})
			files += n
		}
	}
	slices.SortFunc(all, func(a, b AccountLeft) int { return strings.Compare(a.Account, b.Account) })
	return all, files
}

// lock takes the lock of a drive, or returns nil if its program runs. Who only asks whether it does has the lock for a
// moment too, so one try isn't enough.
func lock(dir string) (unlock func(), err error) {
	for range 25 {
		if unlock, err = secret.Lock(filepath.Join(dir, "lock"), false); err != nil || unlock != nil {
			return unlock, err
		}
		time.Sleep(40 * time.Millisecond)
	}
	return nil, nil
}

// DeleteRead deletes from all drives that aren't mounted what is only kept to be read again.
func DeleteRead() {
	base, err := Base()
	if err != nil {
		return
	}
	entries, _ := os.ReadDir(base)
	for _, e := range entries {
		dir := filepath.Join(base, e.Name())
		all := caches(dir)
		if len(all) == 0 {
			continue
		}
		unlock, err := lock(dir)
		if err != nil || unlock == nil {
			continue
		}
		for _, path := range all {
			cache.DeleteClean(path)
		}
		unlock()
	}
}

// Left returns how many files of a drive that isn't mounted aren't saved.
func Left(key string) int {
	dir, err := Dir(key)
	if err != nil {
		return 0
	}
	_, n := leftIn(dir, "")
	return n
}
