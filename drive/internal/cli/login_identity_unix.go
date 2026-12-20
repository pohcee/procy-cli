//go:build !windows

package cli

import "os/user"

// currentAccount is the name of the account this runs as; system is for Windows' Local System.
var currentAccount = func() (name string, system bool, err error) {
	u, err := user.Current()
	if err != nil {
		return "", false, err
	}
	return u.Username, false, nil
}
