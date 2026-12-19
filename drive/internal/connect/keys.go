package connect

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"sync"

	"github.com/pohcee/procy-server/share/session"

	"github.com/pohcee/procy-cli/drive/internal/auth"
)

// KeyFunc loads or makes a key, and returns it with its fingerprint.
type KeyFunc func(path string) (session.Key, string, error)

// DialFunc is the person's side of a session; key is the fingerprint of o.Key.
type DialFunc func(ctx context.Context, raw io.ReadWriteCloser, o session.DialOptions, key string) (session.Conn, error)

var (
	hooks   sync.Mutex
	loadKey KeyFunc = func(path string) (session.Key, string, error) {
		k, err := session.LoadOrCreateKey(path)
		if err != nil {
			return k, "", err
		}
		return k, k.Fingerprint(), nil
	}
	dialSession DialFunc = func(ctx context.Context, raw io.ReadWriteCloser, o session.DialOptions, _ string) (session.Conn, error) {
		return session.Dial(ctx, raw, o)
	}
)

// SetSession replaces the session for tests, until the function it returns is called.
func SetSession(key KeyFunc, dial DialFunc) (restore func()) {
	hooks.Lock()
	oldKey, oldDial := loadKey, dialSession
	loadKey, dialSession = key, dial
	hooks.Unlock()
	return func() {
		hooks.Lock()
		loadKey, dialSession = oldKey, oldDial
		hooks.Unlock()
	}
}

func sessionFuncs() (KeyFunc, DialFunc) {
	hooks.Lock()
	defer hooks.Unlock()
	return loadKey, dialSession
}

// PersonKeyPath is where the person's key is: person.key in the folder of the procy commands. It is never the
// key of a device.
func PersonKeyPath() (string, error) {
	dir, err := auth.ConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "person.key"), nil
}

// personKey loads the person's key, and makes it the first time. A damaged file is an error and stays as it is.
func personKey() (session.Key, string, error) {
	path, err := PersonKeyPath()
	if err != nil {
		return session.Key{}, "", err
	}
	load, _ := sessionFuncs()
	k, fp, err := load(path)
	if err != nil {
		return k, "", fmt.Errorf("your key for connections, %s, can't be used: %w", path, err)
	}
	return k, fp, nil
}
