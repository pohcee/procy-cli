package devicesvc

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// UpdateStatus is status.json of the update supervisor (Linux and Windows write the same keys).
type UpdateStatus struct {
	Status   string `json:"status"` // running, success, rolled_back, rollback_failed
	From     string `json:"from"`
	To       string `json:"to"`
	Started  string `json:"started"`
	Finished string `json:"finished"`
	Message  string `json:"message"`
}

// StatusFile is the result of the last update in the stage folder.
func (p Paths) StatusFile() string {
	if p.Stage == "" {
		return ""
	}
	if p.goos == "windows" {
		return p.Stage + `\status.json`
	}
	return p.Stage + "/status.json"
}

// SupervisorSince tells whether the update script started the supervisor after a time: it writes the supervisor's
// script anew each time, just before it starts it.
func (s System) SupervisorSince(p Paths, t time.Time) bool {
	if p.Stage == "" {
		return false
	}
	file := p.Stage + "/supervise.sh"
	if p.goos == "windows" {
		file = p.Stage + `\supervise.ps1`
	}
	st, err := s.Stat(file)
	return err == nil && !st.ModTime().Before(t)
}

// ReadUpdateStatus reads the result of the last update, and the file as it is. A missing file is an error that
// wraps fs.ErrNotExist.
func (s System) ReadUpdateStatus(p Paths) (UpdateStatus, []byte, error) {
	var u UpdateStatus
	if p.Stage == "" {
		return u, nil, fmt.Errorf("no supervised update on this system: %w", errNotExist)
	}
	b, err := s.ReadFile(p.StatusFile())
	if err != nil {
		return u, nil, err
	}
	b = bytes.TrimPrefix(b, []byte("\xef\xbb\xbf")) // Windows PowerShell may write a byte order mark
	if err := json.Unmarshal(b, &u); err != nil {
		return u, b, fmt.Errorf("%s can't be read: %w", p.StatusFile(), err)
	}
	return u, b, nil
}

// Code is the exit status of procy service update --status for this result.
func (u UpdateStatus) Code() int {
	switch u.Status {
	case "success":
		return ExitOK
	case "running":
		return ExitRunning
	case "rolled_back":
		return ExitRolledBack
	case "rollback_failed":
		return ExitRollbackFailed
	}
	return ExitError
}

// When is the time of the result, as a person reads it.
func (u UpdateStatus) When() string {
	at := u.Finished
	if at == "" {
		at = u.Started
	}
	t, err := time.Parse(time.RFC3339, at)
	if err != nil {
		return at
	}
	return t.UTC().Format("2006-01-02 15:04 UTC")
}

// String is the result in one line: "success, 0.30.2 to 0.30.3, 2026-12-20 10:04 UTC".
func (u UpdateStatus) String() string {
	parts := []string{u.Status}
	if u.From != "" || u.To != "" {
		parts = append(parts, u.From+" to "+u.To)
	}
	if w := u.When(); w != "" {
		parts = append(parts, w)
	}
	text := strings.Join(parts, ", ")
	if u.Status != "success" && u.Message != "" {
		text += ": " + u.Message
	}
	return text
}

// ClientVersion asks the client its version (rport --version prints "version 0.30.3"); "" if it can't say.
func (s System) ClientVersion(ctx context.Context, p Paths) string {
	if !s.Exists(p.Client) {
		return ""
	}
	if s.GOOS == "windows" && s.IsAdmin != nil && s.IsAdmin() && s.CheckProgram(p.Client) != nil {
		return "" // --config names another folder: an administrator doesn't run what somebody else put there
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := s.Output(ctx, p.Client, "--version")
	if err != nil {
		return ""
	}
	f := strings.Fields(out)
	if len(f) >= 2 && f[0] == "version" {
		return f[1]
	}
	return ""
}
