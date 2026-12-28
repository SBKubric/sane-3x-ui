//go:build linux && !android

package labconfig

import (
	"io"
	"os"
	"strings"
	"syscall"
)

const (
	maxFileSize = 64 << 10
	// O_PATH is a Linux flag not exported by syscall on all architectures.
	oPath    = 0x200000
	dirFlags = oPath | syscall.O_DIRECTORY | syscall.O_NOFOLLOW | syscall.O_CLOEXEC
)

func readLab(dir string) (labFiles, error) {
	uid := uint32(os.Getuid())
	fd, ok := openDir(dir, uid)
	if !ok {
		return labFiles{}, errDirectory
	}
	defer syscall.Close(fd)

	var files labFiles
	for _, input := range []struct {
		name string
		data *[]byte
	}{
		{"server.crt", &files.cert},
		{"server.key", &files.key},
		{"client-ca.crt", &files.clientCA},
		{"bindings.json", &files.bindings},
	} {
		data, ok := readFile(fd, input.name, uid)
		if !ok {
			return labFiles{}, errFile
		}
		*input.data = data
	}
	return files, nil
}

func openDir(path string, uid uint32) (int, bool) {
	if !strings.HasPrefix(path, "/") || strings.Trim(path, "/") == "" {
		return -1, false
	}
	fd, err := syscall.Open("/", dirFlags, 0)
	if err != nil {
		return -1, false
	}
	// Anchor each component before opening the next one. In particular, do
	// not clean the path: it could hide a symlink followed by "..".
	for part := range strings.SplitSeq(path, "/") {
		switch part {
		case "":
			continue
		case ".", "..":
			_ = syscall.Close(fd)
			return -1, false
		}
		next, err := syscall.Openat(fd, part, dirFlags, 0)
		_ = syscall.Close(fd)
		if err != nil {
			return -1, false
		}
		fd = next
	}
	var st syscall.Stat_t
	if syscall.Fstat(fd, &st) != nil || st.Uid != uid || st.Mode&07777 != 0700 {
		_ = syscall.Close(fd)
		return -1, false
	}
	return fd, true
}

func readFile(dir int, name string, uid uint32) ([]byte, bool) {
	// Nonblocking open prevents a FIFO substituted for a file from stalling
	// startup. Inspect and read the same descriptor, never re-open by name.
	fd, err := syscall.Openat(dir, name, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_NOCTTY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, false
	}
	var st syscall.Stat_t
	if syscall.Fstat(fd, &st) != nil || st.Mode&syscall.S_IFMT != syscall.S_IFREG || st.Uid != uid ||
		st.Mode&07077 != 0 || st.Mode&0400 == 0 || (name == "server.key" && st.Mode&0777 != 0600) ||
		st.Size < 0 || st.Size > maxFileSize {
		_ = syscall.Close(fd)
		return nil, false
	}
	file := os.NewFile(uintptr(fd), name)
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxFileSize+1))
	if err != nil || len(data) > maxFileSize {
		return nil, false
	}
	return data, true
}
