// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"fmt"
	"math/bits"
	"testing"

	"github.com/model-delivery/registry/internal/registry"
)

func TestPathIndexFindsFilesAndDirectories(t *testing.T) {
	t.Parallel()
	// In path order. "a.b/x" sorts before "a/y": '.' comes before '/'.
	x := &pathIndex{files: []registry.File{
		{Path: "a.b/x"}, {Path: "a/b/c.txt"}, {Path: "a/y"}, {Path: "config.json"}, {Path: "configs-old/z"},
	}}
	tests := []struct {
		path          string
		isFile, isDir bool
	}{
		{"config.json", true, false},
		{"a/y", true, false},
		{"a", false, true},
		{"a/b", false, true},
		{"a.b", false, true},
		{"configs-old", false, true},
		{"config", false, false},  // a prefix of a file's name, not a directory
		{"configs", false, false}, // the same, of a directory's name
		{"a/b/c", false, false},
		{"zzz", false, false},
		{"", false, false},
	}
	for _, tc := range tests {
		f, isFile, isDir := x.find(tc.path)
		if isFile != tc.isFile || isDir != tc.isDir || (isFile && f.Path != tc.path) {
			t.Errorf("find(%q) = %q, file %v, directory %v; want file %v, directory %v", tc.path, f.Path, isFile, isDir, tc.isFile, tc.isDir)
		}
	}
}

// Looking up many paths in a revision of many files costs about paths
// times the log of files, not paths times files. The work is counted, not
// timed.
func TestPathIndexWorkGrowsWithTheLogOfTheFiles(t *testing.T) {
	t.Parallel()
	const nFiles, nPaths = 100_000, maxPathsInfo
	files := make([]registry.File, nFiles)
	for i := range files {
		files[i].Path = fmt.Sprintf("data/shard-%06d.parquet", i)
	}
	x := &pathIndex{files: files}
	for i := range nPaths {
		// Not there, and sharing a long prefix with every file: the case a
		// scan of the files would pay for in full.
		if _, isFile, isDir := x.find(fmt.Sprintf("data/shard-%06d", i)); isFile || isDir {
			t.Fatalf("found a path that is not there")
		}
	}
	// Two binary searches per path, each at most log2(files)+1 probes.
	limit := nPaths * 2 * (bits.Len(nFiles) + 1)
	if x.probes > limit {
		t.Fatalf("%d paths among %d files took %d comparisons; want at most %d (a scan would take %d)", nPaths, nFiles, x.probes, limit, nPaths*nFiles)
	}
}
