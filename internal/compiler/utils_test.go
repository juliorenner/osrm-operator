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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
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

	md5Body      *string       // when set, served as the .md5 instead of a valid checksum line
	pbfStatus    int           // when set, the error status every .pbf request gets
	rangedStatus int           // when set, the error status a ranged .pbf request gets
	cutAfter     int           // when set, a .pbf answer drops the connection after this many body bytes
	pace         time.Duration // when set, a .pbf answer sends its body in small chunks, this long apart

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
	default:
		// ServeContent answers a Range with 206, or 416 when it starts at the end.
		http.ServeContent(w, r, "", time.Time{}, s.pbfBody())
	}
}

// pbfBody is the .pbf as ServeContent reads it, cut short or slowed down when the test
// asks for it. The headers always promise the full length.
func (s *downloadTestServer) pbfBody() io.ReadSeeker {
	var body io.ReadSeeker = bytes.NewReader(s.pbf)
	if s.cutAfter > 0 {
		body = &cutReader{ReadSeeker: body, left: s.cutAfter}
	}
	if s.pace > 0 {
		body = &slowReader{ReadSeeker: body, pace: s.pace}
	}
	return body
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

// slowReader hands out the body in small chunks with a pause before each, so a
// download lasts long enough for the script to report progress.
type slowReader struct {
	io.ReadSeeker
	pace time.Duration
}

func (s *slowReader) Read(p []byte) (int, error) {
	const chunk = 4096
	if len(p) > chunk {
		p = p[:chunk]
	}
	time.Sleep(s.pace)
	return s.ReadSeeker.Read(p)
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
	dataDir  string // the directory standing in for the volume
}

// leftoverGrace is how long a run waits, once the script's shell has ended, for every
// process it started to let go of the output. A reporter or sleep still running after
// that fails the test.
const leftoverGrace = 5 * time.Second

// runDownloadScript runs the real download script with /bin/sh in a temporary
// directory standing in for the build volume, with the production progress interval.
// existing, when not nil, is a .pbf an earlier pod of the same Job left on the volume.
func runDownloadScript(t *testing.T, server *downloadTestServer, existing []byte) downloadRun {
	t.Helper()
	return runDownloadScriptReportingEvery(t, downloadProgressInterval, server, existing)
}

// runDownloadScriptReportingEvery is runDownloadScript with the progress interval as
// a parameter. It also checks that the script left nothing on the volume but the .pbf
// and its .md5.
func runDownloadScriptReportingEvery(
	t *testing.T, progressInterval time.Duration, server *downloadTestServer, existing []byte,
) downloadRun {
	t.Helper()
	run := runDownloadScriptWith(t, server, existing, downloadRunOptions{progressInterval: progressInterval})
	assertOnlyTheExtractIsLeft(t, run.dataDir, testPBFName)
	return run
}

// checksumOK is md5sum -c's line for a good .pbf, the last line of a successful run.
const checksumOK = "monaco-261220.osm.pbf: OK"

// testPBFName is the .pbf file name the script derives from the test region and date.
var testPBFName = DatasetBasename(downloadTestRegion, downloadTestSourceDate) + ".osm.pbf"

// downloadRunOptions are the less common ways runDownloadScriptWith can run the script.
type downloadRunOptions struct {
	progressInterval time.Duration                             // required
	interrupt        func(serverURL string, shell *os.Process) // called alongside the run when set
	toolsFirst       string                                    // a directory searched before PATH, to shadow a tool
	onlyStdout       bool                                      // output holds stdout only; stderr is discarded
	seedVolume       func(dataDir string)                      // prepares the volume before the run
}

// runDownloadScriptWith runs the script with options. Every run fails the test when a
// process the script started outlives it by more than leftoverGrace.
func runDownloadScriptWith(
	t *testing.T, server *downloadTestServer, existing []byte, opts downloadRunOptions,
) downloadRun {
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
	if opts.seedVolume != nil {
		opts.seedVolume(dataDir)
	}

	path := os.Getenv("PATH")
	if opts.toolsFirst != "" {
		path = opts.toolsFirst + string(os.PathListSeparator) + path
	}
	cmd := exec.Command(shellInterpreter, "-c", renderDownloadScript(dataDir, ts.URL, opts.progressInterval))
	cmd.Env = []string{
		"PATH=" + path,
		envRegion + "=" + downloadTestRegion,
		envSourceDate + "=" + downloadTestSourceDate,
	}
	out, err := runUntilTheOutputCloses(t, cmd, opts.onlyStdout, func() {
		if opts.interrupt != nil {
			opts.interrupt(ts.URL, cmd.Process)
		}
	})

	run := downloadRun{output: string(out), dataDir: dataDir}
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

// runUntilTheOutputCloses runs cmd with its output on a pipe of our own, calls
// alongside once the command has started, and returns the output once every process
// holding the pipe has let go of it. exec's own pipes cannot tell a leftover process
// apart when the command fails, so the pipe is handled here. With onlyStdout, stderr
// goes to the null device.
func runUntilTheOutputCloses(t *testing.T, cmd *exec.Cmd, onlyStdout bool, alongside func()) ([]byte, error) {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("creating the output pipe: %v", err)
	}
	defer func() { _ = reader.Close() }()
	cmd.Stdout, cmd.Stderr = writer, writer
	if onlyStdout {
		cmd.Stderr = nil
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting the download script: %v", err)
	}
	_ = writer.Close()

	output := make(chan []byte, 1)
	go func() {
		data, _ := io.ReadAll(reader)
		output <- data
	}()
	go alongside()

	waitErr := cmd.Wait()
	select {
	case data := <-output:
		return data, waitErr
	case <-time.After(leftoverGrace):
		t.Fatalf("a process the download script started was still running %s after it ended", leftoverGrace)
		return nil, nil
	}
}

// assertOnlyTheExtractIsLeft fails the test when the script left a file on the volume
// other than the .pbf and its .md5: anything else would end up in the snapshot.
func assertOnlyTheExtractIsLeft(t *testing.T, dataDir, pbfName string) {
	t.Helper()
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		t.Fatalf("listing %s: %v", dataDir, err)
	}
	for _, entry := range entries {
		if name := entry.Name(); name != pbfName && name != pbfName+".md5" {
			t.Errorf("the script left %s on the volume", name)
		}
	}
}

// lastLine is the last non-empty line of the script's output.
func lastLine(output string) string {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	return lines[len(lines)-1]
}

// progressLines are the progress lines in the script's output.
func progressLines(output string) []string {
	var lines []string
	for line := range strings.SplitSeq(output, "\n") {
		if strings.HasPrefix(line, "downloading ") {
			lines = append(lines, line)
		}
	}
	return lines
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
	if got, want := lastLine(run.output), checksumOK; got != want {
		t.Errorf("last output line = %q, want the checksum result %q:\n%s", got, want, run.output)
	}
	if got := progressLines(run.output); len(got) != 0 {
		t.Errorf("a download shorter than the interval printed progress lines %q", got)
	}
}

// progressLine is the shape of a progress line: the file and the size on the volume.
var progressLine = regexp.MustCompile(`^downloading monaco-261220\.osm\.pbf: (\d+) KB$`)

// A download that takes hours must show in the log that it is alive and how far it is.
func TestDownloadScriptReportsProgressDuringASlowDownload(t *testing.T) {
	t.Parallel()
	server := &downloadTestServer{pbf: testExtract(), pace: 200 * time.Millisecond}

	run := runDownloadScriptReportingEvery(t, time.Second, server, nil)

	if run.exitCode != 0 {
		t.Fatalf("exit code = %d, want 0\n%s", run.exitCode, run.output)
	}
	if !bytes.Equal(run.pbf, server.pbf) {
		t.Errorf("the .pbf on the volume differs from the served one (%d bytes, want %d)", len(run.pbf), len(server.pbf))
	}
	lines := progressLines(run.output)
	if len(lines) == 0 {
		t.Fatalf("no progress line during a slow download:\n%s", run.output)
	}
	for _, line := range lines {
		if !progressLine.MatchString(line) {
			t.Errorf("progress line %q does not read %q", line, progressLine)
		}
	}
	if got, want := lastLine(run.output), checksumOK; got != want {
		t.Errorf("last output line = %q, want the checksum result %q:\n%s", got, want, run.output)
	}
}

// A resumed download counts the part an earlier pod fetched: the server's answer
// covers only the rest, but the line shows what is on the volume.
func TestDownloadScriptReportsTheWholeFileWhileResuming(t *testing.T) {
	t.Parallel()
	server := &downloadTestServer{pbf: testExtract(), pace: 400 * time.Millisecond}
	half := len(server.pbf) / 2

	run := runDownloadScriptReportingEvery(t, time.Second, server, server.pbf[:half])

	if run.exitCode != 0 {
		t.Fatalf("exit code = %d, want 0\n%s", run.exitCode, run.output)
	}
	lines := progressLines(run.output)
	if len(lines) == 0 {
		t.Fatalf("no progress line during a slow resume:\n%s", run.output)
	}
	halfKB := half / 1000
	for _, line := range lines {
		match := progressLine.FindStringSubmatch(line)
		if match == nil {
			t.Errorf("progress line %q does not read %q", line, progressLine)
			continue
		}
		if kb, _ := strconv.Atoi(match[1]); kb < halfKB {
			t.Errorf("progress line %q counts only the resumed part, want at least %d KB", line, halfKB)
		}
	}
}

// Progress lines go to stdout, like the script's other progress messages.
func TestDownloadScriptPrintsProgressOnStdout(t *testing.T) {
	t.Parallel()
	server := &downloadTestServer{pbf: testExtract(), pace: 200 * time.Millisecond}

	run := runDownloadScriptWith(t, server, nil, downloadRunOptions{progressInterval: time.Second, onlyStdout: true})

	if run.exitCode != 0 {
		t.Fatalf("exit code = %d, want 0\n%s", run.exitCode, run.output)
	}
	if len(progressLines(run.output)) == 0 {
		t.Errorf("no progress line on stdout:\n%s", run.output)
	}
}

// A reporter that cannot do its job (here: ls and awk broken) must not show in the
// result: the download succeeds, and the broken tools' errors stay out of the log.
func TestDownloadScriptSucceedsWhenTheReporterCannotWork(t *testing.T) {
	t.Parallel()
	brokenTools := t.TempDir()
	for _, tool := range []string{"ls", "awk"} {
		broken := "#!/bin/sh\necho broken " + tool + " >&2\nexit 2\n"
		if err := os.WriteFile(filepath.Join(brokenTools, tool), []byte(broken), 0o700); err != nil { //nolint:gosec // a test script in t.TempDir()
			t.Fatalf("writing the broken %s: %v", tool, err)
		}
	}
	server := &downloadTestServer{pbf: testExtract(), pace: 200 * time.Millisecond}

	run := runDownloadScriptWith(t, server, nil, downloadRunOptions{progressInterval: time.Second, toolsFirst: brokenTools})

	if run.exitCode != 0 {
		t.Fatalf("exit code = %d, want 0\n%s", run.exitCode, run.output)
	}
	if !bytes.Equal(run.pbf, server.pbf) {
		t.Errorf("the .pbf on the volume differs from the served one (%d bytes, want %d)", len(run.pbf), len(server.pbf))
	}
	if strings.Contains(run.output, "broken") {
		t.Errorf("the reporter's errors reached the log:\n%s", run.output)
	}
}

// Nothing the reporter does may sit in curl's way: an entry next to the .pbf that
// nobody can write (once, the name of a headers file curl wrote to) changes nothing.
func TestDownloadScriptSucceedsWithAnUnwritableEntryBesideTheExtract(t *testing.T) {
	t.Parallel()
	server := &downloadTestServer{pbf: testExtract()}
	readOnlyDir := func(dataDir string) {
		if err := os.Mkdir(filepath.Join(dataDir, testPBFName+".headers"), 0o500); err != nil {
			t.Fatalf("seeding the read-only directory: %v", err)
		}
	}

	run := runDownloadScriptWith(t, server, nil, downloadRunOptions{progressInterval: time.Second, seedVolume: readOnlyDir})

	if run.exitCode != 0 {
		t.Fatalf("exit code = %d, want 0\n%s", run.exitCode, run.output)
	}
	if !bytes.Equal(run.pbf, server.pbf) {
		t.Errorf("the .pbf on the volume differs from the served one (%d bytes, want %d)", len(run.pbf), len(server.pbf))
	}
	if got, want := lastLine(run.output), checksumOK; got != want {
		t.Errorf("last output line = %q, want the checksum result %q:\n%s", got, want, run.output)
	}
}

// sleep 0 would make the reporter a busy loop, so an interval under a second rounds
// up to one.
func TestDownloadScriptSleepsAtLeastOneSecondBetweenLines(t *testing.T) {
	script := renderDownloadScript("/data", "http://example.invalid", 100*time.Millisecond)

	if !strings.Contains(script, "sleep 1 </dev/null >/dev/null 2>&1 &") {
		t.Errorf("the script does not sleep 1 s between progress lines for a 100 ms interval:\n%s", script)
	}
}

// curl killed outright (SIGKILL) while progress is being reported: the script fails as
// for any broken download, and the reporter stops with it. The long interval keeps a
// left-behind sleep visible.
func TestDownloadScriptStopsReportingWhenCurlIsKilled(t *testing.T) {
	t.Parallel()
	server := &downloadTestServer{pbf: testExtract(), pace: 300 * time.Millisecond}

	killCurl := func(serverURL string, _ *os.Process) {
		time.Sleep(1500 * time.Millisecond)
		killExtractDownload(t, serverURL)
	}
	run := runDownloadScriptWith(t, server, nil, downloadRunOptions{progressInterval: 30 * time.Second, interrupt: killCurl})

	if run.exitCode == 0 || run.exitCode == int(sourceNotFoundExitCode) {
		t.Errorf("exit code = %d, want non-zero and not %d\n%s", run.exitCode, sourceNotFoundExitCode, run.output)
	}
	if !strings.HasPrefix(lastLine(run.output), "could not fetch ") {
		t.Errorf("last output line = %q, want the download failure:\n%s", lastLine(run.output), run.output)
	}
	assertOnlyTheExtractIsLeft(t, run.dataDir, testPBFName)
}

// killExtractDownload sends SIGKILL to the curl fetching the .pbf from serverURL.
func killExtractDownload(t *testing.T, serverURL string) {
	t.Helper()
	pattern := regexp.QuoteMeta(serverURL+"/"+downloadTestRegion+"/"+
		DatasetBasename(downloadTestRegion, downloadTestSourceDate)+".osm.pbf") + "$"
	if out, err := exec.Command("pkill", "-KILL", "-f", pattern).CombinedOutput(); err != nil {
		t.Errorf("killing curl (pkill -f %q): %v %s", pattern, err, out)
	}
}

// The script's shell killed from outside: the reporter notices the shell is gone and
// stops by itself. SIGKILL because no shell runs a trap on it; bash runs its EXIT trap
// on SIGTERM and would hide a reporter that cannot stop on its own.
func TestDownloadScriptStopsReportingWhenTheScriptIsKilled(t *testing.T) {
	t.Parallel()
	server := &downloadTestServer{pbf: testExtract(), pace: 200 * time.Millisecond}

	killShell := func(_ string, shell *os.Process) {
		time.Sleep(1200 * time.Millisecond)
		_ = shell.Signal(syscall.SIGKILL)
	}
	run := runDownloadScriptWith(t, server, nil, downloadRunOptions{progressInterval: time.Second, interrupt: killShell})

	if run.exitCode == 0 {
		t.Errorf("exit code = 0 after SIGKILL, want a failure\n%s", run.output)
	}
}

// A download cut mid-way, while progress is being reported, fails as before and leaves
// nothing running behind it. The long interval keeps a left-behind sleep visible.
func TestDownloadScriptStopsReportingWhenTheDownloadIsCut(t *testing.T) {
	t.Parallel()
	server := &downloadTestServer{pbf: testExtract(), pace: 100 * time.Millisecond, cutAfter: 3 * 4096}

	start := time.Now()
	run := runDownloadScriptReportingEvery(t, 30*time.Second, server, nil)

	if run.exitCode == 0 || run.exitCode == int(sourceNotFoundExitCode) {
		t.Errorf("exit code = %d, want non-zero and not %d\n%s", run.exitCode, sourceNotFoundExitCode, run.output)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("the script took %s to fail, want it to return once the download fails", elapsed)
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
