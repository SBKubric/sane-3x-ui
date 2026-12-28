//go:build linux && !android

package labconfig

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestDirectoryAndFileOwnerChecks(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "lab")
	if os.Mkdir(dir, 0700) != nil || os.Chmod(dir, 0700) != nil ||
		os.WriteFile(filepath.Join(dir, "server.key"), []byte("synthetic canary"), 0600) != nil ||
		os.Chmod(filepath.Join(dir, "server.key"), 0600) != nil {
		t.Fatal("synthetic fixture setup failed")
	}
	uid := uint32(os.Getuid())
	fd, ok := openDir(dir, uid)
	if !ok {
		t.Fatal("actual owner was rejected")
	}
	defer syscall.Close(fd)
	if fd, ok := openDir(dir, uid+1); ok {
		_ = syscall.Close(fd)
		t.Fatal("directory with wrong owner was accepted")
	}
	if _, ok := readFile(fd, "server.key", uid); !ok {
		t.Fatal("actual file owner was rejected")
	}
	if _, ok := readFile(fd, "server.key", uid+1); ok {
		t.Fatal("file with wrong owner was accepted")
	}
}

func TestReadFileStaysAnchoredAfterDirectoryReplacement(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "lab")
	name := "bindings.json"
	makeFixture := func(content string) {
		t.Helper()
		if os.Mkdir(dir, 0700) != nil || os.Chmod(dir, 0700) != nil ||
			os.WriteFile(filepath.Join(dir, name), []byte(content), 0600) != nil || os.Chmod(filepath.Join(dir, name), 0400) != nil {
			t.Fatal("synthetic fixture setup failed")
		}
	}
	makeFixture("opened directory")
	uid := uint32(os.Getuid())
	fd, ok := openDir(dir, uid)
	if !ok {
		t.Fatal("could not anchor lab directory")
	}
	defer syscall.Close(fd)
	if os.Rename(dir, filepath.Join(parent, "moved")) != nil {
		t.Fatal("could not move the anchored fixture")
	}
	makeFixture("replacement directory")
	if data, ok := readFile(fd, name, uid); !ok || string(data) != "opened directory" {
		t.Fatal("file read did not use the already anchored directory")
	}
}
