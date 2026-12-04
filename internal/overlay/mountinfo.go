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
	"fmt"
	"io"
	"slices"
	"strings"
)

// MountEntry is one parsed line of /proc/self/mountinfo.
type MountEntry struct {
	MountID  int
	ParentID int
	Target   string
	Options  string
	FSType   string
}

// ParseMountInfo parses proc(5) mountinfo entries.
func ParseMountInfo(r io.Reader) ([]MountEntry, error) {
	var entries []MountEntry
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		entry, err := parseMountInfoLine(line)
		if err != nil {
			return nil, fmt.Errorf("mountinfo line %d: %w", lineNo, err)
		}
		entries = append(entries, entry)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read mountinfo: %w", err)
	}
	return entries, nil
}

func parseMountInfoLine(line string) (MountEntry, error) {
	fields := strings.Fields(line)
	sep := slices.Index(fields, "-")
	if sep < 6 || len(fields) < sep+2 {
		return MountEntry{}, fmt.Errorf("malformed mountinfo line: %q", line)
	}
	return MountEntry{
		MountID:  parsePosInt(fields[0]),
		ParentID: parsePosInt(fields[1]),
		Target:   unescapeMountPath(fields[4]),
		Options:  fields[5],
		FSType:   fields[sep+1],
	}, nil
}

func parsePosInt(s string) int {
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return -1
		}
		n = n*10 + int(r-'0')
	}
	return n
}

func unescapeMountPath(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) && isOctal(s[i+1]) && isOctal(s[i+2]) && isOctal(s[i+3]) {
			v := int(s[i+1]-'0')<<6 | int(s[i+2]-'0')<<3 | int(s[i+3]-'0')
			b.WriteByte(byte(v))
			i += 3
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func isOctal(c byte) bool { return c >= '0' && c <= '7' }

// DirectChildMounts finds the topmost mount entry at rootfs and returns every
// mount whose ParentID equals that rootfs MountID (i.e. direct children mounted
// onto rootfs). Moving each direct child with MS_MOVE automatically carries its
// own submounts (e.g. /dev/pts, /dev/shm, /proc/driver/nvidia) along intact.
func DirectChildMounts(entries []MountEntry, rootfs string) (int, []MountEntry, error) {
	rootfs = strings.TrimSuffix(rootfs, "/")
	rootfsID := -1
	for _, e := range entries {
		if e.Target == rootfs {
			// Take the last entry so stacked mounts resolve to the active top mount.
			rootfsID = e.MountID
		}
	}
	if rootfsID < 0 {
		return -1, nil, fmt.Errorf("rootfs mount %q not found in mountinfo", rootfs)
	}

	prefix := rootfs + "/"
	var children []MountEntry
	for _, e := range entries {
		if e.ParentID == rootfsID && strings.HasPrefix(e.Target, prefix) {
			children = append(children, e)
		}
	}
	slices.SortStableFunc(children, func(a, b MountEntry) int {
		return strings.Compare(a.Target, b.Target)
	})
	return rootfsID, children, nil
}
