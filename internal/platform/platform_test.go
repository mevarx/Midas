package platform

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestDirectoryLinkRemovalPreservesDestination(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "destination")
	link := filepath.Join(root, "original")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(target, "data")
	if err := os.WriteFile(data, []byte("preserve"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Current().CreateLink(link, target); err != nil {
		t.Skipf("directory links unavailable: %v", err)
	}
	got, isLink, err := Current().ReadLink(link)
	if err != nil || !isLink || !SamePath(got, target) {
		t.Fatalf("ReadLink = %q, %v, %v", got, isLink, err)
	}
	if err := Current().RemoveLink(link); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Fatalf("link remains after removal: %v", err)
	}
	if got, err := os.ReadFile(data); err != nil || string(got) != "preserve" {
		t.Fatalf("removing link changed destination: %q, %v", got, err)
	}
}

func TestCreateLinkRejectsExistingDirectoryWithoutChangingIt(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target")
	link := filepath.Join(root, "existing")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(link, 0o700); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(link, "user")
	if err := os.WriteFile(data, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Current().CreateLink(link, target); err == nil {
		t.Fatal("link creation overwrote an existing directory")
	}
	if got, err := os.ReadFile(data); err != nil || string(got) != "keep" {
		t.Fatalf("existing directory changed: %q, %v", got, err)
	}
}

func TestResolvePathFollowsDirectoryLink(t *testing.T) {
	root := t.TempDir()
	external := t.TempDir()
	link := filepath.Join(root, "linked")
	if err := Current().CreateLink(link, external); err != nil {
		t.Skipf("directory links unavailable: %v", err)
	}
	got, err := Current().ResolvePath(filepath.Join(link, "state"))
	if err != nil {
		t.Fatal(err)
	}
	want, err := Current().ResolvePath(filepath.Join(external, "state"))
	if err != nil {
		t.Fatal(err)
	}
	if !SamePath(got, want) {
		t.Fatalf("ResolvePath = %q, want %q", got, want)
	}
}

func TestIsRealDirectoryRejectsDirectoryLink(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	if !IsRealDirectory(real) {
		t.Fatal("real directory was rejected")
	}
	link := filepath.Join(root, "linked")
	if err := Current().CreateLink(link, real); err != nil {
		t.Skipf("directory links unavailable: %v", err)
	}
	if IsRealDirectory(link) {
		t.Fatal("directory link was accepted as a real directory")
	}
	if !IsDirectoryLink(link) {
		t.Fatal("directory link target was not recognized as a directory")
	}
}

// TestPathInsideAndOverlaps pins the lexical rules of the vault-overlap
// guard shared by move, plan, manifest and journal validation.
func TestPathInsideAndOverlaps(t *testing.T) {
	if runtime.GOOS == "windows" {
		cases := []struct {
			child, parent string
			want          bool
		}{
			{`C:\v\apps\a`, `C:\v`, true},
			{`C:\v`, `C:\v`, true}, // equal counts as inside: overlap guard refuses it
			{`C:\V\APPS`, `c:\v`, true},
			{`C:\v\..`, `C:\v`, false},
			{`C:\other\a`, `C:\v`, false},
			// Cross-volume: Midas's primary layout (vault on another
			// drive) must never read as overlapping.
			{`D:\vault\apps\a`, `C:\v`, false},
			{`C:\v`, `D:\vault`, false},
			{`\\server\share\a`, `C:\v`, false},
		}
		for _, tc := range cases {
			if got := PathInside(tc.child, tc.parent); got != tc.want {
				t.Errorf("PathInside(%q, %q) = %t, want %t", tc.child, tc.parent, got, tc.want)
			}
		}
		if !PathOverlaps(`C:\v`, `C:\v\apps\a`) {
			t.Error("PathOverlaps did not detect parent inside child")
		}
		if PathOverlaps(`C:\v\a`, `D:\v\a`) {
			t.Error("PathOverlaps flagged cross-volume paths")
		}
		return
	}
	// POSIX: no volume names; plain nesting rules.
	if !PathInside("/v/apps/a", "/v") || !PathInside("/v", "/v") {
		t.Error("nested or equal paths were not inside")
	}
	if PathInside("/v/..", "/v") || PathInside("/other/a", "/v") {
		t.Error("escaping or unrelated paths reported inside")
	}
	if !PathOverlaps("/v/a", "/v/a/b") || !PathOverlaps("/v/a", "/v/a") {
		t.Error("PathOverlaps missed nesting or equality")
	}
	if PathOverlaps("/v/a", "/v/b") {
		t.Error("PathOverlaps flagged sibling paths")
	}
}
