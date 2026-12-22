// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/model-delivery/registry/internal/nettest"
	"github.com/model-delivery/registry/internal/regtest"
	"github.com/model-delivery/registry/internal/server"
)

// person is someone at a terminal: an environment, and a file of saved
// sign-ins that lasts from one command to the next.
type person struct {
	env map[string]string
}

func newPerson(t *testing.T) *person {
	t.Helper()
	return &person{env: map[string]string{"MODELCTL_CONFIG": filepath.Join(t.TempDir(), "conf", "logins.json")}}
}

func (p *person) with(k, v string) *person {
	out := &person{env: map[string]string{k: v}}
	for key, val := range p.env {
		if key != k {
			out.env[key] = val
		}
	}
	return out
}

func (p *person) run(t *testing.T, stdin string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = runWith(context.Background(), args, strings.NewReader(stdin), &out, &errOut, func(k string) string { return p.env[k] })
	return code, out.String(), errOut.String()
}

func (p *person) must(t *testing.T, stdin string, args ...string) (stdout, stderr string) {
	t.Helper()
	code, out, errOut := p.run(t, stdin, args...)
	if code != 0 {
		t.Fatalf("modelctl %v: exit code %d\n%s%s", args, code, out, errOut)
	}
	return out, errOut
}

func (p *person) saved(t *testing.T) logins {
	t.Helper()
	l, err := (&env{getenv: func(k string) string { return p.env[k] }}).loadLogins()
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestSigningInAndOut(t *testing.T) {
	t.Parallel()
	first := regtest.Start(t, server.Config{Version: "test"})
	second := regtest.Start(t, server.Config{Version: "test"})
	p := newPerson(t)

	if _, out := p.must(t, "", "status"); out != "" {
		t.Fatalf("status before any sign-in wrote %q to stderr", out)
	}
	out, _ := p.must(t, first.Admin+"\n", "login", first.URL+"/", "--with-token")
	if want := "Signed in to " + first.URL + " with token admin (admin)\n"; out != want {
		t.Fatalf("login printed %q, want %q", out, want)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(p.env["MODELCTL_CONFIG"])
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("the saved sign-ins: %v, %v; want mode 0600", info, err)
		}
	}
	// The sign-in is what an admin command now uses.
	p.must(t, "", "token", "list")

	// A second registry becomes the one in use; its read token cannot list
	// tokens, which shows that it is the one asked.
	p.must(t, second.Read, "login", second.URL, "--with-token")
	if code, _, _ := p.run(t, "", "token", "list"); code != 1 {
		t.Fatalf("the second registry's read token listed tokens: exit code %d", code)
	}
	out, _ = p.must(t, "", "status", "--json")
	var doc struct {
		Registries []statusRow       `json:"registries"`
		InUse      map[string]string `json:"in_use"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Registries) != 2 || doc.InUse["endpoint"] != second.URL || doc.InUse["source"] != "login" {
		t.Fatalf("status: %s", out)
	}
	for _, r := range doc.Registries {
		if !r.OK || r.Active != (r.Endpoint == second.URL) {
			t.Errorf("status of %+v", r)
		}
	}
	for _, secret := range []string{first.Admin, second.Read} {
		text, _ := p.must(t, "", "status")
		if strings.Contains(out+text, secret) {
			t.Fatal("status printed a token")
		}
	}

	// Back to the first, named by its host alone.
	p.must(t, "", "switch", strings.TrimPrefix(first.URL, "http://"))
	p.must(t, "", "token", "list")

	// Signing out of the one in use leaves none in use, not the other.
	if code, _, _ := p.run(t, "", "logout"); code != 2 {
		t.Fatalf("logout without an address, with two sign-ins: exit code %d, want 2", code)
	}
	p.must(t, "", "logout", first.URL)
	if l := p.saved(t); l.Active != "" || !slices.Equal(l.addresses(), []string{second.URL}) {
		t.Fatalf("after signing out: active %q, %v", l.Active, l.addresses())
	}
	p.must(t, "", "logout")
	if code, _, errOut := p.run(t, "", "logout"); code != 1 || !strings.Contains(errOut, "not signed in") {
		t.Fatalf("logout with no sign-in: %d %q", code, errOut)
	}
}

func TestLoginSavesNothingItCouldNotCheck(t *testing.T) {
	t.Parallel()
	reg := regtest.Start(t, server.Config{Version: "test"})
	var mu sync.Mutex
	var auths []string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		auths = append(auths, r.Header.Get("Authorization"))
		_, _ = io.WriteString(w, "<html>some other site</html>")
	}))
	t.Cleanup(other.Close)
	tests := []struct {
		name, stdin string
		args        []string
		code        int
		want        string
	}{
		{"a token the registry does not know", "md_wrong", []string{reg.URL, "--with-token"}, 1, "does not accept this token"},
		{"no token", "\n", []string{reg.URL, "--with-token"}, 1, "no token was given"},
		{"not a token", "two words", []string{reg.URL, "--with-token"}, 1, "not an access token"},
		{"far too long", strings.Repeat("a", maxTokenInput+10), []string{reg.URL, "--with-token"}, 1, "not an access token"},
		{"no terminal to ask on", "", []string{reg.URL}, 2, "--with-token"},
		{"another web site", "md_secret", []string{other.URL, "--with-token"}, 1, "does not answer as a Model Delivery registry"},
		{"nobody there", "md_secret", []string{nettest.GoneURL(t), "--with-token"}, 1, "cannot reach the registry"},
		{"not an address", "md_secret", []string{"ftp://x", "--with-token"}, 2, "not a registry address"},
		{"no address", "", nil, 2, "expected 1 argument"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newPerson(t)
			code, out, errOut := p.run(t, tc.stdin, append([]string{"login"}, tc.args...)...)
			if code != tc.code || !strings.Contains(errOut, tc.want) {
				t.Fatalf("exit code %d, want %d, saying %q:\n%s%s", code, tc.code, tc.want, out, errOut)
			}
			if _, err := os.Stat(p.env["MODELCTL_CONFIG"]); !os.IsNotExist(err) {
				t.Fatalf("a file of sign-ins was written (%v)", err)
			}
		})
	}
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		if len(auths) == 0 || slices.ContainsFunc(auths, func(a string) bool { return a != "" }) {
			t.Errorf("the other web site was sent %q; want it asked, and never with the token", auths)
		}
	})
}

// Which registry a command uses and which token it sends there.
func TestTargetNeverSendsATokenElsewhere(t *testing.T) {
	t.Parallel()
	const active, other = "https://active.example", "https://other.example"
	saved := logins{Active: active, Registries: map[string]login{active: {Token: "active-token"}, other: {Token: "other-token"}}}
	none := saved
	none.Active = ""
	tests := []struct {
		name            string
		saved           logins
		env             map[string]string
		endpoint, token string
		want            target
	}{
		{"no sign-in", logins{}, nil, "", "", target{defaultEndpoint, "", fromDefault}},
		{"the active sign-in", saved, nil, "", "", target{active, "active-token", fromLogin}},
		{"none active", none, nil, "", "", target{defaultEndpoint, "", fromDefault}},
		{"an address by flag has its own token", saved, nil, "https://OTHER.example/", "", target{"https://OTHER.example/", "other-token", fromSettings}},
		{"an address by variable", saved, map[string]string{"MODELCTL_ENDPOINT": other}, "", "", target{other, "other-token", fromSettings}},
		{"an address never signed in to gets no token", saved, nil, "https://new.example", "", target{"https://new.example", "", fromSettings}},
		{"the same host over http is another address", saved, nil, "http://active.example", "", target{"http://active.example", "", fromSettings}},
		{"a token alone does not go to the active registry", saved, map[string]string{"MODELCTL_TOKEN": "env-token"}, "", "", target{defaultEndpoint, "env-token", fromSettings}},
		{"both given", saved, map[string]string{"MODELCTL_ENDPOINT": other, "MODELCTL_TOKEN": "env-token"}, "", "", target{other, "env-token", fromSettings}},
		{"flags before the environment", saved, map[string]string{"MODELCTL_ENDPOINT": other, "MODELCTL_TOKEN": "env-token"}, active, "flag-token", target{active, "flag-token", fromSettings}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newPerson(t)
			for k, v := range tc.env {
				p.env[k] = v
			}
			e := &env{getenv: func(k string) string { return p.env[k] }}
			if err := e.saveLogins(tc.saved); err != nil {
				t.Fatal(err)
			}
			if got, err := e.target(tc.endpoint, tc.token); err != nil || got != tc.want {
				t.Fatalf("target = %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}

func TestNormalEndpoint(t *testing.T) {
	t.Parallel()
	tests := []struct{ in, want string }{
		{"models.example.com", "https://models.example.com"},
		{"https://Models.Example.com/", "https://models.example.com"},
		{"https://models.example.com:443", "https://models.example.com"},
		{"http://models.example.com:80/hub/", "http://models.example.com/hub"},
		{"localhost:8080", "http://localhost:8080"},
		{"127.0.0.1:8080", "http://127.0.0.1:8080"},
		{"[::1]:8080", "http://[::1]:8080"},
		{"192.168.1.5:8080", "https://192.168.1.5:8080"},
		{"", ""}, {"https://", ""}, {"ftp://x", ""}, {"https://me:pw@x", ""}, {"https://x/?a=b", ""}, {"https://x/#a", ""},
	}
	for _, tc := range tests {
		got, err := normalEndpoint(tc.in)
		if got != tc.want || (err != nil) != (tc.want == "") {
			t.Errorf("normalEndpoint(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
}

func TestWhereSignInsAreSaved(t *testing.T) {
	t.Parallel()
	home := map[string]string{"HOME": "/home/me", "AppData": "/home/me"}
	inHome := filepath.Join("/home/me", ".config", "modelctl", "logins.json")
	if runtime.GOOS == "windows" {
		inHome = filepath.Join("/home/me", "modelctl", "logins.json")
	}
	tests := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"nowhere", nil, ""},
		{"the user's directory", home, inHome},
		{"XDG_CONFIG_HOME", map[string]string{"HOME": "/home/me", "XDG_CONFIG_HOME": "/xdg"}, filepath.Join("/xdg", "modelctl", "logins.json")},
		{"MODELCTL_CONFIG", map[string]string{"HOME": "/home/me", "MODELCTL_CONFIG": "/a/b.json"}, "/a/b.json"},
	}
	for _, tc := range tests {
		if got := (&env{getenv: func(k string) string { return tc.env[k] }}).loginsPath(); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	if err := (&env{getenv: func(string) string { return "" }}).saveLogins(logins{}); err == nil || !strings.Contains(err.Error(), "MODELCTL_CONFIG") {
		t.Errorf("saving nowhere: %v", err)
	}
}

func TestADamagedFileOfSignInsIsReportedWithoutItsContent(t *testing.T) {
	t.Parallel()
	p := newPerson(t)
	file := filepath.Join(t.TempDir(), "logins.json")
	if err := os.WriteFile(file, []byte(`{"token":"md_secret`), 0o600); err != nil {
		t.Fatal(err)
	}
	p.env["MODELCTL_CONFIG"] = file
	code, out, errOut := p.run(t, "", "list")
	if code != 1 || !strings.Contains(errOut, file) || strings.Contains(out+errOut, "md_secret") {
		t.Fatalf("exit code %d\n%s%s", code, out, errOut)
	}
}

func TestEnvForTheHuggingFaceTools(t *testing.T) {
	t.Parallel()
	const addr = "https://models.example.com"
	tests := []struct {
		name  string
		token string
		args  []string
		env   map[string]string
		want  string
		code  int
	}{
		{"sh", "md_ab", []string{"--shell", "sh"}, nil,
			"export HF_ENDPOINT='https://models.example.com'\nexport HF_TOKEN='md_ab'\nexport HF_HUB_DISABLE_XET='1'\nunset HF_HUB_DISABLE_IMPLICIT_TOKEN\n", 0},
		{"fish", "md_ab", []string{"--shell", "fish"}, nil,
			"set -gx HF_ENDPOINT 'https://models.example.com'\nset -gx HF_TOKEN 'md_ab'\nset -gx HF_HUB_DISABLE_XET '1'\nset -e HF_HUB_DISABLE_IMPLICIT_TOKEN\n", 0},
		{"powershell", "md_ab", []string{"--shell", "powershell"}, nil,
			"$env:HF_ENDPOINT = 'https://models.example.com'\n$env:HF_TOKEN = 'md_ab'\n$env:HF_HUB_DISABLE_XET = '1'\nRemove-Item Env:HF_HUB_DISABLE_IMPLICIT_TOKEN -ErrorAction SilentlyContinue\n", 0},
		{"no token: one left over is removed", "", []string{"--shell", "sh"}, nil,
			"export HF_ENDPOINT='https://models.example.com'\nunset HF_TOKEN\nexport HF_HUB_DISABLE_XET='1'\nexport HF_HUB_DISABLE_IMPLICIT_TOKEN='1'\n", 0},
		{"the shell is found", "", nil, map[string]string{"SHELL": "/usr/bin/fish"},
			"set -gx HF_ENDPOINT 'https://models.example.com'\nset -e HF_TOKEN\nset -gx HF_HUB_DISABLE_XET '1'\nset -gx HF_HUB_DISABLE_IMPLICIT_TOKEN '1'\n", 0},
		{"a quote, which another shell would end the word at", "", []string{"--shell", "sh"}, map[string]string{"MODELCTL_ENDPOINT": "https://x/';hostname;'"}, "", 1},
		{"a backslash", `md_a\`, []string{"--shell", "fish"}, nil, "", 1},
		{"a token no shell line can hold", "md_a\nrm", []string{"--shell", "sh"}, nil, "", 1},
		{"an unknown shell", "md_a", []string{"--shell", "csh"}, nil, "", 2},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newPerson(t).with("MODELCTL_ENDPOINT", addr+"/").with("MODELCTL_TOKEN", tc.token)
			for k, v := range tc.env {
				p = p.with(k, v)
			}
			code, out, errOut := p.run(t, "", append([]string{"env"}, tc.args...)...)
			if code != tc.code || out != tc.want {
				t.Fatalf("exit code %d, printed\n%swant %d and\n%s%s", code, out, tc.code, tc.want, errOut)
			}
		})
	}
}

// After `modelctl env`, HF_TOKEN holds the registry's token. mirror must
// not pass it on as the upstream hub's.
func TestARegistryTokenInHFTokenIsNotSentUpstream(t *testing.T) {
	t.Parallel()
	const saved = "a-token-the-operator-chose"
	tests := []struct{ name, hfToken, hfEndpoint, want string }{
		{"a hub token", "hf_real", "", "hf_real"},
		{"a hub token of another form", "api_org_old", "https://huggingface.co", "api_org_old"},
		{"a hub token, with the tools pointed at a registry", "hf_real", "https://models.example.com", "hf_real"},
		{"another token, with the tools pointed at a registry", "chosen-and-signed-out", "https://models.example.com", ""},
		{"a generated registry token", "md_0123", "", ""},
		{"a chosen one that is saved", saved, "", ""},
		{"the one in use", "in-use", "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newPerson(t)
			var errOut bytes.Buffer
			e := &env{stderr: &errOut, getenv: func(k string) string {
				switch k {
				case "HF_TOKEN":
					return tc.hfToken
				case "HF_ENDPOINT":
					return tc.hfEndpoint
				}
				return p.env[k]
			}}
			if err := e.saveLogins(logins{Registries: map[string]login{"https://x.example": {Token: saved}}}); err != nil {
				t.Fatal(err)
			}
			c := &command{e: e, to: target{token: "in-use"}}
			if got := c.upstreamToken(""); got != tc.want {
				t.Fatalf("passed on %q, want %q", got, tc.want)
			}
			if said := errOut.Len() > 0; said != (tc.want == "") {
				t.Fatalf("said %q", errOut.String())
			}
		})
	}
}

// A command that removes something says where, when only a saved sign-in
// decides it.
func TestRemovingNamesTheRegistry(t *testing.T) {
	t.Parallel()
	reg := regtest.Start(t, server.Config{Version: "test"})
	p := newPerson(t)
	p.must(t, reg.Admin, "login", reg.URL, "--with-token")
	if code, _, errOut := p.run(t, "", "delete", "acme/x"); code != 2 || !strings.Contains(errOut, "from "+reg.URL) {
		t.Fatalf("an unconfirmed delete: %d %q", code, errOut)
	}
	where := "On " + reg.URL + ":\n"
	if _, errOut := p.must(t, "", "gc"); errOut != where {
		t.Fatalf("gc wrote %q to stderr, want %q", errOut, where)
	}
	// Named by the caller, it is not repeated.
	if _, errOut := p.with("MODELCTL_ENDPOINT", reg.URL).must(t, "", "gc"); errOut != "" {
		t.Fatalf("gc wrote %q to stderr", errOut)
	}
}

func TestLoginSaysWhenTheEnvironmentComesFirst(t *testing.T) {
	t.Parallel()
	reg := regtest.Start(t, server.Config{Version: "test"})
	p := newPerson(t).with("MODELCTL_TOKEN", "md_other")
	_, errOut := p.must(t, reg.Read, "login", reg.URL, "--with-token")
	if !strings.Contains(errOut, "MODELCTL_TOKEN is set") || !strings.Contains(errOut, defaultEndpoint) || strings.Contains(errOut, "md_other") {
		t.Fatalf("login wrote %q", errOut)
	}
}

// Every string of an answer is escaped when it is printed, not only the
// fields somebody thought of.
func TestSayfEscapesEveryString(t *testing.T) {
	t.Parallel()
	type kind string
	var b bytes.Buffer
	sayf(&b, "%s\t%s %d %v\n", "a\x1b[2J", kind("\x07"), 3, nil)
	if got, want := b.String(), "a\\x1b[2J\t\\x07 3 <nil>\n"; got != want {
		t.Fatalf("printed %q, want %q", got, want)
	}
}

func TestListEscapesRepositoryNames(t *testing.T) {
	t.Parallel()
	reg := newScripted(t, map[string]answer{"GET /api/v1/repos": {body: `{"repos":[{"name":"acme/\u001b[2Jx","source":"\u001b]0;t"}]}`}})
	if code, out, errOut := reg.run(t, nil, "list"); code != 0 || strings.Contains(out, "\x1b") {
		t.Fatalf("exit code %d, printed %q %s", code, out, errOut)
	}
}
