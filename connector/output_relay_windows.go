//go:build windows

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/openabstractions/abstraction-facade/go/supervision"
	"golang.org/x/sys/windows"
)

// A started Comfy Desktop server's standard output and error become OA
// logging records of this application, one per line (designs/0.9.0/logging.md
// 3.1; architect ruling C1 of 2026-11-23; A9 of 2026-11-22). No file holds
// them.
//
// The server outlives the connector, and a server whose output pipe lost its
// reader fails its next print. The connector therefore starts itself as
// "output-relay" beside the server, outside the connector's job, holding the
// pipes' read ends. The relay writes each line as a record of this program,
// the only identity it can attest, with attributes the launch gives it: the
// started program, the stream and a launch id. A line's content never names
// its emitter. The relay echoes each line to the connector, which keeps the
// start's phase and last line in memory; once the connector ends, the relay
// keeps writing records until the server's output ends.

// outputRelayOperation is the connector operation that carries a started
// server's output to OA logging.
const outputRelayOperation = "output-relay"

// outputRelayEnvironment carries the relay's outputRelaySpec as JSON.
const outputRelayEnvironment = "OA_COMFYUI_OUTPUT_RELAY"

// outputRelaySpec names the relay's two inherited read handles and the launch
// whose output they carry.
type outputRelaySpec struct {
	Stdout  uint64 `json:"stdout"`
	Stderr  uint64 `json:"stderr"`
	Program string `json:"program"`
	Launch  string `json:"launch"`
}

const (
	// outputLineLimit cuts a line without an end; the logging service cuts
	// a message at 16 KiB too.
	outputLineLimit = 16 << 10
	// outputQueue bounds the lines waiting for OA logging.
	outputQueue = 1024
	// outputRetry is how long lines are dropped after OA logging failed.
	outputRetry = 30 * time.Second
	// outputDrain bounds the delivery of queued lines once the output ended.
	outputDrain = 5 * time.Second
)

// recordWriter writes one OA logging record of this program.
type recordWriter func(ctx context.Context, level int64, message string, attrs map[string]string) error

// outputLaunchID is a fresh id tying a launch's records together.
func outputLaunchID() string {
	raw := make([]byte, 8)
	_, _ = rand.Read(raw)
	return hex.EncodeToString(raw)
}

// scanOutputLines calls emit with each line of r until r ends. A carriage
// return starts the line over, as a console shows a progress bar; a line
// longer than outputLineLimit is cut there and its rest, up to the next
// newline, is dropped, so a credential that straddles the cut never becomes
// a record of its own the service cannot recognise.
func scanOutputLines(r io.Reader, emit func(string)) {
	reader := bufio.NewReaderSize(r, outputLineLimit)
	var pending []byte
	skipping := false
	flush := func() {
		line := bytes.TrimRight(pending, "\r\n")
		if i := bytes.LastIndexByte(line, '\r'); i >= 0 {
			line = line[i+1:]
		}
		text := strings.TrimRightFunc(strings.ToValidUTF8(string(line), "�"), unicode.IsSpace)
		pending = pending[:0]
		if text != "" {
			emit(text)
		}
	}
	for {
		chunk, err := reader.ReadSlice('\n')
		if skipping {
			// The rest of a cut line.
			if err == nil {
				skipping = false
			} else if !errors.Is(err, bufio.ErrBufferFull) {
				return
			}
			continue
		}
		pending = append(pending, chunk...)
		switch {
		case err == nil:
			flush()
		case errors.Is(err, bufio.ErrBufferFull):
			// Only what follows the last carriage return shows; one ending
			// the chunk may begin a CRLF.
			if len(pending) > 1 {
				if i := bytes.LastIndexByte(pending[:len(pending)-1], '\r'); i >= 0 {
					pending = append(pending[:0], pending[i+1:]...)
				}
			}
			if len(pending) >= outputLineLimit {
				flush()
				skipping = true
			}
		default:
			flush()
			return
		}
	}
}

// outputRecords writes a started program's lines as records of this program
// without holding up the reader. A line that finds the queue full, or arrives
// within outputRetry of a failed write, is dropped and counted; the next
// delivered line is preceded by one warning with the count.
type outputRecords struct {
	lines   chan [2]string
	done    chan struct{}
	dropped atomic.Int64
}

func newOutputRecords(write recordWriter, program, launch string) *outputRecords {
	o := &outputRecords{lines: make(chan [2]string, outputQueue), done: make(chan struct{})}
	attrs := func(extra map[string]string) map[string]string {
		out := map[string]string{"output.program": program, "output.launch": launch}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	send := func(level int64, message string, extra map[string]string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return write(ctx, level, message, attrs(extra))
	}
	go func() {
		defer close(o.done)
		var retryAt time.Time
		for line := range o.lines {
			if write == nil || time.Now().Before(retryAt) {
				o.dropped.Add(1)
				continue
			}
			if n := o.dropped.Load(); n > 0 {
				message := fmt.Sprintf("%d lines of %s's output were not recorded while OpenAbstractions logging was unavailable", n, filepath.Base(program))
				if err := send(nativeLevelWarn, message, map[string]string{"output.dropped": strconv.FormatInt(n, 10)}); err != nil {
					retryAt = time.Now().Add(outputRetry)
					o.dropped.Add(1)
					continue
				}
				o.dropped.Add(-n)
			}
			if err := send(nativeLevelInfo, line[1], map[string]string{"output.stream": line[0]}); err != nil {
				retryAt = time.Now().Add(outputRetry)
				o.dropped.Add(1)
			}
		}
	}()
	return o
}

func (o *outputRecords) add(stream, line string) {
	select {
	case o.lines <- [2]string{stream, line}:
	default:
		o.dropped.Add(1)
	}
}

// close delivers the queued lines within outputDrain.
func (o *outputRecords) close() {
	close(o.lines)
	select {
	case <-o.done:
	case <-time.After(outputDrain):
	}
}

// relayOutput reads each stream to its end, adding every line to records and
// handing it to echo.
func relayOutput(streams map[string]io.Reader, records *outputRecords, echo func(string)) {
	var wg sync.WaitGroup
	for stream, r := range streams {
		wg.Add(1)
		go func() {
			defer wg.Done()
			scanOutputLines(r, func(line string) {
				records.add(stream, line)
				echo(line)
			})
		}()
	}
	wg.Wait()
}

// lineEcho writes each line to w until a write fails: the connector that
// read the echo has ended.
func lineEcho(w io.Writer) func(string) {
	var mu sync.Mutex
	return func(line string) {
		mu.Lock()
		defer mu.Unlock()
		if w == nil {
			return
		}
		if _, err := io.WriteString(w, line+"\n"); err != nil {
			w = nil
		}
	}
}

// runOutputRelay is the output-relay operation: it reads the server output
// handles outputRelayEnvironment names until both end, writes each line
// through write and echoes it to echo.
func runOutputRelay(echo io.Writer, write recordWriter) error {
	var spec outputRelaySpec
	if err := json.Unmarshal([]byte(os.Getenv(outputRelayEnvironment)), &spec); err != nil {
		return fmt.Errorf("output relay: %w", err)
	}
	streams := map[string]io.Reader{}
	for name, h := range map[string]uint64{"stdout": spec.Stdout, "stderr": spec.Stderr} {
		if kind, err := windows.GetFileType(windows.Handle(h)); h == 0 || err != nil || kind != windows.FILE_TYPE_PIPE {
			return fmt.Errorf("output relay: the %s handle is not a pipe", name)
		}
		f := os.NewFile(uintptr(h), name)
		defer f.Close()
		streams[name] = f
	}
	records := newOutputRecords(write, spec.Program, spec.Launch)
	relayOutput(streams, records, lineEcho(echo))
	records.close()
	return nil
}

// serverOutput is the pipes a started server writes to, and the phase and
// last line of what it wrote.
type serverOutput struct {
	// stdout and stderr are the ends the server writes; started closes the
	// connector's copies.
	stdout, stderr *os.File
	log            *serverLog
	echo           *os.File
}

// startServerOutput makes the started program's pipes and starts the relay
// reading them. When the relay cannot start, the server writes to the null
// device instead: its output is not kept, and a write never fails once the
// connector has exited (security review of L3, finding 6).
func startServerOutput(program, launch string, write recordWriter, warn func(string)) (*serverOutput, error) {
	outR, outW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		outR.Close()
		outW.Close()
		return nil, err
	}
	o := &serverOutput{stdout: outW, stderr: errW, log: newServerLog()}
	if err := o.startRelay(outR, errR, program, launch); err == nil {
		outR.Close()
		errR.Close()
		return o, nil
	} else if warn != nil {
		warn("ComfyUI's output is not kept: " + err.Error())
	}
	for _, f := range []*os.File{outR, outW, errR, errW} {
		f.Close()
	}
	// Two handles: each stream is its own handle in the child's list.
	if o.stdout, err = os.OpenFile(os.DevNull, os.O_WRONLY, 0); err != nil {
		return nil, err
	}
	if o.stderr, err = os.OpenFile(os.DevNull, os.O_WRONLY, 0); err != nil {
		o.stdout.Close()
		return nil, err
	}
	o.log.end()
	return o, nil
}

// startRelay starts this program as the output relay, outside the
// connector's job, with the read ends and an echo pipe back.
func (o *serverOutput) startRelay(outR, errR *os.File, program, launch string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	for _, f := range []*os.File{outR, errR} {
		if err := windows.SetHandleInformation(windows.Handle(f.Fd()), windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
			return err
		}
	}
	restore := func() {
		for _, f := range []*os.File{outR, errR} {
			_ = windows.SetHandleInformation(windows.Handle(f.Fd()), windows.HANDLE_FLAG_INHERIT, 0)
		}
	}
	spec, err := json.Marshal(outputRelaySpec{Stdout: uint64(outR.Fd()), Stderr: uint64(errR.Fd()), Program: program, Launch: launch})
	if err != nil {
		restore()
		return err
	}
	echoR, echoW, err := os.Pipe()
	if err != nil {
		restore()
		return err
	}
	relay, err := supervision.StartRetained(context.Background(), supervision.Options{
		Executable: self, Args: []string{outputRelayOperation},
		Env:    mergeEnvironment(os.Environ(), []string{outputRelayEnvironment + "=" + string(spec)}),
		Stdout: echoW, Inherit: []uintptr{outR.Fd(), errR.Fd()},
	})
	echoW.Close()
	if err != nil {
		echoR.Close()
		restore()
		return err
	}
	relay.Release()
	o.echo = echoR
	go func() {
		scanOutputLines(echoR, o.log.add)
		o.log.end()
	}()
	return nil
}

// started closes the connector's copies of the server's ends, so the output
// ends when the server's processes have.
func (o *serverOutput) started() {
	o.stdout.Close()
	o.stderr.Close()
}

// close stops reading the relay's echo; the relay keeps writing records.
func (o *serverOutput) close() {
	if o.echo != nil {
		o.echo.Close()
	}
}

// serverLog is the phase and last line of a started server's output, kept in
// memory.
type serverLog struct {
	mu    sync.Mutex
	last  string
	seen  map[string]bool
	done  chan struct{}
	ended sync.Once
	// changed holds one signal once a phase's first mark appeared.
	changed chan struct{}
}

func newServerLog() *serverLog {
	return &serverLog{seen: map[string]bool{}, done: make(chan struct{}), changed: make(chan struct{}, 1)}
}

// serverMarks are the output lines each phase starts with.
var serverMarks = map[string][]string{
	"custom_nodes": {"Prestartup times for custom nodes", "Total VRAM", "custom_nodes", "Import times for custom nodes"},
	"listening":    {"Starting server", "To see the GUI go to"},
}

func (l *serverLog) add(line string) {
	line = strings.TrimSpace(line)
	if line == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.last = line
	for phase, marks := range serverMarks {
		for _, mark := range marks {
			if strings.Contains(line, mark) && !l.seen[phase] {
				l.seen[phase] = true
				select {
				case l.changed <- struct{}{}:
				default:
				}
			}
		}
	}
}

// end marks the output read to its end.
func (l *serverLog) end() { l.ended.Do(func() { close(l.done) }) }

// phase is L, K or W from the output so far.
func (l *serverLog) phase() byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case l.seen["listening"]:
		return 'W'
	case l.seen["custom_nodes"]:
		return 'K'
	}
	return 'L'
}

// lastLine is the output's last line, at most 400 bytes, read once the output
// ended or a second passed.
func (l *serverLog) lastLine() string {
	select {
	case <-l.done:
	case <-time.After(time.Second):
	}
	l.mu.Lock()
	last := l.last
	l.mu.Unlock()
	if len(last) > 400 {
		last = strings.ToValidUTF8(last[:400], "")
	}
	return last
}
