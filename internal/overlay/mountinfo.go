/*
Copyright 2026 scclabs.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package overlay

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"sync"
)

// MountEntry is one parsed line of /proc/self/mountinfo.
type MountEntry struct {
	MountID  int
	ParentID int
	Target   string
	Options  string
	FSType   string
}

var mountInfoReaderPool = sync.Pool{
	New: func() any {
		return bufio.NewReaderSize(nil, 16*1024)
	},
}

// DirectChildMountsFromReader scans a mountinfo stream and returns the topmost
// rootfs MountID and all direct child mounts without allocating MountEntry structs
// or strings for unrelated host/pod mounts.
func DirectChildMountsFromReader(r io.Reader, rootfs string) (int, []MountEntry, error) {
	rootfs = strings.TrimSuffix(rootfs, "/")
	prefix := rootfs + "/"

	rootfsID := -1
	var candidatesBuf [8]MountEntry
	candidates := candidatesBuf[:0]

	err := scanMountInfoLines(r, func(line []byte) error {
		mountID, parentID, targetRaw, optionsRaw, fsTypeRaw, err := splitMountInfoFields(line)
		if err != nil {
			return err
		}
		// Fast path: if targetRaw contains no backslash, compare directly against
		// rootfs/prefix without any string allocation.
		var target string
		if bytes.IndexByte(targetRaw, '\\') < 0 {
			if string(targetRaw) == rootfs {
				rootfsID = mountID
				return nil
			}
			if !hasPrefixBytes(targetRaw, rootfs, '/') {
				return nil
			}
			target = string(targetRaw)
		} else {
			target = unescapeMountBytes(targetRaw)
			if target == rootfs {
				rootfsID = mountID
				return nil
			}
			if !strings.HasPrefix(target, prefix) {
				return nil
			}
		}
		if strings.IndexByte(target, 0) >= 0 {
			return fmt.Errorf("mountinfo target contains NUL byte")
		}
		candidates = append(candidates, MountEntry{
			MountID:  mountID,
			ParentID: parentID,
			Target:   target,
			Options:  string(optionsRaw),
			FSType:   string(fsTypeRaw),
		})
		return nil
	})
	if err != nil {
		return -1, nil, err
	}
	if rootfsID < 0 {
		return -1, nil, fmt.Errorf("rootfs mount %q not found in mountinfo", rootfs)
	}

	// Keep direct children of the active topmost rootfsID, in mount order.
	children := candidates[:0]
	for _, c := range candidates {
		if c.ParentID == rootfsID {
			children = append(children, c)
		}
	}
	children = dropShadowedMounts(children, rootfs)
	slices.SortStableFunc(children, func(a, b MountEntry) int {
		return strings.Compare(a.Target, b.Target)
	})
	return rootfsID, children, nil
}

// MountPointForPathFromReader scans a mountinfo stream and returns the deepest
// mount target that equals targetPath or is an ancestor directory of it.
func MountPointForPathFromReader(r io.Reader, targetPath string) (string, error) {
	clean := cleanAbsPath(targetPath)
	best := ""
	err := scanMountInfoLines(r, func(line []byte) error {
		_, _, targetRaw, _, _, err := splitMountInfoFields(line)
		if err != nil {
			return err
		}
		var target string
		if bytes.IndexByte(targetRaw, '\\') < 0 {
			target = string(targetRaw)
		} else {
			target = unescapeMountBytes(targetRaw)
		}
		if target == "" || strings.IndexByte(target, 0) >= 0 {
			return nil
		}
		if target == clean || isPathWithin(clean, target) {
			if len(target) > len(best) {
				best = target
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if best == "" {
		return "/", nil
	}
	return best, nil
}

// dropShadowedMounts removes direct children that are no longer reachable by
// path: a mount whose target (or an ancestor directory of it below rootfs) was
// mounted over later in mountinfo order is hidden, and MS_MOVE on its path
// would hit the covering mount instead (EINVAL). Hidden mounts are invisible
// to the container anyway, so they are skipped. Runs in O(n * depth).
func dropShadowedMounts(children []MountEntry, rootfs string) []MountEntry {
	if len(children) < 2 {
		return children
	}
	last := make(map[string]int, len(children))
	for i, c := range children {
		last[c.Target] = i
	}
	out := children[:0]
	for i, c := range children {
		shadowed := last[c.Target] > i
		for anc := c.Target; !shadowed; {
			idx := strings.LastIndexByte(anc, '/')
			if idx <= len(rootfs) {
				break
			}
			anc = anc[:idx]
			if j, ok := last[anc]; ok && j > i {
				shadowed = true
			}
		}
		if !shadowed {
			out = append(out, c)
		}
	}
	return out
}

func hasPrefixBytes(b []byte, prefix string, sep byte) bool {
	if len(b) <= len(prefix) || b[len(prefix)] != sep {
		return false
	}
	return string(b[:len(prefix)]) == prefix
}

func scanMountInfoLines(r io.Reader, fn func(line []byte) error) error {
	br := mountInfoReaderPool.Get().(*bufio.Reader)
	br.Reset(r)
	defer func() {
		br.Reset(nil)
		mountInfoReaderPool.Put(br)
	}()

	var overflow []byte
	lineNo := 0
	for {
		frag, err := br.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			overflow = append(overflow[:0], frag...)
			for errors.Is(err, bufio.ErrBufferFull) {
				frag, err = br.ReadSlice('\n')
				overflow = append(overflow, frag...)
				if len(overflow) > 1024*1024 {
					return fmt.Errorf("mountinfo line %d exceeds 1MiB", lineNo+1)
				}
			}
			frag = overflow
		}

		if len(frag) > 0 {
			lineNo++
			trimmed := trimASCIISpace(frag)
			if len(trimmed) > 0 {
				if parseErr := fn(trimmed); parseErr != nil {
					return fmt.Errorf("mountinfo line %d: %w", lineNo, parseErr)
				}
			}
		}

		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("read mountinfo: %w", err)
		}
	}
}

func trimASCIISpace(b []byte) []byte {
	start := 0
	for start < len(b) && isASCIISpace(b[start]) {
		start++
	}
	end := len(b)
	for end > start && isASCIISpace(b[end-1]) {
		end--
	}
	return b[start:end]
}

func isASCIISpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f'
}

func nextToken(b []byte, pos int) (tok []byte, nextPos int, ok bool) {
	for pos < len(b) && isASCIISpace(b[pos]) {
		pos++
	}
	if pos >= len(b) {
		return nil, pos, false
	}
	start := pos
	for pos < len(b) && !isASCIISpace(b[pos]) {
		pos++
	}
	return b[start:pos], pos, true
}

func splitMountInfoFields(line []byte) (mountID, parentID int, target, options, fsType []byte, err error) {
	pos := 0
	f0, pos, ok := nextToken(line, pos)
	if !ok {
		return 0, 0, nil, nil, nil, fmt.Errorf("malformed mountinfo line: %q", line)
	}
	f1, pos, ok := nextToken(line, pos)
	if !ok {
		return 0, 0, nil, nil, nil, fmt.Errorf("malformed mountinfo line: %q", line)
	}
	// Skip fields 2 (major:minor) and 3 (root).
	if _, pos, ok = nextToken(line, pos); !ok {
		return 0, 0, nil, nil, nil, fmt.Errorf("malformed mountinfo line: %q", line)
	}
	if _, pos, ok = nextToken(line, pos); !ok {
		return 0, 0, nil, nil, nil, fmt.Errorf("malformed mountinfo line: %q", line)
	}
	f4, pos, ok := nextToken(line, pos)
	if !ok {
		return 0, 0, nil, nil, nil, fmt.Errorf("malformed mountinfo line: %q", line)
	}
	f5, pos, ok := nextToken(line, pos)
	if !ok {
		return 0, 0, nil, nil, nil, fmt.Errorf("malformed mountinfo line: %q", line)
	}

	// Scan optional fields until the "-" separator.
	foundSep := false
	for {
		tok, next, has := nextToken(line, pos)
		if !has {
			break
		}
		pos = next
		if len(tok) == 1 && tok[0] == '-' {
			foundSep = true
			break
		}
	}
	if !foundSep {
		return 0, 0, nil, nil, nil, fmt.Errorf("malformed mountinfo line: %q", line)
	}
	fsTypeTok, _, ok := nextToken(line, pos)
	if !ok {
		return 0, 0, nil, nil, nil, fmt.Errorf("malformed mountinfo line: %q", line)
	}

	mountID = parsePosIntBytes(f0)
	parentID = parsePosIntBytes(f1)
	if mountID < 0 || parentID < 0 {
		return 0, 0, nil, nil, nil, fmt.Errorf("malformed mountinfo line IDs: %q", line)
	}
	return mountID, parentID, f4, f5, fsTypeTok, nil
}

func parsePosIntBytes(b []byte) int {
	if len(b) == 0 {
		return -1
	}
	n := 0
	for _, c := range b {
		if c < '0' || c > '9' {
			return -1
		}
		d := int(c - '0')
		if n > (math.MaxInt-d)/10 {
			return -1
		}
		n = n*10 + d
	}
	return n
}

func unescapeMountBytes(b []byte) string {
	if bytes.IndexByte(b, '\\') < 0 {
		return string(b)
	}
	var sb strings.Builder
	sb.Grow(len(b))
	for i := 0; i < len(b); i++ {
		if b[i] == '\\' && i+3 < len(b) && isOctal(b[i+1]) && isOctal(b[i+2]) && isOctal(b[i+3]) {
			v := int(b[i+1]-'0')<<6 | int(b[i+2]-'0')<<3 | int(b[i+3]-'0')
			sb.WriteByte(byte(v))
			i += 3
			continue
		}
		sb.WriteByte(b[i])
	}
	return sb.String()
}

func isOctal(c byte) bool { return c >= '0' && c <= '7' }
