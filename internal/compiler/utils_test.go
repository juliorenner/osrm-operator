package compiler

import (
	"bytes"
	"crypto/md5" //nolint:gosec // the extract server publishes MD5 checksums; nothing here relies on MD5 for security
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	downloadTestRegion     = "europe/monaco"
	downloadTestSourceDate = "261220"
)

// downloadTestServer stands in for the extract server. It serves one .pbf and its
// .md5 at the paths the download script builds, and records every .pbf request.
type downloadTestServer struct {
	pbf []byte

	md5Missing  bool // answer 404 for the .md5
	pbfMissing  bool // answer 404 for the .pbf
	dropPBF     bool // close the connection without an answer for the .pbf
	ignoreRange bool // answer every .pbf request with the whole file and 200

	md5Body      *string // when set, served as the .md5 instead of a valid checksum line
	pbfStatus    int     // when set, the error status every .pbf request gets
	rangedStatus int     // when set, the error status a ranged .pbf request gets
	cutAfter     int     // when set, a .pbf answer drops the connection after this many body bytes

	mu          sync.Mutex
	pbfRequests []string // the Range header of each .pbf request, "" when none
}

func (s *downloadTestServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	pbfName := DatasetBasename(downloadTestRegion, downloadTestSourceDate) + ".osm.pbf"
	pbfPath := "/" + downloadTestRegion + "/" + pbfName

	switch r.URL.Path {
	case pbfPath + ".md5":
		if s.md5Missing {
			http.NotFound(w, r)
			return
		}
		if s.md5Body != nil {
			_, _ = io.WriteString(w, *s.md5Body)
			return
		}
		_, _ = fmt.Fprintf(w, "%x  %s\n", md5.Sum(s.pbf), pbfName) //nolint:gosec // see the import
	case pbfPath:
		s.servePBF(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *downloadTestServer) servePBF(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.pbfRequests = append(s.pbfRequests, r.Header.Get("Range"))
	s.mu.Unlock()

	switch {
	case s.pbfMissing:
		http.NotFound(w, r)
	case s.pbfStatus != 0:
		http.Error(w, "<html>refused</html>", s.pbfStatus)
	case s.rangedStatus != 0 && r.Header.Get("Range") != "":
		http.Error(w, "<html>refused</html>", s.rangedStatus)
	case s.dropPBF:
		if hijacker, ok := w.(http.Hijacker); ok {
			if conn, _, err := hijacker.Hijack(); err == nil {
				_ = conn.Close()
			}
		}
	case s.ignoreRange:
		_, _ = w.Write(s.pbf)
	case s.cutAfter > 0:
		// The headers promise the full length; the body stops short.
		http.ServeContent(w, r, "", time.Time{}, &cutReader{ReadSeeker: bytes.NewReader(s.pbf), left: s.cutAfter})
	default:
		// ServeContent answers a Range with 206, or 416 when it starts at the end.
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(s.pbf))
	}
}

// cutReader fails after left bytes, so http.ServeContent sends a short body.
type cutReader struct {
	io.ReadSeeker
	left int
}

func (c *cutReader) Read(p []byte) (int, error) {
	if c.left <= 0 {
		return 0, errors.New("connection cut by the test")
	}
	if len(p) > c.left {
		p = p[:c.left]
	}
	n, err := c.ReadSeeker.Read(p)
	c.left -= n
	return n, err
}

func (s *downloadTestServer) rangeRequests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.pbfRequests...)
}

// downloadRun is what one run of the download script left behind.
type downloadRun struct {
	exitCode int
	output   string
	pbf      []byte // the .pbf on the volume afterwards, nil when there is none
}

// runDownloadScript runs the real download script with /bin/sh in a temporary
// directory standing in for the build volume. existing, when not nil, is a .pbf an
// earlier pod of the same Job left on the volume.
func runDownloadScript(t *testing.T, server *downloadTestServer, existing []byte) downloadRun {
	t.Helper()
	for _, tool := range []string{"curl", "md5sum"} {
		if _, err := exec.LookPath(tool); err != nil {
			// CI must not go green with the script untested.
			if os.Getenv("CI") != "" {
				t.Fatalf("the download script needs %s on PATH: %v", tool, err)
			}
			t.Skipf("the download script needs %s on PATH: %v", tool, err)
		}
	}

	ts := httptest.NewServer(server)
	defer ts.Close()

	dataDir := t.TempDir()
	pbfFile := filepath.Join(dataDir, DatasetBasename(downloadTestRegion, downloadTestSourceDate)+".osm.pbf")
	if existing != nil {
		if err := os.WriteFile(pbfFile, existing, 0o600); err != nil {
			t.Fatalf("seeding %s: %v", pbfFile, err)
		}
	}

	cmd := exec.Command(shellInterpreter, "-c", renderDownloadScript(dataDir, ts.URL))
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		envRegion + "=" + downloadTestRegion,
		envSourceDate + "=" + downloadTestSourceDate,
	}
	out, err := cmd.CombinedOutput()

	run := downloadRun{output: string(out)}
	var exitErr *exec.ExitError
	switch {
	case errors.As(err, &exitErr):
		run.exitCode = exitErr.ExitCode()
	case err != nil:
		t.Fatalf("running the download script: %v", err)
	}
	if data, err := os.ReadFile(pbfFile); err == nil { //nolint:gosec // a path inside t.TempDir()
		run.pbf = data
	}
	return run
}

// testExtract is a stand-in .pbf: big enough that half of it is a real partial file.
func testExtract() []byte {
	return bytes.Repeat([]byte("osm-extract-"), 4096)
}

func TestDownloadScriptFetchesAFreshExtract(t *testing.T) {
	server := &downloadTestServer{pbf: testExtract()}

	run := runDownloadScript(t, server, nil)

	if run.exitCode != 0 {
		t.Fatalf("exit code = %d, want 0\n%s", run.exitCode, run.output)
	}
	if !bytes.Equal(run.pbf, server.pbf) {
		t.Errorf("the .pbf on the volume differs from the served one (%d bytes, want %d)", len(run.pbf), len(server.pbf))
	}
	if got := server.rangeRequests(); len(got) != 1 || got[0] != "" {
		t.Errorf(".pbf requests (Range headers) = %q, want one request without a Range", got)
	}
}

// A retry of the same Job finds the finished .pbf on the volume: it must not be
// fetched again.
func TestDownloadScriptReusesAValidExtractOnTheVolume(t *testing.T) {
	server := &downloadTestServer{pbf: testExtract()}

	run := runDownloadScript(t, server, server.pbf)

	if run.exitCode != 0 {
		t.Fatalf("exit code = %d, want 0\n%s", run.exitCode, run.output)
	}
	if got := server.rangeRequests(); len(got) != 0 {
		t.Errorf(".pbf requests = %q, want none", got)
	}
	if !strings.Contains(run.output, "skipping the download") {
		t.Errorf("output does not say the download was skipped:\n%s", run.output)
	}
}

// A retry after a pod died mid-download continues the partial file.
func TestDownloadScriptResumesAPartialExtract(t *testing.T) {
	server := &downloadTestServer{pbf: testExtract()}
	half := len(server.pbf) / 2

	run := runDownloadScript(t, server, server.pbf[:half])

	if run.exitCode != 0 {
		t.Fatalf("exit code = %d, want 0\n%s", run.exitCode, run.output)
	}
	if !bytes.Equal(run.pbf, server.pbf) {
		t.Errorf("the resumed .pbf differs from the served one (%d bytes, want %d)", len(run.pbf), len(server.pbf))
	}
	want := fmt.Sprintf("bytes=%d-", half)
	if got := server.rangeRequests(); len(got) != 1 || got[0] != want {
		t.Errorf(".pbf requests (Range headers) = %q, want [%q]", got, want)
	}
}

// A full-length file with wrong bytes: resuming gets 416 (nothing left to fetch), the
// checksum fails, and the script fetches the file once from the start.
func TestDownloadScriptRefetchesACorruptExtractOnce(t *testing.T) {
	server := &downloadTestServer{pbf: testExtract()}
	corrupt := bytes.ToUpper(server.pbf)

	run := runDownloadScript(t, server, corrupt)

	if run.exitCode != 0 {
		t.Fatalf("exit code = %d, want 0\n%s", run.exitCode, run.output)
	}
	if !bytes.Equal(run.pbf, server.pbf) {
		t.Errorf("the .pbf on the volume differs from the served one")
	}
	want := []string{fmt.Sprintf("bytes=%d-", len(corrupt)), ""}
	if got := server.rangeRequests(); !slices.Equal(got, want) {
		t.Errorf(".pbf requests (Range headers) = %q, want %q", got, want)
	}
}

// A server, or a redirect target, that ignores the Range sends the whole file again.
// The script must still end with a correct file, not the partial file plus a full copy.
func TestDownloadScriptHandlesAServerThatIgnoresTheRange(t *testing.T) {
	server := &downloadTestServer{pbf: testExtract(), ignoreRange: true}
	half := len(server.pbf) / 2

	run := runDownloadScript(t, server, server.pbf[:half])

	if run.exitCode != 0 {
		t.Fatalf("exit code = %d, want 0\n%s", run.exitCode, run.output)
	}
	if !bytes.Equal(run.pbf, server.pbf) {
		t.Errorf("the .pbf on the volume differs from the served one (%d bytes, want %d)", len(run.pbf), len(server.pbf))
	}
	want := []string{fmt.Sprintf("bytes=%d-", half), ""}
	if got := server.rangeRequests(); !slices.Equal(got, want) {
		t.Errorf(".pbf requests (Range headers) = %q, want %q", got, want)
	}
}

func TestDownloadScriptExitsSourceNotFoundOnA404(t *testing.T) {
	// The checksum is fetched first, so a missing one costs no .pbf request.
	tests := []struct {
		name            string
		server          *downloadTestServer
		wantPBFRequests int
	}{
		{"checksum missing", &downloadTestServer{pbf: testExtract(), md5Missing: true}, 0},
		{"extract missing", &downloadTestServer{pbf: testExtract(), pbfMissing: true}, 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			run := runDownloadScript(t, tt.server, nil)

			if run.exitCode != int(sourceNotFoundExitCode) {
				t.Errorf("exit code = %d, want %d\n%s", run.exitCode, sourceNotFoundExitCode, run.output)
			}
			if !strings.Contains(run.output, "source extract not found (HTTP 404)") {
				t.Errorf("output does not name the 404:\n%s", run.output)
			}
			if got := len(tt.server.rangeRequests()); got != tt.wantPBFRequests {
				t.Errorf(".pbf requests = %d, want %d", got, tt.wantPBFRequests)
			}
		})
	}
}

// A transport error is transient: a plain failure for backoffLimit to retry, and the
// partial file stays on the volume for that retry to continue.
func TestDownloadScriptKeepsThePartialExtractOnATransportError(t *testing.T) {
	server := &downloadTestServer{pbf: testExtract(), dropPBF: true}
	partial := server.pbf[:len(server.pbf)/2]

	run := runDownloadScript(t, server, partial)

	if run.exitCode == 0 || run.exitCode == int(sourceNotFoundExitCode) {
		t.Errorf("exit code = %d, want non-zero and not %d\n%s", run.exitCode, sourceNotFoundExitCode, run.output)
	}
	if !bytes.Equal(run.pbf, partial) {
		t.Errorf("the partial .pbf changed (%d bytes, want %d)", len(run.pbf), len(partial))
	}
}

// A transfer cut after the 206 headers is transient too: the partial file stays, grown
// by whatever arrived, and is still a prefix of the extract.
func TestDownloadScriptKeepsThePartialExtractWhenTheResumeIsCut(t *testing.T) {
	server := &downloadTestServer{pbf: testExtract(), cutAfter: 1000}
	half := len(server.pbf) / 2

	run := runDownloadScript(t, server, server.pbf[:half])

	if run.exitCode == 0 || run.exitCode == int(sourceNotFoundExitCode) {
		t.Errorf("exit code = %d, want non-zero and not %d\n%s", run.exitCode, sourceNotFoundExitCode, run.output)
	}
	if len(run.pbf) < half || !bytes.HasPrefix(server.pbf, run.pbf) {
		t.Errorf("the partial .pbf was lost or damaged (%d bytes, want a prefix of at least %d)", len(run.pbf), half)
	}
}

// A 5xx is transient too. 501 is one curl does not retry, so the test stays fast; the
// error page must not be appended to the partial file.
func TestDownloadScriptKeepsThePartialExtractOnAServerError(t *testing.T) {
	server := &downloadTestServer{pbf: testExtract(), pbfStatus: http.StatusNotImplemented}
	partial := server.pbf[:len(server.pbf)/2]

	run := runDownloadScript(t, server, partial)

	if run.exitCode == 0 || run.exitCode == int(sourceNotFoundExitCode) {
		t.Errorf("exit code = %d, want non-zero and not %d\n%s", run.exitCode, sourceNotFoundExitCode, run.output)
	}
	if !bytes.Equal(run.pbf, partial) {
		t.Errorf("the partial .pbf changed (%d bytes, want %d)", len(run.pbf), len(partial))
	}
}

// The dated extract can disappear between two pods of one Job: a 404 while resuming
// is as final as on the first download.
func TestDownloadScriptExitsSourceNotFoundOnA404WhileResuming(t *testing.T) {
	server := &downloadTestServer{pbf: testExtract(), pbfMissing: true}

	run := runDownloadScript(t, server, server.pbf[:len(server.pbf)/2])

	if run.exitCode != int(sourceNotFoundExitCode) {
		t.Errorf("exit code = %d, want %d\n%s", run.exitCode, sourceNotFoundExitCode, run.output)
	}
}

// A server or proxy that refuses ranged requests but serves plain ones: the script
// gives up on resuming and downloads once from the start.
func TestDownloadScriptRefetchesWhenTheRangeIsRefused(t *testing.T) {
	server := &downloadTestServer{pbf: testExtract(), rangedStatus: http.StatusForbidden}
	half := len(server.pbf) / 2

	run := runDownloadScript(t, server, server.pbf[:half])

	if run.exitCode != 0 {
		t.Fatalf("exit code = %d, want 0\n%s", run.exitCode, run.output)
	}
	if !bytes.Equal(run.pbf, server.pbf) {
		t.Errorf("the .pbf on the volume differs from the served one (%d bytes, want %d)", len(run.pbf), len(server.pbf))
	}
	want := []string{fmt.Sprintf("bytes=%d-", half), ""}
	if got := server.rangeRequests(); !slices.Equal(got, want) {
		t.Errorf(".pbf requests (Range headers) = %q, want %q", got, want)
	}
}

// A 403 on every request: the resume is given up, so the partial file is deleted, and
// the fresh download fails too. No error page may be left behind as the .pbf.
func TestDownloadScriptFailsAndDropsThePartialWhenEveryRequestIsRefused(t *testing.T) {
	server := &downloadTestServer{pbf: testExtract(), pbfStatus: http.StatusForbidden}

	run := runDownloadScript(t, server, server.pbf[:len(server.pbf)/2])

	if run.exitCode == 0 || run.exitCode == int(sourceNotFoundExitCode) {
		t.Errorf("exit code = %d, want non-zero and not %d\n%s", run.exitCode, sourceNotFoundExitCode, run.output)
	}
	if run.pbf != nil {
		t.Errorf("a .pbf of %d bytes is on the volume, want none:\n%s", len(run.pbf), run.pbf)
	}
}

// A bad checksum file would fail every check and throw away a good .pbf on each retry,
// so the script stops before using it and leaves the .pbf alone.
func TestDownloadScriptRejectsABadChecksumFile(t *testing.T) {
	tests := map[string]string{
		"html page": "<html><body>maintenance</body></html>\n",
		"empty":     "",
		"truncated": "4f2a9c",
		// Two records for the file: one of them always fails, which would throw the
		// good .pbf away.
		"two records": "00000000000000000000000000000000  monaco-261220.osm.pbf\n" +
			"11111111111111111111111111111111  monaco-261220.osm.pbf\n",
	}

	for name, body := range tests {
		t.Run(name, func(t *testing.T) {
			server := &downloadTestServer{pbf: testExtract(), md5Body: &body}

			run := runDownloadScript(t, server, server.pbf)

			if run.exitCode == 0 || run.exitCode == int(sourceNotFoundExitCode) {
				t.Errorf("exit code = %d, want non-zero and not %d\n%s", run.exitCode, sourceNotFoundExitCode, run.output)
			}
			if got := server.rangeRequests(); len(got) != 0 {
				t.Errorf(".pbf requests = %q, want none", got)
			}
			if !bytes.Equal(run.pbf, server.pbf) {
				t.Errorf("the .pbf on the volume changed (%d bytes, want %d)", len(run.pbf), len(server.pbf))
			}
		})
	}
}
