package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pohcee/procy-cli/drive/internal/auth"
	"github.com/pohcee/procy-cli/drive/internal/people"
	"github.com/pohcee/procy-cli/drive/internal/secret"
)

const usageShells = `Usage: $0 bash|zsh|powershell

Prints what completes procy's commands in a shell. To use it, put this in the file that your shell reads at its start:

  bash        eval "$(procy completion bash)"
  zsh         eval "$(procy completion zsh)"
  PowerShell  procy completion powershell | Out-String | Invoke-Expression
`

// What the shell does with the words it gets.
const (
	completeWords   = "words"   // offers them
	completeFiles   = "files"   // offers files of this computer
	completeFolders = "folders" // offers folders of this computer
)

// The names that completion is for, besides procy.
func completedNames() []string {
	var names []string
	for _, c := range peopleNames {
		names = append(names, "procy-"+c)
	}
	for _, c := range legacyNames {
		names = append(names, "rport-"+c)
	}
	return names
}

// The shells' parts only pass on the words of the line: complete decides. PROGRAM is the path of this program.
const bashCompletion = `_procy_complete() {
    local program=PROGRAM kind="" line
    [ -x "$program" ] || program="$(type -P procy)" || return 0
    COMPREPLY=()
    while IFS= read -r line; do
        if [ -z "$kind" ]; then kind="$line"; else COMPREPLY+=("$line"); fi
    done < <("$program" completion words bash "$COMP_CWORD" "${COMP_WORDS[@]}" 2>/dev/null </dev/null)
    case "$kind" in
        files) compopt -o default 2>/dev/null ;;
        folders) compopt -o dirnames 2>/dev/null ;;
    esac
    return 0
}
complete -F _procy_complete procy procy.sh NAMES
`

const zshCompletion = `_procy_complete() {
    local program=PROGRAM
    [ -x "$program" ] || program="$(whence -p procy)" || return 0
    local -a lines
    lines=("${(@f)$("$program" completion words zsh "$((CURRENT - 1))" "${words[@]}" 2>/dev/null </dev/null)}")
    case "$lines[1]" in
        files) _files ;;
        folders) _files -/ ;;
        *) (( $#lines > 1 )) && compadd -- "${(@)lines[2,-1]}" ;;
    esac
}
(( $+functions[compdef] )) || { autoload -Uz compinit && compinit }
compdef _procy_complete procy NAMES
`

const powershellCompletion = `Register-ArgumentCompleter -Native -CommandName procy, procy.exe -ScriptBlock {
    param($word, $ast, $cursor)
    $program = PROGRAM
    if (-not (Test-Path -LiteralPath $program)) { $program = 'procy.exe' }
    $words = @($ast.CommandElements | Where-Object { $_.Extent.StartOffset -lt $cursor } | ForEach-Object { $_.Extent.Text.Trim("'", '"') })
    if ($word -eq '') { $words += '""' }
    $kind, $found = & $program completion words powershell ($words.Count - 1) @words 2>$null
    if ($kind -eq 'words') {
        $found | Where-Object { $_ } | ForEach-Object { [System.Management.Automation.CompletionResult]::new($_, $_, 'ParameterValue', $_) }
    }
}
`

func (a *app) completion(ctx context.Context, args []string) error {
	if len(args) >= 3 && args[0] == "words" {
		return a.completeLine(ctx, args[1], args[2], args[3:])
	}
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		return a.peopleUsage(nil, "completion", usageShells, true)
	}
	scripts := map[string]string{"bash": bashCompletion, "zsh": zshCompletion, "powershell": powershellCompletion}
	if len(args) != 1 || scripts[args[0]] == "" {
		return a.peopleUsage(a.err, "completion", usageShells, false)
	}
	program, err := executable()
	if err != nil {
		return err
	}
	if args[0] == "powershell" {
		program = "'" + strings.ReplaceAll(program, "'", "''") + "'"
	} else {
		program = "'" + strings.ReplaceAll(program, "'", `'\''`) + "'"
	}
	text := strings.NewReplacer("PROGRAM", program, "NAMES", strings.Join(completedNames(), " ")).Replace(scripts[args[0]])
	_, err = io.WriteString(a.out, text)
	return err
}

// completeLine prints what the shell does (a line), and the words it offers (a line each).
func (a *app) completeLine(ctx context.Context, shell, at string, words []string) error {
	n, err := strconv.Atoi(at)
	if err != nil || n < 0 || len(words) == 0 {
		return nil
	}
	if n < len(words) {
		words = words[:n+1]
	} else {
		words = append(words, "")
	}
	if shell == "powershell" { // it can't pass an empty word on
		for i := range words {
			words[i] = strings.Trim(words[i], `"`)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second) // the terminal waits
	defer cancel()
	c := &completer{a: a}
	kind, all := c.line(ctx, words)
	a.say("%s", kind)
	cur := words[len(words)-1]
	for _, w := range all {
		if !strings.HasPrefix(w, cur) || strings.ContainsFunc(w, func(r rune) bool { return r < ' ' || r == 0x7f }) {
			continue
		}
		// A name of the server must not be a command of the shell. zsh quotes by itself.
		switch q := people.Quote(w); {
		case shell == "bash":
			w = q
		case shell == "powershell" && q != w:
			w = "'" + strings.ReplaceAll(w, "'", "''") + "'"
		}
		a.say("%s", w)
	}
	return nil
}

type completer struct{ a *app }

// commandsOf are the commands that completion offers.
func commandsOf() []string {
	all := []string{"login", "logout", "whoami", "orgs", "org", "help", "version", "clients", "ssh", "rdp", "scp", "rsync",
		"sshfs", "forward", "connect", "service", "tunnel", "mount", "unmount", "mounts", "status", "metadata", "credentials",
		"storage", "direct", "operator", "completion", "licenses", "upgrade"}
	return slices.DeleteFunc(all, func(c string) bool {
		return !drivesBuilt && slices.Contains([]string{"mount", "unmount", "mounts"}, c) ||
			osName() == "windows" && (c == "rsync" || c == "sshfs")
	})
}

// line completes the last word. The words may be split at ":" and "=", as bash does.
func (c *completer) line(ctx context.Context, words []string) (kind string, offers []string) {
	if command, _ := byName(words[0]); command != "" {
		return c.command(ctx, command, words[1:])
	}
	words = words[1:]
	last := len(words) - 1
	if last < 0 {
		return completeWords, nil
	}
	path := "" // completed only
	options := map[string]*string{"--org": &c.a.choice.Org, "--profile": &c.a.choice.Profile, "--host": &c.a.choice.Host, "--path": &path}
	for i := 0; i < last; i++ {
		name, value, stuck := strings.Cut(words[i], "=")
		to := options[name]
		switch {
		case to != nil && stuck && value != "":
			*to = value
		case to != nil:
			i++
			if i < last && words[i] == "=" {
				i++
			}
			if i >= last {
				return completeWords, c.option(name)
			}
			*to = words[i]
		case strings.HasPrefix(words[i], "-"):
		default:
			return c.command(ctx, words[i], words[i+1:])
		}
	}
	if strings.HasPrefix(words[last], "-") {
		return completeWords, []string{"--org", "--profile", "--host", "--path", "--help", "--version"}
	}
	return completeWords, commandsOf()
}

func (c *completer) option(name string) []string {
	switch name {
	case "--org":
		return orgWords()
	case "--profile":
		return profileNames()
	case "--path":
		return pathWords
	}
	return nil
}

var pathWords = []string{"relay", "direct-first", "direct"}

func orgWords() []string {
	s, err := auth.Load()
	if err != nil {
		return nil
	}
	var all []string
	for _, o := range s.Orgs {
		all = append(all, o.Name, o.ID)
	}
	return all
}

func profileNames() []string {
	b, err := os.ReadFile(people.CredentialsFile())
	if err != nil {
		return nil
	}
	var all []string
	for line := range strings.Lines(string(b)) {
		if line = strings.TrimSpace(line); len(line) > 2 && line[0] == '[' && line[len(line)-1] == ']' {
			all = append(all, strings.TrimSpace(line[1:len(line)-1]))
		}
	}
	return all
}

// flags are the options of each command. One with a "=" has a value, which isn't completed.
var flags = map[string][]string{
	"login": {"--host=", "--lifetime=", "--no-browser"}, "orgs": {"--json"}, "status": {"--switches"},
	"clients": {"--json", "--status=", "--online"}, "ssh": {"--verbose", "--copy-key"}, "rdp": {"--user=", "-u="}, "rsync": {"-d"},
	"credentials": {"--json"}, "forward": {"--end-to-end", "--path=", "--local=", "--print-port"},
	"connect": {"--stdio", "--check", "--end-to-end", "--path=", "--scheme=", "--quiet"},
	"mount":   {"--as=", "--read-only", "--at-login", "--cache-size="}, "unmount": {"--all", "--now", "--forget"}, "mounts": {"--json"},
	"storage": {"--json"}, "direct": {"--json", "--name=", "--group="}, "operator": {"--json", "--limit=", "--decline=", "--answer="},
}

// command completes the last of the words after a command.
func (c *completer) command(ctx context.Context, command string, words []string) (kind string, offers []string) {
	last := len(words) - 1
	if last < 0 {
		return completeWords, nil
	}
	cur, options := words[last], flags[command]
	if strings.HasPrefix(cur, "-") {
		for _, o := range options {
			offers = append(offers, strings.TrimSuffix(o, "="))
		}
		return completeWords, offers
	}
	var before []string // the words before, without options
	for i := 0; i < last; i++ {
		if slices.Contains(options, words[i]+"=") {
			if i++; i == last {
				return completeWords, c.option(words[i-1])
			}
			continue
		}
		if !strings.HasPrefix(words[i], "-") {
			before = append(before, words[i])
		}
	}
	first := len(before) == 0
	remote := slices.ContainsFunc(words, func(w string) bool { return strings.Contains(w, ":") })
	switch command {
	case "help":
		if first {
			return completeWords, commandsOf()
		}
	case "org":
		if first {
			return completeWords, []string{"use", "show"}
		}
		if len(before) == 1 && before[0] == "use" {
			return completeWords, orgWords()
		}
	case "service":
		if first {
			return completeWords, []string{"status", "start", "stop", "restart", "logs", "install", "update", "uninstall"}
		}
	case "storage":
		if first {
			return completeWords, []string{"locations", "list", "run", "pause", "resume", "continue"}
		}
		if len(before) == 1 && before[0] == "list" {
			return completeWords, c.clients(ctx)
		}
	case "direct":
		if len(before) == 3 && before[0] == "key" && before[1] == "add" {
			return completeFiles, nil // the key may be a file
		}
		if len(before) == 1 && slices.Contains([]string{"device", "tunnel", "port", "check"}, before[0]) {
			return completeWords, c.clients(ctx)
		}
		return completeWords, directWords(before)
	case "operator":
		return completeWords, operatorWords(before)
	case "completion":
		if first {
			return completeWords, []string{"bash", "zsh", "powershell"}
		}
	case "scp", "rsync":
		if remote {
			return completeFiles, nil
		}
		offers = c.clients(ctx)
		if !slices.ContainsFunc(offers, func(w string) bool { return strings.HasPrefix(w, cur) }) {
			return completeFiles, nil
		}
		return completeWords, offers
	case "sshfs", "mount":
		if first && !remote {
			return completeWords, append(mountWords(command), c.clients(ctx)...)
		}
		if strings.HasSuffix(words[max(last-1, 0)], ":") || strings.Contains(cur, ":") {
			return completeWords, nil // the folder is on the device
		}
		return completeFolders, nil
	case "ssh", "rdp", "tunnel", "forward", "connect", "metadata", "credentials", "clients":
		if first {
			return completeWords, c.clients(ctx)
		}
	case "unmount":
		return completeWords, c.mounts(ctx)
	}
	return completeWords, nil
}

// mounts are the folders or letters of the mapped drives.
func (c *completer) mounts(ctx context.Context) []string {
	var out strings.Builder
	b := *c.a
	b.out, b.err = &out, io.Discard
	do := b.driveCommands()["mounts"]
	if do == nil || do(ctx, &params{args: []string{"--json"}}) != nil {
		return nil
	}
	var list []struct {
		Mount string `json:"mount"`
	}
	_ = json.Unmarshal([]byte(out.String()), &list)
	var all []string
	for _, m := range list {
		all = append(all, m.Mount)
	}
	return all
}

const clientNamesLast = 5 * time.Minute

// clients are the names of the devices. They are kept for five minutes in the person's own folder, for each sign-in.
func (c *completer) clients(ctx context.Context) []string {
	l, err := people.Resolve(ctx, c.a.choice, nil)
	if err != nil {
		return nil
	}
	who := l.Secret
	if l.From == auth.FromSession {
		who = "session" // its tokens change
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{l.Host, l.From, l.Org, l.Profile, who}, "\x00")))
	file := ""
	if dir, err := os.UserCacheDir(); err == nil {
		file = filepath.Join(dir, "procy", "clients-"+hex.EncodeToString(sum[:8]))
		if st, err := os.Stat(file); err == nil && people.Now().Sub(st.ModTime()) < clientNamesLast {
			if b, err := os.ReadFile(file); err == nil { //nolint:gosec // G304: our own file
				return strings.Split(strings.TrimSpace(string(b)), "\n")
			}
		}
	}
	r := l.Request("GET", "/clients")
	r.Tries = 1
	answer, err := r.Do(ctx)
	if err != nil || !answer.OK() {
		return nil
	}
	var list []struct {
		Name string `json:"name"`
	}
	if answer.Data(&list) != nil {
		return nil
	}
	var names []string
	for _, d := range list {
		if d.Name != "" && !strings.ContainsFunc(d.Name, func(r rune) bool { return r < ' ' || r == 0x7f }) {
			names = append(names, d.Name)
		}
	}
	if file != "" && len(names) > 0 {
		_ = secret.WritePlain(file, []byte(strings.Join(names, "\n")+"\n"))
	}
	return names
}

// mountWords are what procy mount offers besides devices.
func mountWords(command string) []string {
	if command == "mount" {
		return []string{"shared"}
	}
	return nil
}

// operatorWords are the words of procy operator after before.
func operatorWords(before []string) []string {
	switch {
	case len(before) == 0:
		return []string{"org", "requests"}
	case len(before) == 1 && before[0] == "org":
		return []string{"show", "set"}
	case len(before) == 3 && before[0] == "org" && before[1] == "set":
		return []string{"procy-storage", "desktop-recordings"}
	case len(before) == 4 && before[0] == "org" && before[1] == "set":
		return []string{"on", "off"}
	}
	return nil
}

// directWords are the words of procy direct after before.
func directWords(before []string) []string {
	switch {
	case len(before) == 0:
		return []string{"show", "path", "key", "page", "devices", "device", "tunnel", "port", "check"}
	case len(before) == 1 && before[0] == "path":
		return pathWords
	case len(before) == 2 && before[0] == "tunnel":
		return []string{"on", "off", "remove"}
	case len(before) == 1 && (before[0] == "key" || before[0] == "page"):
		return []string{"add", "remove"}
	}
	return nil
}
