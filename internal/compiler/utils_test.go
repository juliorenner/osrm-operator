package compiler

import (
	"bytes"
	"crypto/md5" //nolint:gosec // the extract server publishes MD5 checksums; nothing here relies on MD5 for security
	"errors"
	"fmt"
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
	case s.dropPBF:
		if hijacker, ok := w.(http.Hijacker); ok {
			if conn, _, err := hijacker.Hijack(); err == nil {
				_ = conn.Close()
			}
		}
	case s.ignoreRange:
		_, _ = w.Write(s.pbf)
	default:
		// ServeContent answers a Range with 206, or 416 when it starts at the end.
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(s.pbf))
	}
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
