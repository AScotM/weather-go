package main

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMissingFields(t *testing.T) {
	if requireCurrentFields([]byte(`{"current":{"temp":0}}`), "temp") != nil {
		t.Fatal("zero rejected")
	}
	if requireCurrentFields([]byte(`{"current":{"temp":null}}`), "temp") == nil {
		t.Fatal("null accepted")
	}
}
func TestMalformedFloat(t *testing.T) {
	if !math.IsNaN(parseStringFloat("bad")) {
		t.Fatal("invalid value accepted")
	}
}
func TestLimit(t *testing.T) {
	if _, err := readLimited(strings.NewReader(strings.Repeat("x", maximumResponseBytes+1))); err == nil {
		t.Fatal("oversized response accepted")
	}
}
func TestCacheClear(t *testing.T) {
	dir := t.TempDir()
	keep := filepath.Join(dir, "notes.json")
	os.WriteFile(keep, []byte("test"), 0600)
	if err := clearOwnedCache(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatal(err)
	}
}
