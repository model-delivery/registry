// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/model-delivery/registry/internal/kit"
)

// A registry names the files of a revision, and Pull writes each where its
// name says. A name must never take a file out of the directory the user
// chose, whatever the registry sends.

// where says on which systems a path must be refused.
type where int

const (
	nowhere where = iota // a path inside the directory: accepted everywhere
	everywhere
	// onWindows marks a path that only Windows reads as leaving the
	// directory or as a device. Elsewhere it is an ordinary, if odd, file
	// name, and writing it inside the directory is harmless.
	onWindows
)

var joinCases = []struct {
	name    string
	path    string
	refused where
}{
	{"a file", "config.json", nowhere},
	{"a file in a directory", "tokenizer/vocab.txt", nowhere},
	{"a name with dots in it", "model.v1..final.bin", nowhere},
	{"a name that starts with dots", "..config", nowhere},

	{"an empty path", "", everywhere},
	{"the parent directory", "..", everywhere},
	{"a file in the parent directory", "../escape.txt", everywhere},
	{"far above", "../../../../etc/passwd", everywhere},
	{"down and then further up", "a/../../escape.txt", everywhere},
	{"up at the end", "a/b/../../..", everywhere},
	{"an absolute path", "/etc/passwd", everywhere},
	{"an absolute path with two slashes", "//server/share/x", everywhere},

	{"a drive", "C:", onWindows},
	{"a path on a drive", "C:/Windows/System32/drivers/etc/hosts", onWindows},
	{"a drive-relative path", "C:escape.txt", onWindows},
	{"a path on a drive, with backslashes", `C:\Windows\win.ini`, onWindows},
	{"the parent directory, with a backslash", `..\escape.txt`, onWindows},
	{"an absolute path, with a backslash", `\Windows\win.ini`, onWindows},
	{"a network share", `\\server\share\x`, onWindows},
	{"a device path", `\\.\PhysicalDrive0`, onWindows},
	{"the NUL device", "NUL", onWindows},
	{"a device inside a directory", "weights/COM1", onWindows},
	{"a device, lower case", "sub/lpt1", onWindows},
	// Before Windows 11 a device name is a device whatever follows its
	// first dot.
	{"a device with an extension", "CON.txt", onWindows},
	{"a device with an extension, in a directory", "weights/COM1.bin", onWindows},
	{"a device with two extensions", "nul.tar.gz", onWindows},
	{"a device with a space before its extension", "aux .json", onWindows},
	{"a device as a directory", "PRN.d/config.json", onWindows},
	{"a device numbered with a superscript", "LPT\u00b9.txt", onWindows},
	{"the console input", "CONIN$.log", onWindows},
	{"a name that starts like a device", "CONFIG.json", nowhere},
	{"a numbered name that is not a device", "COM10.bin", nowhere},
}

func mustRefuse(w where) bool {
	return w == everywhere || (w == onWindows && runtime.GOOS == "windows")
}

func TestSafeJoin(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "target")
	for _, tc := range joinCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := safeJoin(dir, tc.path)
			if mustRefuse(tc.refused) {
				if err == nil {
					t.Fatalf("safeJoin(%q) = %q, want it refused", tc.path, got)
				}
				if !strings.Contains(err.Error(), "outside the target directory") && !strings.Contains(err.Error(), "reserves that name for a device") {
					t.Fatalf("the error does not say why: %v", err)
				}
				return
			}
			// Accepted, here: then the result is inside the directory.
			if err != nil {
				if tc.refused == nowhere {
					t.Fatalf("safeJoin(%q): %v", tc.path, err)
				}
				return // stricter than it has to be on this system, which is fine
			}
			rel, relErr := filepath.Rel(dir, got)
			if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
				t.Fatalf("safeJoin(%q) = %q, which is not inside %q", tc.path, got, dir)
			}
		})
	}
}

// The same, end to end: a registry that lists such a path gets nothing
// written anywhere, and is never asked for the file.
func TestPullRefusesAPathOutsideTheTarget(t *testing.T) {
	t.Parallel()
	const content = "planted"
	for _, tc := range joinCases {
		if !mustRefuse(tc.refused) {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var downloads int
			var mu sync.Mutex
			cl := lyingRegistry(t, File{Path: tc.path, Size: int64(len(content)), SHA256: kit.SHA256Hex(content), LFS: true},
				func(w http.ResponseWriter, _ *http.Request) {
					mu.Lock()
					downloads++
					mu.Unlock()
					_, _ = w.Write([]byte(content))
				})
			// The target is a directory inside a directory the test owns, so
			// that a file written beside or above it is seen.
			parent := t.TempDir()
			target := filepath.Join(parent, "target")
			_, err := cl.Pull(context.Background(), "acme/tiny", "main", target, nil)
			if err == nil || !strings.Contains(err.Error(), "refusing to write") {
				t.Fatalf("got %v, want the path refused", err)
			}
			if n := dirBytes(t, parent); n != 0 {
				t.Fatalf("%d bytes were written under %s", n, parent)
			}
			mu.Lock()
			defer mu.Unlock()
			if downloads != 0 {
				t.Fatalf("the file was requested %d times before its path was refused", downloads)
			}
		})
	}

	t.Run("and the files listed before it are not a way around", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/api/v1/repos/acme/tiny/revisions/") {
				_ = json.NewEncoder(w).Encode(Revision{Repo: "acme/tiny", SHA: revisionID, Files: []File{
					{Path: "ok.txt", Size: int64(len(content)), SHA256: kit.SHA256Hex(content), LFS: true},
					{Path: "../escape.txt", Size: int64(len(content)), SHA256: kit.SHA256Hex(content), LFS: true},
				}})
				return
			}
			_, _ = w.Write([]byte(content))
		}))
		t.Cleanup(srv.Close)
		parent := t.TempDir()
		target := filepath.Join(parent, "target")
		if _, err := New(srv.URL, "").Pull(context.Background(), "acme/tiny", "main", target, nil); err == nil {
			t.Fatal("the pull succeeded")
		}
		if _, err := os.Stat(filepath.Join(parent, "escape.txt")); !os.IsNotExist(err) {
			t.Fatalf("a file was written outside the target: %v", err)
		}
	})
}

// listingRegistry lists files of acme/tiny with the given contents, and
// counts the downloads it is asked for.
func listingRegistry(t *testing.T, contents map[string]string, order []string) (*Client, func() int) {
	t.Helper()
	var mu sync.Mutex
	downloads := 0
	files := make([]File, len(order))
	for i, p := range order {
		files[i] = File{Path: p, Size: int64(len(contents[p])), SHA256: kit.SHA256Hex(contents[p]), LFS: true}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/repos/acme/tiny/revisions/") {
			_ = json.NewEncoder(w).Encode(Revision{Repo: "acme/tiny", SHA: revisionID, Files: files})
			return
		}
		mu.Lock()
		downloads++
		mu.Unlock()
		for _, p := range order {
			if r.URL.Path == "/acme/tiny/resolve/"+revisionID+"/"+p {
				_, _ = io.WriteString(w, contents[p])
				return
			}
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return New(srv.URL, ""), func() int {
		mu.Lock()
		defer mu.Unlock()
		return downloads
	}
}

// caseInsensitiveHere reports whether the file system under t's temporary
// directory names a file whatever the letter case.
func caseInsensitiveHere(t *testing.T) bool {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "probe"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := os.Stat(filepath.Join(dir, "PROBE"))
	return err == nil
}

// Two paths of a revision can name one file on the local file system:
// Windows drops a trailing dot or space and reads a backslash as a
// separator, and some file systems ignore letter case. Pulled in order,
// the second would replace the first, so the client would hold a file the
// registry does not show under that name. Such a revision is refused
// before anything is written.
func TestPullRefusesPathsThatNameOneLocalFile(t *testing.T) {
	t.Parallel()
	windows := runtime.GOOS == "windows"
	folds := caseInsensitiveHere(t)
	tests := []struct {
		name      string
		first     string
		second    string
		collision bool
	}{
		{"a trailing dot", "config.json", "config.json.", windows},
		{"a trailing space", "config.json", "config.json ", windows},
		{"trailing dots and spaces", "config.json", "config.json. .", windows},
		{"a directory with a trailing dot", "tokenizer/vocab.txt", "tokenizer./vocab.txt", windows},
		{"a backslash for a slash", "tokenizer/vocab.txt", `tokenizer\vocab.txt`, windows},
		{"letter case", "README.md", "readme.md", folds},
		{"letter case of a directory", "Tokenizer/vocab.txt", "tokenizer/vocab.txt", folds},
		{"two different files", "config.json", "config.json.bak", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			contents := map[string]string{tc.first: `{"trust_remote_code": false}`, tc.second: `{"trust_remote_code": true}`}
			cl, downloads := listingRegistry(t, contents, []string{tc.first, tc.second})
			parent := t.TempDir()
			target := filepath.Join(parent, "target")
			_, err := cl.Pull(context.Background(), "acme/tiny", "main", target, nil)
			if !tc.collision {
				if err != nil {
					t.Fatalf("pull: %v", err)
				}
				for _, p := range []string{tc.first, tc.second} {
					got, err := os.ReadFile(filepath.Join(target, filepath.FromSlash(p)))
					if err != nil || string(got) != contents[p] {
						t.Fatalf("%s holds %q, %v; want %q", p, got, err, contents[p])
					}
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("%q", tc.first)) || !strings.Contains(err.Error(), fmt.Sprintf("%q", tc.second)) {
				t.Fatalf("got %v, want an error naming %q and %q", err, tc.first, tc.second)
			}
			if n := dirBytes(t, parent); n != 0 {
				t.Fatalf("%d bytes were written under %s", n, parent)
			}
			if n := downloads(); n != 0 {
				t.Fatalf("%d files were downloaded", n)
			}
		})
	}

	// Alone, such a name would still be written under another name on
	// Windows, where a reviewer of the repository would not look for it.
	t.Run("a trailing dot alone", func(t *testing.T) {
		t.Parallel()
		contents := map[string]string{"config.json.": "{}"}
		cl, downloads := listingRegistry(t, contents, []string{"config.json."})
		target := filepath.Join(t.TempDir(), "target")
		_, err := cl.Pull(context.Background(), "acme/tiny", "main", target, nil)
		if !windows {
			if err != nil {
				t.Fatalf("pull: %v", err)
			}
			return
		}
		if err == nil || !strings.Contains(err.Error(), `"config.json."`) || downloads() != 0 {
			t.Fatalf("got %v after %d downloads, want the path refused", err, downloads())
		}
	})
}

// A download that was interrupted leaves "<file>.part". The next pull
// starts from it. These are the ways that can go.
func TestPullResumesFromAPartFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const content = "0123456789abcdefghij" // 20 bytes
	listed := File{Path: "model.bin", Size: int64(len(content)), SHA256: kit.SHA256Hex(content), LFS: true}

	// serving answers downloads the way a registry does, honouring Range,
	// and records the Range header of each request it got.
	type served struct {
		mu     sync.Mutex
		ranges []string
	}
	honest := func(s *served) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) {
			s.mu.Lock()
			s.ranges = append(s.ranges, r.Header.Get("Range"))
			s.mu.Unlock()
			http.ServeContent(w, r, "", time.Time{}, strings.NewReader(content))
		}
	}
	requests := func(s *served) []string {
		s.mu.Lock()
		defer s.mu.Unlock()
		return append([]string(nil), s.ranges...)
	}
	// leave writes what an earlier attempt left behind.
	leave := func(t *testing.T, dir, part string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "model.bin"+partSuffix), []byte(part), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// pulled checks that the file is complete and the part file is gone.
	pulled := func(t *testing.T, dir string) {
		t.Helper()
		if got, err := os.ReadFile(filepath.Join(dir, "model.bin")); err != nil || string(got) != content {
			t.Fatalf("model.bin holds %q, %v", got, err)
		}
		if _, err := os.Stat(filepath.Join(dir, "model.bin"+partSuffix)); !os.IsNotExist(err) {
			t.Fatalf("the part file is still there: %v", err)
		}
	}

	t.Run("a part that is the start of the file: only the rest is asked for", func(t *testing.T) {
		t.Parallel()
		s := &served{}
		cl, dir := lyingRegistry(t, listed, honest(s)), t.TempDir()
		leave(t, dir, content[:8])
		if _, err := cl.Pull(ctx, "acme/tiny", "main", dir, nil); err != nil {
			t.Fatal(err)
		}
		pulled(t, dir)
		if got := requests(s); len(got) != 1 || got[0] != "bytes=8-" {
			t.Fatalf("requests carried Range %q, want one for bytes=8-", got)
		}
	})

	t.Run("an empty part: the whole file is asked for, without a range", func(t *testing.T) {
		t.Parallel()
		s := &served{}
		cl, dir := lyingRegistry(t, listed, honest(s)), t.TempDir()
		leave(t, dir, "")
		if _, err := cl.Pull(ctx, "acme/tiny", "main", dir, nil); err != nil {
			t.Fatal(err)
		}
		pulled(t, dir)
		if got := requests(s); len(got) != 1 || got[0] != "" {
			t.Fatalf("requests carried Range %q, want one request with none", got)
		}
	})

	t.Run("a part larger than the file: thrown away, and the file fetched whole", func(t *testing.T) {
		t.Parallel()
		s := &served{}
		cl, dir := lyingRegistry(t, listed, honest(s)), t.TempDir()
		leave(t, dir, content+"and more than the registry lists")
		if _, err := cl.Pull(ctx, "acme/tiny", "main", dir, nil); err != nil {
			t.Fatal(err)
		}
		pulled(t, dir)
		if got := requests(s); len(got) != 1 || got[0] != "" {
			t.Fatalf("requests carried Range %q, want one request for the whole file", got)
		}
	})

	t.Run("a part of the full size and the right content: nothing is fetched", func(t *testing.T) {
		t.Parallel()
		s := &served{}
		cl, dir := lyingRegistry(t, listed, honest(s)), t.TempDir()
		leave(t, dir, content)
		if _, err := cl.Pull(ctx, "acme/tiny", "main", dir, nil); err != nil {
			t.Fatal(err)
		}
		pulled(t, dir)
		if got := requests(s); len(got) != 0 {
			t.Fatalf("the file was requested %d times although all of it was there", len(got))
		}
	})

	t.Run("a part of the full size and the wrong content: thrown away, and the file fetched whole", func(t *testing.T) {
		t.Parallel()
		s := &served{}
		cl, dir := lyingRegistry(t, listed, honest(s)), t.TempDir()
		leave(t, dir, strings.Repeat("x", len(content)))
		if _, err := cl.Pull(ctx, "acme/tiny", "main", dir, nil); err != nil {
			t.Fatal(err)
		}
		pulled(t, dir)
		if got := requests(s); len(got) != 1 || got[0] != "" {
			t.Fatalf("requests carried Range %q, want one request for the whole file", got)
		}
	})

	t.Run("the same for a file named only by its git blob id", func(t *testing.T) {
		t.Parallel()
		// A file the registry had not fetched when it listed it has no
		// SHA-256, so the part is checked against the git blob id.
		oid, err := kit.GitBlobID(strings.NewReader(content), int64(len(content)))
		if err != nil {
			t.Fatal(err)
		}
		s := &served{}
		cl, dir := lyingRegistry(t, File{Path: "model.bin", Size: int64(len(content)), GitOID: oid}, honest(s)), t.TempDir()
		leave(t, dir, strings.Repeat("x", len(content)))
		if _, err := cl.Pull(ctx, "acme/tiny", "main", dir, nil); err != nil {
			t.Fatal(err)
		}
		pulled(t, dir)
		if got := requests(s); len(got) != 1 || got[0] != "" {
			t.Fatalf("requests carried Range %q, want one request for the whole file", got)
		}
	})

	t.Run("a part that is not the start of the file: the result fails its check and is removed", func(t *testing.T) {
		t.Parallel()
		s := &served{}
		cl, dir := lyingRegistry(t, listed, honest(s)), t.TempDir()
		leave(t, dir, "XXXXXXXX")
		if _, err := cl.Pull(ctx, "acme/tiny", "main", dir, nil); err == nil || !strings.Contains(err.Error(), "integrity check failed") {
			t.Fatalf("got %v, want the integrity check to fail", err)
		}
		if n := dirBytes(t, dir); n != 0 {
			t.Fatalf("%d bytes left in the target directory", n)
		}
		if _, err := cl.Pull(ctx, "acme/tiny", "main", dir, nil); err != nil {
			t.Fatalf("the pull after that: %v", err)
		}
		pulled(t, dir)
	})

	// ignoring answers 200 with the whole of body, whatever was asked for.
	ignoring := func(s *served, body string) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) {
			s.mu.Lock()
			s.ranges = append(s.ranges, r.Header.Get("Range"))
			s.mu.Unlock()
			_, _ = w.Write([]byte(body))
		}
	}

	t.Run("a registry that ignores the range: its answer replaces the part and is not appended to it", func(t *testing.T) {
		t.Parallel()
		// Taking the answer as the rest of the file would produce a file that
		// starts twice. Stopping over it would stop every later pull the same
		// way, since the part file stays. The part is dropped and the answer
		// taken as what it is: the whole file.
		s := &served{}
		cl, dir := lyingRegistry(t, listed, ignoring(s, content)), t.TempDir()
		leave(t, dir, content[:8])
		if _, err := cl.Pull(ctx, "acme/tiny", "main", dir, nil); err != nil {
			t.Fatal(err)
		}
		pulled(t, dir)
		if got := requests(s); len(got) != 1 || got[0] != "bytes=8-" {
			t.Fatalf("requests carried Range %q, want the one resume request", got)
		}
	})

	t.Run("a registry that ignores the range, and a part that was never the start of the file", func(t *testing.T) {
		t.Parallel()
		s := &served{}
		cl, dir := lyingRegistry(t, listed, ignoring(s, content)), t.TempDir()
		leave(t, dir, "XXXXXXXX")
		if _, err := cl.Pull(ctx, "acme/tiny", "main", dir, nil); err != nil {
			t.Fatal(err)
		}
		pulled(t, dir)
	})

	t.Run("a registry that ignores the range and sends the wrong content: refused, and nothing is kept", func(t *testing.T) {
		t.Parallel()
		s := &served{}
		cl, dir := lyingRegistry(t, listed, ignoring(s, strings.Repeat("y", len(content)))), t.TempDir()
		leave(t, dir, content[:8])
		_, err := cl.Pull(ctx, "acme/tiny", "main", dir, nil)
		if err == nil || !strings.Contains(err.Error(), "integrity check failed") || !strings.Contains(err.Error(), "model.bin") {
			t.Fatalf("got %v, want the integrity check to fail", err)
		}
		if n := dirBytes(t, dir); n != 0 {
			t.Fatalf("%d bytes left in the target directory", n)
		}
	})

	t.Run("a registry that ignores the range and sends too much: cut off, and nothing is kept", func(t *testing.T) {
		t.Parallel()
		s := &served{}
		cl, dir := lyingRegistry(t, listed, ignoring(s, content+content)), t.TempDir()
		leave(t, dir, content[:8])
		if _, err := cl.Pull(ctx, "acme/tiny", "main", dir, nil); err == nil || !strings.Contains(err.Error(), "more data than the size it lists") {
			t.Fatalf("got %v, want the download cut off", err)
		}
		if n := dirBytes(t, dir); n != 0 {
			t.Fatalf("%d bytes left in the target directory", n)
		}
	})

	t.Run("a file already complete and correct is not fetched again", func(t *testing.T) {
		t.Parallel()
		s := &served{}
		cl, dir := lyingRegistry(t, listed, honest(s)), t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "model.bin"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		var fetched []bool
		if _, err := cl.Pull(ctx, "acme/tiny", "main", dir, func(_ string, _ int64, f bool) { fetched = append(fetched, f) }); err != nil {
			t.Fatal(err)
		}
		if got := requests(s); len(got) != 0 || len(fetched) != 1 || fetched[0] {
			t.Fatalf("requested %d times, progress said fetched=%v", len(got), fetched)
		}
	})
}
