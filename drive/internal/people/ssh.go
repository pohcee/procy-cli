package people

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"unicode"

	"github.com/pohcee/procy-cli/drive/internal/plain"
)

// SSHUsername is the username for SSH to a device. The server picks it (the default SSH credential, else the ssh-user
// vault entry). Only when the server is too old for that, or the person may not ask it, the vault entry is read here;
// every other failure is an error.
func (l *Login) SSHUsername(ctx context.Context, id, name string) (string, error) {
	endpoint := "/clients/" + url.PathEscape(id) + "/ssh-username"
	a, err := l.Raw(ctx, http.MethodGet, endpoint)
	if err != nil {
		return "", err
	}
	if a.Status == http.StatusForbidden || a.RouteMissing() {
		user, err := l.vaultValue(ctx, id, "ssh-user")
		if err != nil {
			return "", err
		}
		return user, checkSSHUsername(name, user)
	}
	if err := l.Check(endpoint, a); err != nil {
		return "", err
	}
	var data struct {
		Username string `json:"username"`
	}
	if a.Data(&data) != nil {
		return "", Failf("Unexpected answer from %s for %s.", l.Host, endpoint)
	}
	user := strings.TrimRight(data.Username, "\n")
	if user == "" {
		return "", Failf("No SSH username is saved for client %s. Add an SSH credential to it in Procy.", name)
	}
	return user, checkSSHUsername(name, user)
}

// checkSSHUsername fails unless the username can be used for SSH, wherever it came from. It becomes part of
// "user|host|port", and an argument of ssh or scp: so no leading -, no | and no control character.
func checkSSHUsername(name, user string) error {
	if user == "" || user[0] == '-' || strings.Contains(user, "|") || strings.ContainsFunc(user, unicode.IsControl) {
		return Failf("Client %s: the SSH username '%s' can't be used.", name, Printable(user))
	}
	return nil
}

// Printable is a text without its control characters, for a message.
func Printable(s string) string {
	return plain.Text(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s))
}

// vaultValue is the value of a device's vault entry.
func (l *Login) vaultValue(ctx context.Context, id, key string) (string, error) {
	a, err := l.Get(ctx, "/vault?filter%5Bclient_id%5D="+url.QueryEscape(id))
	if err != nil {
		return "", err
	}
	var items []struct {
		ID  json.RawMessage `json:"id"`
		Key string          `json:"key"`
	}
	if a.Data(&items) != nil {
		return "", Failf("Unexpected answer from %s for /vault.", l.Host)
	}
	item := ""
	for _, i := range items {
		if i.Key == key {
			item = strings.Trim(string(i.ID), `"`)
			break
		}
	}
	if item == "" {
		return "", Failf("Client %s: Failed to look up '%s' in vault.", id, key)
	}
	if a, err = l.Get(ctx, "/vault/"+url.PathEscape(item)); err != nil {
		return "", err
	}
	var data struct {
		Value any `json:"value"`
	}
	if a.Data(&data) != nil {
		return "", Failf("Unexpected answer from %s for /vault.", l.Host)
	}
	value := ""
	if data.Value != nil && data.Value != false {
		value = strings.TrimRight(text(data.Value), "\n")
	}
	if value == "" {
		return "", Failf("Client %s: Vault key '%s' has no value.", id, key)
	}
	return value, nil
}
