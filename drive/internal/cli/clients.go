package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"text/tabwriter"

	"github.com/pohcee/procy-cli/drive/internal/api"
	"github.com/pohcee/procy-cli/drive/internal/auth"
)

const usageClients = `Usage: NAME clients [--json] [NAME]

Lists the devices: name, id, whether online, hostname and number of tunnels. With NAME, only the devices of that name.
--json prints what the server answered.
`

func (a *app) clients(ctx context.Context, args []string) error {
	var asJSON bool
	p := &params{args: args}
	err := p.parse(false, func(name string) (bool, error) {
		switch name {
		case "-h", "--help":
			return true, errHelp
		case "--json":
			asJSON = true
			return true, nil
		}
		return a.global(p, name)
	})
	if errors.Is(err, errHelp) {
		_, err = io.WriteString(a.out, strings.ReplaceAll(usageClients, "NAME", a.name))
		return err
	}
	if err != nil {
		return err
	}
	if len(p.words) > 1 {
		return cmpErr(nil, a, usageClients)
	}
	au, err := auth.Resolve(ctx, a.choice)
	if err != nil {
		return err
	}
	path := "/clients?sort=name"
	if len(p.words) == 1 {
		path = "/clients?filter%5Bname%5D=" + url.QueryEscape(p.words[0])
	}
	body, err := rawGet(ctx, au, path)
	if err != nil {
		return err
	}
	if asJSON {
		_, err = a.out.Write(append(bytes.TrimRight(body, "\n"), '\n'))
		return err
	}
	return clientsTable(a.out, body)
}

// rawGet returns the whole answer to a GET, signed in again if the token has ended.
func rawGet(ctx context.Context, au *auth.Auth, path string) ([]byte, error) {
	for {
		h, err := au.Header(ctx)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, api.Root(au.Host)+path, nil)
		if err != nil {
			return nil, err
		}
		req.Header = h.Clone()
		req.Header.Set("User-Agent", "procy-cli")
		client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		res, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("can't reach %s: %w", au.Host, err)
		}
		b, err := io.ReadAll(io.LimitReader(res.Body, 32<<20))
		_ = res.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("can't reach %s: %w", au.Host, err)
		}
		if res.StatusCode == 401 && au.Refused() {
			continue
		}
		if res.StatusCode < 200 || res.StatusCode > 299 {
			var e struct {
				Errors []struct{ Title, Detail string } `json:"errors"`
			}
			msg := ""
			if json.Unmarshal(b, &e) == nil && len(e.Errors) > 0 {
				msg = e.Errors[0].Title + e.Errors[0].Detail
			}
			return nil, &api.Error{Status: res.StatusCode, Message: msg}
		}
		return b, nil
	}
}

// clientsTable prints the table of procy-clients.sh: the same columns, the same status rule.
func clientsTable(out io.Writer, body []byte) error {
	var answer struct {
		Data []map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &answer); err != nil {
		return errors.New("the server answered something that isn't a list of devices")
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "CLIENT_NAME\tCLIENT_ID\tSTATUS\tHOSTNAME\tTUNNELS")
	for _, c := range answer.Data {
		var tunnels []json.RawMessage
		_ = json.Unmarshal(c["tunnels"], &tunnels)
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\n", plain(text(c["name"])), plain(text(c["id"])), status(c),
			plain(text(c["hostname"])), len(tunnels))
	}
	return w.Flush()
}

func text(raw json.RawMessage) string {
	var s string
	_ = json.Unmarshal(raw, &s)
	return s
}

// plain drops control characters, which a name could hide a terminal command in.
func plain(s string) string {
	return strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return -1
		}
		return r
	}, s)
}

// status is "online" or "offline", by the first field there is, as procy-clients.sh decides it.
func status(c map[string]json.RawMessage) string {
	state := ""
	boolOf := func(name, yes, no string) bool {
		raw, ok := c[name]
		if !ok {
			return false
		}
		var b bool
		_ = json.Unmarshal(raw, &b)
		state = map[bool]string{true: yes, false: no}[b]
		return true
	}
	for _, name := range []string{"connection_state", "state", "status"} {
		if raw, ok := c[name]; ok && string(raw) != "null" && string(raw) != "false" {
			state = text(raw)
			break
		}
	}
	if state == "" && !boolOf("connected", "connected", "disconnected") && !boolOf("online", "online", "offline") {
		if raw, ok := c["disconnected_at"]; ok {
			state = "disconnected"
			if string(raw) == "null" {
				state = "connected"
			}
		} else {
			state = "connected"
		}
	}
	switch strings.ToLower(state) {
	case "connected", "online", "up", "active":
		return "online"
	}
	return "offline"
}
