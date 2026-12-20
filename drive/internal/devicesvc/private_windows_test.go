package devicesvc

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

// asNormalUser runs do as a new user who is no administrator, and returns that user's SID. It needs a computer that
// is there for tests only (PROCY_TEST_DEVICE).
func asNormalUser(t *testing.T) (sid string, as func(do func())) {
	t.Helper()
	if os.Getenv("PROCY_TEST_DEVICE") != "1" {
		t.Skip("makes a user: PROCY_TEST_DEVICE=1")
	}
	const name, password = "procytest", "Pr0cy-test-0k!" //nolint:gosec // G101: a user for this test
	_ = exec.Command("net", "user", name, "/delete").Run()
	out, err := exec.Command("net", "user", name, password, "/add").CombinedOutput()
	require.NoError(t, err, string(out))
	t.Cleanup(func() { _ = exec.Command("net", "user", name, "/delete").Run() })
	u, _ := windows.UTF16PtrFromString(name)
	d, _ := windows.UTF16PtrFromString(".")
	p, _ := windows.UTF16PtrFromString(password)
	var token, thread windows.Token
	const logonNetwork, providerDefault = 3, 0
	ok, _, err := windows.NewLazySystemDLL("advapi32.dll").NewProc("LogonUserW").Call(uintptr(unsafe.Pointer(u)),
		uintptr(unsafe.Pointer(d)), uintptr(unsafe.Pointer(p)), logonNetwork, providerDefault, uintptr(unsafe.Pointer(&token)))
	require.NotZero(t, ok, "%v", err)
	t.Cleanup(func() { _ = token.Close() })
	require.NoError(t, windows.DuplicateTokenEx(token, windows.MAXIMUM_ALLOWED, nil, windows.SecurityImpersonation, windows.TokenImpersonation, &thread))
	t.Cleanup(func() { _ = thread.Close() })
	user, err := token.GetTokenUser()
	require.NoError(t, err)
	return user.User.Sid.String(), func(do func()) {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		require.NoError(t, windows.SetThreadToken(nil, thread))
		defer func() { _ = windows.RevertToSelf() }()
		do()
	}
}

func plant(dir string) error {
	f, err := os.OpenFile(filepath.Join(dir, "rport-update.ps1"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // a test file
	if err == nil {
		_ = f.Close()
	}
	return err
}

// A normal user can't put the script there before procy does, nor change or read it. In a folder that takes over the
// usual rights of C:\Windows\Temp, they can put it there: this is why PrivateDir is needed.
func TestPrivateDirAgainstANormalUser(t *testing.T) {
	sid, as := asNormalUser(t)
	temp, err := AdminDirPath("")
	require.NoError(t, err)
	old, err := os.MkdirTemp(temp, "procy-old-")
	require.NoError(t, err)
	defer func() { _ = os.RemoveAll(old) }()
	rights, _ := exec.Command("icacls", temp).CombinedOutput()
	inherited, _ := exec.Command("icacls", old).CombinedOutput()
	t.Logf("%s\n%s", rights, inherited)
	// What Windows gives to the users there by default; the computers of the CI are stricter.
	out, err := exec.Command("icacls", old, "/grant", "*S-1-5-32-545:(CI)(S,WD,AD,X)").CombinedOutput() //nolint:gosec // a test folder
	require.NoError(t, err, string(out))
	dir, err := Host.PrivateDir()
	require.NoError(t, err)
	defer func() { _ = os.RemoveAll(dir) }()
	shared, err := AdminDir("procy-test-"+filepath.Base(dir), sid)
	require.NoError(t, err)
	defer func() { _ = os.RemoveAll(shared) }()
	for _, d := range []string{dir, shared} {
		require.NoError(t, os.WriteFile(filepath.Join(d, "x.txt"), []byte("x"), 0o600))
	}
	var plantedOld, planted, plantedShared, write, remove, read, readShared, rename error
	as(func() {
		plantedOld, planted, plantedShared = plant(old), plant(dir), plant(shared)
		_, write = os.OpenFile(filepath.Join(shared, "x.txt"), os.O_WRONLY, 0)
		remove = os.Remove(filepath.Join(shared, "x.txt"))
		rename = os.Rename(dir, dir+"-moved")
		_, read = os.ReadFile(filepath.Join(dir, "x.txt"))
		_, readShared = os.ReadFile(filepath.Join(shared, "x.txt"))
	})
	assert.NoError(t, plantedOld, "the usual rights let them")
	assert.ErrorIs(t, planted, os.ErrPermission)
	assert.ErrorIs(t, plantedShared, os.ErrPermission)
	assert.ErrorIs(t, write, os.ErrPermission)
	assert.ErrorIs(t, remove, os.ErrPermission)
	assert.ErrorIs(t, rename, os.ErrPermission)
	assert.ErrorIs(t, read, os.ErrPermission)
	assert.NoError(t, readShared, "the person who asked reads the output")
	assert.Error(t, Host.CheckPrivateDir(old))
}

func TestAdminDirACL(t *testing.T) {
	if !isAdmin() {
		t.Skip("needs an administrator")
	}
	dir, err := Host.PrivateDir()
	require.NoError(t, err)
	defer func() { _ = os.RemoveAll(dir) }()
	require.NoError(t, Host.CheckPrivateDir(dir))
	file := filepath.Join(dir, "x")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	for _, path := range []string{dir, file} {
		sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
		require.NoError(t, err)
		text := sd.String()
		for _, others := range []string{";;;BU)", ";;;WD)", ";;;AU)", ";;;CO)", ";;;IU)"} {
			require.NotContains(t, text, others, path)
		}
		require.Contains(t, text, ";;;OW)", "%s: its owner can't change the rights", path)
	}
	_, err = AdminDir(filepath.Base(dir), "")
	require.ErrorIs(t, err, os.ErrExist, "never a folder that is there")
	for _, reader := range []string{"BU", "S-1-5-32-545)(A;;FA;;;WD", "x"} {
		_, err = AdminDir("procy-test-acl", reader)
		require.Error(t, err, reader)
	}
	require.True(t, strings.HasSuffix(SystemProgram("powershell"), `\powershell.exe`))
	require.FileExists(t, SystemProgram("powershell"))
	require.FileExists(t, SystemProgram("cmd"))
}
