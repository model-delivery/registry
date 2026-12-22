// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/model-delivery/registry/internal/kit"
)

// The registries a person has signed in to with `modelctl login` are kept
// in one file. It is created readable by its owner only. Windows ignores
// that: there it is as private as the directory it is in, which is the
// user's own unless they named another. A token in it belongs to the
// address it was saved for and is never sent to another.

const (
	loginsDirMode = 0o700
	loginsDir     = "modelctl"
	loginsFile    = "logins.json"
)

// logins is that file's content.
type logins struct {
	// Active is the address of the registry commands use when nothing names
	// one; empty when there is none.
	Active string `json:"active"`
	// Registries is by address, as normalEndpoint writes it.
	Registries map[string]login `json:"registries"`
}

type login struct {
	Token string `json:"token"`
	// Name is the token's name on the registry when it was saved.
	Name string `json:"name"`
}

// loginsPath is where the file is: MODELCTL_CONFIG, or else modelctl's
// directory in the user's configuration directory. It is empty when the
// environment names none, as in a container; nothing is saved there then.
func (e *env) loginsPath() string {
	if p := e.getenv("MODELCTL_CONFIG"); p != "" {
		return p
	}
	if p := e.getenv("XDG_CONFIG_HOME"); p != "" {
		return filepath.Join(p, loginsDir, loginsFile)
	}
	if runtime.GOOS == "windows" {
		if p := e.getenv("AppData"); p != "" {
			return filepath.Join(p, loginsDir, loginsFile)
		}
		return ""
	}
	if p := e.getenv("HOME"); p != "" {
		return filepath.Join(p, ".config", loginsDir, loginsFile)
	}
	return ""
}

// loadLogins reads the saved sign-ins; a file that is not there holds none.
func (e *env) loadLogins() (logins, error) {
	l := logins{Registries: map[string]login{}}
	path := e.loginsPath()
	if path == "" {
		return l, nil
	}
	raw, err := os.ReadFile(path) //nolint:gosec // G304: the user's own configuration file.
	if errors.Is(err, fs.ErrNotExist) {
		return l, nil
	}
	if err != nil {
		return l, fmt.Errorf("cannot read the saved sign-ins: %w", err)
	}
	// The error does not quote the file: it holds tokens.
	if err := json.Unmarshal(raw, &l); err != nil {
		return l, fmt.Errorf("the saved sign-ins in %s cannot be read as JSON; remove the file and sign in again with modelctl login", path)
	}
	if l.Registries == nil {
		l.Registries = map[string]login{}
	}
	return l, nil
}

// saveLogins replaces the file as a whole, so it is never half-written.
func (e *env) saveLogins(l logins) error {
	path := e.loginsPath()
	if path == "" {
		return errors.New("there is no configuration directory to save the sign-in in; set MODELCTL_CONFIG to a file path")
	}
	raw, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, loginsDirMode); err != nil {
		return fmt.Errorf("cannot save the sign-in: %w", err)
	}
	tmp, err := os.CreateTemp(dir, loginsFile+".*") // readable by its owner only
	if err != nil {
		return fmt.Errorf("cannot save the sign-in: %w", err)
	}
	if _, err := kit.InstallFile(tmp, path, bytes.NewReader(append(raw, '\n'))); err != nil {
		return fmt.Errorf("cannot save the sign-in: %w", err)
	}
	return nil
}

// addresses lists the registries signed in to, in order.
func (l logins) addresses() []string {
	out := make([]string, 0, len(l.Registries))
	for a := range l.Registries {
		out = append(out, a)
	}
	slices.Sort(out)
	return out
}

// find is the saved address that name means: the address itself, or its
// host when only one saved registry has it.
func (l logins) find(name string) (string, error) {
	if a, err := normalEndpoint(name); err == nil {
		if _, ok := l.Registries[a]; ok {
			return a, nil
		}
	}
	var found []string
	for _, a := range l.addresses() {
		if u, err := url.Parse(a); err == nil && strings.EqualFold(u.Host, name) {
			found = append(found, a)
		}
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		return "", fmt.Errorf("not signed in to %s; run modelctl status to see the registries you are signed in to", kit.RedactPasswords(name))
	}
	return "", usagef("%s is more than one registry: name one of %s", name, strings.Join(found, ", "))
}

// normalEndpoint writes a registry's address the one way it is saved and
// looked up. An address without a scheme is https, or http on this machine.
func normalEndpoint(s string) (string, error) {
	if !strings.Contains(s, "://") {
		scheme := "https://"
		if u, err := url.Parse("http://" + s); err == nil && isLoopback(u) {
			scheme = "http://"
		}
		s = scheme + s
	}
	u, err := url.Parse(s)
	switch {
	case err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https"):
		return "", errors.New("not a registry address: use one like https://models.example.com")
	case u.User != nil:
		return "", errors.New("leave the user name and password out of the address")
	case u.RawQuery != "" || u.Fragment != "":
		return "", errors.New("leave everything from ? or # on out of the address")
	}
	u.Host = strings.ToLower(u.Host)
	if (u.Scheme == "https" && u.Port() == "443") || (u.Scheme == "http" && u.Port() == "80") {
		u.Host = strings.TrimSuffix(u.Host, ":"+u.Port())
	}
	return strings.TrimRight(u.String(), "/"), nil
}

func isLoopback(u *url.URL) bool {
	ip := net.ParseIP(u.Hostname())
	return strings.EqualFold(u.Hostname(), "localhost") || (ip != nil && ip.IsLoopback())
}

// source says what chose the registry a command uses.
type source string

const (
	fromSettings source = "settings" // a flag or an environment variable
	fromLogin    source = "login"    // the active saved sign-in
	fromDefault  source = "default"
)

// target is the registry a command uses and the token it presents.
type target struct {
	endpoint, token string
	source          source
}

// target decides which registry a command uses. A flag comes before the
// environment, and either before a saved sign-in.
//
// A token given without an address goes to the default address, as it did
// before there were sign-ins, and not to the active registry: a token is
// never sent to a registry it was not given for. An address given without
// a token uses the token saved for that address, if there is one.
func (e *env) target(endpointFlag, tokenFlag string) (target, error) {
	t := target{
		endpoint: e.option(endpointFlag, "", "MODELCTL_ENDPOINT"),
		token:    e.option(tokenFlag, "", "MODELCTL_TOKEN"),
		source:   fromSettings,
	}
	if t.token != "" {
		if t.endpoint == "" {
			t.endpoint = defaultEndpoint
		}
		return t, nil
	}
	saved, err := e.loadLogins()
	if err != nil {
		return target{}, err
	}
	if t.endpoint == "" {
		if l, ok := saved.Registries[saved.Active]; ok {
			return target{endpoint: saved.Active, token: l.Token, source: fromLogin}, nil
		}
		t.endpoint, t.source = defaultEndpoint, fromDefault
	}
	if a, err := normalEndpoint(t.endpoint); err == nil {
		t.token = saved.Registries[a].Token
	}
	return t, nil
}

// isHub reports whether HF_ENDPOINT's value leaves the Hugging Face tools
// with the hub itself: it is not set, or names it.
func isHub(endpoint string) bool {
	u, err := url.Parse(endpoint)
	return endpoint == "" || (err == nil && strings.EqualFold(u.Hostname(), "huggingface.co"))
}

// upstreamToken is the token `modelctl mirror` passes on for the upstream
// hub. HF_TOKEN stands in for one, except when it holds a registry's token,
// as it does after `modelctl env`: that one is not the hub's to see.
func (c *command) upstreamToken(flagValue string) string {
	if t := c.e.option(flagValue, "", "MODELCTL_UPSTREAM_TOKEN"); t != "" {
		return t
	}
	t := c.e.getenv("HF_TOKEN")
	if t == "" {
		return ""
	}
	own := strings.HasPrefix(t, "md_") || t == c.to.token ||
		// The Hugging Face tools are pointed elsewhere, so their token is for
		// there, unless it is plainly the hub's.
		(!isHub(c.e.getenv("HF_ENDPOINT")) && !strings.HasPrefix(t, "hf_"))
	if !own {
		saved, _ := c.e.loadLogins() // a file that cannot be read was reported by target
		for _, l := range saved.Registries {
			own = own || t == l.Token
		}
	}
	if own {
		fmt.Fprintln(c.e.stderr, "HF_TOKEN holds a registry token, so it is not passed on to the upstream; for a gated repository, set MODELCTL_UPSTREAM_TOKEN")
		return ""
	}
	return t
}
