package people

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/plain"
)

// ResolveClient is the id of the device with exactly this name. With a session and no organization asked for, a device
// that isn't in the default organization is looked for in the person's other ones. One that is found there is used only
// if the person says so at the terminal; then this sign-in is for that organization from there on.
func (l *Login) ResolveClient(ctx context.Context, name string) (string, error) {
	endpoint := "/clients?filter%5Bname%5D=" + URI(name)
	a, err := l.Get(ctx, endpoint)
	if err != nil {
		return "", err
	}
	ids, err := clientIDs(a)
	if err != nil {
		return "", Failf("Unexpected answer from %s for /clients.", l.Host)
	}
	if len(ids) == 1 && ids[0] != "" {
		return ids[0], nil
	}
	if len(ids) == 0 && l.From == auth.FromSession && !l.OrgAsked {
		if id, err := l.elsewhere(ctx, name, endpoint); id != "" || err != nil {
			return id, err
		}
	}
	return "", Failf("Unable to find exact match for client: %s", name)
}

func clientIDs(a *Answer) ([]string, error) {
	var found []struct {
		ID string `json:"id"`
	}
	err := a.Data(&found)
	ids := make([]string, len(found))
	for i := range found {
		ids[i] = found[i].ID
	}
	return ids, err
}

// match is a device in another organization, with a token for it.
type match struct {
	org, id, token string
	made           bool // the token was made for the search
}

// elsewhere looks for a device in the other organizations. The id is "" if it is in none of them.
func (l *Login) elsewhere(ctx context.Context, name, endpoint string) (string, error) {
	s, err := LoadSession()
	if err != nil {
		return "", err
	}
	orgs, err := FetchOrgs(ctx, s, Request{Notice: l.Notice})
	if err != nil {
		return "", err
	}
	label := func(org string) string { return plain.Text(s.OrgName(org)) }
	var found []match
	var missed []string
	miss := func(org, why string) { missed = append(missed, label(org)+": "+why) }
	tries := 0 // as many as usual
	for _, o := range orgs {
		if o.ID == "" || o.ID == l.Org {
			continue
		}
		m := match{org: o.ID, token: s.Token}
		if o.ID != s.Org {
			m.token = CachedToken(s, o.ID)
		}
		if m.token == "" {
			// short-lived (the server's default), and not kept unless this organization is chosen
			token, why, err := l.Mint(ctx, s, o.ID, 0)
			if err != nil {
				return "", err
			}
			if why != "" {
				miss(o.ID, why)
				continue
			}
			m.token, m.made = token, true
		}
		a, err := Request{Method: http.MethodGet, Host: l.Host, Path: endpoint, Kind: Bearer, Secret: m.token,
			Tries: tries, Notice: l.Notice}.Do(ctx)
		var ne *NetError
		if errors.As(err, &ne) {
			miss(o.ID, "no answer, "+ne.Error())
			tries = 1 // the same server: don't wait as long again for every other organization
			continue
		}
		if err != nil {
			return "", err
		}
		there := *l // what is wrong is in that organization: its token is forgotten, not that of this one
		there.Org = o.ID
		if err := there.Fatal(a.Status); err != nil {
			return "", err
		}
		if !a.OK() {
			miss(o.ID, fmt.Sprintf("HTTP %d", a.Status))
			continue
		}
		if ids, err := clientIDs(a); err == nil && len(ids) == 1 && ids[0] != "" {
			m.id = ids[0]
			found = append(found, m)
		}
	}

	here := label(l.Org)
	notSearched := ""
	if len(missed) > 0 {
		notSearched = " Some organizations could not be searched (" + strings.Join(missed, ", ") + ")."
	}
	switch {
	case len(found) == 0 && notSearched == "":
		return "", nil
	case len(found) == 0:
		return "", Failf("Client '%s' is not in %s, and it may be in another organization.%s Try again, or choose one with --org ORG (or PROCY_ORG).", name, here, notSearched)
	case len(found) > 1:
		var all []string
		for _, m := range found {
			all = append(all, label(m.org))
		}
		return "", Failf("Client '%s' is not in %s; it is in several organizations: %s. Choose one with --org ORG (or PROCY_ORG).%s", name, here, strings.Join(all, ", "), notSearched)
	}
	m := found[0]
	there := label(m.org)
	t, err := openAsk()
	if err != nil {
		return "", Failf("Client '%s' is not in %s; it is in %s. To use it, pass --org %s (or PROCY_ORG=%s).%s", name, here, there, m.org, m.org, notSearched)
	}
	defer t.close()
	question := fmt.Sprintf("procy: '%s' is not in %s; use the one in %s? [y/N] ", name, here, there)
	if notSearched != "" {
		question = "procy:" + notSearched + "\n" + question
	}
	answer, err := t.ask(ctx, question)
	if err != nil {
		return "", err
	}
	switch answer {
	case "y", "Y", "yes", "YES", "Yes":
	default:
		return "", Failf("Not using '%s' in %s. Pass --org to choose an organization.", name, there)
	}
	if m.made {
		// the search token is kept for as long as the server's default lifetime: 10 minutes
		if err := CacheToken(m.org, m.token, Now().Unix()+600); err != nil {
			return "", err
		}
	}
	l.Secret, l.Org = m.token, m.org
	return m.id, nil
}

// ask asks at the terminal. An answer that can't be read is none; the error is that of ctx.
func (t *terminal) ask(ctx context.Context, question string) (string, error) {
	if _, err := t.out.WriteString(question); err != nil {
		return "", nil //nolint:nilerr // nobody was asked
	}
	answer := make(chan string, 1)
	go func() {
		line, err := bufio.NewReader(t.in).ReadString('\n')
		if err != nil {
			line = ""
		}
		answer <- strings.TrimRight(line, "\r\n")
	}()
	select {
	case s := <-answer:
		return s, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// URI writes a string for a query, as jq's @uri does: only letters, digits and -_.~ stay.
func URI(s string) string {
	var b strings.Builder
	for i := range len(s) {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("-_.~", c) >= 0 {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte("0123456789ABCDEF"[c>>4])
		b.WriteByte("0123456789ABCDEF"[c&15])
	}
	return b.String()
}

// CantReachTo is CantReach for a request that was to do something.
func CantReachTo(host, do string, err error) error {
	return NoAnswer(fmt.Sprintf("Cannot reach %s to %s (%v).", host, do, err), err)
}
