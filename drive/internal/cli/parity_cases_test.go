//go:build !windows

package cli

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	htmlPage  = "502 <html>\r\n<head><title>502 Bad Gateway</title></head>\n\n<body>\t<h1>\x1b[31mBäd & Gateway</h1></body>\n</html>\n\n"
	findNas   = "GET /clients?filter%5Bname%5D=nas"
	nasIsC1   = `200 {"data":[{"id":"c1","name":"nas"}]}`
	creds     = "GET /clients/c1/credentials"
	vault     = "GET /vault?filter%5Bclient_id%5D=c1"
	askTable  = "GET /clients?sort=name&fields*"
	unicodes  = `Zürich`
	apiError  = `{"errors":[{"code":"ERR","title":"No,\n\u001b[31mnot <you> & é","detail":"d"}]}`
	startBody = `200 {"data":{"device_code":"dc","user_code":"AB-CD","verification_uri":"https://HOST/cli","verification_uri_complete":"https://HOST/cli?code=AB-CD","expires_in":600,"interval":1}}`
	tokenBody = `200 {"data":{"token":"new","username":"jo@example.com","organization":"o1","expires_at":"2099-01-01T02:00:00.5+02:00"}}`
	orgsBody  = `200 {"data":[{"id":"o1","name":"Acme","current":true},{"id":"o2","name":"Beta"}]}`
)

// apiToken is a sign-in that doesn't look for a device in other organizations.
var apiToken = map[string]string{"PROCY_CREDENTIALS": "u:p", "PROCY_HOST": "HOST"}

// errorAnswers are answers that aren't 2xx, for one request.
func errorAnswers(request string, args ...string) []parityCase {
	var cases []parityCase
	for name, answer := range map[string]string{
		"html": htmlPage, "api error": "400 " + apiError, "401": "401 {}", "403": "403 " + apiError, "404": "404 404 page not found",
		"423": "423 x", "429": "429 x", "500 empty": "500 ", "old error": `400 {"error":{"text":"old <text>"}}`,
		"object error": `400 {"error":{"b":1,"a":["<&>"]}}`, "other JSON": `400 {"message":"x","list":[],"o":{"a":null}}`,
		"detail": `400 {"errors":[{"title":null,"detail":"only a detail"}]}`, "code": `400 {"errors":[{"code":"E_1"}]}`,
		"empty title": `400 {"errors":[{"title":""}]}`, "no errors": `400 {"errors":[]}`, "302": "302 moved", "405": "405 ",
	} {
		cases = append(cases, parityCase{name: name, args: args, answers: map[string]string{request: answer}})
	}
	return cases
}

func with(answers map[string]string, cases []parityCase) []parityCase {
	for i := range cases {
		for k, v := range answers {
			if _, ok := cases[i].answers[k]; !ok {
				cases[i].answers[k] = v
			}
		}
	}
	return cases
}

func TestParityGlobal(t *testing.T) {
	clients := map[string]string{"GET /clients": "200 {}"}
	newParity(t).check([]parityCase{
		{args: []string{"--org"}}, {args: []string{"--org", ""}}, {args: []string{"--profile"}}, {args: []string{"--host"}},
		{args: []string{"--bogus=1", "clients"}}, {args: []string{"-"}}, {args: []string{""}}, {args: []string{"frobnicate", "x"}},
		{args: []string{"--", "frobnicate"}}, {args: []string{"help", "frobnicate"}}, {args: []string{"help", "help"}},
		{args: []string{"help", "--org"}}, {args: []string{"help", ""}}, {args: []string{"--bogus", "--help"}},
		{args: []string{"help", "login"}}, {args: []string{"help", "logout"}}, {args: []string{"help", "whoami"}},
		{args: []string{"help", "orgs"}}, {args: []string{"help", "org"}}, {args: []string{"help", "version"}},
		{args: []string{"version"}, why: "this is the version of the build", goOut: ptr("dev\n")},
		{args: []string{"version", "x"}}, {args: []string{"version", "-h"}}, {args: []string{"version", "--help", "x"}},
		{args: []string{"--org=", "clients", "--json"}, env: map[string]string{"PROCY_ORG": "nope"}, answers: clients},
		{args: []string{"--host=", "clients", "--json"}, env: map[string]string{"PROCY_HOST_ARG": "nope"}, answers: clients},
		{args: []string{"--host", "other.example", "clients", "--json"}},
		{args: []string{"--org", "Beta", "clients", "--json"}, answers: clients},
		{args: []string{"--org", "BETA", "clients", "--json"}, answers: clients},
		{args: []string{"--org", "Nope", "clients", "--json"}, answers: map[string]string{"GET /me/organizations": orgsBody}},
		{args: []string{"--profile", "p", "clients", "--json"}},
		{args: []string{"--profile", "p", "clients", "--json"}, name: "profile", credentials: "; x\n[p]\r\nhost = HOST\r\ncredentials= u:a=b \n", answers: clients},
		{name: "profile without credentials", args: []string{"--profile", "p", "clients", "--json"}, credentials: "[p]\nhost=HOST\n"},
		{name: "another profile", args: []string{"--profile", "q", "clients", "--json"}, credentials: "[p]\nhost=HOST\n"},
		{name: "profile with an organization", args: []string{"--profile", "p", "--org", "x", "clients"}},
		{name: "nothing set", command: "clients", session: "-"},
		{name: "only a host", command: "clients", session: "-", env: map[string]string{"PROCY_HOST": "h.example"}},
		{name: "token without a host", command: "clients", session: "-", env: map[string]string{"PROCY_TOKEN": "t"}},
		{name: "token and organization", command: "clients", env: map[string]string{"PROCY_TOKEN": "t", "PROCY_ORG": "o"}},
		{name: "token and profile", command: "clients", args: []string{"--json"}, answers: clients, env: map[string]string{"PROCY_TOKEN": "t", "PROCY_HOST": "HOST", "PROCY_PROFILE": "p"}},
		{name: "tries that are no number", command: "clients", args: []string{"--json"}, env: map[string]string{"PROCY_CURL_TRIES": "0"}, answers: map[string]string{"GET /clients": "503 x"}},
	})
}

// Sessions as another version, or an accident, may have left them.
func TestParitySessionFile(t *testing.T) {
	json := map[string]string{"GET /clients": "200 {}", "POST /me/organization*": `200 {"data":{"token":"minted"}}`, "GET /me/organizations": orgsBody}
	var cases []parityCase
	for name, session := range map[string]string{
		"not JSON": "{", "empty": "", "null": "null", "no token": `{"host":"HOST","expires":4070908800}`, "no host": `{"token":"t"}`,
		"no expiry": `{"host":"HOST","token":"t"}`, "expired": `{"host":"HOST","token":"t","expires":1000}`,
		"expiry in a string":  `{"host":"HOST","token":"t","organization":"o1","expires":"4070908800"}`,
		"expiry isn't one":    `{"host":"HOST","token":"t","organization":"o1","expires":"a[0]"}`,
		"negative expiry":     `{"host":"HOST","token":"t","organization":"o1","expires":-5}`,
		"no default":          `{"host":"HOST","token":"t","organization":"o1","expires":4070908800}`,
		"another default":     `{"host":"HOST","token":"t","organization":"o1","default_organization":"o9","expires":4070908800,"new":[1,{"b":2}]}`,
		"cached without time": `{"host":"HOST","token":"t","organization":"o1","default_organization":"o9","expires":4070908800,"org_tokens":{"o8":{"token":"y","expires":"z","more":1},"o9":{"token":"x"}}}`,
	} {
		if name == "empty" {
			session = "\n"
		}
		cases = append(cases, parityCase{name: name, command: "clients", args: []string{"--json"}, session: session, answers: json},
			orgShow(name, session),
			parityCase{name: name + " logout", args: []string{"logout"}, session: session, answers: map[string]string{"DELETE /logout": "204 "}})
	}
	cases = append(cases, parityCase{name: "organization without an answer", args: []string{"--org", "o2", "clients", "--json"},
		session: `{"host":"HOST","token":"t","organization":"o1","expires":4070908800,"organizations":[]}`, answers: json},
		parityCase{name: "revoked organization token", args: []string{"--org", "o2", "clients", "--json"}, answers: map[string]string{"GET /clients": "401 {}"}})
	newParity(t).check(cases)
}

// orgShow is procy org, which said twice in Bash that it can't read the session.
func orgShow(name, session string) parityCase {
	c := parityCase{name: name + " org show", args: []string{"org"}, session: session}
	switch name {
	case "not JSON", "empty", "null", "no token", "no host":
		c.why, c.goCode = "the message comes once, not twice", 1
		c.goErr = ptr("❌ Error: The session file CONFIG/session.json is unreadable: run 'procy login' again.\n")
	}
	return c
}

func TestParityMint(t *testing.T) {
	s := strings.Replace(paritySession, `"o2":{"token":"two","expires":4070908800}`, "", 1)
	cases := errorAnswers("POST /me/organization*", "--org", "o2", "clients", "--json")
	cases = append(cases, parityCase{name: "no token", args: []string{"--org", "o2", "clients", "--json"}, answers: map[string]string{"POST /me/organization*": `200 {"data":{}}`}},
		parityCase{name: "minted", args: []string{"--org", "o2", "clients", "--json"}, answers: map[string]string{"POST /me/organization*": `200 {"data":{"token":"m"}}`, "GET /clients": "200 {}"}})
	for i := range cases {
		cases[i].session = s
	}
	newParity(t).check(cases)
}

func TestParityLogin(t *testing.T) {
	start, poll := "POST /cli-login", "POST /cli-login/token"
	good := map[string]string{start: startBody, poll: tokenBody, "GET /me/organizations": orgsBody, "DELETE /logout": "204 "}
	login := []string{"login", "--host", "HOST"}
	cases := []parityCase{
		{args: []string{"login", "--help"}}, {args: []string{"login", "x"}}, {args: []string{"login", "--bogus=1"}},
		{args: []string{"login", "--host"}}, {args: []string{"login", "--host", ""}}, {args: []string{"login", "--lifetime"}},
		{args: []string{"login"}, session: "-"}, {args: []string{"login", "--host="}, session: "-"},
		{args: []string{"login", "--lifetime", "soon"}}, {args: []string{"login", "--lifetime="}}, {args: []string{"login", "--lifetime", "0d"}},
		{args: []string{"login", "--lifetime", "1234567890"}}, {args: []string{"login", "--lifetime", "5w"}},
		{name: "as the session", args: []string{"login", "--lifetime=08h", "--no-browser"}, answers: good},
		{name: "first", args: login, session: "-", answers: good},
		{name: "procy --host", args: []string{"--host", "HOST", "login"}, session: "-", answers: good},
		{name: "note", args: login, session: "-", answers: good, env: map[string]string{"RPORT_CREDENTIALS": "a:b", "PROCY_TOKEN": "t"}},
		{name: "note of a profile", args: append([]string{"--profile", "p"}, login...), session: "-", answers: good},
		{name: "no organizations", args: login, session: "-", answers: map[string]string{start: startBody, poll: tokenBody}},
		{name: "organizations fail", args: login, session: "-", answers: map[string]string{start: startBody, poll: tokenBody, "GET /me/organizations": "403 x"}},
		{name: "a broken session before", args: login, session: "{", answers: good},
		{name: "in no data", args: login, answers: map[string]string{start: "200 {" + strings.TrimSuffix(strings.SplitN(startBody, `{"data":{`, 2)[1], "}"),
			poll: `200 {"token":"t","organization":"o1"}`}},
	}
	for name, body := range map[string]string{
		"not JSON": "<html>", "empty": "", "list": "[]", "nothing": "{}", "no page": strings.Replace(startBody[4:], `"verification_uri"`, `"x"`, 1),
		"foreign page":    strings.ReplaceAll(startBody[4:], "https://HOST/", "https://HOST.evil.example/"),
		"http page":       strings.ReplaceAll(startBody[4:], "https://HOST/", "http://HOST.example/"),
		"page with space": strings.ReplaceAll(startBody[4:], "/cli", "/c li"),
	} {
		cases = append(cases, parityCase{name: "start " + name, args: login, answers: map[string]string{start: "200 " + body}})
	}
	for name, c := range map[string][2]string{
		"local page":     {"https://HOST/", "http://localhost:99/"},
		"odd numbers":    {`"expires_in":600`, `"expires_in":"a[0]"`},
		"text numbers":   {`"expires_in":600,"interval":1`, `"expires_in":"90","interval":"1"`},
		"escape in code": {"\"AB-CD\"", `"A\u001b[31mB\n"`},
		"page complete":  {"https://HOST/cli?", "https://evil.example/?"},
	} {
		cases = append(cases, parityCase{name: name, args: login, answers: map[string]string{start: strings.ReplaceAll(startBody, c[0], c[1]), poll: tokenBody}})
	}
	for name, body := range map[string]string{
		"not JSON": "<html>", "no token": `{"data":{}}`, "no expiry": `{"data":{"token":"t","username":"u","organization":"o1"}}`,
		"odd expiry": `{"data":{"token":"t","organization":"o1","expires_at":"soon"}}`, "minus offset": `{"data":{"token":"t","organization":"o1","expires_at":"2099-01-01T00:00:00-03:30"}}`,
	} {
		cases = append(cases, parityCase{name: "token " + name, args: login, answers: map[string]string{start: startBody, poll: "200 " + body}})
	}
	pending := `400 {"errors":[{"code":"authorization_pending","title":"p"}]}`
	for name, answers := range map[string]string{
		"approved later": pending + "|then|" + tokenBody, "denied": `400 {"errors":[{"code":"access_denied"}]}`,
		"expired": `400 {"errors":[{"code":"expired_token"}]}`, "other": "400 " + apiError, "other HTML": "400 <p>\n\x1b[1mx</p>\n",
		"ban": "429 x", "lost": "503 x|then|" + `400 {"errors":[{"code":"expired_token"}]}`, "back": "502 x|then|" + tokenBody,
	} {
		cases = append(cases, parityCase{name: "poll " + name, args: login, session: "-", answers: map[string]string{start: startBody, poll: answers}})
	}
	for _, c := range errorAnswers(start, login...) {
		c.name = "start " + c.name
		cases = append(cases, c)
	}
	newParity(t).check(cases)
}

func TestParityLogout(t *testing.T) {
	newParity(t).check([]parityCase{
		{args: []string{"logout"}, session: "-"}, {args: []string{"logout", "x"}}, {args: []string{"logout", "-h"}},
		{name: "all", args: []string{"logout"}, answers: map[string]string{"DELETE /logout": "204 "}},
		{name: "some", args: []string{"logout"}, answers: map[string]string{"DELETE /logout": "204 |then|400 x"}},
		{name: "none", args: []string{"logout"}, answers: map[string]string{"DELETE /logout": "503 x"}},
	})
}

func TestParityWhoami(t *testing.T) {
	who := []string{"whoami"}
	cases := []parityCase{
		{args: []string{"whoami", "x"}}, {args: []string{"whoami", "--help"}}, {args: who, session: "-"},
		{name: "session", args: who, answers: map[string]string{"GET /me": `200 {"data":{"username":"` + unicodes + `"}}`}},
		{name: "no name", args: who, answers: map[string]string{"GET /me": "200 {}"}},
	}
	for name, org := range map[string]string{
		"name": `200 {"data":{"id":"o1","name":"Acme ` + unicodes + `"}}`, "same name": `200 {"data":{"id":"o1","name":"o1"}}`,
		"no name": `200 {"data":{"id":"o1"}}`, "no data": "200 {}", "none": "404 x", "forbidden": "403 x", "401": "401 x", "429": "429 x", "503": "503 x",
	} {
		for from, env := range map[string]map[string]string{
			"credentials": {"PROCY_CREDENTIALS": "u:p", "PROCY_HOST": "HOST"}, "token": {"PROCY_TOKEN": "t", "PROCY_HOST": "HOST"}, "profile": {"PROCY_PROFILE": "p"},
		} {
			cases = append(cases, parityCase{name: from + " " + name, args: who, env: env, credentials: "[p]\nhost=HOST\ncredentials=u:p\n",
				answers: map[string]string{"GET /me": `200 {"data":{"username":"u"}}`, "GET /me/organization": org}})
		}
	}
	newParity(t).check(append(cases, errorAnswers("GET /me", who...)...))
}

func TestParityOrgs(t *testing.T) {
	cases := []parityCase{{args: []string{"orgs", "x"}}, {args: []string{"orgs", "-h"}}, {args: []string{"orgs"}, session: "-"}}
	for name, body := range map[string]string{
		"two": orgsBody, "empty": `200 {"data":[]}`, "no data": "200 {}", "null": `200 {"data":null}`,
		"letters": `200 {"data":[{"id":"o1","name":"` + unicodes + `"},{"id":"a-long-id","name":"漢字 a\\b\tc"}]}`,
		"missing": `200 {"data":[{"id":"o1"},{"name":"x"},{"id":"o3","name":null}]}`,
	} {
		for _, args := range [][]string{{"orgs"}, {"orgs", "--json"}, {"orgs", "--json", "x"}} {
			cases = append(cases, parityCase{name: name + " " + strings.Join(args, " "), args: args, answers: map[string]string{"GET /me/organizations": body}})
		}
	}
	newParity(t).check(append(cases, errorAnswers("GET /me/organizations", "orgs")...))
}

func TestParityOrg(t *testing.T) {
	list := map[string]string{"GET /me/organizations": orgsBody}
	newParity(t).check([]parityCase{
		{args: []string{"org"}}, {args: []string{"org", ""}}, {args: []string{"org", "show", "x"}}, {args: []string{"org", "help"}}, {args: []string{"org", "x"}},
		{args: []string{"org", "use"}}, {args: []string{"org", "use", "a", "b"}}, {args: []string{"org", "use", "-h"}, answers: list},
		{name: "signed out", args: []string{"org"}, session: "-"}, {name: "use signed out", args: []string{"org", "use", "x"}, session: "-"},
		{args: []string{"org", "use", "Beta"}}, {args: []string{"org", "use", "beta"}}, {args: []string{"org", "use", "o2"}},
		{args: []string{"org", "use", "Nope"}, answers: list},
		{args: []string{"org", "use", "É"}, answers: map[string]string{"GET /me/organizations": `200 {"data":[{"id":"o5","name":"é"}]}`}},
		{args: []string{"org", "use", "twin"}, answers: map[string]string{"GET /me/organizations": `200 {"data":[{"id":"o5","name":"twin"},{"id":"o6","name":"twin"}]}`}},
		{args: []string{"org", "use", "New"}, answers: map[string]string{"GET /me/organizations": `200 {"data":[{"id":"o5","name":"New"}]}`}},
	})
}

func TestParityClients(t *testing.T) {
	full := `{"data":[` +
		`{"id":"c1","name":"nas","hostname":"nas.lan","disconnected_at":null,"tunnels":[{"a":1},{"b":[]}]},` +
		`{"id":"c2","name":"Zürich","hostname":"","disconnected_at":"2026-01-01","tunnels":[]},` +
		`{"id":"c3","name":null,"hostname":null,"disconnected_at":null,"tunnels":null},` +
		`{"id":"c4","name":"漢字","hostname":"x","connection_state":"Connected","tunnels":[]},` +
		`{"id":"c5","name":"a\\b","hostname":"<&>","connection_state":"","tunnels":[]},` +
		`{"id":"c6","name":"e\u0301","hostname":"h","state":"UP","tunnels":[]},` +
		`{"id":"c7","name":"t\tn\nr\r","hostname":"h","status":"idle","tunnels":[]},` +
		`{"id":"c8","name":"x","hostname":"h","connected":false,"tunnels":[]},` +
		`{"id":"c9","name":"x","hostname":"h","online":true,"connected":null,"tunnels":[]}],"links":{"z":1,"a":"\u0026\u007f"},"meta":{"count":9,"page":1}}`
	slim := `{"data":[{"id":"c1","name":"nas","x":1},{"id":"c2","name":"b"}],"links":1,"meta":{"count":2}}`
	details := map[string]string{"GET /clients/c1": `200 {"data":{"name":"nas2","disconnected_at":null,"tunnels":[1]}}`, "GET /clients/c2": `200 {"data":{"disconnected_at":"x","hostname":"h"}}`}
	var cases []parityCase
	for _, args := range [][]string{{"-h"}, {"x", "y"}, {"--bogus"}, {"--status"}, {"--status=up"}, {"--status", "up"}, {"--json=1"}, {""}, {"-o", "--bogus", "-h"}} {
		cases = append(cases, parityCase{command: "clients", args: args})
	}
	for name, body := range map[string]string{
		"full": full, "empty": `{"data":[],"meta":{"count":0}}`, "no data": `{"meta":null}`, "no meta": `{"data":[]}`, "slim": slim,
	} {
		for _, args := range [][]string{{}, {"--json"}, {"--nostatus"}, {"-o"}, {"--status=offline"}, {"--status", "online", "--json"}, {"--json", "--status=offline"}, {"--status", ""}, {"--status=", "--json"}} {
			if name == "no data" && strings.Contains(strings.Join(args, ""), "line") || name == "no data" && slices.Contains(args, "-o") {
				continue // in TestParityDifferences
			}
			c := parityCase{name: name + " " + strings.Join(args, " "), command: "clients", args: args, answers: map[string]string{askTable: "200 " + body, "GET /clients": "200 " + body + "\n\n"}}
			cases = append(cases, with(details, []parityCase{c})...)
		}
	}
	cases = append(cases, parityCase{name: "a client that fails", command: "clients", answers: map[string]string{askTable: "200 " + slim, "GET /clients/c1": "404 " + apiError}})
	for _, args := range [][]string{{"clients"}, {"clients", "--json"}, {"clients", "--online", "--json"}} {
		for _, request := range []string{askTable, "GET /clients"} {
			for _, c := range with(map[string]string{askTable: "400 x", "GET /clients": "200 " + full}, errorAnswers(request, args...)) {
				c.name = strings.Join(args, " ") + " " + request + " " + c.name
				cases = append(cases, c)
			}
		}
	}
	newParity(t).check(cases)
}

func TestParityMetadata(t *testing.T) {
	var cases []parityCase
	for _, args := range [][]string{{}, {"-h"}, {"--help", "x"}, {"a", "b"}, {"none"}, {"-x"}, {""}} {
		cases = append(cases, parityCase{command: "metadata", args: args, env: apiToken, answers: map[string]string{"GET /clients?*": `200 {"data":[]}`}})
	}
	nas := map[string]string{findNas: nasIsC1}
	values := map[string]string{
		"GET /vault/1": `200 {"data":{"value":"a\"b\\c\nd\n\n"}}`, "GET /vault/2": `200 {"data":{"value":null}}`,
		"GET /vault/3": `200 {"data":{"value":{"a":[1]}}}`, "GET /vault/4": `200 {"data":{"value":5}}`, "GET /vault/5": `200 {}`,
		"GET /vault/6": `200 {"data":{"value":"ü\u001b\u0026"}}`,
	}
	for name, list := range map[string]string{
		"all":   `[{"id":1,"key":"one"},{"id":2,"key":"two"},{"id":3,"key":"three"},{"id":4,"key":"four"},{"id":"5","key":"five"},{"id":6,"key":"ü"}]`,
		"twice": `[{"id":1,"key":"a"},{"id":4,"key":"b"},{"id":6,"key":"a"}]`, "no key": `[{"id":1}]`, "none": "[]", "null": "null",
	} {
		c := parityCase{name: name, command: "metadata", args: []string{"nas"}, answers: map[string]string{vault: `200 {"data":` + list + `}`}}
		cases = append(cases, with(nas, with(values, []parityCase{c}))...)
	}
	cases = append(cases, parityCase{name: "two clients", command: "metadata", args: []string{"nas"}, env: apiToken, answers: map[string]string{findNas: `200 {"data":[{"id":"a"},{"id":"b"}]}`}},
		parityCase{name: "encoded", args: []string{"--org", "o2", "metadata", "a b/ü&*'"}, answers: map[string]string{"GET /clients?*": nasIsC1, vault: "200 {\"data\":[]}"}})
	for _, request := range []string{findNas, vault, "GET /vault/1"} {
		for _, c := range with(map[string]string{vault: `200 {"data":[{"id":1,"key":"a"}]}`}, with(nas, errorAnswers(request, "metadata", "nas"))) {
			c.name = request + " " + c.name
			cases = append(cases, c)
		}
	}
	newParity(t).check(cases)
}

func TestParityCredentials(t *testing.T) {
	var cases []parityCase
	for _, args := range [][]string{{}, {"-h"}, {"x", "--help"}, {"a", "b"}, {"a", "b", "-h"}, {"--json"}, {"a", "--"}, {"a", "--json=1"}, {"-x"}, {""}} {
		cases = append(cases, parityCase{command: "credentials", args: args})
	}
	for name, list := range map[string]string{
		"all": `[{"id":1,"type":"ssh","username":"ubuntu","domain":"","label":"Admin","secret_kind":"private_key","default":true,"settings":{}},
			{"type":"rdp","username":"jo","domain":"CORP","label":"D\u001b[31m\te\nsk","secret_kind":"password"},{"type":"x","secret_kind":"a_b_c","label":"  "},{}]`,
		"letters": `[{"type":"ssh","username":"jo","label":"Zürich"},{"type":"ssh","username":"bo","label":"漢字"}]`, "none": "[]", "null": "null",
	} {
		for _, args := range [][]string{{"nas"}, {"--json", "nas"}} {
			c := parityCase{name: name + " " + strings.Join(args, " "), command: "credentials", args: args, answers: map[string]string{creds: `200 {"data":` + list + `}`}}
			cases = append(cases, with(map[string]string{findNas: nasIsC1}, []parityCase{c})...)
		}
	}
	cases = append(cases, parityCase{name: "letters in a column", command: "credentials", args: []string{"nas"},
		why: "awk counts bytes or letters, not the columns of a terminal", goOut: ptr("TYPE  USERNAME  SECRET  DEFAULT  LABEL\n" +
			"ssh   jörg      none    no       x\nssh   漢字-Ada  none    no       y\n"),
		answers: map[string]string{findNas: nasIsC1, creds: `200 {"data":[{"type":"ssh","username":"jörg","label":"x"},{"type":"ssh","username":"漢字-Ada","label":"y"}]}`}})
	for _, request := range []string{findNas, creds} {
		for _, c := range with(map[string]string{findNas: nasIsC1}, errorAnswers(request, "credentials", "nas")) {
			c.name = request + " " + c.name
			cases = append(cases, c)
		}
	}
	newParity(t).check(cases)
}

func TestParityStatus(t *testing.T) {
	cases := []parityCase{{command: "status", session: "-"}}
	for name, body := range map[string]string{
		"data": `{"data":{"b":1.50,"a":[],"o":{},"s":"\u0026<ü>\u001b\n","n":null,"l":[1,[2,{"x":true}]]}}`, "no data": "{}", "twice": `{"data":{"a":1,"b":2,"a":3}}`,
	} {
		cases = append(cases, parityCase{name: name, command: "status", answers: map[string]string{"GET /status": "200 " + body}},
			parityCase{name: name + " empty argument", args: []string{"status", "", "x"}, answers: map[string]string{"GET /status": "200 " + body}})
	}
	newParity(t).check(append(cases, errorAnswers("GET /status", "status")...))
}

// What Bash printed was jq's here: its own error and exit status, or a text that it couldn't read.
func TestParityDifferences(t *testing.T) {
	jq := "jq's own error and exit status"
	unexpected := func(endpoint string) *string {
		return ptr("❌ Error: Unexpected answer from HOST for " + endpoint + ".\n")
	}
	notJSON := "200 <html>Sign in to the Wi-Fi</html>"
	cases := []parityCase{
		{name: "status", command: "status", why: jq, goErr: unexpected("/status"), answers: map[string]string{"GET /status": notJSON}},
		{name: "whoami", args: []string{"whoami"}, why: jq, goErr: unexpected("/me"), answers: map[string]string{"GET /me": notJSON}},
		{name: "metadata", command: "metadata", args: []string{"nas"}, why: jq, goErr: unexpected("/vault?filter%5Bclient_id%5D=c1"),
			answers: map[string]string{findNas: nasIsC1, vault: notJSON}},
		{name: "metadata value", command: "metadata", args: []string{"nas"}, why: jq, goErr: unexpected("/vault/1"),
			answers: map[string]string{findNas: nasIsC1, vault: `200 {"data":[{"id":1,"key":"a"}]}`, "GET /vault/1": notJSON}},
		{name: "clients", command: "clients", why: jq, goErr: unexpected("/clients"), answers: map[string]string{askTable: notJSON}},
		{name: "clients without data", command: "clients", args: []string{"-o"}, why: jq, goErr: unexpected("/clients"), answers: map[string]string{askTable: "200 {}"}},
	}
	for i := range cases {
		cases[i].goCode, cases[i].goOut = 1, ptr("")
	}
	cases = append(cases,
		parityCase{name: "a text as the error", command: "status", why: "jq can't read it, so Bash showed the whole answer", goCode: 1,
			goErr: ptr("❌ Error: API request failed for /status: HTTP 400 - no\n"), answers: map[string]string{"GET /status": `400 {"error":"no"}`}},
		parityCase{name: "other control characters", command: "status", why: "tr only knows those of ASCII", goCode: 1,
			goErr:   ptr("❌ Error: API request failed for /status: HTTP 400 - ab\n"),
			answers: map[string]string{"GET /status": "400 {\"errors\":[{\"title\":\"a\u009b\u202eb\"}]}"}},
		parityCase{name: "escapes in an organization's name", args: []string{"orgs"}, why: "Bash let them through to the terminal",
			goOut: ptr("  ID  NAME\n* o1  [31mred\n"), answers: map[string]string{"GET /me/organizations": `200 {"data":[{"id":"o1","name":"\u001b[31mred"}]}`}},
		parityCase{name: "escapes in a client's name", command: "clients", why: "Bash let them through to the terminal",
			goOut:   ptr("CLIENT_NAME  CLIENT_ID  STATUS  HOSTNAME  TUNNELS\n[31mred      c1         online  h         0\n"),
			answers: map[string]string{askTable: `200 {"data":[{"id":"c1","name":"\u001b[31mred","hostname":"h","disconnected_at":null,"tunnels":[]}]}`}},
		parityCase{name: "numbers", command: "status", why: "jq writes 1e3 as 1000 or 1E+3, by its version", goOut: ptr("{\n  \"n\": 1e3\n}\n"),
			answers: map[string]string{"GET /status": `200 {"data":{"n":1e3}}`}},
		parityCase{name: "the global options after the command", args: []string{"whoami", "--org", "o2"}, why: "procy.exe always took them there",
			goOut:   ptr("host:         HOST\nuser:         jo\norganization: Beta (o2)\ncredentials:  session (procy login), expires 2099-01-01T00:00:00Z\n"),
			answers: map[string]string{"GET /me": `200 {"data":{"username":"jo"}}`}},
		parityCase{name: "clients NAME", args: []string{"clients", "--json", "nas"}, why: "procy.exe has it", goOut: ptr(nasIsC1[4:] + "\n"),
			answers: map[string]string{findNas: nasIsC1}},
		parityCase{name: "a host that is none", args: []string{"login", "--host", "a b"}, why: "the second line", goCode: 1,
			goErr: ptr("❌ Error: Cannot reach a b (curl error 3).\n\"a b\" isn't the name of a server, such as procy.example.com.\n")},
	)
	newParity(t).check(cases)
}

// Each reads and changes the session that the other one wrote.
func TestParitySharedSession(t *testing.T) {
	p := newParity(t)
	p.prepare(&parityCase{session: "-", answers: map[string]string{"POST /cli-login": startBody, "POST /cli-login/token": tokenBody, "GET /me/organizations": orgsBody,
		"POST /me/organization*": `200 {"data":{"token":"minted"}}`, "GET /clients": "200 {}", "DELETE /logout": "204 "}})
	require.Contains(t, ok(t, "login", "--host", p.host), "in organization Acme (o1).")
	_, errs, code := p.bash(t, "", "org", "use", "Beta")
	require.Equal(t, "Default organization: Beta (o2)\n", errs)
	require.Equal(t, 0, code)
	require.Equal(t, "Beta (o2)\n", ok(t, "org"))
	require.Equal(t, "{}\n", ok(t, "clients", "--json"))
	out, _, _ := p.bash(t, "clients", "--json")
	require.Equal(t, "{}\n", out)
	p.mu.Lock()
	asked := strings.Join(p.requests, "\n")
	p.mu.Unlock()
	require.Equal(t, 1, strings.Count(asked, "POST /me/organization?"), "Bash uses the token that the Go program got")
	require.Equal(t, 2, strings.Count(asked, "GET /clients Bearer minted"))
	_, errs, _ = p.bash(t, "", "logout")
	require.Equal(t, "Signed out of "+p.host+".\n", errs)
	require.Equal(t, "Not signed in.\n", ok(t, "logout"))
}

func ptr(s string) *string { return &s }
