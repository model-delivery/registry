// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

// Package cli implements the modelctl command line: the server
// (modelctl serve) and the client commands that talk to it.
//
// A client command reads its flags, makes one call on internal/client and
// prints the answer. It builds no request and decodes no response itself.
package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"reflect"
	"runtime/debug"
	"slices"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/model-delivery/registry/internal/client"
	"github.com/model-delivery/registry/internal/kit"
	"github.com/model-delivery/registry/internal/registry"
)

// Version is set at build time with -ldflags. A binary built without
// them, as "go install module@version" builds it, reports the version of
// the module it was built from instead (see init).
var Version = "dev"

func init() {
	if info, ok := debug.ReadBuildInfo(); ok {
		Version = versionOr(Version, info.Main.Version)
	}
}

// versionOr is the version to report: the one set at build time, or else
// the module version the Go toolchain recorded, when it recorded one.
func versionOr(set, module string) string {
	if set != "dev" || module == "" || module == "(devel)" {
		return set
	}
	return module
}

const usage = `modelctl - self-hosted model registry, compatible with Hugging Face clients

Server:
  modelctl serve                      run the registry

Client:
  modelctl mirror <repo>              copy a repository from the upstream hub into the registry
                                      (--all-refs: every branch and tag; --follow: keep it up to date)
  modelctl follow list|stop           show or stop what the registry keeps up to date
  modelctl sync <repo>|--all          check followed repositories against the upstream now
  modelctl upstreams                  show the upstreams, in the order they are tried, and how each is doing
  modelctl push <dir> <repo>          upload a directory as a new revision
  modelctl pull <repo>                download a revision and verify it
  modelctl list                       list repositories
  modelctl inspect <repo>             show revisions, refs and files
  modelctl delete <repo>              delete a repository and free its storage
  modelctl token create|list|revoke   manage access tokens
  modelctl gc                         remove stored files nothing references
  modelctl verify                     re-read every stored file and check it against its digest
  modelctl backup now|list|download   back up the registry's metadata

Sign in:
  modelctl login <address>            save a registry and your access token for it
  modelctl status                     show the registries you are signed in to, and the one in use
  modelctl switch <address>           use another of them
  modelctl logout [address]           forget one
  modelctl env                        print what points the hf tools at the registry in use

Recovery (registry stopped):
  modelctl restore <file>|--latest    put a metadata backup back in place
  modelctl version

Client commands use the registry you signed in to, or MODELCTL_ENDPOINT and
MODELCTL_TOKEN when they are set (default http://localhost:8080). Add --json to any of them for machine-readable output.
mirror, push, pull, list, inspect, delete, follow stop and sync work on
models; add --repo-type dataset to work on datasets instead, as with hf.
Run "modelctl <command> --help" for a command's flags.
`

// Defaults and formats of the client commands.
const (
	// defaultEndpoint is the registry a client command talks to when neither
	// --endpoint nor MODELCTL_ENDPOINT names one.
	defaultEndpoint = "http://localhost:8080"
	// defaultBranch is the branch a push moves and a pull or mirror reads
	// when none is named.
	defaultBranch = "main"
	// timeLayout is how a time is shown in a table, in the local zone.
	timeLayout = "2006-01-02 15:04"
	// The columns of a table: at least tableMinWidth wide, tabs every
	// tableTabWidth, tablePadding spaces between them.
	tableMinWidth = 0
	tableTabWidth = 4
	tablePadding  = 2
)

// env is what a command needs from its surroundings.
type env struct {
	ctx    context.Context
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer
	getenv func(string) string
}

// Run executes modelctl with args (without the program name) and returns
// the process exit code.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	return runWith(ctx, args, os.Stdin, stdout, stderr, getenv)
}

// runWith is Run with a standard input of the caller's, which login reads.
func runWith(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, getenv func(string) string) int {
	e := &env{ctx: ctx, stdin: stdin, stdout: stdout, stderr: stderr, getenv: getenv}
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	commands := map[string]func(*env, []string) error{
		"serve": cmdServe, "mirror": cmdMirror, "push": cmdPush, "pull": cmdPull, "list": cmdList,
		"inspect": cmdInspect, "delete": cmdDelete, "token": cmdToken, "gc": cmdGC,
		"backup": cmdBackup, "restore": cmdRestore, "verify": cmdVerify,
		"follow": cmdFollow, "sync": cmdSync, "upstreams": cmdUpstreams,
		"login": cmdLogin, "logout": cmdLogout, "status": cmdStatus, "switch": cmdSwitch, "env": cmdEnv,
	}
	switch args[0] {
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return 0
	case "version", "--version":
		fmt.Fprintln(stdout, Version)
		return 0
	}
	cmd, ok := commands[args[0]]
	if !ok {
		fmt.Fprintf(stderr, "modelctl: unknown command %q\n\n%s", args[0], usage)
		return 2
	}
	err := cmd(e, args[1:])
	switch {
	case err == nil:
		return 0
	case errors.Is(err, flag.ErrHelp):
		return 0
	case errors.As(err, new(usageError)):
		sayf(stderr, "modelctl %s: %s\n", args[0], printable(err.Error()))
		return 2
	default:
		sayf(stderr, "modelctl %s: %s\n", args[0], printable(err.Error()))
		return 1
	}
}

type usageError struct{ msg string }

func (u usageError) Error() string { return u.msg }

func usagef(format string, a ...any) error { return usageError{fmt.Sprintf(format, a...)} }

// command is a flag set plus the options every client command shares.
type command struct {
	*flag.FlagSet
	e        *env
	endpoint string
	token    string
	jsonOut  bool
	// remote is set for a command that talks to a registry; parse then
	// decides which one, to.
	remote bool
	to     target
	// notes is printed after the flags by --help.
	notes string
	// envErr is the first environment variable found with a value that
	// cannot be read. It is reported by parse, after the flags, so that
	// --help still works.
	envErr error
}

func (e *env) envOr(key, fallback string) string {
	if v := e.getenv(key); v != "" {
		return v
	}
	return fallback
}

// option resolves a client option the way every one of them is resolved:
// what the flag was given, else the first of the environment variables
// keys that is set, else fallback. The environment is read after the flags
// are parsed and not as the flag's default, because a default is printed by
// --help, and two of these options are tokens.
func (e *env) option(flagValue, fallback string, keys ...string) string {
	if flagValue != "" {
		return flagValue
	}
	for _, key := range keys {
		if v := e.getenv(key); v != "" {
			return v
		}
	}
	return fallback
}

func newCommand(e *env, name, synopsis string) *command {
	c := &command{FlagSet: flag.NewFlagSet(name, flag.ContinueOnError), e: e}
	c.SetOutput(e.stderr)
	c.Usage = func() {
		fmt.Fprintf(e.stderr, "usage: modelctl %s\n\nflags:\n", synopsis)
		c.PrintDefaults()
		if c.notes != "" {
			fmt.Fprintf(e.stderr, "\n%s", c.notes)
		}
	}
	return c
}

func newClientCommand(e *env, name, synopsis string) *command {
	c := newCommand(e, name, synopsis)
	c.remote = true
	c.StringVar(&c.endpoint, "endpoint", "", "registry URL (env MODELCTL_ENDPOINT; default the one signed in to with modelctl login, or "+defaultEndpoint+")")
	c.StringVar(&c.token, "token", "", "access token; prefer the environment variable MODELCTL_TOKEN, which does not show in the process list")
	c.BoolVar(&c.jsonOut, "json", false, "print machine-readable JSON")
	return c
}

// parse accepts flags before, between and after positional arguments, and
// checks how many positionals were given.
func (c *command) parse(args []string, minArgs, maxArgs int) ([]string, error) {
	var pos []string
	for {
		if err := c.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil, err
			}
			return nil, usageError{err.Error()}
		}
		if c.NArg() == 0 {
			break
		}
		pos = append(pos, c.Arg(0))
		args = c.Args()[1:]
	}
	if c.envErr != nil {
		return nil, c.envErr
	}
	if len(pos) < minArgs || len(pos) > maxArgs {
		c.Usage()
		return nil, usagef("expected %s, got %d", argCount(minArgs, maxArgs), len(pos))
	}
	if c.remote {
		var err error
		if c.to, err = c.e.target(c.endpoint, c.token); err != nil {
			return nil, err
		}
	}
	return pos, nil
}

func argCount(lo, hi int) string {
	if lo == hi {
		return fmt.Sprintf("%d argument(s)", lo)
	}
	return fmt.Sprintf("%d to %d arguments", lo, hi)
}

func (c *command) client() *client.Client { return client.New(c.to.endpoint, c.to.token) }

// registry names the registry in use, for a message.
func (c *command) registry() string { return printable(kit.RedactPasswords(c.to.endpoint)) }

// sayWhere names the registry a command is about to remove something from
// when a saved sign-in chose it: nothing on the command line or in the
// environment says which one it is.
func (c *command) sayWhere() {
	if c.to.source == fromLogin {
		sayf(c.e.stderr, "On %s:\n", c.registry())
	}
}

func (c *command) printJSON(v any) error {
	enc := json.NewEncoder(c.e.stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// table starts a table on standard output. Cells are separated by tabs and
// rows end with a newline; Flush writes it.
func (c *command) table() *tabwriter.Writer {
	return tabwriter.NewWriter(c.e.stdout, tableMinWidth, tableTabWidth, tablePadding, ' ', 0)
}

// warn prints what the registry said went wrong after it did what was
// asked. The command still succeeded.
func (c *command) warn(warning string) {
	if warning != "" {
		sayf(c.e.stderr, "Warning: %s\n", printable(warning))
	}
}

// localTime shows t in the local zone, to the minute.
func localTime(t time.Time) string { return t.Local().Format(timeLayout) }

// checkRepo rejects a malformed repository name before any request is made.
func checkRepo(name string) error {
	if err := registry.ValidateRepoName(name); err != nil {
		return usagef("%q is not a repository name: use namespace/name, for example my-team/my-model", name)
	}
	return nil
}

// repoTypeFlag adds --repo-type to a command that names repositories,
// spelled as the hf CLI spells it so that there is one thing to learn.
func (c *command) repoTypeFlag() *string {
	return c.String("repo-type", string(client.Model), "repository type: model or dataset, as with hf --repo-type")
}

// repoType reads the value of --repo-type.
func repoType(flagValue string) (client.RepoType, error) {
	typ, err := client.ParseRepoType(flagValue)
	if err != nil {
		return "", usagef("--repo-type: %v", err)
	}
	return typ, nil
}

// repoKey checks a repository name given on the command line and the
// --repo-type given with it, and returns the key the client addresses the
// repository by.
func repoKey(name, typeFlag string) (string, error) {
	typ, err := repoType(typeFlag)
	if err != nil {
		return "", err
	}
	if err := checkRepo(name); err != nil {
		return "", err
	}
	return client.RepoKey(typ, name), nil
}

// shown is how output names a repository: by its name, with "dataset"
// before the name of a dataset. A model's lines read as they always have.
// printable is s with its control characters escaped (\x1b for an escape),
// and any byte that is not UTF-8. Names, paths and reasons can come from an
// upstream hub or from another user of the registry, and a terminal acts on
// the control characters in what it is given to print. Names recorded today
// hold none, but older ones and the text of an error may.
func printable(s string) string {
	if utf8.ValidString(s) && !strings.ContainsFunc(s, unicode.IsControl) {
		return s
	}
	var b strings.Builder
	for i, r := range s {
		switch {
		case r == utf8.RuneError && !strings.HasPrefix(s[i:], string(utf8.RuneError)):
			fmt.Fprintf(&b, `\x%02x`, s[i]) // a byte that is not UTF-8
		case unicode.IsControl(r) && r < utf8.RuneSelf:
			fmt.Fprintf(&b, `\x%02x`, r)
		case unicode.IsControl(r):
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// sayf is fmt.Fprintf with every string among its arguments made printable.
// Whatever a command prints for a person to read goes through it, so that
// no field of an answer is forgotten.
func sayf(w io.Writer, format string, a ...any) {
	for i, v := range a {
		if r := reflect.ValueOf(v); r.IsValid() && r.Kind() == reflect.String {
			a[i] = printable(r.String())
		}
	}
	fmt.Fprintf(w, format, a...)
}

func shown(name string, typ client.RepoType) string {
	if typ == client.Dataset {
		return "dataset " + name
	}
	return name
}

// ---- mirror ----

func cmdMirror(e *env, args []string) error {
	c := newClientCommand(e, "mirror", "mirror <namespace/name> [flags]")
	revision := c.String("revision", defaultBranch, "upstream branch, tag or revision id")
	upToken := c.String("upstream-token", "", "token for the upstream hub, for private or gated repositories (env MODELCTL_UPSTREAM_TOKEN, then HF_TOKEN)")
	allRefs := c.Bool("all-refs", false, "mirror every branch and tag the upstream has, instead of one revision")
	follow := c.Bool("follow", false, "then keep the repository up to date with the upstream: the --revision branch, or every branch and tag with --all-refs")
	rebind := c.Bool("rebind", false, "ask the upstreams in order, even for a repository that comes from one of them, and from now on take its branches and tags from the one that answers (admin token)")
	typeFlag := c.repoTypeFlag()
	pos, err := c.parse(args, 1, 1)
	if err != nil {
		return err
	}
	key, err := repoKey(pos[0], *typeFlag)
	if err != nil {
		return err
	}
	revisionGiven := false
	c.Visit(func(f *flag.Flag) { revisionGiven = revisionGiven || f.Name == "revision" })
	switch {
	case *allRefs && revisionGiven:
		return usagef("--all-refs mirrors every branch and tag; leave out --revision")
	case *follow && !*allRefs && registry.IsSHA(*revision):
		return usagef("--follow keeps a branch up to date, and a revision id never moves; name a branch with --revision, or use --all-refs")
	}
	upstreamToken := c.upstreamToken(*upToken)
	if *allRefs {
		return c.mirrorAllRefs(key, upstreamToken, *follow, *rebind)
	}
	var done client.MirrorEvent
	if *rebind {
		done, err = c.client().MirrorRebind(e.ctx, key, *revision, upstreamToken, false, c.mirrorProgress)
	} else {
		done, err = c.client().Mirror(e.ctx, key, *revision, upstreamToken, c.mirrorProgress)
	}
	if err != nil {
		return err
	}
	if c.jsonOut {
		if err := c.printJSON(done.Raw); err != nil {
			return err
		}
	} else {
		sayf(e.stdout, "Mirrored %s at revision %s\n", shown(done.Repo, done.RepoType), done.SHA)
		sayf(e.stdout, "%d files verified: %s downloaded, %s already stored\n",
			done.Files, kit.HumanBytes(done.DownloadedBytes), kit.HumanBytes(done.ReusedBytes))
	}
	if *follow {
		return c.startFollowing(key, client.FollowOptions{Branch: *revision})
	}
	return nil
}

// mirrorProgress prints what a mirror is doing as it does it: each revision
// it starts and each file. Nothing is printed with --json.
func (c *command) mirrorProgress(ev client.MirrorEvent) {
	if c.jsonOut {
		return
	}
	switch ev.Event {
	case client.EventStart:
		sayf(c.e.stderr, "Mirroring %s at revision %s: %d files, %s\n", shown(ev.Repo, ev.RepoType), ev.SHA, ev.Files, kit.HumanBytes(ev.Bytes))
	case client.EventFile:
		c.progress(ev.Status, ev.Size, ev.Path)
	}
}

// progress prints one file's line while a mirror, push or pull runs: what
// happened to it, its size and its path. Nothing is printed with --json.
func (c *command) progress(status string, size int64, path string) {
	if !c.jsonOut {
		sayf(c.e.stderr, "  %-10s %10s  %s\n", status, kit.HumanBytes(size), printable(path))
	}
}

// ---- push ----

type stringList []string

func (s *stringList) String() string     { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error { *s = append(*s, v); return nil }

func cmdPush(e *env, args []string) error {
	c := newClientCommand(e, "push", "push <directory> <namespace/name> [flags]")
	branch := c.String("branch", defaultBranch, "branch to move to the new revision")
	message := c.String("message", "", "revision message")
	merge := c.Bool("merge", false, "keep the branch's existing files and add or replace these (default: the directory becomes the whole revision)")
	var tags stringList
	c.Var(&tags, "tag", "tag to create at the new revision; repeatable; tags never move")
	typeFlag := c.repoTypeFlag()
	pos, err := c.parse(args, 2, 2)
	if err != nil {
		return err
	}
	if fi, err := os.Stat(pos[0]); err != nil || !fi.IsDir() {
		return usagef("%s is not a directory", pos[0])
	}
	key, err := repoKey(pos[1], *typeFlag)
	if err != nil {
		return err
	}
	res, err := c.client().Push(e.ctx, pos[0], key, client.PushOptions{
		Branch: *branch, Tags: tags, Message: *message, Merge: *merge,
		Progress: func(p string, size int64, uploaded bool) {
			status := "exists"
			if uploaded {
				status = "uploaded"
			}
			c.progress(status, size, p)
		},
	})
	if err != nil {
		return err
	}
	if c.jsonOut {
		return c.printJSON(res.Raw)
	}
	sayf(e.stdout, "Pushed %s at revision %s (%s)\n", shown(res.Repo, res.RepoType), res.SHA, *branch)
	return nil
}

// ---- pull ----

func cmdPull(e *env, args []string) error {
	c := newClientCommand(e, "pull", "pull <namespace/name> [flags]")
	revision := c.String("revision", defaultBranch, "branch, tag or revision id")
	dir := c.String("dir", "", "target directory (default: ./<name>)")
	typeFlag := c.repoTypeFlag()
	pos, err := c.parse(args, 1, 1)
	if err != nil {
		return err
	}
	key, err := repoKey(pos[0], *typeFlag)
	if err != nil {
		return err
	}
	target := *dir
	if target == "" {
		_, target, _ = strings.Cut(pos[0], "/")
	}
	rev, err := c.client().Pull(e.ctx, key, *revision, target, func(p string, size int64, fetched bool) {
		status := "up to date"
		if fetched {
			status = "downloaded"
		}
		c.progress(status, size, p)
	})
	if err != nil {
		return err
	}
	if c.jsonOut {
		out := map[string]any{"repo": rev.Repo, "sha": rev.SHA, "dir": target, "files": len(rev.Files)}
		if rev.RepoType != "" {
			out["repo_type"] = rev.RepoType
		}
		return c.printJSON(out)
	}
	sayf(e.stdout, "Pulled %s at revision %s into %s (%d files verified)\n", shown(rev.Repo, rev.RepoType), rev.SHA, target, len(rev.Files))
	return nil
}

// ---- list / inspect / delete ----

func cmdList(e *env, args []string) error {
	c := newClientCommand(e, "list", "list [flags]")
	typeFlag := c.repoTypeFlag()
	if _, err := c.parse(args, 0, 0); err != nil {
		return err
	}
	typ, err := repoType(*typeFlag)
	if err != nil {
		return err
	}
	// The listing arrives a page at a time, and is printed as it arrives.
	// One page, which is the listing of up to a thousand repositories, is
	// printed exactly as before. Several are one document of the same shape
	// for --json (jsonList), and one table whose columns are aligned within
	// each page.
	var list *jsonList
	var tw *tabwriter.Writer
	pages := 0
	err = c.client().ListRepositoryPages(e.ctx, typ, func(p client.RepoPage) error {
		pages++
		switch {
		case c.jsonOut && pages == 1 && !p.More:
			return c.printJSON(p.Raw)
		case c.jsonOut:
			if list == nil {
				list = newJSONList(e.stdout, "repos")
			}
			return list.add(p.RawRepos)
		case pages == 1 && len(p.Repos) == 0:
			if typ == client.Dataset {
				fmt.Fprintln(e.stdout, "No datasets yet. Try: modelctl mirror --repo-type dataset <namespace/name>")
				return nil
			}
			fmt.Fprintln(e.stdout, "No repositories yet. Try: modelctl mirror <namespace/name>")
			return nil
		}
		if tw == nil {
			tw = c.table()
			fmt.Fprintln(tw, "REPOSITORY\tSOURCE\tREVISIONS\tSIZE\tUPDATED")
		}
		for _, r := range p.Repos {
			source := "push"
			if r.Upstream != "" {
				source = "mirror"
			}
			sayf(tw, "%s\t%s\t%d\t%s\t%s\n", r.Name, source, r.Revisions, kit.HumanBytes(r.StoredBytes), localTime(r.UpdatedAt))
		}
		return tw.Flush()
	})
	if err != nil {
		return err
	}
	if list != nil {
		return list.end()
	}
	return nil
}

// jsonList writes one JSON document of a single key, an array, whose
// elements arrive in parts: the document printJSON would write for
// {key: [elements...]}, written as the elements come, without holding them.
// Each element is written as the registry sent it.
type jsonList struct {
	w   io.Writer
	err error
	n   int
}

func newJSONList(w io.Writer, key string) *jsonList {
	l := &jsonList{w: w}
	k, _ := json.Marshal(key)
	_, l.err = fmt.Fprintf(w, "{\n  %s: [", k)
	return l
}

// add writes elements, indented as printJSON indents them.
func (l *jsonList) add(elements []json.RawMessage) error {
	for _, el := range elements {
		if l.err != nil {
			return l.err
		}
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetIndent("    ", "  ")
		if err := enc.Encode(el); err != nil {
			return err
		}
		sep := ",\n    "
		if l.n == 0 {
			sep = "\n    "
		}
		l.n++
		_, l.err = fmt.Fprintf(l.w, "%s%s", sep, bytes.TrimSuffix(b.Bytes(), []byte("\n")))
	}
	return l.err
}

// end closes the array and the document.
func (l *jsonList) end() error {
	if l.err != nil {
		return l.err
	}
	closing := "\n  ]\n}\n"
	if l.n == 0 {
		closing = "]\n}\n"
	}
	_, err := io.WriteString(l.w, closing)
	return err
}

func cmdInspect(e *env, args []string) error {
	c := newClientCommand(e, "inspect", "inspect <namespace/name> [flags]")
	revision := c.String("revision", "", "also list the files of this branch, tag or revision id")
	typeFlag := c.repoTypeFlag()
	pos, err := c.parse(args, 1, 1)
	if err != nil {
		return err
	}
	key, err := repoKey(pos[0], *typeFlag)
	if err != nil {
		return err
	}
	cl := c.client()
	d, err := cl.Repo(e.ctx, key)
	if err != nil {
		return err
	}
	var rev *client.Revision
	if *revision != "" {
		r, err := cl.Revision(e.ctx, key, *revision)
		if err != nil {
			return err
		}
		rev = &r
	}
	if c.jsonOut {
		if rev != nil {
			return c.printJSON(map[string]any{"repository": d.Raw, "revision": rev.Raw})
		}
		return c.printJSON(d.Raw)
	}
	sayf(e.stdout, "Repository: %s\n", shown(d.Name, d.Type))
	if d.Upstream != "" {
		sayf(e.stdout, "Mirror of:  %s/%s\n", d.Upstream, key) // the key is the path on the hub
		if b := boundTo(d.UpstreamPosition, d.Binding); b != "" {
			sayf(e.stdout, "Names from: %s\n", b)
		}
	}
	tw := c.table()
	fmt.Fprintln(tw, "\nREF\tKIND\tREVISION")
	for _, r := range d.Refs {
		sayf(tw, "%s\t%s\t%s\n", printable(r.Name), r.Kind, r.SHA)
	}
	fmt.Fprintln(tw, "\nREVISION\tSOURCE\tFILES\tSIZE\tSTORED")
	for _, r := range d.Revisions {
		sayf(tw, "%s\t%s\t%d\t%s\t%s\n", r.SHA, r.Source, r.Files, kit.HumanBytes(r.Bytes), localTime(r.CreatedAt))
	}
	if rev != nil {
		sayf(tw, "\nFILES AT %s\tSIZE\tSHA256\n", kit.Short(rev.SHA))
		for _, f := range rev.Files {
			digest := f.SHA256
			if f.Pending {
				digest = "(not fetched yet: fetched on first download)"
			}
			sayf(tw, "%s\t%s\t%s\n", printable(f.Path), kit.HumanBytes(f.Size), digest)
		}
	}
	return tw.Flush()
}

// boundTo says which upstream a repository's branches, tags and listings
// are asked of, from its binding; empty when the registry did not say.
func boundTo(position int, binding string) string {
	switch binding {
	case client.BindingBound:
		return fmt.Sprintf("upstream %d, and no other", position)
	case client.BindingUnconfigured:
		return "the upstreams in order: the one it came from is no longer configured, and the next mirror or sync binds it to the one that answers"
	case client.BindingOutOfScope:
		return fmt.Sprintf("none: upstream %d, which it comes from, no longer has it in its scope; move it with modelctl mirror --rebind", position)
	}
	return ""
}

func cmdDelete(e *env, args []string) error {
	c := newClientCommand(e, "delete", "delete <namespace/name> --yes [flags]")
	yes := c.Bool("yes", false, "confirm: this removes every revision and cannot be undone")
	typeFlag := c.repoTypeFlag()
	pos, err := c.parse(args, 1, 1)
	if err != nil {
		return err
	}
	key, err := repoKey(pos[0], *typeFlag)
	if err != nil {
		return err
	}
	typ, _ := repoType(*typeFlag) // checked by repoKey
	if !*yes {
		return usagef("deleting %s from %s removes every revision and cannot be undone; pass --yes to confirm", shown(pos[0], typ), c.registry())
	}
	c.sayWhere()
	res, err := c.client().DeleteRepo(e.ctx, key)
	if err != nil {
		return err
	}
	if c.jsonOut {
		return c.printJSON(res.Raw)
	}
	sayf(e.stdout, "Deleted %s: freed %s in %d stored files\n", shown(pos[0], typ), kit.HumanBytes(res.Bytes), res.Blobs)
	c.warn(res.Warning)
	return nil
}

func cmdGC(e *env, args []string) error {
	c := newClientCommand(e, "gc", "gc [flags]")
	if _, err := c.parse(args, 0, 0); err != nil {
		return err
	}
	c.sayWhere()
	res, err := c.client().GC(e.ctx)
	if err != nil {
		return err
	}
	if c.jsonOut {
		return c.printJSON(res.Raw)
	}
	sayf(e.stdout, "Removed %d unreferenced stored files, freed %s\n", res.Blobs, kit.HumanBytes(res.Bytes))
	c.warn(res.Warning)
	return nil
}

// cmdUpstreams shows the registry's upstreams in the order they are tried,
// and how each has been doing.
func cmdUpstreams(e *env, args []string) error {
	c := newClientCommand(e, "upstreams", "upstreams [flags]")
	if _, err := c.parse(args, 0, 0); err != nil {
		return err
	}
	list, err := c.client().Upstreams(e.ctx)
	if err != nil {
		return err
	}
	if c.jsonOut {
		return c.printJSON(list.Raw)
	}
	// The scope column is shown only when an upstream has a scope.
	scoped := slices.ContainsFunc(list.Upstreams, func(u client.UpstreamStatus) bool { return len(u.Scope) > 0 })
	tw := c.table()
	if scoped {
		fmt.Fprintln(tw, "#\tUPSTREAM\tSCOPE\tTOKEN\tBREAKER\tLAST SUCCESS\tLAST FAILURE")
	} else {
		fmt.Fprintln(tw, "#\tUPSTREAM\tTOKEN\tBREAKER\tLAST SUCCESS\tLAST FAILURE")
	}
	for _, u := range list.Upstreams {
		token := "no"
		if u.Token {
			token = "yes"
		}
		failure := "-"
		if !u.LastFailure.IsZero() {
			failure = fmt.Sprintf("%s: %s (%s)", when(u.LastFailure), printable(u.LastFailureReason), u.LastFailureCause)
		}
		address := u.URL
		if scoped {
			scope := "the rest"
			if len(u.Scope) > 0 {
				scope = printable(strings.Join(u.Scope, ","))
			}
			address += "\t" + scope
		}
		sayf(tw, "%d\t%s\t%s\t%s\t%s\t%s\n", u.Position, address, token, strings.ReplaceAll(u.Breaker, "_", "-"), when(u.LastSuccess), failure)
	}
	return tw.Flush()
}

// ---- token ----

func cmdToken(e *env, args []string) error {
	if len(args) == 0 {
		return usagef("expected a subcommand: create, list or revoke")
	}
	switch args[0] {
	case "create":
		c := newClientCommand(e, "token create", "token create <name> [--role read|write|admin]")
		role := c.String("role", string(registry.RoleRead), "read (download), write (also push and mirror) or admin (also delete and manage tokens)")
		pos, err := c.parse(args[1:], 1, 1)
		if err != nil {
			return err
		}
		created, err := c.client().CreateToken(e.ctx, pos[0], *role)
		if err != nil {
			return err
		}
		if c.jsonOut {
			return c.printJSON(created.Raw)
		}
		sayf(e.stderr, "Created %s token %q. It is shown only this once:\n", *role, pos[0])
		fmt.Fprintln(e.stdout, created.Token)
		return nil
	case "list":
		c := newClientCommand(e, "token list", "token list")
		if _, err := c.parse(args[1:], 0, 0); err != nil {
			return err
		}
		list, err := c.client().ListTokens(e.ctx)
		if err != nil {
			return err
		}
		if c.jsonOut {
			return c.printJSON(list.Raw)
		}
		tw := c.table()
		fmt.Fprintln(tw, "NAME\tROLE\tCREATED")
		for _, t := range list.Tokens {
			sayf(tw, "%s\t%s\t%s\n", printable(t.Name), t.Role, localTime(t.CreatedAt))
		}
		return tw.Flush()
	case "revoke":
		c := newClientCommand(e, "token revoke", "token revoke <name>")
		pos, err := c.parse(args[1:], 1, 1)
		if err != nil {
			return err
		}
		c.sayWhere()
		if err := c.client().RevokeToken(e.ctx, pos[0]); err != nil {
			return err
		}
		if c.jsonOut {
			// The registry answers a revocation with no document, so this
			// one is the command's own.
			return c.printJSON(map[string]any{"name": pos[0], "revoked": true})
		}
		sayf(e.stdout, "Revoked token %q\n", pos[0])
		return nil
	}
	return usagef("unknown subcommand %q: expected create, list or revoke", args[0])
}
