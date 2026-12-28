package lima

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/fetch"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/safefile"
	"github.com/devvmhq/devvm/internal/ubuntu"
)

// localImage is the pinned cloud image img as a file of devvm's own
// (Dirs.UbuntuImage), which Lima is given in place of its address: devvm
// downloads it itself (ubuntu.Download), resuming across cuts, stalls and
// runs, where Lima's own download neither retries nor times out. One
// devvm downloads at a time (UbuntuImageLock). Before downloading, it
// takes the image from Lima's own cache when that has it (fromLimaCache):
// what a build of base that had Lima download the image left there, which
// Ubuntu may no longer have. Lima still checks the file against the
// digest, and base's record keeps the image's address (createFromUbuntu).
// The address is https, or a test build's DEVVM_UBUNTU_URL on disk
// (file://), which goes the same way; anything else is refused.
func (l *Lima) localImage(ctx context.Context, img ubuntu.Image) (string, error) {
	if !strings.HasPrefix(img.URL, "https://") && !strings.HasPrefix(img.URL, "file://") {
		return "", fmt.Errorf("lima: Ubuntu's cloud image %s isn't an https address", img.URL)
	}
	sum, ok := strings.CutPrefix(img.Digest, "sha256:")
	if !ok || !ubuntu.IsSHA256(sum) {
		return "", fmt.Errorf("lima: the pinned image's digest %q isn't a SHA-256", img.Digest)
	}
	path := l.Dirs.UbuntuImage(sum)
	if regular(path) {
		return path, nil
	}
	for _, dir := range []string{l.Dirs.UbuntuImages(), l.Dirs.ImageLocks()} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", err
		}
	}
	unlock, err := platform.LockFile(ctx, l.Dirs.UbuntuImageLock(), msg.Waiting(l.Status, msg.UbuntuImageWaiting()))
	if err != nil {
		return "", err
	}
	defer unlock()
	if regular(path) {
		return path, nil // another devvm downloaded it meanwhile
	}
	rel := "release-" + ubuntu.ReleaseDate(img.URL)
	if ok, err := l.fromLimaCache(ctx, img, sum, path, rel); err != nil {
		return "", err
	} else if ok {
		return path, nil
	}
	if err := l.trust(); err != nil {
		return "", err
	}
	stop := l.Status(msg.DownloadingUbuntu(rel))
	err = ubuntu.Download(ctx, l.ImageClient, img, path, l.LogWriter())
	stop()
	m, isMsg := errors.AsType[msg.M](err)
	reason, unverified := fetch.Unverified(err)
	from, _ := l.ImageClient.At(img.URL) // its mirror's address when [mirrors] has one
	switch {
	case err == nil:
		return path, nil
	case ctx.Err() != nil:
		return "", ctx.Err()
	case errors.Is(err, fetch.ErrChecksum):
		return "", msg.UbuntuImageChecksum(rel, from)
	case errors.Is(err, fetch.ErrProxy) && isMsg:
		return "", m // the company proxy's own refusal, such as its password unsaved
	case errors.Is(err, fetch.ErrWrite):
		return "", fmt.Errorf("lima: saving Ubuntu's cloud image in %s: %w", l.Dirs.UbuntuImages(), err)
	case fetch.Untrusted(err):
		// A network that inspects TLS, whose CA this machine doesn't have.
		return "", msg.UbuntuUntrusted(l.Dirs.TrustedCAs(), from).Because(err)
	case fetch.BadCertificate(err):
		// A CA it trusts, on a certificate for another host or out of
		// date: no CA to add, and trying again gets the same.
		return "", msg.UbuntuBadCertificate(from).Because(err)
	case unverified:
		// Any other: only its reason names the cause.
		return "", msg.UbuntuCertificateInvalid(reason, from).Because(err)
	case fetch.Gone(err):
		// Ubuntu removed the release: trying again gets the same answer.
		return "", msg.UbuntuReleaseGone(rel, from).Because(err)
	}
	_, _ = fmt.Fprintln(l.LogWriter(), err)
	return "", backend.Logged(msg.UbuntuDownloadFailed(rel, from).Because(err))
}

// trust makes the clients that find and download Ubuntu's cloud image
// trust Roots, the user's CAs with this machine's own, once a run, before
// their first request; with Roots nil, this machine's alone.
func (l *Lima) trust() error {
	if l.trusted == nil {
		return nil
	}
	return l.trusted()
}

// trustRoots makes clients trust the CAs roots returns, which may be
// none (nil): trust's one run.
func trustRoots(roots func() (*x509.CertPool, error), clients ...*fetch.Client) error {
	if roots == nil {
		return nil
	}
	pool, err := roots()
	if err != nil || pool == nil {
		return err
	}
	for _, c := range clients {
		c.Trust(pool)
	}
	return nil
}

// fromLimaCache takes img out of Lima's download cache into path when Lima
// has it: copied into a new file of devvm's own, hashed as it's written,
// and kept only once its SHA-256 is the pin's (sum). Lima's cache stays
// as it is. False when it has no such entry, or one that doesn't check
// out or can't be copied (said in the run log), which the download then
// replaces; the context's error once ctx ends.
func (l *Lima) fromLimaCache(ctx context.Context, img ubuntu.Image, sum, path, rel string) (bool, error) {
	dir, err := l.downloadCache()
	if err != nil {
		return false, nil // no cache folder: nothing to take
	}
	name := sha256.Sum256([]byte(img.URL))
	src := filepath.Join(dir, hex.EncodeToString(name[:]), "data")
	if fi, err := os.Lstat(src); err != nil || !fi.Mode().IsRegular() {
		return false, nil // no entry of Lima's for the image
	}
	defer l.Status(msg.ImportingUbuntu(rel))()
	tmp := path + ".import"
	_ = os.Remove(tmp) // what a killed import left: devvm's own
	got, err := copyHashed(ctx, src, tmp, ubuntu.ImageCap)
	if err == nil && got == sum {
		err = os.Rename(tmp, path)
		if err == nil {
			return true, nil
		}
	}
	_ = os.Remove(tmp)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if err == nil {
		err = fmt.Errorf("its SHA-256 is %s, not the pin's", got)
	}
	_, _ = fmt.Fprintf(l.LogWriter(), "lima: not taking Ubuntu's cloud image from Lima's cache (%s): %v\n", src, err)
	return false, nil
}

// copyHashed copies the regular file src to a new file dst, mode 600, no
// more than limit bytes, returning the SHA-256 of what it wrote: the
// bytes dst holds, whatever src holds by then. It stops once ctx ends.
// src is in Lima's download cache, which a project folder may be or hold,
// so it's opened through safefile: never through a link, and never
// waiting on a FIFO.
func copyHashed(ctx context.Context, src, dst string, limit int64) (string, error) {
	in, err := safefile.Open(src, safefile.Opts{})
	if err != nil {
		return "", err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:forbidigo,gosec // a new file, O_EXCL
	if err != nil {
		return "", err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), io.LimitReader(ctxReader{ctx, in}, limit+1))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil && n > limit {
		err = fmt.Errorf("%s: %w: more than %d bytes", src, fetch.ErrTooLarge, limit)
	}
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ctxReader reads r until ctx ends, then fails with its error.
type ctxReader struct {
	ctx context.Context //nolint:containedctx // a copy's own, which ends it
	r   io.Reader
}

func (c ctxReader) Read(b []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(b)
}

// regular reports whether path is a regular file.
func regular(path string) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.Mode().IsRegular()
}
