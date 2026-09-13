//go:build windows

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openabstractions/abstraction-facade/go/supervision"
)

// standInRecords is the relay's record writer in this test binary: each
// record is one JSON line appended to file; "" drops them.
func standInRecords(file string) recordWriter {
	if file == "" {
		return nil
	}
	var mu sync.Mutex
	return func(_ context.Context, level int64, message string, attrs map[string]string) error {
		mu.Lock()
		defer mu.Unlock()
		raw, err := json.Marshal(map[string]any{"level": level, "msg": message, "attrs": attrs})
		if err != nil {
			return err
		}
		f, err := os.OpenFile(file, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = f.Write(append(raw, '\n'))
		return err
	}
}

// standInPrinter is a started server's output: lines on both streams, a
// progress bar, then, once gate exists, one more line. A failed print exits 7.
func standInPrinter(gate string) int {
	fmt.Println("Total VRAM 8192 MB, total RAM 32768 MB")
	fmt.Fprintln(os.Stderr, "Traceback: fetch https://user:pa55word@example.com/m failed")
	fmt.Print("sampling 10%\rsampling 50%\rsampling 100%\r\n")
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(gate); err == nil {
			break
		}
		if time.Now().After(deadline) {
			return 6
		}
	}
	if _, err := fmt.Println("printed after the connector ended"); err != nil {
		return 7
	}
	return 0
}

type relayedRecord struct {
	Level int64             `json:"level"`
	Msg   string            `json:"msg"`
	Attrs map[string]string `json:"attrs"`
}

func readRelayed(t *testing.T, file string) []relayedRecord {
	t.Helper()
	f, err := os.Open(file)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []relayedRecord
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		var r relayedRecord
		if err := json.Unmarshal(scanner.Bytes(), &r); err != nil {
			t.Fatalf("%v: %s", err, scanner.Bytes())
		}
		out = append(out, r)
	}
	return out
}

// A started Comfy Desktop server's output becomes records of this program,
// one per line, naming the launch, the started program and the stream; no
// log file is written. The relay outlives the connector's reading: a line the
// server prints after the connector stopped reading still arrives, and the
// server's print succeeds.
func TestTheStartedServersOutputBecomesRecords(t *testing.T) {
	const childEnv = "OA_COMFY_RELAY_TEST_CHILD"
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv(childEnv) == "" && !desktopFixtureCanBreakAway(t) {
		// The connector runs in a job that lets its retained starts break
		// away, as the runtime's does; this test's job may not.
		log, err := os.Create(filepath.Join(t.TempDir(), "child.log"))
		if err != nil {
			t.Fatal(err)
		}
		defer log.Close()
		child, err := supervision.Start(context.Background(), supervision.Options{
			Executable: self, Args: []string{"-test.run=^TestTheStartedServersOutputBecomesRecords$"},
			Env: append(os.Environ(), childEnv+"=1"), Stdout: log, Stderr: log, ForceTimeout: 10 * time.Second, AllowBreakaway: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		code, err := child.Wait()
		raw, _ := os.ReadFile(log.Name())
		if err != nil || code != 0 || !strings.Contains(string(raw), "PASS") {
			t.Fatalf("the test in a job allowing breakaway: exit %d %v\n%s", code, err, raw)
		}
		return
	}
	root := t.TempDir()
	records := filepath.Join(root, "records.jsonl")
	gate := filepath.Join(root, "gate")
	t.Setenv("OA_STANDIN_RELAY_RECORDS", records)
	launch := outputLaunchID()
	srv, err := startDesktopServer(desktopLaunch{Program: self, Dir: root, Env: []string{"OA_STANDIN_PRINT=" + gate}}, launch, nil,
		func(warning string) { t.Errorf("the relay did not start: %s", warning) })
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(20 * time.Second); srv.log.phase() != 'K'; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the server's output never reached the connector")
		}
	}
	// The connector ends: it stops reading the echo and releases the server.
	srv.close()
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-srv.exited:
	case <-time.After(30 * time.Second):
		t.Fatal("the server did not exit")
	}
	if srv.code != 0 {
		t.Fatalf("the server exited %d after the connector ended", srv.code)
	}
	want := map[string]string{
		"Total VRAM 8192 MB, total RAM 32768 MB":                      "stdout",
		"Traceback: fetch https://user:pa55word@example.com/m failed": "stderr",
		"sampling 100%":                     "stdout",
		"printed after the connector ended": "stdout",
	}
	var got []relayedRecord
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		got = readRelayed(t, records)
		if len(got) >= len(want) || time.Now().After(deadline) {
			break
		}
	}
	if len(got) != len(want) {
		t.Fatalf("records %+v", got)
	}
	for _, r := range got {
		stream, ok := want[r.Msg]
		if !ok || r.Level != nativeLevelInfo || r.Attrs["output.stream"] != stream || r.Attrs["output.launch"] != launch ||
			!strings.EqualFold(r.Attrs["output.program"], self) {
			t.Errorf("record %+v", r)
		}
	}
	// The client redacts nothing (LOG-S19): the service does on admission.
	logs := []string{}
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(d.Name(), ".log") {
			logs = append(logs, path)
		}
		return nil
	})
	if len(logs) != 0 {
		t.Fatalf("log files written: %v", logs)
	}
}

// Lines are cut at their ends; a carriage return starts one over, a CRLF ends
// one, and a line without an end is cut at outputLineLimit with its rest
// dropped up to the next newline, so a secret straddling the cut never
// becomes a record of its own (security review of L3, finding 4).
func TestOutputLinesAreSplitAsAConsoleShowsThem(t *testing.T) {
	long := strings.Repeat("x", outputLineLimit+10)
	input := "one\r\ntwo\n\n  indented\nbar 1%\rbar 99%\r\n" + long + "\nlast"
	var got []string
	scanOutputLines(strings.NewReader(input), func(line string) { got = append(got, line) })
	want := []string{"one", "two", "  indented", "bar 99%", long[:outputLineLimit], "last"}
	if !slices.Equal(got, want) {
		t.Fatalf("lines %q", got)
	}
}

// Lines arriving while OA logging fails are dropped, counted and named in one
// warning once it works again; the reader never waits for logging.
func TestOutputRecordsDropWhileLoggingFails(t *testing.T) {
	var mu sync.Mutex
	failing := true
	var written []string
	write := func(_ context.Context, level int64, message string, attrs map[string]string) error {
		mu.Lock()
		defer mu.Unlock()
		if failing {
			return fmt.Errorf("logging unavailable")
		}
		written = append(written, fmt.Sprintf("%d %s %s", level, message, attrs["output.dropped"]))
		return nil
	}
	o := newOutputRecords(write, `C:\ComfyUI\python.exe`, "l1")
	o.add("stdout", "lost one")
	o.add("stdout", "lost two")
	for deadline := time.Now().Add(5 * time.Second); o.dropped.Load() < 2; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no drop counted")
		}
	}
	o.close()
	// A fresh writer after the retry time delivers the count first.
	o = newOutputRecords(write, `C:\ComfyUI\python.exe`, "l1")
	o.dropped.Store(2)
	mu.Lock()
	failing = false
	mu.Unlock()
	o.add("stderr", "kept")
	o.close()
	if !slices.Equal(written, []string{"4 2 lines of python.exe's output were not recorded while OpenAbstractions logging was unavailable 2", "0 kept "}) {
		t.Fatalf("written %q", written)
	}
}
