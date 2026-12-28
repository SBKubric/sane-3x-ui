//go:build linux && !android

package labconfig_test

import (
	"bytes"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/labconfig"
)

func TestLoadRejectsUnsafeDirectory(t *testing.T) {
	f := newFixture(t)
	for _, tc := range []struct {
		name   string
		change func(*testing.T, string) string
	}{
		{"empty", func(t *testing.T, dir string) string { return "" }},
		{"relative", func(t *testing.T, dir string) string { return filepath.Base(dir) }},
		{"missing", func(t *testing.T, dir string) string { return filepath.Join(dir, "missing-canary") }},
		{"file", func(t *testing.T, dir string) string { return filepath.Join(dir, "server.key") }},
		{"directory accessible to group", func(t *testing.T, dir string) string {
			must(t, os.Chmod(dir, 0710))
			return dir
		}},
		{"directory accessible to others", func(t *testing.T, dir string) string {
			must(t, os.Chmod(dir, 0701))
			return dir
		}},
		{"directory not writable by owner", func(t *testing.T, dir string) string {
			must(t, os.Chmod(dir, 0500))
			t.Cleanup(func() { _ = os.Chmod(dir, 0700) })
			return dir
		}},
		{"directory symlink with trailing slash", func(t *testing.T, dir string) string {
			link := filepath.Join(t.TempDir(), "link-canary")
			must(t, os.Symlink(dir, link))
			return link + "/"
		}},
		{"ancestor symlink", func(t *testing.T, dir string) string {
			link := filepath.Join(t.TempDir(), "link-canary")
			must(t, os.Symlink(filepath.Dir(dir), link))
			return filepath.Join(link, filepath.Base(dir))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reject(t, tc.change(t, f.write(t)), "invalid lab directory")
		})
	}
}

func TestLoadRejectsUnsafeFiles(t *testing.T) {
	f := newFixture(t)
	for _, tc := range []struct {
		name, file string
		change     func(*testing.T, string)
	}{
		{"missing", "server.crt", func(t *testing.T, path string) { must(t, os.Remove(path)) }},
		{"key under wrong name", "server.key", func(t *testing.T, path string) { must(t, os.Rename(path, path+"-canary")) }},
		{"public CA", "client-ca.crt", func(t *testing.T, path string) { must(t, os.Chmod(path, 0644)) }},
		{"group-writable bindings", "bindings.json", func(t *testing.T, path string) { must(t, os.Chmod(path, 0620)) }},
		{"read-only key", "server.key", func(t *testing.T, path string) { must(t, os.Chmod(path, 0400)) }},
		{"key with execute bit", "server.key", func(t *testing.T, path string) { must(t, os.Chmod(path, 0700)) }},
		{"directory", "bindings.json", func(t *testing.T, path string) {
			must(t, os.Remove(path))
			must(t, os.Mkdir(path, 0700))
		}},
		{"symlink to private regular file", "server.key", func(t *testing.T, path string) {
			must(t, os.Rename(path, path+"-canary"))
			must(t, os.Symlink(path+"-canary", path))
		}},
		{"FIFO without writer", "server.crt", func(t *testing.T, path string) {
			must(t, os.Remove(path))
			must(t, syscall.Mkfifo(path, 0600))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := f.write(t)
			tc.change(t, filepath.Join(dir, tc.file))
			reject(t, dir, "invalid lab file")
		})
	}
}

func TestLoadFileSizeBoundary(t *testing.T) {
	f := newFixture(t)
	for _, file := range []string{"server.crt", "server.key", "client-ca.crt", "bindings.json"} {
		t.Run(file, func(t *testing.T) {
			dir := f.write(t)
			data, err := os.ReadFile(filepath.Join(dir, file))
			must(t, err)
			write(t, dir, file, append(data, bytes.Repeat([]byte(" "), (64<<10)-len(data))...))
			if _, err := labconfig.Load(dir); err != nil {
				t.Fatalf("64 KiB fixture refused: %v", err)
			}
			must(t, os.Truncate(filepath.Join(dir, file), (64<<10)+1))
			reject(t, dir, "invalid lab file")
		})
	}
}

// Exact messages prevent an OS/decoder error, a path or input bytes from leaking.
func reject(t *testing.T, dir, message string) {
	t.Helper()
	got, err := labconfig.Load(dir)
	if got.TLS != nil || got.Bindings != nil {
		t.Fatal("loader returned configuration for invalid input")
	}
	if err == nil || err.Error() != message {
		t.Fatalf("expected a redacted error for %q", message)
	}
}
