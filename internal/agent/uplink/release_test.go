package uplink

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/c2tech-sys/cryobackup/internal/api"
)

func releaseServer(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	c, err := New(Options{BaseURL: srv.URL, Token: func() string { return "tok" }, InsecureLab: true, AgentVersion: "0.4.2"})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestGetRelease(t *testing.T) {
	signed := []byte("{\n  \"format\": 1\n}\n")
	var gotCurrent string
	nothing := false
	c := releaseServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != api.RouteRelease || r.Method != http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		gotCurrent = r.URL.Query().Get(api.QueryCurrentVersion)
		if nothing {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_ = json.NewEncoder(w).Encode(api.ReleaseResponse{Version: "0.5.0", Manifest: signed, Signature: "sig"})
	})
	resp, ok, err := c.GetRelease(context.Background(), "0.4.2")
	if err != nil || !ok || resp.Version != "0.5.0" || !bytes.Equal(resp.Manifest, signed) || resp.Signature != "sig" {
		t.Fatalf("GetRelease = %+v, %v, %v", resp, ok, err)
	}
	if gotCurrent != "0.4.2" {
		t.Fatalf("current=%q", gotCurrent)
	}
	nothing = true
	if _, ok, err := c.GetRelease(context.Background(), "0.4.2"); ok || err != nil {
		t.Fatalf("204: ok=%v err=%v", ok, err)
	}
}

func TestGetReleaseWithoutTokenOrRoute(t *testing.T) {
	c := releaseServer(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNotFound) })
	_, _, err := c.GetRelease(context.Background(), "0.4.2")
	var ue *Error
	if !errors.As(err, &ue) || ue.Status != http.StatusNotFound {
		t.Fatalf("404: %v", err)
	}
	noTok, _ := New(Options{BaseURL: "http://127.0.0.1:1", InsecureLab: true})
	if _, _, err := noTok.GetRelease(context.Background(), "0.4.2"); !errors.Is(err, ErrNoToken) {
		t.Fatalf("no token: %v", err)
	}
}

// artifactServer serves body with Range; mode changes the answer.
func artifactServer(t *testing.T, body []byte, mode string) (*Client, *[]string) {
	var ranges []string
	c := releaseServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != api.RouteReleaseArtifact("0.5.0", "a.msi") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		rg := r.Header.Get("Range")
		ranges = append(ranges, rg)
		start := 0
		if rg != "" && mode != "ignore-range" {
			start, _ = strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(rg, "bytes="), "-"))
			first := start
			if mode == "wrong-range" {
				first++
			}
			w.Header().Set("Content-Range", "bytes "+strconv.Itoa(first)+"-"+strconv.Itoa(len(body)-1)+"/"+strconv.Itoa(len(body)))
			w.WriteHeader(http.StatusPartialContent)
		}
		out := body[start:]
		if mode == "too-long" {
			out = append(append([]byte(nil), out...), 'X')
		}
		if mode == "chunked-too-long" {
			// No Content-Length: the cap must hold while reading.
			for _, b := range append(append([]byte(nil), out...), 'X', 'Y') {
				_, _ = w.Write([]byte{b})
				w.(http.Flusher).Flush()
			}
			return
		}
		_, _ = w.Write(out)
	})
	return c, &ranges
}

func TestDownloadReleaseArtifactResumesWithRange(t *testing.T) {
	body := []byte("0123456789abcdefghij")
	c, ranges := artifactServer(t, body, "")
	var buf bytes.Buffer
	buf.Write(body[:7])
	n, err := c.DownloadReleaseArtifact(context.Background(), "0.5.0", "a.msi", 7, int64(len(body)), func(start int64) (io.Writer, error) {
		if start != 7 {
			t.Fatalf("start %d, want 7", start)
		}
		return &buf, nil
	})
	if err != nil || n != int64(len(body)-7) || !bytes.Equal(buf.Bytes(), body) {
		t.Fatalf("n=%d err=%v got %q", n, err, buf.Bytes())
	}
	if (*ranges)[0] != "bytes=7-" {
		t.Fatalf("Range %q", (*ranges)[0])
	}
	// From the start: no Range header.
	buf.Reset()
	if _, err := c.DownloadReleaseArtifact(context.Background(), "0.5.0", "a.msi", 0, int64(len(body)), func(int64) (io.Writer, error) { return &buf, nil }); err != nil || !bytes.Equal(buf.Bytes(), body) {
		t.Fatalf("full: %v", err)
	}
	if (*ranges)[1] != "" {
		t.Fatalf("Range on a download from 0: %q", (*ranges)[1])
	}
}

func TestDownloadReleaseArtifactRangeIgnoredRestartsAtZero(t *testing.T) {
	body := []byte("0123456789")
	c, _ := artifactServer(t, body, "ignore-range")
	var starts []int64
	var buf bytes.Buffer
	if _, err := c.DownloadReleaseArtifact(context.Background(), "0.5.0", "a.msi", 4, 10, func(s int64) (io.Writer, error) {
		starts = append(starts, s)
		return &buf, nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(starts) != 1 || starts[0] != 0 || !bytes.Equal(buf.Bytes(), body) {
		t.Fatalf("starts %v got %q", starts, buf.Bytes())
	}
}

func TestDownloadReleaseArtifactNeverWritesPastTheSize(t *testing.T) {
	body := []byte("0123456789")
	for _, mode := range []string{"too-long", "chunked-too-long"} {
		t.Run(mode, func(t *testing.T) {
			c, _ := artifactServer(t, body, mode)
			var buf bytes.Buffer
			_, err := c.DownloadReleaseArtifact(context.Background(), "0.5.0", "a.msi", 0, 10, func(int64) (io.Writer, error) { return &buf, nil })
			if !errors.Is(err, ErrArtifactTooLarge) {
				t.Fatalf("err %v, want ErrArtifactTooLarge", err)
			}
			if buf.Len() > 10 {
				t.Fatalf("%d bytes written, cap 10", buf.Len())
			}
		})
	}
	c, _ := artifactServer(t, body, "wrong-range")
	_, err := c.DownloadReleaseArtifact(context.Background(), "0.5.0", "a.msi", 3, 10, func(int64) (io.Writer, error) { return io.Discard, nil })
	if !errors.Is(err, ErrBadContentRange) {
		t.Fatalf("a Content-Range that starts elsewhere: %v", err)
	}
	if _, err := c.DownloadReleaseArtifact(context.Background(), "0.5.0", "a.msi", 11, 10, nil); err == nil {
		t.Fatal("an offset past the size is accepted")
	}
}

type failWriter struct{ err error }

func (f failWriter) Write([]byte) (int, error) { return 0, f.err }

func TestDownloadReleaseArtifactReturnsTheWritersError(t *testing.T) {
	c, _ := artifactServer(t, []byte("0123456789"), "")
	full := errors.New("disk full")
	_, err := c.DownloadReleaseArtifact(context.Background(), "0.5.0", "a.msi", 0, 10, func(int64) (io.Writer, error) { return failWriter{full}, nil })
	if !errors.Is(err, full) {
		t.Fatalf("err %v, want the writer's own error", err)
	}
	var ue *Error
	if errors.As(err, &ue) {
		t.Fatal("a write failure reported as a network error")
	}
}

func TestContentRange(t *testing.T) {
	for _, c := range []struct {
		v    string
		off  int64
		size int64
		ok   bool
	}{
		{"bytes 5-9/10", 5, 10, true},
		{"bytes 5-9/*", 5, 10, true},
		{"bytes 5-7/10", 5, 10, true},
		{"bytes 4-9/10", 5, 10, false},
		{"bytes 5-10/10", 5, 10, false},
		{"bytes 5-9/11", 5, 10, false},
		{"5-9/10", 5, 10, false},
		{"bytes 9-5/10", 9, 10, false},
		{"", 5, 10, false},
	} {
		if got := contentRangeStarts(c.v, c.off, c.size); got != c.ok {
			t.Errorf("%q off %d size %d: %v, want %v", c.v, c.off, c.size, got, c.ok)
		}
	}
}
