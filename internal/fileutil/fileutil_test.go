package fileutil

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCheckCaseCollision(t *testing.T) {
	seen := make(map[string]string)
	if err := CheckCaseCollision(seen, `dir\Foo`); err != nil {
		t.Fatalf("first registration failed: %v", err)
	}
	err := CheckCaseCollision(seen, `dir\foo`)
	if err == nil {
		t.Fatal("case collision was not detected")
	}
	// Repeating the exact same path stays allowed (rebuilds revisit entries).
	if err := CheckCaseCollision(seen, `dir\Foo`); err != nil {
		t.Fatalf("identical path rejected: %v", err)
	}
	// A failed registration must not overwrite the recorded path: the
	// original form still passes, the colliding form still fails.
	if err := CheckCaseCollision(seen, `dir\Foo`); err != nil {
		t.Fatalf("original form rejected after a collision: %v", err)
	}
	if err := CheckCaseCollision(seen, `dir\foo`); err == nil {
		t.Fatal("colliding form accepted after its first rejection")
	}
}

func TestCopyBufRoundTrip(t *testing.T) {
	bufp := GetCopyBuf()
	if len(*bufp) != copyBufSize {
		t.Fatalf("buffer size = %d, want %d", len(*bufp), copyBufSize)
	}
	PutCopyBuf(bufp)
	again := GetCopyBuf()
	if len(*again) != copyBufSize {
		t.Fatalf("pooled buffer resized to %d", len(*again))
	}
	PutCopyBuf(again)
	// Undersized and nil buffers must be dropped, not pooled.
	small := make([]byte, 16)
	PutCopyBuf(&small)
	PutCopyBuf(nil)
}

func TestSameFileMetadata(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a")
	if err := os.WriteFile(a, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	fi1, err := os.Stat(a)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	if err := os.WriteFile(a, []byte("data2"), 0o600); err != nil {
		t.Fatal(err)
	}
	fi2, err := os.Stat(a)
	if err != nil {
		t.Fatal(err)
	}
	if SameFileMetadata(fi1, fi2) {
		t.Fatal("changed content still reported as same metadata")
	}
	if !SameFileMetadata(fi2, fi2) {
		t.Fatal("identical stat not reported as same metadata")
	}
	other := filepath.Join(dir, "b")
	if err := os.WriteFile(other, []byte("data2"), 0o600); err != nil {
		t.Fatal(err)
	}
	fi3, err := os.Stat(other)
	if err != nil {
		t.Fatal(err)
	}
	if SameFileMetadata(fi2, fi3) {
		t.Fatal("different files with equal metadata reported as same")
	}
}
