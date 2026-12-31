package copilot

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
)

// PinnedRelease is the first managed Copilot module release. The source and
// checksums come from the vendor's exact v1.0.129 release and SHA256SUMS.txt.
// Directly installed Windows clients can be discovered; managed Windows and
// musl installations are not advertised by this Unix staging implementation.
const PinnedRelease = "1.0.129"
const source = "https://github.com/github/copilot-cli/releases/download/v" + PinnedRelease + "/"
const maxExpanded = 512 << 20

// Artifact identifies one pinned official release archive.
type Artifact struct {
	URL, SHA256 string
	Size        int64
}

var releases = map[string]Artifact{
	"darwin/arm64": {source + "copilot-darwin-arm64.tar.gz", "27bfe735803d9b3aabfe1d56a56467e25b651314219c57f7c4657742d6cf1397", 172653518},
	"darwin/amd64": {source + "copilot-darwin-x64.tar.gz", "43244295147a8cd36826374d5869d2b81bbf54feab27632fc54ac0dc0c6dc4db", 181439134},
	"linux/arm64":  {source + "copilot-linux-arm64.tar.gz", "cf54443fc1a324fa72eb1a5a94f22f622252b54bf43af7c9d8e892f155ea6701", 182604262},
	"linux/amd64":  {source + "copilot-linux-x64.tar.gz", "b505a3226876543e5f24a20fe00916b80ece8d349a78e7ab6d37dcb368bddf87", 188981323},
}

// PinnedArtifact returns only an exact supported platform and pinned version.
func PinnedArtifact(goos, arch, version string) (Artifact, bool) {
	if version != PinnedRelease {
		return Artifact{}, false
	}
	a, ok := releases[goos+"/"+arch]
	return a, ok
}

// StagePinnedRelease populates only a caller-created private release directory.
// No activation, PATH mutation, credential reads or install shell is involved.
func StagePinnedRelease(ctx context.Context, dir, pin string, transport http.RoundTripper) error {
	a, ok := PinnedArtifact(runtime.GOOS, runtime.GOARCH, pin)
	if !ok {
		return ErrIncompatible
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.URL, http.NoBody)
	if err != nil {
		return err
	}
	client := http.Client{Transport: transport, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		// The official GitHub release URL redirects to GitHub's release-asset CDN.
		// No token, cookies, client-supplied URL, downgrade, or unrelated host.
		if len(via) > 3 || req.URL.Scheme != "https" || req.URL.User != nil || req.URL.Port() != "" {
			return http.ErrUseLastResponse
		}
		switch req.URL.Hostname() {
		case "github.com", "release-assets.githubusercontent.com", "objects.githubusercontent.com":
			return nil
		default:
			return http.ErrUseLastResponse
		}
	}}
	res, err := client.Do(req)
	if err != nil {
		return errors.New("copilot: official artifact download failed")
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("copilot: official artifact returned HTTP %d", res.StatusCode)
	}
	if res.ContentLength >= 0 && res.ContentLength != a.Size {
		return errors.New("copilot: unexpected archive size")
	}
	if err := writeVerifiedArchive(dir, res.Body, a); err != nil {
		return err
	}
	version, err := Inspect(ctx, filepath.Join(dir, "copilot"))
	if err != nil || version != pin {
		return errors.New("copilot: staged identity/version does not match pin")
	}
	return nil
}
func writeVerifiedArchive(dir string, r io.Reader, a Artifact) error {
	return writeVerifiedArchiveBounded(dir, r, a, maxExpanded)
}

func writeVerifiedArchiveBounded(dir string, r io.Reader, a Artifact, expansionLimit int64) error {
	archive, err := os.CreateTemp(dir, ".copilot-release-*.tar.gz")
	if err != nil {
		return err
	}
	name := archive.Name()
	defer func() { _ = os.Remove(name) }()
	defer func() { _ = archive.Close() }()
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(archive, hash), io.LimitReader(r, a.Size+1))
	if err != nil {
		return err
	}
	if n != a.Size || fmt.Sprintf("%x", hash.Sum(nil)) != a.SHA256 {
		return errors.New("copilot: archive checksum or size mismatch")
	}
	if _, err = archive.Seek(0, io.SeekStart); err != nil {
		return err
	}
	compressed, err := gzip.NewReader(archive)
	if err != nil {
		return err
	}
	defer func() { _ = compressed.Close() }()
	limited := &io.LimitedReader{R: compressed, N: expansionLimit + 1}
	entries := tar.NewReader(limited)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	found := false
	success := false
	defer func() {
		if found && !success {
			_ = root.Remove("copilot")
		}
	}()
	for count := 0; ; count++ {
		h, e := entries.Next()
		if errors.Is(e, io.EOF) {
			break
		}
		if e != nil {
			return e
		}
		if count >= 64 {
			return errors.New("copilot: too many archive entries")
		}
		clean := strings.TrimPrefix(h.Name, "./")
		if clean == "" || clean == "." {
			if h.Typeflag == tar.TypeDir {
				continue
			}
			return errors.New("copilot: invalid archive entry")
		}
		if path.Clean(clean) != clean || strings.Contains(clean, "\\") || strings.HasPrefix(clean, "/") || clean == ".." || strings.HasPrefix(clean, "../") {
			return errors.New("copilot: unsafe archive path")
		}
		if h.Typeflag == tar.TypeDir {
			continue
		}
		if h.Typeflag != tar.TypeReg {
			return errors.New("copilot: links and special files are not allowed")
		}
		if clean != "copilot" {
			continue
		}
		if found || h.Size <= 0 || h.Size > expansionLimit || h.Size >= limited.N {
			return errors.New("copilot: invalid executable entry")
		}
		file, e := root.OpenFile("copilot", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if e != nil {
			return e
		}
		found = true
		// Copy exactly the verified entry size under the remaining total expansion
		// budget; truncated archives and excess data cannot stage an executable.
		_, copyErr := io.CopyN(file, entries, h.Size)
		if e := errors.Join(copyErr, file.Close()); e != nil {
			return e
		}
	}
	// Consume the remainder to enforce the expansion bound and gzip checksum.
	if _, err = io.Copy(io.Discard, limited); err != nil {
		return err
	}
	if limited.N <= 0 || !found {
		return errors.New("copilot: archive did not contain exactly one bounded executable")
	}
	if err := root.Chmod("copilot", 0o700); err != nil {
		return err
	}
	success = true
	return nil
}
