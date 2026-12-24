package sshkeys

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// MaxPassphraseTries is how many times a passphrase is asked for one signature.
const MaxPassphraseTries = 3

// ErrRefused is the answer to what this agent doesn't do: add, remove, lock.
var ErrRefused = errors.New("procy's agent of stored keys only lists keys and signs")

// Signer is the server's signature of data with a stored key.
type Signer func(ctx context.Context, k Key, data []byte, flags uint32, passphrase string) (*ssh.Signature, error)

// Agent is an ssh-agent with the stored keys, followed by those of the person's own agent (upstream), if any.
type Agent struct {
	Keys     []Key
	SignWith Signer
	Upstream agent.ExtendedAgent // nil: none
	// Prompt asks the person for a passphrase, without echo. Without a terminal it fails.
	Prompt func(question string) (string, error)
	// Log says what happens (with -v): never data, signatures or passphrases.
	Log func(format string, args ...any)
	// Context is that of the requests to the server.
	Context context.Context //nolint:containedctx // the agent's requests come from ssh, not from a caller

	signing     sync.Mutex // one signature with a stored key at a time, as one may ask for a passphrase
	mu          sync.Mutex
	passphrases map[int]string // only in memory, for this process
}

var _ agent.ExtendedAgent = (*Agent)(nil)

func (a *Agent) log(format string, args ...any) {
	if a.Log != nil {
		a.Log(format, args...)
	}
}

func (a *Agent) ctx() context.Context {
	if a.Context != nil {
		return a.Context
	}
	return context.Background()
}

// List is the stored keys, then those of the upstream agent that aren't stored ones too.
func (a *Agent) List() ([]*agent.Key, error) {
	var all []*agent.Key
	seen := map[string]bool{}
	for _, k := range a.Keys {
		blob := k.pub.Marshal()
		seen[string(blob)] = true
		all = append(all, &agent.Key{Format: k.pub.Type(), Blob: blob, Comment: k.Name + " (Procy)"})
	}
	for _, k := range a.upstream() {
		if !seen[string(k.Blob)] {
			all = append(all, k)
		}
	}
	return all, nil
}

// upstream is the list of the upstream agent; nothing if it fails.
func (a *Agent) upstream() []*agent.Key {
	if a.Upstream == nil {
		return nil
	}
	keys, err := a.Upstream.List()
	if err != nil {
		a.log("Your own SSH agent didn't list its keys: %v", err)
		return nil
	}
	return keys
}

func (a *Agent) Sign(key ssh.PublicKey, data []byte) (*ssh.Signature, error) {
	return a.SignWithFlags(key, data, 0)
}

// SignWithFlags signs with a stored key through the server, or with another key through the upstream agent. A stored
// key that the upstream agent has too is signed with there.
func (a *Agent) SignWithFlags(key ssh.PublicKey, data []byte, flags agent.SignatureFlags) (*ssh.Signature, error) {
	blob := key.Marshal()
	upstream := false
	for _, k := range a.upstream() {
		if bytes.Equal(k.Blob, blob) {
			upstream = true
			break
		}
	}
	if !upstream {
		for _, k := range a.Keys {
			if bytes.Equal(k.pub.Marshal(), blob) {
				return a.signStored(k, data, flags)
			}
		}
		return nil, errors.New("no such key")
	}
	if flags == 0 {
		return a.Upstream.Sign(key, data)
	}
	return a.Upstream.SignWithFlags(key, data, flags)
}

func (a *Agent) signStored(k Key, data []byte, flags agent.SignatureFlags) (*ssh.Signature, error) {
	a.signing.Lock()
	defer a.signing.Unlock()
	a.mu.Lock()
	passphrase := a.passphrases[k.ID]
	a.mu.Unlock()
	asked, wrong := 0, false
	ask := func() error {
		if a.Prompt == nil {
			return errors.New("no terminal to ask for the passphrase")
		}
		question := fmt.Sprintf("Passphrase of SSH key %q (stored in Procy): ", k.Name)
		if wrong {
			question = "Wrong passphrase, try again. " + question
		}
		p, err := a.Prompt(question)
		if err != nil {
			return err
		}
		passphrase, asked = p, asked+1
		return nil
	}
	if k.HasPassphrase && passphrase == "" {
		if err := ask(); err != nil {
			a.log("SSH key %q (stored in Procy) has a passphrase, which can't be asked: %v", k.Name, err)
			return nil, err
		}
	}
	for {
		a.log("Asking Procy to sign with SSH key %q (%s)", k.Name, k.Fingerprint)
		sig, err := a.SignWith(a.ctx(), k, data, uint32(flags), passphrase)
		if err == nil {
			if err := k.pub.Verify(data, sig); err != nil {
				a.log("The signature of SSH key %q from Procy is wrong: %v", k.Name, err)
				return nil, fmt.Errorf("the signature from Procy is wrong: %w", err)
			}
			if passphrase != "" {
				a.mu.Lock()
				if a.passphrases == nil {
					a.passphrases = map[int]string{}
				}
				a.passphrases[k.ID] = passphrase
				a.mu.Unlock()
			}
			a.log("Procy signed with SSH key %q", k.Name)
			return sig, nil
		}
		code := Code(err)
		if code == CodeWrongPassphrase || code == CodePassphraseNeeded {
			a.mu.Lock()
			delete(a.passphrases, k.ID)
			a.mu.Unlock()
			wrong = code == CodeWrongPassphrase && asked > 0
			if wrong {
				a.log("Wrong passphrase of SSH key %q", k.Name)
			}
			if asked < MaxPassphraseTries {
				perr := ask()
				if perr == nil {
					continue
				}
				a.log("The passphrase of SSH key %q can't be asked: %v", k.Name, perr)
			}
		}
		a.log("Procy didn't sign with SSH key %q: %v", k.Name, err)
		return nil, err
	}
}

func (a *Agent) Add(agent.AddedKey) error   { return ErrRefused }
func (a *Agent) Remove(ssh.PublicKey) error { return ErrRefused }
func (a *Agent) RemoveAll() error           { return ErrRefused }
func (a *Agent) Lock([]byte) error          { return ErrRefused }
func (a *Agent) Unlock([]byte) error        { return ErrRefused }

// Signers is for agent.ExtendedAgent; the private keys aren't here.
func (a *Agent) Signers() ([]ssh.Signer, error) { return nil, ErrRefused }

func (a *Agent) Extension(string, []byte) ([]byte, error) { return nil, agent.ErrExtensionUnsupported }

// Running is an agent that listens on a socket of its own.
type Running struct {
	Socket string
	dir    string
	ln     net.Listener
	wg     sync.WaitGroup
}

// Listen serves the agent on a socket in a new folder that only this user may open.
func Listen(a agent.Agent) (*Running, error) {
	dir, err := os.MkdirTemp("", "procy-ssh-")
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	r := &Running{Socket: filepath.Join(dir, "agent"), dir: dir}
	if r.ln, err = net.Listen("unix", r.Socket); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	if err := os.Chmod(r.Socket, 0o600); err != nil {
		r.Close()
		return nil, err
	}
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		for {
			c, err := r.ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				_ = agent.ServeAgent(a, c)
			}()
		}
	}()
	return r, nil
}

// Close stops listening, and removes the socket and its folder.
func (r *Running) Close() {
	_ = r.ln.Close()
	r.wg.Wait()
	_ = os.RemoveAll(r.dir)
}

// Dial is the agent at a socket: the person's own one.
func Dial(socket string) (agent.ExtendedAgent, net.Conn, error) {
	c, err := net.Dial("unix", socket)
	if err != nil {
		return nil, nil, err
	}
	return agent.NewClient(c), c, nil
}
