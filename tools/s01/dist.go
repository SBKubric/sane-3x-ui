// Package main stages the verified Xray and geodata used by Docker and releases.
package main

import (
	"archive/zip"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const manifest = "tools/s01/artifacts.tsv"

var xrayFiles = map[string]string{
	"xray-linux-386":     "Xray-linux-32.zip",
	"xray-linux-amd64":   "Xray-linux-64.zip",
	"xray-linux-arm64":   "Xray-linux-arm64-v8a.zip",
	"xray-linux-armv5":   "Xray-linux-arm32-v5.zip",
	"xray-linux-armv6":   "Xray-linux-arm32-v6.zip",
	"xray-linux-armv7":   "Xray-linux-arm32-v7a.zip",
	"xray-linux-s390x":   "Xray-linux-s390x.zip",
	"xray-windows-amd64": "Xray-windows-64.zip",
}

var geoRepos = map[string]string{
	"geoip.dat":      "Loyalsoldier/v2ray-rules-dat",
	"geosite.dat":    "Loyalsoldier/v2ray-rules-dat",
	"geoip_IR.dat":   "Chocolate4U/Iran-v2ray-rules",
	"geosite_IR.dat": "Chocolate4U/Iran-v2ray-rules",
	"geoip_RU.dat":   "runetfreedom/russia-v2ray-rules-dat",
	"geosite_RU.dat": "runetfreedom/russia-v2ray-rules-dat",
}

var (
	shaFormat     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	sizeFormat    = regexp.MustCompile(`^[1-9][0-9]*$`)
	stableVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	geoVersion    = regexp.MustCompile(`^[0-9]{12}$`)
	// Match the directive token, not dependencies with names like go.uber.org/atomic.
	goDirective = regexp.MustCompile(`^go(?:$|[[:space:]()\[\]{},]|//|/\*)`)
)

type pin struct {
	sha, url string
	size     int64
}

type target struct {
	id, member, filename, dest string
}

func selectTarget(args []string) (target, error) {
	switch {
	case len(args) == 4 && args[0] == "docker":
		arch, variant := args[1], args[2]
		platform := arch
		switch arch + "/" + variant {
		case "386/", "amd64/", "arm64/", "arm64/v8":
		case "arm/v6", "arm/v7":
			platform += variant
		default:
			return target{}, fmt.Errorf("unsupported Docker platform %q variant %q", arch, variant)
		}
		return target{"xray-linux-" + platform, "xray", "xray-linux-" + arch, args[3]}, nil
	case len(args) == 3 && (args[0] == "linux" || args[0] == "windows"):
		id := "xray-" + args[0] + "-" + args[1]
		if _, ok := xrayFiles[id]; !ok {
			return target{}, fmt.Errorf("unsupported release platform %q/%q", args[0], args[1])
		}
		if args[0] == "windows" {
			return target{id, "xray.exe", id + ".exe", args[2]}, nil
		}
		return target{id, "xray", id, args[2]}, nil
	default:
		return target{}, errors.New("usage: dist (docker ARCH VARIANT | linux PLATFORM | windows amd64) DEST")
	}
}

func readRootGoVersion() (string, error) {
	data, err := os.ReadFile("go.mod")
	if err != nil {
		return "", fmt.Errorf("read root go.mod: %w", err)
	}
	var version string
	for n, raw := range strings.Split(string(data), "\n") {
		// Allow the Windows checkout's CRLF here, not in the artifact table.
		line := strings.Trim(strings.TrimSuffix(raw, "\r"), " 	")
		if !goDirective.MatchString(line) {
			continue
		}
		if version != "" {
			return "", fmt.Errorf("root go.mod:%d: duplicate go directive", n+1)
		}
		version = strings.TrimLeft(line[len("go"):], " 	")
		if !stableVersion.MatchString(version) {
			return "", fmt.Errorf("root go.mod:%d: invalid go directive", n+1)
		}
	}
	if version == "" {
		return "", errors.New("root go.mod: missing go directive")
	}
	return version, nil
}

func validateURL(id, url, goVersion string) error {
	var prefix, suffix string
	version := stableVersion
	isGo := false
	if name, ok := xrayFiles[id]; ok {
		prefix = "https://github.com/XTLS/Xray-core/releases/download/v"
		suffix = "/" + name
	} else if repo, ok := geoRepos[id]; ok {
		name := "geosite.dat"
		if strings.HasPrefix(id, "geoip") {
			name = "geoip.dat"
		}
		prefix = "https://github.com/" + repo + "/releases/download/"
		suffix = "/" + name
		version = geoVersion
	} else {
		// Validate the unused Go rows of the shared table without downloading them.
		arch, _ := strings.CutPrefix(id, "go-linux-")
		if arch == id || (arch != "386" && arch != "amd64" && arch != "arm64" && arch != "armv6l" && arch != "s390x") {
			return fmt.Errorf("unsupported artifact %q", id)
		}
		prefix = "https://go.dev/dl/go"
		suffix = ".linux-" + arch + ".tar.gz"
		isGo = true
	}
	tag, hasPrefix := strings.CutPrefix(url, prefix)
	tag, hasSuffix := strings.CutSuffix(tag, suffix)
	if !hasPrefix || !hasSuffix || !version.MatchString(tag) {
		return fmt.Errorf("%s: unexpected source URL", id)
	}
	if isGo && tag != goVersion {
		return fmt.Errorf("%s: unexpected source URL: Go version %s does not match root go.mod (%s)", id, tag, goVersion)
	}
	return nil
}

func readPins(windowsRelease bool) (map[string]pin, error) {
	goVersion, err := readRootGoVersion()
	if err != nil {
		return nil, err
	}
	var data []byte
	if windowsRelease {
		// git's Windows checkout may convert text to CRLF. Read the exact
		// checked-in LF bytes, without normalizing or rewriting the checkout.
		data, err = exec.Command("git", "cat-file", "blob", "HEAD:"+manifest).Output()
	} else {
		data, err = os.ReadFile(manifest)
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", manifest, err)
	}
	text, terminated := strings.CutSuffix(string(data), "\n")
	if !terminated {
		return nil, fmt.Errorf("%s: expected LF-terminated rows", manifest)
	}
	pins := make(map[string]pin)
	var previous string
	for line, row := range strings.Split(text, "\n") {
		fields := strings.Split(row, "\t")
		if len(fields) != 4 {
			return nil, fmt.Errorf("%s:%d: expected four tab-separated fields", manifest, line+1)
		}
		id, sha, rawSize, url := fields[0], fields[1], fields[2], fields[3]
		if _, duplicate := pins[id]; duplicate {
			return nil, fmt.Errorf("duplicate artifact %q", id)
		}
		if id <= previous {
			return nil, fmt.Errorf("%s:%d: identifiers must be sorted", manifest, line+1)
		}
		previous = id
		if !shaFormat.MatchString(sha) {
			return nil, fmt.Errorf("%s: invalid SHA-256 pin", id)
		}
		size, err := strconv.ParseInt(rawSize, 10, 64)
		if err != nil || !sizeFormat.MatchString(rawSize) {
			return nil, fmt.Errorf("%s: invalid byte count", id)
		}
		if err := validateURL(id, url, goVersion); err != nil {
			return nil, err
		}
		pins[id] = pin{sha: sha, url: url, size: size}
	}
	if len(pins) != 19 {
		return nil, fmt.Errorf("%s: incomplete artifact table (expected 19 entries)", manifest)
	}
	return pins, nil
}

func download(id string, p pin, dst string) error {
	cmd := exec.Command("curl", "--disable", "--fail", "--silent", "--show-error", "--location",
		"--proto", "=https", "--proto-redir", "=https", "--retry", "4", "--retry-connrefused",
		"--output", dst, "--", p.url)
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: download failed: %w", id, err)
	}
	f, err := os.Open(dst)
	if err != nil {
		return err
	}
	defer f.Close()
	sha := sha256.New()
	size, err := io.Copy(sha, f)
	if err != nil {
		return err
	}
	if size != p.size {
		return fmt.Errorf("%s: size mismatch (got %d, want %d)", id, size, p.size)
	}
	if fmt.Sprintf("%x", sha.Sum(nil)) != p.sha {
		return fmt.Errorf("%s: SHA-256 mismatch", id)
	}
	return nil
}

func copyMember(root *os.Root, file *zip.File, path string, mode os.FileMode) error {
	if err := root.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	in, err := file.Open()
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := root.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Close())
}

func extractXray(archive, dest string, t target) error {
	z, err := zip.OpenReader(archive)
	if z != nil {
		defer z.Close()
	}
	if errors.Is(err, zip.ErrInsecurePath) {
		return fmt.Errorf("unsafe archive member: %w", err)
	}
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(dest)
	if err != nil {
		return err
	}
	defer root.Close()
	found := false
	for _, file := range z.File {
		name := strings.TrimSuffix(file.Name, "/")
		local, err := filepath.Localize(name)
		if err != nil || name == "." || strings.ContainsAny(name, `\:`) {
			return fmt.Errorf("unsafe archive member %q", file.Name)
		}
		switch file.Mode().Type() {
		case os.ModeDir:
			if err := root.MkdirAll(local, 0755); err != nil {
				return err
			}
			continue
		case 0:
		default:
			return fmt.Errorf("not a regular archive member: %q", file.Name)
		}
		if _, bundledGeo := geoRepos[file.Name]; bundledGeo {
			continue // Use only the independently pinned geodata.
		}
		mode := os.FileMode(0644)
		if file.Name == t.member {
			if file.UncompressedSize64 == 0 {
				return fmt.Errorf("empty archive member %q", file.Name)
			}
			found, local, mode = true, t.filename, 0755
		}
		if err := copyMember(root, file, local, mode); err != nil {
			return err
		}
	}
	if !found {
		return fmt.Errorf("missing archive member %q", t.member)
	}
	return nil
}

func stage(t target) error {
	pins, err := readPins(t.id == "xray-windows-amd64")
	if err != nil {
		return err
	}
	if _, err := os.Lstat(t.dest); err == nil {
		return fmt.Errorf("destination already exists: %s", t.dest)
	} else if !os.IsNotExist(err) {
		return err
	}
	parent := filepath.Dir(t.dest)
	if err := os.MkdirAll(parent, 0755); err != nil {
		return err
	}
	work, err := os.MkdirTemp(parent, ".s01-dist-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	bin := filepath.Join(work, "bin")
	if err := os.Mkdir(bin, 0755); err != nil {
		return err
	}
	archive := filepath.Join(work, xrayFiles[t.id])
	if err := download(t.id, pins[t.id], archive); err != nil {
		return err
	}
	geo := make([]string, 0, len(geoRepos))
	for id := range geoRepos {
		geo = append(geo, id)
	}
	sort.Strings(geo)
	for _, id := range geo {
		if err := download(id, pins[id], filepath.Join(bin, id)); err != nil {
			return err
		}
	}
	if err := extractXray(archive, bin, t); err != nil {
		return fmt.Errorf("%s: %w", t.id, err)
	}
	// Move the complete, verified set into place in one rename on this filesystem.
	return os.Rename(bin, t.dest)
}

func main() {
	t, err := selectTarget(os.Args[1:])
	if err == nil {
		err = stage(t)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "s01-dist:", err)
		os.Exit(1)
	}
}
