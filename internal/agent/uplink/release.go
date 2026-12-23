package uplink

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/api"
)

// Self-update calls (ADR 0041 decisions 4 and 7). Both carry the device token
// and go through the same pinned transport as every other call.

// ErrArtifactTooLarge: the console sent more bytes than the caller's size cap
// (the signed manifest's size). Nothing beyond the cap was written.
var ErrArtifactTooLarge = errors.New("uplink: release artifact is larger than its manifest says")

// ErrBadContentRange: a 206 answer whose Content-Range does not start where
// the request asked, or names a total other than the expected size.
var ErrBadContentRange = errors.New("uplink: release artifact range answer does not match the request")

// DefaultDownloadTimeout bounds one artifact download (a 30 MiB MSI over a
// slow link). A download cut by it resumes from where it stopped.
const DefaultDownloadTimeout = 60 * time.Minute

// GetRelease performs GET /release?current=<version>. ok is false for 204
// (nothing newer for this device). The response is not verified here: the
// caller runs release.Verify on Manifest and Signature before it trusts any
// field of it.
func (c *Client) GetRelease(ctx context.Context, current string) (resp api.ReleaseResponse, ok bool, err error) {
	tok, err := c.deviceToken()
	if err != nil {
		return resp, false, err
	}
	q := url.Values{api.QueryCurrentVersion: {current}}
	status, err := c.do(ctx, call{op: "release", method: http.MethodGet, route: api.RouteRelease, bearer: tok,
		query: q, out: &resp})
	if err != nil {
		return resp, false, err
	}
	if status != http.StatusOK {
		return api.ReleaseResponse{}, false, nil
	}
	return resp, true, nil
}

// DownloadReleaseArtifact performs GET /release/artifact/{version}/{name}
// from byte offset (a Range request when offset > 0). size is the artifact's
// exact size from the signed manifest: the transfer never writes more than
// size bytes in total, and a body that would go past it is ErrArtifactTooLarge.
//
// open is called once the answer's headers arrived, with the offset the body
// starts at: offset for a 206, 0 for a 200 (the console ignored the Range, so
// the caller must start its file again). It returns the writer for the body.
// The result is the number of body bytes written. A 416 (the range is past
// the end) comes back as an *Error with Status 416.
func (c *Client) DownloadReleaseArtifact(ctx context.Context, version, name string, offset, size int64,
	open func(start int64) (io.Writer, error)) (int64, error) {
	if offset < 0 || size <= 0 || offset > size {
		return 0, errors.New("uplink: release artifact offset outside the artifact")
	}
	tok, err := c.deviceToken()
	if err != nil {
		return 0, err
	}
	if _, has := ctx.Deadline(); !has {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, DefaultDownloadTimeout)
		defer cancel()
	}
	u := *c.base
	u.Path = strings.TrimRight(u.Path, "/") + api.RouteReleaseArtifact(version, name)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return 0, err
	}
	if c.version != "" {
		req.Header.Set(api.HeaderAgentVersion, c.version)
	}
	req.Header.Set(api.HeaderAuthorization, api.BearerPrefix+tok)
	if offset > 0 {
		req.Header.Set("Range", "bytes="+strconv.FormatInt(offset, 10)+"-")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return 0, transportError("release_artifact", err)
	}
	defer resp.Body.Close()
	c.observe(resp.Header, c.clock())

	var start int64
	switch resp.StatusCode {
	case http.StatusOK:
		start = 0
	case http.StatusPartialContent:
		if !contentRangeStarts(resp.Header.Get("Content-Range"), offset, size) {
			return 0, ErrBadContentRange
		}
		start = offset
	default:
		return 0, c.problem("release_artifact", resp)
	}
	if resp.ContentLength > 0 && start+resp.ContentLength > size {
		return 0, ErrArtifactTooLarge
	}
	w, err := open(start)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(errWriter{w}, io.LimitReader(resp.Body, size-start))
	if err != nil {
		var we writeErr
		if errors.As(err, &we) {
			return n, we.err
		}
		return n, transportError("release_artifact", err)
	}
	if start+n == size {
		// Exactly the manifest's size arrived: one more byte means the
		// console is sending something else. It is read, never written.
		var one [1]byte
		if k, _ := io.ReadFull(resp.Body, one[:]); k > 0 {
			return n, ErrArtifactTooLarge
		}
	}
	return n, nil
}

// writeErr marks a failure of the caller's writer, so that a full disk is
// reported as the writer's error and not as a network error.
type writeErr struct{ err error }

func (e writeErr) Error() string { return e.err.Error() }

// errWriter wraps the caller's writer so that its failures (a full disk) are
// told apart from transport failures and returned as they are.
type errWriter struct{ w io.Writer }

func (e errWriter) Write(p []byte) (int, error) {
	n, err := e.w.Write(p)
	if err != nil {
		return n, writeErr{err}
	}
	return n, nil
}

// contentRangeStarts reports whether a Content-Range header reads
// "bytes <offset>-<last>/<size or *>" with last inside the artifact.
func contentRangeStarts(v string, offset, size int64) bool {
	rest, ok := strings.CutPrefix(strings.TrimSpace(v), "bytes ")
	if !ok {
		return false
	}
	rng, total, ok := strings.Cut(rest, "/")
	if !ok {
		return false
	}
	first, last, ok := strings.Cut(rng, "-")
	if !ok {
		return false
	}
	a, err1 := strconv.ParseInt(first, 10, 64)
	b, err2 := strconv.ParseInt(last, 10, 64)
	if err1 != nil || err2 != nil || a != offset || b < a || b >= size {
		return false
	}
	if total != "*" {
		t, err := strconv.ParseInt(total, 10, 64)
		if err != nil || t != size {
			return false
		}
	}
	return true
}
