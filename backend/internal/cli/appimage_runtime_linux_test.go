//go:build linux

package cli

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// These tests drive a real AppImage type2 runtime through startProcess, the
// launcher `ao start` uses on Linux, to prove the #165 leak cannot recur:
// repeated bootstrap, failed startup (headless Electron exits at once), an
// upgrade that replaces the AppImage while an older copy runs, and repeated
// app restarts must all leave no runtime process and no FUSE mount behind.
//
// They are opt-in because they need FUSE, mksquashfs, and the runtime binary:
//
//	AO_TEST_APPIMAGE_RUNTIME=/path/to/agent-orchestrator.AppImage \
//	  go test ./internal/cli -run TestAppImageRuntime -count=1 -v
//
// AO_TEST_APPIMAGE_RUNTIME may name a bare runtime or a full AppImage, whose
// embedded runtime is extracted without running it. Every process and mount
// the test creates lives under its temp dir and is adopted by a dedicated
// subreaper helper process, so nothing outside the test is signalled.

const (
	appImageRuntimeEnv     = "AO_TEST_APPIMAGE_RUNTIME"
	appImageLeakHelperEnv  = "AO_TEST_APPIMAGE_LEAK_HELPER_DIR"
	appImageExitGrace      = 5 * time.Second
	appImageLeakReportFile = "report.json"
)

type appImageLeakScenario struct {
	Name           string `json:"name"`
	Launches       int    `json:"launches"`
	Survivors      int    `json:"survivors"`
	Mounts         int    `json:"mounts"`
	BusyThreads    int    `json:"busyThreads"`
	MaxThreadCPU   int    `json:"maxThreadCpuPercent"`
	SIGKILLed      int    `json:"sigkilled"`
	StdioClosed    bool   `json:"stdioClosed"`
	DetectorDetail string `json:"detail,omitempty"`
}

type appImageLeakReport struct {
	Scenarios []appImageLeakScenario `json:"scenarios"`
	Error     string                 `json:"error,omitempty"`
}

func TestAppImageRuntimeLaunchCyclesLeaveNoRuntime(t *testing.T) {
	source := os.Getenv(appImageRuntimeEnv)
	if source == "" {
		t.Skipf("set %s to an AppImage or type2 runtime to run the AppImage leak regression", appImageRuntimeEnv)
	}
	if _, err := os.Stat("/dev/fuse"); err != nil {
		t.Skipf("FUSE unavailable: %v", err)
	}
	if _, err := exec.LookPath("mksquashfs"); err != nil {
		t.Skip("mksquashfs is required to build the test AppImage")
	}
	if fusermountBinary() == "" {
		t.Skip("fusermount3/fusermount is required to mount an AppImage")
	}

	dir := t.TempDir()
	runtimeBin := filepath.Join(dir, "runtime")
	if err := extractAppImageRuntime(source, runtimeBin); err != nil {
		t.Fatalf("extract runtime from %s: %v", source, err)
	}
	for _, version := range []string{"v1", "v2"} {
		if err := buildTestAppImage(dir, runtimeBin, version); err != nil {
			t.Fatalf("build %s AppImage: %v", version, err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "tmp"), 0o700); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	helper := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAppImageRuntimeLeakHelper$", "-test.count=1") //nolint:forbidigo,gosec // re-exec of this test binary as an isolated subreaper
	helper.Env = append(os.Environ(), appImageLeakHelperEnv+"="+dir)
	output, err := helper.CombinedOutput()
	reportBytes, readErr := os.ReadFile(filepath.Join(dir, appImageLeakReportFile))
	if readErr != nil {
		t.Fatalf("helper produced no report (err=%v): %v\n%s", err, readErr, output)
	}
	var report appImageLeakReport
	if err := json.Unmarshal(reportBytes, &report); err != nil {
		t.Fatalf("decode report: %v\n%s", err, reportBytes)
	}
	if report.Error != "" {
		t.Fatalf("helper failed: %s\n%s", report.Error, output)
	}
	if err != nil {
		t.Fatalf("helper exited with %v\n%s", err, output)
	}

	for _, s := range report.Scenarios {
		t.Logf("%-22s launches=%d survivors=%d mounts=%d busyThreads=%d maxThreadCPU=%d%% sigkilled=%d %s",
			s.Name, s.Launches, s.Survivors, s.Mounts, s.BusyThreads, s.MaxThreadCPU, s.SIGKILLed, s.DetectorDetail)
		if s.StdioClosed {
			// The control replays the pre-fix launch (fds 1/2 closed). It proves
			// the detector sees the leak on a vulnerable runtime; a future runtime
			// that fixed the keepalive pipe upstream would simply not leak.
			if s.Survivors == 0 {
				t.Logf("control: runtime did not leak with closed stdio; detector not exercised by this runtime")
			}
			continue
		}
		if s.Survivors != 0 || s.Mounts != 0 || s.BusyThreads != 0 {
			t.Errorf("%s leaked AppImage runtimes: survivors=%d mounts=%d busyThreads=%d", s.Name, s.Survivors, s.Mounts, s.BusyThreads)
		}
	}
}

// TestAppImageRuntimeLeakHelper runs the scenarios inside a child-subreaper
// process. It is a no-op unless re-executed by the test above.
func TestAppImageRuntimeLeakHelper(t *testing.T) {
	dir := os.Getenv(appImageLeakHelperEnv)
	if dir == "" {
		t.Skip("helper process for TestAppImageRuntimeLaunchCyclesLeaveNoRuntime")
	}
	report := appImageLeakReport{}
	if err := runAppImageLeakScenarios(dir, &report); err != nil {
		report.Error = err.Error()
	}
	b, _ := json.MarshalIndent(report, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, appImageLeakReportFile), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func runAppImageLeakScenarios(dir string, report *appImageLeakReport) error {
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("become child subreaper: %w", err)
	}
	h := &appImageLeakHarness{dir: dir, image: filepath.Join(dir, "agent-orchestrator.AppImage")}
	defer h.cleanup()
	if err := copyFile(filepath.Join(dir, "app-v1.AppImage"), h.image); err != nil {
		return err
	}

	run := func(name string, fn func() (int, error)) error {
		launches, err := fn()
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		report.Scenarios = append(report.Scenarios, h.settle(name, launches, false))
		return nil
	}

	// Successful bootstrap repeated: the app runs briefly and quits.
	if err := run("repeated-bootstrap", func() (int, error) {
		for i := 0; i < 5; i++ {
			if err := h.launchAndWait("run", "0.2"); err != nil {
				return i, err
			}
		}
		return 5, nil
	}); err != nil {
		return err
	}

	// Failed startup: headless Electron exits 1 immediately ("Missing X server
	// or $DISPLAY"), the path every `ao start` took on the incident host.
	if err := run("failed-startup", func() (int, error) {
		for i := 0; i < 3; i++ {
			if err := h.launchAndWait("fail", "0"); err != nil {
				return i, err
			}
		}
		return 3, nil
	}); err != nil {
		return err
	}

	// Upgrade: v1 is still running when `ao start` drops v2 in place with an
	// atomic rename and launches it. Both runtimes must exit with their apps.
	if err := run("upgrade-while-running", func() (int, error) {
		v1, err := h.launch("run", "1.5")
		if err != nil {
			return 0, err
		}
		if _, err := h.waitAppPID(v1); err != nil { // v1's app is up and its mount in use
			return 1, err
		}
		tmp := h.image + ".download"
		if err := copyFile(filepath.Join(dir, "app-v2.AppImage"), tmp); err != nil {
			return 1, err
		}
		if err := os.Rename(tmp, h.image); err != nil {
			return 1, err
		}
		if err := h.launchAndWait("run", "0.2"); err != nil {
			return 2, err
		}
		return 2, h.waitExited(v1)
	}); err != nil {
		return err
	}

	// Restart: the app is terminated externally (quit, crash, relaunch) while
	// its runtime still serves the mount; repeated three times.
	if err := run("repeated-restart", func() (int, error) {
		for i := 0; i < 3; i++ {
			id, err := h.launch("hold", "0")
			if err != nil {
				return i, err
			}
			pid, err := h.waitAppPID(id)
			if err != nil {
				return i, err
			}
			if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
				return i, fmt.Errorf("terminate app %d: %w", pid, err)
			}
			if err := h.waitExitedPID(pid); err != nil {
				return i, err
			}
		}
		return 3, nil
	}); err != nil {
		return err
	}

	// Control: replay the pre-fix launch with fds 1/2 closed. On a vulnerable
	// runtime this leaks exactly one hot runtime, proving the detector works.
	id := h.nextID()
	cmd := exec.Command(h.image, "--installed-via=npm-bootstrap") //nolint:forbidigo,gosec // test-owned AppImage
	cmd.Env = h.env(id, "fail", "0")
	var closedStdout, closedStderr *os.File
	cmd.Stdout, cmd.Stderr = closedStdout, closedStderr // typed nil: the #165 defect
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("control launch: %w", err)
	}
	_ = cmd.Wait()
	if err := h.waitExited(id); err != nil {
		return err
	}
	report.Scenarios = append(report.Scenarios, h.settle("control-closed-stdio", 1, true))
	return nil
}

type appImageLeakHarness struct {
	dir   string
	image string
	seq   int
}

func (h *appImageLeakHarness) nextID() string {
	h.seq++
	return strconv.Itoa(h.seq)
}

func (h *appImageLeakHarness) tmpDir() string { return filepath.Join(h.dir, "tmp") }

func (h *appImageLeakHarness) env(id, mode, seconds string) []string {
	return append(os.Environ(),
		"TMPDIR="+h.tmpDir(),
		"AO_LEAK_TEST_DIR="+h.dir,
		"AO_LEAK_TEST_ID="+id,
		"AO_LEAK_TEST_MODE="+mode,
		"AO_LEAK_TEST_SECONDS="+seconds,
	)
}

// launch starts the AppImage through the production launcher.
func (h *appImageLeakHarness) launch(mode, seconds string) (string, error) {
	id := h.nextID()
	err := startProcess(processStartConfig{
		Path: h.image,
		Args: []string{"--installed-via=npm-bootstrap"},
		Env:  h.env(id, mode, seconds),
	})
	return id, err
}

func (h *appImageLeakHarness) launchAndWait(mode, seconds string) error {
	id, err := h.launch(mode, seconds)
	if err != nil {
		return err
	}
	return h.waitExited(id)
}

func (h *appImageLeakHarness) waitFile(path string) ([]byte, error) {
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(path); err == nil && len(b) > 0 {
			return b, nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return nil, fmt.Errorf("timed out waiting for %s", filepath.Base(path))
}

// waitExited waits for the AppRun marker written just before the app exits.
func (h *appImageLeakHarness) waitExited(id string) error {
	_, err := h.waitFile(filepath.Join(h.dir, "app-"+id+".exited"))
	return err
}

func (h *appImageLeakHarness) waitAppPID(id string) (int, error) {
	b, err := h.waitFile(filepath.Join(h.dir, "app-"+id+".pid"))
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(b)))
}

func (h *appImageLeakHarness) waitExitedPID(pid int) error {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if !procLive(pid) { // gone (reaped) or a zombie: the app has exited
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return fmt.Errorf("app %d did not exit after SIGTERM", pid)
}

// runtimes lists live direct children whose executable is a test AppImage: the
// daemonized FUSE runtimes this subreaper adopted. Apps exec'd from AppRun have
// a different executable and are excluded.
func (h *appImageLeakHarness) runtimes() []int {
	self := os.Getpid()
	var pids []int
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		ppid, state, err := procParent(pid)
		if err != nil || ppid != self || state == 'Z' {
			continue
		}
		exe, _ := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
		if strings.HasPrefix(exe, h.dir+string(os.PathSeparator)) && strings.Contains(exe, ".AppImage") {
			pids = append(pids, pid)
		}
	}
	return pids
}

func (h *appImageLeakHarness) mounts() []string {
	b, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil
	}
	prefix := h.tmpDir() + string(os.PathSeparator)
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) > 4 && strings.HasPrefix(unescapeMountinfo(f[4]), prefix) {
			out = append(out, unescapeMountinfo(f[4]))
		}
	}
	return out
}

// settle waits up to appImageExitGrace for every runtime to unmount and exit,
// measures anything that survived, then removes it.
func (h *appImageLeakHarness) settle(name string, launches int, stdioClosed bool) appImageLeakScenario {
	deadline := time.Now().Add(appImageExitGrace)
	for time.Now().Before(deadline) && (len(h.runtimes()) > 0 || len(h.mounts()) > 0) {
		time.Sleep(50 * time.Millisecond)
	}
	s := appImageLeakScenario{Name: name, Launches: launches, StdioClosed: stdioClosed}
	survivors := h.runtimes()
	s.Survivors, s.Mounts = len(survivors), len(h.mounts())
	for _, pid := range survivors {
		for _, cpu := range threadCPUPercent(pid, 500*time.Millisecond) {
			if cpu > s.MaxThreadCPU {
				s.MaxThreadCPU = cpu
			}
			if cpu >= 50 {
				s.BusyThreads++
			}
		}
		if stdioClosed {
			s.DetectorDetail = describeFDs(pid)
		}
	}
	s.SIGKILLed = h.cleanup()
	return s
}

// cleanup ends test-owned runtimes the way an operator should: unmount (which
// the kernel refuses while the mount is in use), SIGTERM, and only then
// SIGKILL. It returns how many needed SIGKILL and reaps every adopted child.
func (h *appImageLeakHarness) cleanup() int {
	fusermount := fusermountBinary()
	for _, m := range h.mounts() {
		_ = exec.Command(fusermount, "-u", m).Run() //nolint:forbidigo,gosec // test-owned mount under t.TempDir
	}
	for _, pid := range h.runtimes() {
		_ = syscall.Kill(pid, syscall.SIGTERM)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && len(h.runtimes()) > 0 {
		time.Sleep(50 * time.Millisecond)
	}
	killed := 0
	for _, pid := range h.runtimes() {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		killed++
	}
	time.Sleep(100 * time.Millisecond)
	for _, m := range h.mounts() {
		_ = exec.Command(fusermount, "-uz", m).Run() //nolint:forbidigo,gosec // stale mount left by SIGKILL
	}
	for {
		pid, err := syscall.Wait4(-1, nil, syscall.WNOHANG, nil)
		if pid <= 0 || err != nil {
			break
		}
	}
	return killed
}

func threadCPUPercent(pid int, window time.Duration) []int {
	tasks, _ := filepath.Glob(fmt.Sprintf("/proc/%d/task/*", pid))
	before := make([]int, len(tasks))
	for i, task := range tasks {
		before[i] = taskTicks(task)
	}
	time.Sleep(window)
	hz := 100 // USER_HZ is 100 on every Linux ABI Go supports
	out := make([]int, len(tasks))
	for i, task := range tasks {
		out[i] = (taskTicks(task) - before[i]) * 100 * int(time.Second/window) / hz
	}
	return out
}

func taskTicks(task string) int {
	f := statFields(filepath.Join(task, "stat"))
	if len(f) < 13 {
		return 0
	}
	utime, _ := strconv.Atoi(f[11])
	stime, _ := strconv.Atoi(f[12])
	return utime + stime
}

// statFields returns /proc/<pid>/stat fields after the "(comm)" entry, so
// index 0 is the state and index 1 the ppid.
func statFields(path string) []string {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	i := bytes.LastIndexByte(b, ')')
	if i < 0 || i+2 > len(b) {
		return nil
	}
	return strings.Fields(string(b[i+2:]))
}

func procParent(pid int) (int, byte, error) {
	f := statFields(fmt.Sprintf("/proc/%d/stat", pid))
	if len(f) < 2 {
		return 0, 0, errors.New("unreadable stat")
	}
	ppid, err := strconv.Atoi(f[1])
	return ppid, f[0][0], err
}

// procLive reports whether pid exists and has not exited.
func procLive(pid int) bool {
	_, state, err := procParent(pid)
	return err == nil && state != 'Z'
}

func describeFDs(pid int) string {
	var parts []string
	for fd := 0; fd <= 5; fd++ {
		if target, err := os.Readlink(fmt.Sprintf("/proc/%d/fd/%d", pid, fd)); err == nil {
			parts = append(parts, fmt.Sprintf("fd%d=%s", fd, filepath.Base(target)))
		}
	}
	return strings.Join(parts, " ")
}

func unescapeMountinfo(s string) string {
	return strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`).Replace(s)
}

func fusermountBinary() string {
	for _, name := range []string{"fusermount3", "fusermount"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	return ""
}

// extractAppImageRuntime copies the ELF runtime that prefixes an AppImage (or a
// bare runtime as-is) without executing it. A type2 AppImage carries "AI\x02"
// at offset 8; its squashfs payload starts where the ELF section headers end.
func extractAppImageRuntime(source, dest string) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	header := make([]byte, 64)
	if _, err := io.ReadFull(in, header); err != nil {
		return err
	}
	if !bytes.Equal(header[:4], []byte("\x7fELF")) || header[4] != 2 || header[5] != 1 {
		return errors.New("not a little-endian ELF64 file")
	}
	size := int64(-1)
	if bytes.Equal(header[8:11], []byte("AI\x02")) {
		shoff := binary.LittleEndian.Uint64(header[0x28:])
		shentsize := binary.LittleEndian.Uint16(header[0x3A:])
		shnum := binary.LittleEndian.Uint16(header[0x3C:])
		size = int64(shoff) + int64(shentsize)*int64(shnum) //nolint:gosec // bounded by the ELF header of a test fixture
	}
	if _, err := in.Seek(0, io.SeekStart); err != nil {
		return err
	}
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755) //nolint:gosec // G302: runtime must be executable
	if err != nil {
		return err
	}
	defer func() { _ = out.Close() }()
	var reader io.Reader = in
	if size > 0 {
		reader = io.LimitReader(in, size)
	}
	_, err = io.Copy(out, reader)
	return err
}

// appRunScript stands in for Electron. It records its pid, then either exits
// at once with failure (headless), runs briefly, or holds until signalled. The
// .exited marker is written just before the app exits.
const appRunScript = `#!/bin/sh
d="$AO_LEAK_TEST_DIR"; id="$AO_LEAK_TEST_ID"
echo $$ > "$d/app-$id.pid"
case "$AO_LEAK_TEST_MODE" in
fail) echo x > "$d/app-$id.exited"; exit 1 ;;
run) sleep "$AO_LEAK_TEST_SECONDS"; echo x > "$d/app-$id.exited"; exit 0 ;;
hold) exec sleep 300 ;;
esac
`

func buildTestAppImage(dir, runtimeBin, version string) error {
	appDir := filepath.Join(dir, "AppDir-"+version)
	if err := os.MkdirAll(appDir, 0o755); err != nil { //nolint:gosec // G301: squashfs content must be world-readable
		return err
	}
	files := map[string]string{
		"AppRun":                appRunScript + "# " + version + "\n",
		"ao-leak-test.desktop":  "[Desktop Entry]\nType=Application\nName=ao-leak-test\nExec=AppRun\nIcon=ao-leak-test\nCategories=Utility;\n",
		"ao-leak-test.png":      "",
		".ao-leak-test-version": version,
	}
	for name, content := range files {
		mode := os.FileMode(0o644)
		if name == "AppRun" {
			mode = 0o755
		}
		if err := os.WriteFile(filepath.Join(appDir, name), []byte(content), mode); err != nil {
			return err
		}
	}
	squash := filepath.Join(dir, "fs-"+version+".sqfs")
	if out, err := exec.Command("mksquashfs", appDir, squash, "-comp", "zstd", "-root-owned", "-noappend", "-quiet").CombinedOutput(); err != nil { //nolint:forbidigo,gosec // test fixture build
		return fmt.Errorf("mksquashfs: %w: %s", err, out)
	}
	image := filepath.Join(dir, "app-"+version+".AppImage")
	if err := concatFiles(image, runtimeBin, squash); err != nil {
		return err
	}
	return os.Chmod(image, 0o755) //nolint:gosec // G302: AppImage must be executable
}

func concatFiles(dest string, sources ...string) error {
	out, err := os.Create(dest)
	if err != nil {
		return err
	}
	defer func() { _ = out.Close() }()
	for _, src := range sources {
		in, err := os.Open(src)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, in)
		_ = in.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func copyFile(src, dest string) error {
	if err := concatFiles(dest, src); err != nil {
		return err
	}
	return os.Chmod(dest, 0o755) //nolint:gosec // G302: AppImage must be executable
}
