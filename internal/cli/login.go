// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"runtime"
	"strings"
	"sync"
	"time"

	"golang.org/x/term"

	"github.com/model-delivery/registry/internal/client"
	"github.com/model-delivery/registry/internal/kit"
)

// These commands save which registries a person uses, and say which one is
// in use (logins.go).

const (
	// maxTokenInput is the most that is read for a token.
	maxTokenInput = 4096
	// checkTimeout is how long login and status wait for a registry.
	checkTimeout = 10 * time.Second
)

func cmdLogin(e *env, args []string) error {
	c := newCommand(e, "login", "login <registry address> [--with-token]")
	withToken := c.Bool("with-token", false, "read the token from standard input instead of asking for it")
	c.notes = "The token is checked and then saved as plain text in your configuration directory.\n" +
		"An address without http:// or https:// is taken as https.\n"
	pos, err := c.parse(args, 1, 1)
	if err != nil {
		return err
	}
	addr, err := normalEndpoint(pos[0])
	if err != nil {
		return usageError{err.Error()}
	}
	saved, err := e.loadLogins()
	if err != nil {
		return err
	}
	// Before a token is asked for or sent: is this a registry at all?
	if err := isRegistry(e.ctx, addr); err != nil {
		return err
	}
	if u, err := url.Parse(addr); err == nil && u.Scheme == "http" && !isLoopback(u) {
		sayf(e.stderr, "Warning: %s is not HTTPS, so your token is sent to it unencrypted\n", addr)
	}
	token, err := e.readToken(addr, *withToken)
	if err != nil {
		return err
	}
	who, err := whoami(e.ctx, addr, token)
	if err != nil {
		if api := (*client.APIError)(nil); errors.As(err, &api) && api.Status == http.StatusUnauthorized {
			return fmt.Errorf("%s does not accept this token; nothing was saved", addr)
		}
		return err
	}
	saved.Registries[addr] = login{Token: token, Name: who.Name}
	saved.Active = addr
	if err := e.saveLogins(saved); err != nil {
		return err
	}
	sayf(e.stdout, "Signed in to %s with token %s (%s)\n", addr, printable(who.Name), printable(who.Role))
	e.noteOverride()
	return nil
}

func isRegistry(ctx context.Context, addr string) error {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	h, err := client.New(addr, "").Health(ctx)
	if err != nil && !errors.As(err, new(*client.APIError)) && !errors.Is(err, client.ErrNotRegistry) {
		return err // it could not be reached
	}
	if err != nil || h.Status != "ok" || h.Version == "" {
		return fmt.Errorf("%s does not answer as a Model Delivery registry; check the address", addr)
	}
	return nil
}

func whoami(ctx context.Context, addr, token string) (client.Identity, error) {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	return client.New(addr, token).Whoami(ctx)
}

// noteOverride says when the environment keeps commands from using the
// saved sign-in.
func (e *env) noteOverride() {
	var set []string
	for _, k := range []string{"MODELCTL_ENDPOINT", "MODELCTL_TOKEN"} {
		if e.getenv(k) != "" {
			set = append(set, k)
		}
	}
	if len(set) == 0 {
		return
	}
	if t, err := e.target("", ""); err == nil {
		sayf(e.stderr, "Note: %s is set and comes before a saved sign-in, so commands use %s\n",
			strings.Join(set, " and "), printable(kit.RedactPasswords(t.endpoint)))
	}
}

// readToken reads a token from standard input, or asks for it on the
// terminal without showing what is typed.
func (e *env) readToken(addr string, piped bool) (string, error) {
	var raw []byte
	var err error
	if piped {
		raw, err = io.ReadAll(io.LimitReader(e.stdin, maxTokenInput+1))
	} else {
		f, ok := e.stdin.(*os.File)
		if !ok || !term.IsTerminal(int(f.Fd())) {
			return "", usagef("there is no terminal to ask for the token on; pipe it in: modelctl login %s --with-token < token.txt", addr)
		}
		sayf(e.stderr, "Access token for %s: ", addr)
		raw, err = readHidden(e.ctx, int(f.Fd()))
		fmt.Fprintln(e.stderr)
	}
	if err != nil {
		return "", fmt.Errorf("cannot read the token: %w", err)
	}
	token := strings.TrimSpace(string(raw))
	switch {
	case token == "":
		return "", errors.New("no token was given")
	case len(raw) > maxTokenInput || !plainWord(token):
		return "", errors.New("that is not an access token: it is one word of letters, digits and punctuation")
	}
	return token, nil
}

// readHidden is term.ReadPassword that ends when ctx does. An interrupt
// only ends ctx, and the read would otherwise go on, with echo off.
func readHidden(ctx context.Context, fd int) ([]byte, error) {
	before, err := term.GetState(fd)
	if err != nil {
		return nil, err
	}
	type result struct {
		raw []byte
		err error
	}
	done := make(chan result, 1)
	go func() {
		raw, err := term.ReadPassword(fd)
		done <- result{raw, err}
	}()
	select {
	case r := <-done:
		return r.raw, r.err
	case <-ctx.Done():
		_ = term.Restore(fd, before)
		return nil, ctx.Err()
	}
}

// plainWord reports whether s is printable ASCII without spaces, which is
// all a header or a shell line can carry as it is.
func plainWord(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return r <= ' ' || r > '~' })
}

// statusRow is one registry in the answer of `modelctl status`.
type statusRow struct {
	Endpoint string `json:"endpoint"`
	Active   bool   `json:"active"`
	Token    string `json:"token_name"`
	Role     string `json:"role"`
	OK       bool   `json:"ok"`
	Detail   string `json:"detail"`
}

func cmdStatus(e *env, args []string) error {
	c := newCommand(e, "status", "status [--json]")
	c.BoolVar(&c.jsonOut, "json", false, "print machine-readable JSON")
	if _, err := c.parse(args, 0, 0); err != nil {
		return err
	}
	saved, err := e.loadLogins()
	if err != nil {
		return err
	}
	inUse, err := e.target("", "")
	if err != nil {
		return err
	}
	rows := make([]statusRow, len(saved.Registries))
	var wg sync.WaitGroup
	for i, addr := range saved.addresses() {
		l := saved.Registries[addr]
		wg.Go(func() {
			rows[i] = statusRow{Endpoint: addr, Active: addr == saved.Active, Token: l.Name, OK: true, Detail: "ok"}
			who, err := whoami(e.ctx, addr, l.Token)
			if err != nil {
				rows[i].OK, rows[i].Detail = false, whyNot(err)
				return
			}
			rows[i].Token, rows[i].Role = who.Name, who.Role
		})
	}
	wg.Wait()
	shownInUse := kit.RedactPasswords(inUse.endpoint)
	if c.jsonOut {
		return c.printJSON(map[string]any{
			"registries": rows,
			"in_use":     map[string]string{"endpoint": shownInUse, "source": string(inUse.source)},
		})
	}
	if len(rows) == 0 {
		sayf(e.stdout, "Not signed in to any registry; commands use %s. Sign in with: modelctl login <address>\n", printable(shownInUse))
		return nil
	}
	tw := c.table()
	fmt.Fprintln(tw, "\tREGISTRY\tTOKEN\tROLE\tSTATUS")
	for _, r := range rows {
		mark, role := "", r.Role
		if r.Active {
			mark = "*"
		}
		if role == "" {
			role = "-"
		}
		sayf(tw, "%s\t%s\t%s\t%s\t%s\n", mark, printable(r.Endpoint), printable(r.Token), printable(role), printable(r.Detail))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if saved.Active == "" && inUse.source == fromDefault {
		sayf(e.stderr, "None is active, so commands use %s. Choose one with: modelctl switch <address>\n", inUse.endpoint)
	}
	e.noteOverride()
	return nil
}

// whyNot is a failed check in a few words.
func whyNot(err error) string {
	api := (*client.APIError)(nil)
	switch {
	case errors.As(err, &api) && api.Status == http.StatusUnauthorized:
		return "token not accepted; sign in again"
	case errors.As(err, &api):
		return fmt.Sprintf("answered HTTP %d", api.Status)
	case errors.Is(err, client.ErrTokenWithheld):
		return "redirects to another address"
	case errors.Is(err, client.ErrNotRegistry):
		return "does not answer as a registry"
	}
	return "cannot be reached"
}

func cmdSwitch(e *env, args []string) error {
	c := newCommand(e, "switch", "switch <registry address>")
	pos, err := c.parse(args, 1, 1)
	if err != nil {
		return err
	}
	saved, err := e.loadLogins()
	if err != nil {
		return err
	}
	addr, err := saved.find(pos[0])
	if err != nil {
		return err
	}
	saved.Active = addr
	if err := e.saveLogins(saved); err != nil {
		return err
	}
	sayf(e.stdout, "Commands now use %s\n", addr)
	e.noteOverride()
	return nil
}

func cmdLogout(e *env, args []string) error {
	c := newCommand(e, "logout", "logout [registry address]")
	c.notes = "The address can be left out when you are signed in to one registry.\n"
	pos, err := c.parse(args, 0, 1)
	if err != nil {
		return err
	}
	saved, err := e.loadLogins()
	if err != nil {
		return err
	}
	var addr string
	switch all := saved.addresses(); {
	case len(pos) == 1:
		if addr, err = saved.find(pos[0]); err != nil {
			return err
		}
	case len(all) == 1:
		addr = all[0]
	case len(all) == 0:
		return errors.New("not signed in to any registry")
	default:
		return usagef("name the registry to sign out of: %s", strings.Join(all, ", "))
	}
	name := saved.Registries[addr].Name
	delete(saved.Registries, addr)
	wasActive := saved.Active == addr
	if wasActive {
		// No other takes its place: which registry a command acts on is
		// never changed to another one without being asked.
		saved.Active = ""
	}
	if err := e.saveLogins(saved); err != nil {
		return err
	}
	sayf(e.stdout, "Signed out of %s\n", addr)
	sayf(e.stderr, "The token %s still works; an administrator can end it with modelctl token revoke\n", printable(name))
	if wasActive && len(saved.Registries) > 0 {
		sayf(e.stderr, "No registry is active now, so commands use %s. Choose one with: modelctl switch <address>\n", defaultEndpoint)
	}
	return nil
}

// ---- env ----

// cmdEnv prints what points the Hugging Face tools at the registry in use,
// for the shell to run.
func cmdEnv(e *env, args []string) error {
	c := newClientCommand(e, "env", "env [--shell sh|fish|powershell]")
	shell := c.String("shell", "", "the shell to write for: sh (also bash and zsh), fish or powershell; found from the environment when left out")
	c.notes = "The output holds your access token. Run it, rather than reading it:\n" +
		"  sh, bash, zsh   eval \"$(modelctl env)\"\n" +
		"  fish            modelctl env --shell fish | source\n" +
		"  PowerShell      modelctl env --shell powershell | Out-String | Invoke-Expression\n"
	if _, err := c.parse(args, 0, 0); err != nil {
		return err
	}
	vars := []struct{ name, value string }{
		{"HF_ENDPOINT", strings.TrimRight(c.to.endpoint, "/")},
		{"HF_TOKEN", c.to.token},
		// The registry does not speak Xet, which uploads of large files need
		// to be told.
		{"HF_HUB_DISABLE_XET", "1"},
		// Without a token of the registry's, the tools would send it the one
		// `hf auth login` saved, which is the hub's. With one, this must not
		// be set: it would keep them from sending HF_TOKEN.
		{"HF_HUB_DISABLE_IMPLICIT_TOKEN", map[bool]string{true: "1"}[c.to.token == ""]},
	}
	doc := map[string]string{}
	for _, v := range vars {
		// Quotes and backslashes are what ends a quoted word in one shell and
		// not in another. Refused, the output is safe to run even in a shell
		// it was not written for.
		if !plainWord(v.value) || strings.ContainsAny(v.value, `'\`) {
			return fmt.Errorf("the value for %s has a character that cannot be written for a shell: a space, a quote, a backslash or one outside ASCII", v.name)
		}
		doc[v.name] = v.value
	}
	if c.jsonOut {
		return c.printJSON(doc)
	}
	if *shell == "" {
		*shell = e.shell()
	}
	var set, unset string
	switch *shell {
	case "sh":
		set, unset = "export %s='%s'\n", "unset %s\n"
	case "fish":
		set, unset = "set -gx %s '%s'\n", "set -e %s\n"
	case "powershell":
		set, unset = "$env:%s = '%s'\n", "Remove-Item Env:%s -ErrorAction SilentlyContinue\n"
	default:
		return usagef("--shell is sh, fish or powershell, not %q", *shell)
	}
	for _, v := range vars {
		if v.value == "" {
			fmt.Fprintf(e.stdout, unset, v.name)
			continue
		}
		fmt.Fprintf(e.stdout, set, v.name, v.value)
	}
	return nil
}

// shell is the shell modelctl was most likely started from.
func (e *env) shell() string {
	switch s := e.getenv("SHELL"); {
	case path.Base(s) == "fish":
		return "fish"
	case s == "" && runtime.GOOS == "windows":
		return "powershell"
	}
	return "sh"
}
