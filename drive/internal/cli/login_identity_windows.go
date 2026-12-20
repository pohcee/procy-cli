package cli

import "golang.org/x/sys/windows"

// currentAccount is the name of the account this runs as; system is true for Local System, the account of the
// device client's service.
var currentAccount = func() (name string, system bool, err error) {
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", false, err
	}
	account, domain, _, err := u.User.Sid.LookupAccount("")
	if err == nil {
		name = domain + `\` + account
	}
	return name, u.User.Sid.IsWellKnown(windows.WinLocalSystemSid), nil
}
