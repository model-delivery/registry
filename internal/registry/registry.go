// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

// Package registry is the model registry itself: repositories, immutable
// revisions, movable refs, access tokens and the blobs they point at.
// Metadata lives in SQLite; bytes live in a blob.Store.
package registry

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite driver, registered as "sqlite".

	"github.com/model-delivery/registry/internal/blob"
	"github.com/model-delivery/registry/internal/datadir"
	"github.com/model-delivery/registry/internal/kit"
)

// Errors callers can match with errors.Is.
var (
	ErrRepoNotFound     = errors.New("repository not found")
	ErrRevisionNotFound = errors.New("revision not found")
	ErrEntryNotFound    = errors.New("file not found")
	ErrInvalid          = errors.New("invalid request")
	ErrConflict         = errors.New("conflict")
	ErrBlobMissing      = errors.New("blob has not been uploaded")
	ErrTokenNotFound    = errors.New("token not found")
	// ErrLocalRepo refuses to add an upstream revision, on a reader's
	// request, to a repository that was created in this registry.
	ErrLocalRepo = errors.New("repository was created in this registry, not from an upstream")
	// ErrBranchHeld refuses to move a branch the registry holds when
	// pull-through records a revision (CommitLazy). It is a conflict.
	ErrBranchHeld = fmt.Errorf("%w: pull-through does not move a branch the registry holds", ErrConflict)
	// ErrBranchMoved is the conflict of a commit made against a revision
	// its branch no longer points at (CommitInput.ExpectParent). It is an
	// ErrConflict too.
	ErrBranchMoved error = branchMovedError{}
)

// branchMovedError is ErrBranchMoved: written as a conflict, and matched
// by errors.Is as one.
type branchMovedError struct{}

func (branchMovedError) Error() string        { return ErrConflict.Error() }
func (branchMovedError) Is(target error) bool { return target == ErrConflict }

// schemaVersion is the database layout this version reads and writes.
const schemaVersion = 5

const timeLayout = "2006-01-02T15:04:05.000000000Z"

// SQLite keeps a database's write-ahead log and that log's index in two
// files beside it, named after it with these suffixes.
const (
	walSuffix = "-wal"
	shmSuffix = "-shm"
)

const schema = `
CREATE TABLE repos (
  id         INTEGER PRIMARY KEY,
  name       TEXT NOT NULL UNIQUE,
  upstream   TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL
);
CREATE TABLE blobs (
  sha256     TEXT PRIMARY KEY,
  size       INTEGER NOT NULL,
  git_oid    TEXT NOT NULL,
  created_at TEXT NOT NULL
) WITHOUT ROWID;
CREATE INDEX blobs_git_oid ON blobs(git_oid);
CREATE TABLE commits (
  id            INTEGER PRIMARY KEY,
  repo_id       INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
  sha           TEXT NOT NULL,
  parent        TEXT NOT NULL DEFAULT '',
  tree          TEXT NOT NULL,
  message       TEXT NOT NULL DEFAULT '',
  source        TEXT NOT NULL,
  upstream_info TEXT NOT NULL DEFAULT '',
  created_at    TEXT NOT NULL,
  UNIQUE (repo_id, sha)
);
CREATE TABLE files (
  commit_id INTEGER NOT NULL REFERENCES commits(id) ON DELETE CASCADE,
  path      TEXT NOT NULL,
  size      INTEGER NOT NULL,
  sha256    TEXT NOT NULL REFERENCES blobs(sha256),
  git_oid   TEXT NOT NULL,
  lfs       INTEGER NOT NULL,
  PRIMARY KEY (commit_id, path)
) WITHOUT ROWID;
CREATE INDEX files_sha256 ON files(sha256);
CREATE TABLE refs (
  repo_id    INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
  name       TEXT NOT NULL,
  kind       TEXT NOT NULL,
  sha        TEXT NOT NULL,
  updated_at TEXT NOT NULL,
  PRIMARY KEY (repo_id, name)
) WITHOUT ROWID;
CREATE TABLE tokens (
  id         INTEGER PRIMARY KEY,
  name       TEXT NOT NULL UNIQUE,
  hash       TEXT NOT NULL UNIQUE,
  role       TEXT NOT NULL,
  created_at TEXT NOT NULL
);
`

// typesSchema is version 3: a repository's type becomes part of its
// identity, so that a model and a dataset of the same name can both exist.
// SQLite cannot change the uniqueness of an existing column, so the table
// is rebuilt: every row is copied with its id, which the revisions and refs
// point at, and becomes a model. It runs with foreign keys off (see
// migrate), or dropping the old table would delete every revision.
const typesSchema = `
CREATE TABLE repos_v3 (
  id         INTEGER PRIMARY KEY,
  type       TEXT NOT NULL DEFAULT 'model' CHECK (type IN ('model', 'dataset')),
  name       TEXT NOT NULL,
  upstream   TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL,
  UNIQUE (type, name)
);
INSERT INTO repos_v3 (id, type, name, upstream, created_at)
  SELECT id, 'model', name, upstream, created_at FROM repos;
DROP TABLE repos;
ALTER TABLE repos_v3 RENAME TO repos;
`

// upstreamSchema is version 5: each revision records the upstream its
// listing was taken from, now that there can be several (Commit.Upstream).
// Revisions recorded before it have none, and read as they always did.
const upstreamSchema = `
ALTER TABLE commits ADD COLUMN upstream TEXT NOT NULL DEFAULT '';
`

// stepHook, when not nil, is called after each step of a migration has run
// inside its transaction, and an error from it abandons the migration. Only
// tests pass one (openWithHook), to interrupt a migration part-way.
type stepHook func(toVersion int) error

// Registry is safe for concurrent use by one process. Running two processes
// against the same data directory is not supported.
type Registry struct {
	db    *sql.DB
	blobs blob.Store
	// locks orders publishing a blob against removing it, one digest at a
	// time, so a blob can never be deleted between being written and being
	// recorded. Work on different digests never waits on each other.
	locks keyLock
	// awaited is the blobs a writer has stored, or been told are stored,
	// and has not yet recorded a revision for (see awaiting).
	awaited awaiting
	// backupMu lets one backup be taken at a time (see Backup).
	backupMu sync.Mutex
	// lastBackup is the name of the last backup this process stored, which
	// the next one's name has to follow. backupMu guards it.
	lastBackup string
	// activity is what backups and verify runs have done since the process
	// started (see Activity).
	activity activity
	now      func() time.Time
	// dir holds the database and scratch space.
	dir datadir.Dir
}

// keyLock is a mutex per key.
type keyLock struct {
	mu sync.Mutex
	m  map[string]*keyEntry
}

type keyEntry struct {
	mu   sync.Mutex
	refs int
}

// lock blocks until key is free and returns the function that releases it.
func (k *keyLock) lock(key string) func() {
	k.mu.Lock()
	if k.m == nil {
		k.m = map[string]*keyEntry{}
	}
	e := k.m[key]
	if e == nil {
		e = &keyEntry{}
		k.m[key] = e
	}
	e.refs++
	k.mu.Unlock()

	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		k.mu.Lock()
		if e.refs--; e.refs == 0 {
			delete(k.m, key)
		}
		k.mu.Unlock()
	}
}

// Open opens the registry whose metadata lives in dataDir, creating it on
// first use. File content goes to store; nil means local files in dataDir.
//
// ctx bounds the schema migration a newer version may need at the first
// open: cancelling it abandons the migration, which leaves the database at
// its old version (see migrate).
func Open(ctx context.Context, dataDir string, store blob.Store) (*Registry, error) {
	return openWithHook(ctx, dataDir, store, nil)
}

// openWithHook is Open, with a hook into the schema migration for tests.
func openWithHook(ctx context.Context, dataDir string, store blob.Store, hook stepHook) (*Registry, error) {
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	if store == nil {
		fs, err := blob.NewFS(dataDir)
		if err != nil {
			return nil, err
		}
		store = fs
	}
	dir := datadir.Dir(dataDir)
	dsn := "file:" + filepath.ToSlash(dir.Database()) +
		"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)" +
		"&_pragma=foreign_keys(1)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	r := &Registry{db: db, blobs: store, now: time.Now, dir: dir}
	if err := r.migrate(ctx, hook); err != nil {
		_ = db.Close()
		return nil, err
	}
	// The database holds every token's hash. SQLite creates it readable by
	// everyone the data directory lets in; the write-ahead log and its
	// index take their mode from the database, so they follow.
	ownerOnly(dir.Database(), dir.Database()+walSuffix, dir.Database()+shmSuffix)
	return r, nil
}

// ownerOnly makes each file that exists readable and writable by its owner
// alone. It is best effort: on Windows, where access is not expressed in
// mode bits, it changes nothing, and a failure is not worth refusing to
// start over.
func ownerOnly(paths ...string) {
	for _, p := range paths {
		_ = os.Chmod(p, 0o600)
	}
}

// Close releases the database.
func (r *Registry) Close() error { return r.db.Close() }

// migrate brings the database to schemaVersion. Each step keeps everything
// the one before it left: versions 1, 2 and 4 only add tables, version 3
// rebuilds one table row for row (typesSchema), and version 5 adds a column
// with a default.
//
// All the steps and the new version number are one transaction, so an
// interrupted migration (a crash, a full disk, a failed step) leaves the
// database as it was, at its old version, and the next start migrates it
// again. Nothing reads the database before migrate has returned.
func (r *Registry) migrate(ctx context.Context, hook stepHook) error {
	var v int
	if err := r.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	if v == schemaVersion {
		return nil
	}
	if v > schemaVersion {
		return fmt.Errorf("data directory was written by a newer version (schema %d)", v)
	}
	steps := migrationSteps()
	// One connection for the whole migration: foreign keys are switched off
	// on it, which SQLite allows only outside a transaction, so that
	// rebuilding a table does not cascade to the rows that point at it.
	// The check at the end proves nothing was left pointing nowhere. The
	// connection gets its foreign keys back before it returns to the pool,
	// or it is discarded.
	conn, err := r.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys = OFF"); err != nil {
		return fmt.Errorf("prepare the schema upgrade: %w", err)
	}
	restored := false
	defer func() {
		if !restored {
			// A connection whose foreign keys could not be turned back on
			// must not be used again.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	if err := migrateSteps(ctx, conn, v, steps[:], hook); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys = ON"); err != nil {
		return fmt.Errorf("finish the schema upgrade: %w", err)
	}
	restored = true
	return nil
}

// migrationSteps is what each version added, in order: index i takes a
// database from version i to version i+1.
//
// A step that has been released never changes, not even in its layout:
// restore compares a snapshot's schema with what these steps write
// (checkSchema), so an edited step would refuse the backups taken before.
// A change is a new step.
func migrationSteps() [schemaVersion]string {
	return [schemaVersion]string{
		schema,
		// Version 2 adds the table for files a revision lists but has not
		// fetched yet.
		pendingSchema,
		// Version 3 makes a repository's type part of its identity.
		typesSchema,
		// Version 4 adds the follow list (follow.go).
		followsSchema,
		// Version 5 records where each revision came from.
		upstreamSchema,
	}
}

// migrateSteps runs the steps that take a database from version from to
// schemaVersion, and records the new version, in one transaction on conn.
func migrateSteps(ctx context.Context, conn *sql.Conn, from int, steps []string, hook stepHook) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for v := from; v < schemaVersion; v++ {
		if _, err := tx.ExecContext(ctx, steps[v]); err != nil {
			return fmt.Errorf("upgrade schema to version %d: %w", v+1, err)
		}
		if hook != nil {
			if err := hook(v + 1); err != nil {
				return fmt.Errorf("upgrade schema to version %d: %w", v+1, err)
			}
		}
	}
	dangling, err := anyRows(ctx, tx, "PRAGMA foreign_key_check")
	if err != nil {
		return fmt.Errorf("check the upgraded schema: %w", err)
	}
	if dangling {
		return errors.New("upgrading the schema would leave rows pointing at nothing; the database was left as it was")
	}
	// A pragma takes no bound parameter; the value is this package's constant.
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
		return err
	}
	return tx.Commit()
}

// anyRows reports whether query returns at least one row.
func anyRows(ctx context.Context, tx *sql.Tx, query string) (bool, error) {
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	found := rows.Next()
	return found, rows.Err()
}

// SetClock makes the registry read the time from now instead of the
// system's clock. It is for tests, which call it before the registry is
// used: a test of what happens as a stored file grows old moves the clock
// instead of waiting. now must be safe to call from several goroutines.
func (r *Registry) SetClock(now func() time.Time) { r.now = now }

// clock reads the time once, as the value and as the text stored for it,
// so what a call returns and what it wrote are the same instant.
func (r *Registry) clock() (time.Time, string) {
	t := r.now().UTC().Round(0)
	return t, t.Format(timeLayout)
}

func (r *Registry) stamp() string {
	_, s := r.clock()
	return s
}

// parseTime reads a timestamp this package stored. One that does not parse
// means the database holds something this package did not write; that is
// reported, not turned into the year 1.
func parseTime(s string) (time.Time, error) {
	t, err := time.Parse(timeLayout, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("the database holds a timestamp that cannot be read, %q: %w", s, err)
	}
	return t, nil
}

// ---- blobs ----

// PutBlob stores the bytes from rd after verifying them against want.
// Storing bytes that are already present replaces the stored copy with the
// verified one (see blob.Store), and refreshes the record.
func (r *Registry) PutBlob(ctx context.Context, rd io.Reader, want blob.Expect) (blob.Info, error) {
	st, err := r.blobs.Stage(ctx, rd, want)
	if err != nil {
		return blob.Info{}, err
	}
	defer st.Discard()
	info := st.Info()

	defer r.locks.lock(info.SHA256)()
	if err := st.Publish(ctx); err != nil {
		return blob.Info{}, err
	}
	// Re-sending a blob refreshes its age, so garbage collection keeps its
	// hands off content a push is about to reference.
	at, now := r.clock()
	_, err = r.db.ExecContext(ctx,
		`INSERT INTO blobs (sha256, size, git_oid, created_at) VALUES (?, ?, ?, ?)
		 ON CONFLICT (sha256) DO UPDATE SET created_at = excluded.created_at`,
		info.SHA256, info.Size, info.GitOID, now)
	if err != nil {
		return blob.Info{}, fmt.Errorf("record blob: %w", err)
	}
	r.awaited.expect(info.SHA256, at.Add(BlobGrace))
	return info, nil
}

// TouchBlob marks a stored blob as just used. A pusher that finds a file
// already stored calls this instead of uploading, which protects the blob
// from garbage collection, and from the deletion of the repository that
// holds it, until the push records its revision.
//
// It does not take the digest's lock, which an upload of the same content
// can hold for as long as the upload lasts; asking must stay quick.
func (r *Registry) TouchBlob(ctx context.Context, digest string) (blob.Info, bool, error) {
	// Against DeleteRepo deciding about this blob: "it is stored" is
	// answered either before that looks, and is seen, or after the blob is
	// gone, and is then "no".
	r.awaited.asking.Lock()
	defer r.awaited.asking.Unlock()
	at, now := r.clock()
	if _, err := r.db.ExecContext(ctx, "UPDATE blobs SET created_at = ? WHERE sha256 = ?", now, digest); err != nil {
		return blob.Info{}, false, err
	}
	info, ok, err := r.StatBlob(ctx, digest)
	if ok {
		r.awaited.expect(digest, at.Add(BlobGrace))
	}
	return info, ok, err
}

// awaiting is the set of blobs a writer is about to reference. A writer
// stores its files, or is told they are already stored, and only then
// records the revision that uses them. In between, a blob can be
// referenced by nothing, or only by a repository that is being deleted.
//
// Garbage collection covers that gap with the blob's age, which every
// write and every "is it stored?" refreshes. Deleting a repository cannot
// use age alone: the content of a repository that was just mirrored or
// pushed is young by definition, and "delete it and mirror it again" is
// how a damaged file is repaired, so those blobs must go at once. What
// separates the two cases is whether the writer finished. So a blob is
// awaited from the moment it is stored or asked about until a revision
// naming it is recorded, or BlobGrace passes, whichever is first, and
// DeleteRepo leaves an awaited blob to garbage collection.
//
// It is kept in memory: one process owns a data directory, and after a
// restart the worst outcome is the one before this existed, a push that
// fails cleanly with "blob has not been uploaded".
type awaiting struct {
	// asking is held while a writer is told whether a blob is stored, and
	// while DeleteRepo checks for a wait and removes the blob's record, so
	// the two never interleave. Both are a couple of quick statements.
	asking sync.Mutex

	mu    sync.Mutex
	until map[string]time.Time
}

// awaitedSweep is how many entries the set may hold before expired ones
// are looked for on the next addition.
const awaitedSweep = 1024

// expect marks digest as awaited until the given time.
func (a *awaiting) expect(digest string, until time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.until == nil {
		a.until = map[string]time.Time{}
	}
	if len(a.until) >= awaitedSweep {
		// Dropped by the time being marked from, which is no later than now.
		now := until.Add(-BlobGrace)
		for d, t := range a.until {
			if !t.After(now) {
				delete(a.until, d)
			}
		}
	}
	a.until[digest] = until
}

// arrived ends the wait for each digest: a revision naming it is recorded.
func (a *awaiting) arrived(digests ...string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, d := range digests {
		delete(a.until, d)
	}
}

// has reports whether digest is still awaited at now.
func (a *awaiting) has(digest string, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	until, ok := a.until[digest]
	return ok && until.After(now)
}

// recorded ends the wait for the content of each file: a revision that
// names it has been recorded.
func (r *Registry) recorded(files []File) {
	digests := make([]string, len(files))
	for i, f := range files {
		digests[i] = f.SHA256
	}
	r.awaited.arrived(digests...)
}

// PresignBlob returns a direct download URL for a blob when the storage
// backend can provide one. ok is false when it cannot.
func (r *Registry) PresignBlob(ctx context.Context, digest string, ttl time.Duration) (string, bool, error) {
	p, can := r.blobs.(blob.Presigner)
	if !can {
		return "", false, nil
	}
	u, err := p.PresignGet(ctx, digest, ttl)
	return u, err == nil, err
}

// Presigns reports whether the storage backend can hand out direct
// download URLs at all, which is when PresignBlob can succeed.
func (r *Registry) Presigns() bool {
	_, can := r.blobs.(blob.Presigner)
	return can
}

// StatBlob reports whether a blob is stored, and its details if so.
func (r *Registry) StatBlob(ctx context.Context, digest string) (blob.Info, bool, error) {
	info := blob.Info{SHA256: digest}
	err := r.db.QueryRowContext(ctx, "SELECT size, git_oid FROM blobs WHERE sha256 = ?", digest).
		Scan(&info.Size, &info.GitOID)
	if errors.Is(err, sql.ErrNoRows) {
		return blob.Info{}, false, nil
	}
	return info, err == nil, err
}

// FindMirroredBlob looks a blob up by the git blob id of its content, among
// the blobs that a mirrored revision already uses.
//
// A git blob id is a SHA-1, and it is how an upstream names the files it
// does not track with LFS. Content that merely has the right id is not
// trusted to stand in for an upstream file: it has to have come from an
// upstream itself. A blob that was only pushed, or is not referenced at
// all, is never returned.
func (r *Registry) FindMirroredBlob(ctx context.Context, oid string, size int64) (blob.Info, bool, error) {
	info := blob.Info{GitOID: oid, Size: size}
	err := r.db.QueryRowContext(ctx,
		`SELECT b.sha256 FROM blobs b WHERE b.git_oid = ? AND b.size = ?
		 AND EXISTS (SELECT 1 FROM files f JOIN commits c ON c.id = f.commit_id
		             WHERE f.sha256 = b.sha256 AND c.source = ?)
		 LIMIT 1`, oid, size, SourceMirror).
		Scan(&info.SHA256)
	if errors.Is(err, sql.ErrNoRows) {
		return blob.Info{}, false, nil
	}
	return info, err == nil, err
}

// OpenBlob opens stored bytes for reading.
func (r *Registry) OpenBlob(ctx context.Context, digest string) (io.ReadSeekCloser, int64, error) {
	return r.blobs.Open(ctx, digest)
}

// GCResult reports what garbage collection removed.
type GCResult struct {
	Blobs int   `json:"blobs"`
	Bytes int64 `json:"bytes"`
}

// BlobGrace is how long a blob is left alone after it was last written or
// asked about, when nothing references it. A push stores its files, or is
// told they are already stored, before it records the revision that
// references them, and this is what keeps them from being removed in
// between. Garbage collection applies it to a blob's age; deleting a
// repository applies it to the blobs a writer has not finished with (see
// awaiting).
const BlobGrace = time.Hour

// cutoff is the stored form of the time minAge ago: a blob last written
// or touched after it is too young to remove.
func (r *Registry) cutoff(minAge time.Duration) string {
	return r.now().Add(-minAge).UTC().Format(timeLayout)
}

// GC removes blobs that no revision references and that were last written
// or touched more than minAge ago. The age guard protects uploads whose
// revision has not been recorded yet; BlobGrace is the age to pass unless
// nothing else is writing.
func (r *Registry) GC(ctx context.Context, minAge time.Duration) (GCResult, error) {
	cutoff := r.cutoff(minAge)
	rows, err := r.db.QueryContext(ctx,
		`SELECT sha256 FROM blobs b
		 WHERE b.created_at <= ? AND NOT EXISTS (SELECT 1 FROM files f WHERE f.sha256 = b.sha256)`, cutoff)
	if err != nil {
		return GCResult{}, err
	}
	digests, err := scanStrings(rows)
	if err != nil {
		return GCResult{}, err
	}
	return r.dropUnreferenced(ctx, digests, cutoff, false)
}

func scanStrings(rows *sql.Rows) ([]string, error) {
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// dropUnreferenced removes each candidate blob that is still unreferenced
// and not newer than cutoff. The check and the removal of the record are
// one statement, made while holding the blob's lock, so a blob that gained
// a reference or was re-uploaded since it was picked is left alone. With
// spareAwaited, so is one a writer has stored or asked about and not yet
// recorded a revision for.
//
// Every candidate is tried. The result counts the blobs that were removed
// from storage, and only those. The error, a *NotFreedError, carries every
// failure, so both can be set: some blobs freed and some that could not be.
func (r *Registry) dropUnreferenced(ctx context.Context, digests []string, cutoff string, spareAwaited bool) (GCResult, error) {
	var res GCResult
	var notFreed NotFreedError
	for _, d := range digests {
		freed, size, err := r.dropBlob(ctx, d, cutoff, spareAwaited, &notFreed)
		if err != nil {
			notFreed.Failures = append(notFreed.Failures, err)
		}
		if freed {
			res.Blobs++
			res.Bytes += size
		}
	}
	if len(notFreed.Failures) > 0 {
		return res, &notFreed
	}
	return res, nil
}

// dropBlob removes one candidate blob, holding its lock throughout, and
// reports whether its bytes are gone from storage.
//
// The record goes first, in the statement that checks the blob is still
// unreferenced: from then on nothing can come to reference the bytes, so
// removing them cannot leave a revision pointing at nothing. If storage
// then refuses to remove them, the record is put back as it was, still
// under the lock. The blob is then what it was before the attempt, stored
// and unreferenced, and the next garbage collection picks it up again;
// without the record nothing would ever look for those bytes.
func (r *Registry) dropBlob(ctx context.Context, digest, cutoff string, spareAwaited bool, notFreed *NotFreedError) (freed bool, size int64, err error) {
	defer r.locks.lock(digest)()
	was, err := r.forget(ctx, digest, cutoff, spareAwaited)
	if errors.Is(err, sql.ErrNoRows) {
		return false, 0, nil // referenced or refreshed in the meantime
	}
	if err != nil {
		return false, 0, fmt.Errorf("forget blob %s: %w", digest, err)
	}
	removeErr := r.blobs.Delete(ctx, digest)
	if removeErr == nil {
		return true, was.size, nil
	}
	// What follows must happen even if the caller has gone away, which may
	// be the very reason the removal failed.
	settle := context.WithoutCancel(ctx)
	// A removal can fail after it took effect (the answer was lost on the
	// way back). A record must not be put back for bytes that are gone: a
	// push would be told they are stored. So look. If storage cannot say,
	// the record is put back: storage that cannot be reached has most
	// likely removed nothing.
	if rc, _, openErr := r.blobs.Open(settle, digest); openErr == nil {
		_ = rc.Close()
	} else if errors.Is(openErr, blob.ErrNotFound) {
		return true, was.size, nil
	}
	notFreed.Stuck++
	if _, err := r.db.ExecContext(settle,
		`INSERT INTO blobs (sha256, size, git_oid, created_at) VALUES (?, ?, ?, ?) ON CONFLICT (sha256) DO NOTHING`,
		digest, was.size, was.gitOID, was.createdAt); err != nil {
		return false, 0, fmt.Errorf("remove blob %s: %w; and its record could not be restored, so no later garbage collection will find it "+
			"and it has to be removed from storage by hand: %w", digest, removeErr, err)
	}
	return false, 0, fmt.Errorf("remove blob %s: %w", digest, removeErr)
}

// ErrBlobsNotFreed reports that an operation was carried out and that
// some of the blobs it left unreferenced could not then be removed. The
// result returned with it stands: for DeleteRepo, the repository is
// deleted. What is left behind is wasted space, never a dangling
// reference, and the registry still has a record of it, so a later garbage
// collection tries again. It arrives as a *NotFreedError.
var ErrBlobsNotFreed = errors.New("some stored files could not be removed")

// NotFreedError is every failure of one run of removing unreferenced blobs.
// errors.Is finds ErrBlobsNotFreed in it, and each failure's own cause.
type NotFreedError struct {
	// Failures has one error per blob that could not be removed, naming it
	// by its digest.
	Failures []error
	// Stuck is how many of those storage refused to remove, as opposed to
	// blobs the database could not be asked about.
	Stuck int
}

func (e *NotFreedError) Error() string {
	return ErrBlobsNotFreed.Error() + ": " + errors.Join(e.Failures...).Error()
}

// Is makes errors.Is(err, ErrBlobsNotFreed) hold.
func (e *NotFreedError) Is(target error) bool { return target == ErrBlobsNotFreed }

// Unwrap returns the failures, so errors.Is and errors.As see their causes.
func (e *NotFreedError) Unwrap() []error { return e.Failures }

// forgotten is the record forget removed, kept so that it can be put back.
type forgotten struct {
	size      int64
	gitOID    string
	createdAt string
}

// forget removes the record of a blob that is unreferenced and not newer
// than cutoff, and returns what it held. The check is part of the statement
// that deletes. It returns sql.ErrNoRows when the blob is to be kept:
// referenced, refreshed since it was picked, or, with spareAwaited, one a
// writer is about to reference. The caller holds the digest's lock.
func (r *Registry) forget(ctx context.Context, digest, cutoff string, spareAwaited bool) (forgotten, error) {
	if spareAwaited {
		r.awaited.asking.Lock()
		defer r.awaited.asking.Unlock()
		if r.awaited.has(digest, r.now()) {
			return forgotten{}, sql.ErrNoRows
		}
	}
	var was forgotten
	err := r.db.QueryRowContext(ctx,
		`DELETE FROM blobs WHERE sha256 = ? AND created_at <= ?
		 AND NOT EXISTS (SELECT 1 FROM files f WHERE f.sha256 = blobs.sha256)
		 RETURNING size, git_oid, created_at`, digest, cutoff).Scan(&was.size, &was.gitOID, &was.createdAt)
	return was, err
}

// ---- tokens ----

// Role is what a token allows. The zero value allows nothing.
type Role string

// Roles, weakest first. Each allows everything the one before it does.
const (
	RoleRead  Role = "read"
	RoleWrite Role = "write"
	RoleAdmin Role = "admin"
)

// rank orders the roles; 0 is no role at all.
func (r Role) rank() int {
	switch r {
	case RoleRead:
		return 1
	case RoleWrite:
		return 2
	case RoleAdmin:
		return 3
	}
	return 0
}

// valid reports whether r is one of the roles.
func (r Role) valid() bool { return r.rank() > 0 }

// Allows reports whether a token with role r may do what needs at least
// minimum. No role, and a name that is not a role, allow nothing.
func (r Role) Allows(minimum Role) bool {
	return r.valid() && minimum.valid() && r.rank() >= minimum.rank()
}

// Limits on what a token may be called and how short its secret may be.
const (
	maxTokenName    = 64
	minTokenSecret  = 16
	tokenSecretSize = 24 // random bytes in a minted secret, before hex
)

// Token is an access token's record. The secret itself is never stored.
type Token struct {
	Name      string    `json:"name"`
	Role      Role      `json:"role"`
	CreatedAt time.Time `json:"created_at"`
	// Fingerprint tells this token apart from any other that has had or
	// will have its name: it is the stored hash of its secret, set by
	// Authenticate and Token. A token revoked and created again under the
	// same name has another one, where its row id may be the same (SQLite
	// reuses the highest id once it is freed). It is never encoded.
	Fingerprint string `json:"-"`
}

func hashToken(secret string) string {
	return kit.SHA256Hex(secret)
}

// CreateToken mints a token and returns its secret, which is shown once.
func (r *Registry) CreateToken(ctx context.Context, name string, role Role) (string, error) {
	buf := make([]byte, tokenSecretSize)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	secret := "md_" + hex.EncodeToString(buf)
	return secret, r.SetToken(ctx, name, role, secret, false)
}

// SetToken records secret under name. With replace, an existing token of
// that name is overwritten; this is how a configured admin token is applied.
func (r *Registry) SetToken(ctx context.Context, name string, role Role, secret string, replace bool) error {
	if name == "" || len(name) > maxTokenName {
		return fmt.Errorf("%w: token name must be 1-%d characters", ErrInvalid, maxTokenName)
	}
	// Tokens already recorded keep their names; they can still be listed
	// and revoked.
	if hasControl(name) {
		return fmt.Errorf("%w: token name %q contains a control character", ErrInvalid, name)
	}
	if !role.valid() {
		return fmt.Errorf("%w: role must be read, write or admin", ErrInvalid)
	}
	if len(secret) < minTokenSecret {
		return fmt.Errorf("%w: token must be at least %d characters", ErrInvalid, minTokenSecret)
	}
	hash := hashToken(secret)
	if replace {
		_, err := r.db.ExecContext(ctx,
			`INSERT INTO tokens (name, hash, role, created_at) VALUES (?, ?, ?, ?)
			 ON CONFLICT (name) DO UPDATE SET hash = excluded.hash, role = excluded.role`,
			name, hash, role, r.stamp())
		return err
	}
	// A name or a secret that is already taken inserts nothing. Any other
	// failure is the database's and is returned as it is: a busy or broken
	// database is not "already exists".
	res, err := r.db.ExecContext(ctx,
		`INSERT INTO tokens (name, hash, role, created_at) VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING`,
		name, hash, role, r.stamp())
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 1 {
		return err
	}
	var named bool
	if err := r.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM tokens WHERE name = ?)", name).Scan(&named); err != nil {
		return err
	}
	if named {
		return fmt.Errorf("%w: a token named %q already exists", ErrConflict, name)
	}
	return fmt.Errorf("%w: that secret is already another token's; choose a different one for %q", ErrConflict, name)
}

// Authenticate returns the token record for a presented secret. ok is
// false when no token has that secret, which is not an error; an error
// means the database could not answer, and says nothing about the secret.
func (r *Registry) Authenticate(ctx context.Context, secret string) (tok Token, ok bool, err error) {
	if secret == "" {
		return Token{}, false, nil
	}
	t := Token{Fingerprint: hashToken(secret)}
	var created string
	err = r.db.QueryRowContext(ctx, "SELECT name, role, created_at FROM tokens WHERE hash = ?", t.Fingerprint).
		Scan(&t.Name, &t.Role, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return Token{}, false, nil
	}
	if err != nil {
		return Token{}, false, err
	}
	if t.CreatedAt, err = parseTime(created); err != nil {
		return Token{}, false, err
	}
	return t, true, nil
}

// Token returns the record of the token called name, or ErrTokenNotFound.
func (r *Registry) Token(ctx context.Context, name string) (Token, error) {
	t := Token{Name: name}
	var created string
	err := r.db.QueryRowContext(ctx, "SELECT role, created_at, hash FROM tokens WHERE name = ?", name).Scan(&t.Role, &created, &t.Fingerprint)
	if errors.Is(err, sql.ErrNoRows) {
		return Token{}, fmt.Errorf("%w: %s", ErrTokenNotFound, name)
	}
	if err != nil {
		return Token{}, err
	}
	if t.CreatedAt, err = parseTime(created); err != nil {
		return Token{}, err
	}
	return t, nil
}

// ListTokens returns every token record, oldest first.
func (r *Registry) ListTokens(ctx context.Context) ([]Token, error) {
	rows, err := r.db.QueryContext(ctx, "SELECT name, role, created_at FROM tokens ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []Token{}
	for rows.Next() {
		var t Token
		var created string
		if err := rows.Scan(&t.Name, &t.Role, &created); err != nil {
			return nil, err
		}
		if t.CreatedAt, err = parseTime(created); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// RevokeToken deletes a token by name.
func (r *Registry) RevokeToken(ctx context.Context, name string) error {
	res, err := r.db.ExecContext(ctx, "DELETE FROM tokens WHERE name = ?", name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: %s", ErrTokenNotFound, name)
	}
	return nil
}

// ---- stats ----

// Stats summarises what the registry holds. LogicalBytes counts every file
// in every revision; StoredBytes counts each distinct blob once.
type Stats struct {
	Repos        int   `json:"repos"`
	Revisions    int   `json:"revisions"`
	Blobs        int   `json:"blobs"`
	StoredBytes  int64 `json:"stored_bytes"`
	LogicalBytes int64 `json:"logical_bytes"`
}

// Stats returns registry-wide totals.
func (r *Registry) Stats(ctx context.Context) (Stats, error) {
	var s Stats
	err := r.db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM repos),
		(SELECT COUNT(*) FROM commits),
		(SELECT COUNT(*) FROM blobs),
		(SELECT COALESCE(SUM(size), 0) FROM blobs),
		(SELECT COALESCE(SUM(size), 0) FROM files)`).
		Scan(&s.Repos, &s.Revisions, &s.Blobs, &s.StoredBytes, &s.LogicalBytes)
	return s, err
}
