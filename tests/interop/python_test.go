//go:build interop || interop_multicast

package interop

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/zenoh"
)

const (
	readyTimeout = 10 * time.Second
	ioTimeout    = 15 * time.Second
	// Line-protocol sentinels — keep in sync with python_common.py.
	readyMarker = "READY"
	doneMarker  = "DONE"
	goMarker    = "GO"
)

// Compose files, relative to the directory `go test` runs the tests in.
const (
	composeFile          = "../docker-compose.yml"
	multicastComposeFile = "../docker-compose.multicast.yml"
)

// pyProc wraps a docker-compose-exec'd Python script with stdin/stdout plumbing.
type pyProc struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader
	lines  chan string // decoded stdout lines (one per line)
	errs   chan error  // stdout-reader error or EOF
	done   chan struct{}
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// startPythonIn launches `docker compose exec -T python python /work/<script>`
// with args, against the services of composeFile.
func startPythonIn(t *testing.T, composeFile, script string, args ...string) *pyProc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	full := append([]string{
		"compose", "-f", composeFile, "exec", "-T", "python",
		"python", "/work/" + script,
	}, args...)
	cmd := exec.CommandContext(ctx, "docker", full...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		t.Fatalf("stdin pipe: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		t.Fatalf("stdout pipe: %v", err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatalf("docker compose exec python: %v", err)
	}

	p := &pyProc{
		cmd:    cmd,
		stdin:  stdin,
		stdout: bufio.NewReader(stdout),
		lines:  make(chan string, 64),
		errs:   make(chan error, 1),
		done:   make(chan struct{}),
		cancel: cancel,
	}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		defer close(p.lines)
		for {
			line, err := p.stdout.ReadString('\n')
			if line != "" {
				// Guard the send against close(t) so a stuck test never
				// deadlocks this goroutine on a full channel.
				select {
				case p.lines <- strings.TrimRight(line, "\n"):
				case <-p.done:
					return
				}
			}
			if err != nil {
				p.errs <- err
				return
			}
		}
	}()
	return p
}

// waitFor reads lines until it sees want or the timeout fires.
// Unexpected lines in between are logged but tolerated.
func (p *pyProc) waitFor(t *testing.T, want string, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case line, ok := <-p.lines:
			if !ok {
				t.Fatalf("python stdout closed while waiting for %q", want)
			}
			if line == want {
				return
			}
			t.Logf("python > %s (waiting for %q)", line, want)
		case err := <-p.errs:
			if err != nil && !errors.Is(err, io.EOF) {
				t.Fatalf("python stdout error: %v", err)
			}
		case <-deadline:
			t.Fatalf("timeout waiting for %q from python", want)
		}
	}
}

// readLine returns the next line or fails on timeout.
func (p *pyProc) readLine(t *testing.T, timeout time.Duration) string {
	t.Helper()
	select {
	case line, ok := <-p.lines:
		if !ok {
			t.Fatalf("python stdout closed unexpectedly")
		}
		return line
	case <-time.After(timeout):
		t.Fatalf("timeout waiting for a line from python")
	}
	return ""
}

// sendLine writes line + "\n" to the child's stdin. Fails the test on
// write error (the child script is presumably gone).
func (p *pyProc) sendLine(t *testing.T, line string) {
	t.Helper()
	if _, err := io.WriteString(p.stdin, line+"\n"); err != nil {
		t.Fatalf("write %q: %v", line, err)
	}
}

// signalGo wakes a Python script parked at `sys.stdin.readline() == "GO"`.
func (p *pyProc) signalGo(t *testing.T) { p.sendLine(t, goMarker) }

// close closes stdin (triggering the script's EOF-exit path) and waits for
// the process. Errors are logged, not failed, so a lingering python exit
// code doesn't mask the real test failure.
func (p *pyProc) close(t *testing.T) {
	t.Helper()
	close(p.done) // wake a send-blocked reader, if any
	_ = p.stdin.Close()
	waitErr := make(chan error, 1)
	go func() { waitErr <- p.cmd.Wait() }()
	select {
	case err := <-waitErr:
		if err != nil && !errors.As(err, new(*exec.ExitError)) {
			t.Logf("python wait: %v", err)
		}
	case <-time.After(5 * time.Second):
		p.cancel()
		t.Logf("python did not exit in time; killed")
		<-waitErr
	}
	p.wg.Wait()
}

// pyRecord matches the JSON schema emitted by python_common.sample_to_json /
// reply_to_json. Fields not produced by a given helper are left as the zero value.
//
// Kind is json.RawMessage because sample_to_json emits an int (0/1, matching
// wire SampleKind) while reply_to_json emits a string ("ok"/"err"). Callers
// use ReplyKind() or SampleKind() to pick the right decoding.
type pyRecord struct {
	Kind            json.RawMessage `json:"kind"`
	Key             string          `json:"key"`
	Payload         string          `json:"payload"` // base64
	Encoding        string          `json:"encoding,omitempty"`
	Priority        *int            `json:"priority,omitempty"`
	Congestion      *int            `json:"congestion,omitempty"`
	Express         *bool           `json:"express,omitempty"`
	Timestamp       *pyTimestamp    `json:"timestamp,omitempty"`
	Attachment      *string         `json:"attachment,omitempty"`  // base64; nil when absent
	ReplySampleKind *int            `json:"sample_kind,omitempty"` // "ok" replies only
}

// pyTimestamp mirrors the timestamp dict emitted by python_common.
type pyTimestamp struct {
	NTP64 uint64 `json:"ntp64"`
	ZID   string `json:"zid"`
}

// ReplyKind returns the reply-kind string ("ok"/"err") or "" if not a string.
func (r pyRecord) ReplyKind() string {
	var s string
	if err := json.Unmarshal(r.Kind, &s); err != nil {
		return ""
	}
	return s
}

// SampleKind returns the sample kind, or -1 if the Kind field is not an int
// (e.g. record came from reply_to_json).
func (r pyRecord) SampleKind() zenoh.SampleKind {
	var n int
	if err := json.Unmarshal(r.Kind, &n); err != nil {
		return zenoh.SampleKind(^uint8(0))
	}
	return zenoh.SampleKind(n)
}

// decodeRecord parses one JSON line into pyRecord and b64-decodes its payload.
func decodeRecord(t *testing.T, line string) (pyRecord, []byte) {
	t.Helper()
	var r pyRecord
	if err := json.Unmarshal([]byte(line), &r); err != nil {
		t.Fatalf("decode %q: %v", line, err)
	}
	raw, err := base64.StdEncoding.DecodeString(r.Payload)
	if err != nil {
		t.Fatalf("b64 %q: %v", r.Payload, err)
	}
	return r, raw
}
