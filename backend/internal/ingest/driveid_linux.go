package ingest

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// driveID identifies the drive dir is on and the folder of it that dir shows,
// so it changes when a drive is mounted there or goes away. Some file systems
// have no lasting number: a drive can get another ID by a restart.
func driveID(dir string) (string, error) {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(dir, &fs); err != nil {
		return "", err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return "", err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", nil
	}
	return fmt.Sprintf("%08x%08x:%d", uint32(fs.Fsid.X__val[0]), uint32(fs.Fsid.X__val[1]), st.Ino), nil
}

// mountsBelow lists the folders below root that something is mounted on.
func mountsBelow(root string) []string {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil
	}
	if abs, err = filepath.EvalSymlinks(abs); err != nil {
		return nil
	}
	var out []string
	for line := range strings.Lines(string(data)) {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		if rel, ok := strings.CutPrefix(unescapeMount.Replace(fields[4]), folderPrefix(abs)); ok && rel != "" {
			out = append(out, filepath.Join(root, rel))
		}
	}
	return out
}

// The kernel writes these characters of a path as octal numbers.
var unescapeMount = strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
