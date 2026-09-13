//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"github.com/openabstractions/abstraction-facade/go/supervision"
	"golang.org/x/sys/windows"
)

// Starting a Comfy Desktop install's server (architect ruling 2026-11-12,
// adopters/comfyui/connector/README.md, "OA starts a Comfy Desktop install"; desktop_launch.go chooses the command).
//
// open, for a Comfy Desktop install with no ComfyUI serving:
//   - Desktop runs the install (a live comfy-procs record or port lock):
//     phase Y, nothing starts, and the connector attaches once it listens.
//   - Desktop's own program runs: phase D. OA starts nothing while it runs,
//     since two servers on one install share its user folder and assets
//     database, and Desktop refuses a second copy for that reason. The
//     connector attaches when the person starts ComfyUI there, and starts
//     the server itself once Desktop has closed.
//   - Otherwise the connector starts the install's server headless with
//     Desktop's command, in a job object without kill-on-close, outside the
//     connector's job: it outlives the connector and a runtime restart. Its
//     output becomes OA logging records (output_relay_windows.go), the
//     launcher and server are recorded
//     by PID and creation time (started.go), and the phases read L
//     launching, K loading custom nodes, W listening, then R once the
//     connector serves it.
//   - A missing fact keeps the person's start: Comfy Desktop opens on its
//     dashboard as before (decf4a337).
//
// The served server stops only by the Apps page's Stop or when Desktop takes
// the install over: a live comfy-procs record of the install beside OA's
// server makes the connector ask it to stop once idle, then attach to
// Desktop's.

// stillActive is GetExitCodeProcess's code of a running process.
const stillActive = 259

func init() { processImage = windowsProcesses{}.image }

// liveProcess reads pid's creation time as a FILETIME count while it runs.
func liveProcess(pid int) (uint64, bool) {
	if pid <= 0 {
		return 0, false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return 0, false
	}
	defer windows.CloseHandle(h)
	return handleLiveness(h)
}

func handleLiveness(h windows.Handle) (uint64, bool) {
	var code uint32
	if windows.GetExitCodeProcess(h, &code) != nil || code != stillActive {
		return 0, false
	}
	var creation, exit, kernel, user windows.Filetime
	if windows.GetProcessTimes(h, &creation, &exit, &kernel, &user) != nil {
		return 0, false
	}
	return uint64(creation.HighDateTime)<<32 | uint64(creation.LowDateTime), true
}

// processCommandLine reads pid's command line, split as Windows splits it.
func processCommandLine(pid int) ([]string, error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(h)
	buffer := make([]byte, 64<<10)
	var size uint32
	if err := windows.NtQueryInformationProcess(h, windows.ProcessCommandLineInformation, unsafe.Pointer(&buffer[0]), uint32(len(buffer)), &size); err != nil {
		return nil, err
	}
	line := (*windows.NTUnicodeString)(unsafe.Pointer(&buffer[0])).String()
	return windows.DecomposeCommandLine(line)
}

// programVersion is program's product version as major.minor.patch, the
// version an Electron app reports; "" when unreadable.
func programVersion(program string) string {
	size, err := windows.GetFileVersionInfoSize(program, nil)
	if err != nil || size == 0 || size > 1<<20 {
		return ""
	}
	data := make([]byte, size)
	if windows.GetFileVersionInfo(program, 0, size, unsafe.Pointer(&data[0])) != nil {
		return ""
	}
	var fixed *windows.VS_FIXEDFILEINFO
	var length uint32
	if windows.VerQueryValue(unsafe.Pointer(&data[0]), `\`, unsafe.Pointer(&fixed), &length) != nil || fixed == nil || length < uint32(unsafe.Sizeof(*fixed)) {
		return ""
	}
	return fmt.Sprintf("%d.%d.%d", fixed.ProductVersionMS>>16, fixed.ProductVersionMS&0xffff, fixed.ProductVersionLS>>16)
}

// programRuns is whether a process runs program, compared without case.
func programRuns(program string) bool { return len(programProcesses(program)) > 0 }

// programProcesses are the processes that run program.
func programProcesses(program string) []int {
	if program == "" {
		return nil
	}
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer windows.CloseHandle(snapshot)
	name := strings.ToLower(filepath.Base(program))
	var pids []int
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		if strings.ToLower(windows.UTF16ToString(entry.ExeFile[:])) != name {
			continue
		}
		if image, ok := (windowsProcesses{}).image(int(entry.ProcessID)); ok && strings.EqualFold(filepath.Clean(image), filepath.Clean(program)) {
			pids = append(pids, int(entry.ProcessID))
		}
	}
	return pids
}

// ownedServer is a server the connector started.
type ownedServer struct {
	launcher startedProcess
	process  *supervision.RetainedProcess
	exited   chan struct{}
	code     uint32
	log      *serverLog
	output   *serverOutput
}

// startDesktopServer starts the selected backend in a retained supervision job.
// Its output becomes OA logging records of launchID (output_relay_windows.go);
// write carries them when the relay cannot start, and warn reports that.
func startDesktopServer(launch desktopLaunch, launchID string, write recordWriter, warn func(string)) (*ownedServer, error) {
	output, err := startServerOutput(launch.Program, launchID, write, warn)
	if err != nil {
		return nil, err
	}
	process, err := supervision.StartRetained(context.Background(), supervision.Options{
		Executable: launch.Program, Args: launch.Args, Dir: launch.Dir,
		Env: mergeEnvironment(os.Environ(), launch.Env), Stdout: output.stdout, Stderr: output.stderr,
	})
	output.started()
	if err != nil {
		output.close()
		return nil, fmt.Errorf("start ComfyUI's server outside the connector job: %w", err)
	}
	s := &ownedServer{process: process, exited: make(chan struct{}), log: output.log, output: output}
	created := windows.NsecToFiletime(process.Started().UnixNano())
	filetime := uint64(created.HighDateTime)<<32 | uint64(created.LowDateTime)
	s.launcher = startedProcess{PID: process.PID(), Created: strconv.FormatUint(filetime, 10)}
	go func() {
		code, err := process.Wait()
		if err != nil {
			code = 1
		}
		s.code = uint32(code)
		close(s.exited)
	}()
	return s, nil
}

// close releases the server's job and stops reading its output's echo; the
// server and the relay keep running.
func (s *ownedServer) close() {
	s.process.Release()
	s.output.close()
}

// mergeEnvironment is base with set's variables replacing those of the same
// name.
func mergeEnvironment(base, set []string) []string {
	key := func(entry string) string {
		name, _, _ := strings.Cut(entry, "=")
		return strings.ToUpper(name)
	}
	replaced := map[string]bool{}
	for _, entry := range set {
		replaced[key(entry)] = true
	}
	out := make([]string, 0, len(base)+len(set))
	for _, entry := range base {
		if !replaced[key(entry)] {
			out = append(out, entry)
		}
	}
	return append(out, set...)
}

// stopRecorded stops each recorded process that still runs with its recorded
// creation time.
func stopRecorded(processes []startedProcess) {
	for _, p := range processes {
		h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_TERMINATE, false, uint32(p.PID))
		if err != nil {
			continue
		}
		if created, ok := handleLiveness(h); ok && strconv.FormatUint(created, 10) == p.Created {
			_ = windows.TerminateProcess(h, 1)
		}
		windows.CloseHandle(h)
	}
}

// waitRecorded waits up to grace for every recorded process to end.
func waitRecorded(ctx context.Context, processes []startedProcess, grace time.Duration) bool {
	deadline := time.Now().Add(grace)
	for {
		alive := false
		for _, p := range processes {
			if created, ok := liveProcess(p.PID); ok && strconv.FormatUint(created, 10) == p.Created {
				alive = true
			}
		}
		if !alive {
			return true
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return false
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// errDesktopTookOver ends serving OA's server once Desktop runs the install.
var errDesktopTookOver = errors.New("Comfy Desktop took the install over")
