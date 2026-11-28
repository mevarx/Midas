// Package fileutil holds the file-copy safety primitives shared by the
// mover and the backup manager: the copy buffer pool, case-collision
// detection, and source-stability metadata comparison. The behavior of
// these primitives is load-bearing for data safety; change them only with
// both packages' tests in view.
package fileutil

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const copyBufSize = 1 << 20

// copyBufPool recycles copy/hash buffers so a large tree does not churn
// one megabyte per file. Buffers are returned before the function that
// took them exits, so no pool entry can alias live data.
var copyBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, copyBufSize)
		return &buf
	},
}

func GetCopyBuf() *[]byte { return copyBufPool.Get().(*[]byte) }

func PutCopyBuf(buf *[]byte) {
	if buf == nil || cap(*buf) < copyBufSize {
		return
	}
	*buf = (*buf)[:copyBufSize]
	copyBufPool.Put(buf)
}

// CheckCaseCollision records rel (slash-separated by the caller) in seen
// and reports a collision when a different source path already folded to
// the same case-insensitive key. Every entry type is registered
// (directories, links, regular files) because each creates a destination
// name. Repeating the exact same path is allowed: rebuilds revisit
// identical entries.
func CheckCaseCollision(seen map[string]string, rel string) error {
	slash := filepath.ToSlash(rel)
	key := strings.ToLower(slash)
	if other, ok := seen[key]; ok && other != slash {
		return fmt.Errorf("case collision between %q and %q", other, slash)
	}
	seen[key] = slash
	return nil
}

// SameFileMetadata reports whether two Stat results still describe the
// same file with the same size and modification time. Both copy paths use
// it to detect a source that changed while it was being read.
func SameFileMetadata(a, b os.FileInfo) bool {
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}
