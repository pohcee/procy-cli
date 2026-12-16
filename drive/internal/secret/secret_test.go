package secret

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a", "secret")
	want := []byte(`{"token":"hidden"}`)
	if err := Write(path, want); err != nil {
		t.Fatal(err)
	}
	got, err := Read(path)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("%q %v", got, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		if bytes.Contains(raw, []byte("hidden")) {
			t.Fatal("the secret is readable")
		}
	} else if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Fatal(st.Mode())
	}
}

func TestLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	unlock, err := Lock(path, false)
	if err != nil || unlock == nil {
		t.Fatal(err)
	}
	if again, err := Lock(path, false); err != nil || again != nil {
		t.Fatal("locked twice", err)
	}
	unlock()
	again, err := Lock(path, true)
	if err != nil || again == nil {
		t.Fatal(err)
	}
	again()
}
