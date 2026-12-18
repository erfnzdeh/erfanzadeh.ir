package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSaveJSONRoundTripLeavesNoTemp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".downloads.json")

	saveJSON(path, map[string]int{"a.zip": 3})
	saveJSON(path, map[string]int{"a.zip": 4, "b.zip": 1})

	got := map[string]int{}
	loadJSON(path, &got)
	if got["a.zip"] != 4 || got["b.zip"] != 1 || len(got) != 2 {
		t.Fatalf("round trip = %v", got)
	}
	left, _ := filepath.Glob(filepath.Join(dir, "*.tmp-*"))
	if len(left) != 0 {
		t.Fatalf("temp files left behind: %v", left)
	}
}

// A truncated counters file must not be silently replaced by an empty map on
// the next save; the old bytes are kept next to it for recovery.
func TestLoadJSONMovesCorruptFileAside(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".downloads.json")
	if err := os.WriteFile(path, []byte(`{"a.zip": 96821`), 0644); err != nil {
		t.Fatal(err)
	}

	s := &server{countsFile: path}
	s.loadCounts()
	if len(s.counts) != 0 {
		t.Fatalf("counts = %v, want empty", s.counts)
	}
	s.counts["new.zip"] = 1
	s.saveCounts()

	aside, _ := filepath.Glob(path + ".corrupt-*")
	if len(aside) != 1 {
		t.Fatalf("corrupt file not preserved, found %v", aside)
	}
	kept, _ := os.ReadFile(aside[0])
	if string(kept) != `{"a.zip": 96821` {
		t.Fatalf("preserved bytes = %q", kept)
	}
}

func TestLoadJSONMissingFileIsEmpty(t *testing.T) {
	s := &server{ipsFile: filepath.Join(t.TempDir(), "nope.json")}
	s.loadIPs()
	if s.ips == nil || len(s.ips) != 0 {
		t.Fatalf("ips = %v, want empty non-nil map", s.ips)
	}
}
