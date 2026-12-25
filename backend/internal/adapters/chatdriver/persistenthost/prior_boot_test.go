package persistenthost

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/processalive"
)

func stubBootTime(t *testing.T, boot time.Time, err error) {
	t.Helper()
	old := readBootTime
	readBootTime = func() (time.Time, error) { return boot, err }
	t.Cleanup(func() { readBootTime = old })
}

// unrelatedProcess stands in for whatever reused a recorded pid after reboot.
func unrelatedProcess(t *testing.T) int {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=TestProviderHelper") //nolint:forbidigo // test helper process
	cmd.Env = append(os.Environ(), "AO_CHAT_HOST_PROVIDER_HELPER=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	})
	return cmd.Process.Pid
}

func closedAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	return address
}

// writeLegacyRecords writes what a pre-identity host left behind: a descriptor
// without hostIdentity and a launch lock holding only the pid.
func writeLegacyRecords(t *testing.T, dataDir string, d Descriptor, lockTime time.Time) {
	t.Helper()
	if err := writeDescriptor(dataDir, d); err != nil {
		t.Fatal(err)
	}
	writeLegacyLock(t, dataDir, d.SessionID, d.PID, lockTime)
}

func writeLegacyLock(t *testing.T, dataDir, sessionID string, pid int, lockTime time.Time) {
	t.Helper()
	dir, err := hostDir(dataDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path, _ := lockPath(dataDir, sessionID)
	if err := os.WriteFile(path, []byte(strconv.Itoa(pid)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, lockTime, lockTime); err != nil {
		t.Fatal(err)
	}
}

func legacyDescriptor(sessionID, address string, pid int, startedAt time.Time) Descriptor {
	return Descriptor{
		Version: ProtocolVersion, SessionID: sessionID, Address: address,
		Token: "legacy-token", PID: pid, StartedAt: startedAt,
	}
}

var errPrepared = errors.New("replacement launch reached")

// reachesLaunch reports whether ConnectOrStart decided to start a replacement.
func reachesLaunch(t *testing.T, dataDir, sessionID string) error {
	t.Helper()
	_, err := ConnectOrStart(context.Background(), Config{
		SessionID: sessionID, DataDir: dataDir, Workdir: t.TempDir(),
		Prepare: func(context.Context) (PreparedProvider, error) { return PreparedProvider{}, errPrepared },
	})
	return err
}

func TestLegacyRecordsRecoverOnlyWhenClearlyBeforeBoot(t *testing.T) {
	boot := time.Date(2026, 12, 25, 11, 42, 20, 0, time.UTC)
	for _, tc := range []struct {
		name     string
		recorded time.Time
		boot     time.Time
		bootErr  error
		recover  bool
	}{
		{name: "before boot", recorded: boot.Add(-26 * 24 * time.Hour), boot: boot, recover: true},
		{name: "just past margin", recorded: boot.Add(-priorBootMargin - time.Second), boot: boot, recover: true},
		{name: "at margin", recorded: boot.Add(-priorBootMargin), boot: boot},
		{name: "inside margin", recorded: boot.Add(-time.Hour), boot: boot},
		{name: "after boot", recorded: boot.Add(time.Hour), boot: boot},
		{name: "time missing", boot: boot},
		{name: "time at unix epoch", recorded: time.Unix(0, 0), boot: boot},
		{name: "boot time unavailable", recorded: boot.Add(-26 * 24 * time.Hour), bootErr: errors.New("no boot time")},
		{name: "boot time zero", recorded: boot.Add(-26 * 24 * time.Hour)},
		{name: "clock stepped back", recorded: boot.Add(-26 * 24 * time.Hour), boot: boot.Add(-30 * 24 * time.Hour)},
		{name: "clock corrected by a UTC offset", recorded: boot.Add(time.Minute), boot: boot.Add(14 * time.Hour)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubBootTime(t, tc.boot, tc.bootErr)
			dataDir := t.TempDir()
			pid := unrelatedProcess(t)
			lockTime := tc.recorded
			if lockTime.IsZero() {
				lockTime = time.Unix(0, 0)
			}

			// ConnectOrStart, with a descriptor.
			writeLegacyRecords(t, dataDir, legacyDescriptor("connect", closedAddress(t), pid, tc.recorded), lockTime)
			err := reachesLaunch(t, dataDir, "connect")
			assertRecovery(t, "ConnectOrStart", err, errPrepared, tc.recover)

			// ConnectOrStart, lock only.
			writeLegacyLock(t, dataDir, "lock-only", pid, lockTime)
			err = reachesLaunch(t, dataDir, "lock-only")
			assertRecovery(t, "ConnectOrStart lock only", err, errPrepared, tc.recover)

			// The lock holder path the replacement host takes.
			release, err := acquireHostLock(dataDir, "lock-only")
			assertRecovery(t, "acquireHostLock", err, nil, tc.recover)
			if release != nil {
				release()
			}

			// Shutdown, with a descriptor and lock only.
			writeLegacyRecords(t, dataDir, legacyDescriptor("shutdown", closedAddress(t), pid, tc.recorded), lockTime)
			assertRecovery(t, "Shutdown", Shutdown(context.Background(), dataDir, "shutdown"), nil, tc.recover)
			writeLegacyLock(t, dataDir, "shutdown-lock", pid, lockTime)
			assertRecovery(t, "Shutdown lock only", Shutdown(context.Background(), dataDir, "shutdown-lock"), nil, tc.recover)

			// Reconcile, with a descriptor and lock only.
			reconcileDir := t.TempDir()
			writeLegacyRecords(t, reconcileDir, legacyDescriptor("orphan", closedAddress(t), pid, tc.recorded), lockTime)
			writeLegacyLock(t, reconcileDir, "orphan-lock", pid, lockTime)
			err = Reconcile(context.Background(), reconcileDir, nil)
			if tc.recover {
				if err != nil {
					t.Fatalf("Reconcile = %v", err)
				}
				if _, err := readDescriptor(reconcileDir, "orphan"); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("orphan descriptor survived: %v", err)
				}
			} else if !errors.Is(err, ErrOwnershipInconclusive) {
				t.Fatalf("Reconcile = %v, want inconclusive", err)
			}

			if !processalive.Alive(pid) {
				t.Fatal("the unrelated process holding the recorded pid was signalled")
			}
		})
	}
}

func assertRecovery(t *testing.T, path string, got, recovered error, want bool) {
	t.Helper()
	if want {
		if !errors.Is(got, recovered) {
			t.Fatalf("%s = %v, want %v", path, got, recovered)
		}
		return
	}
	if !errors.Is(got, ErrOwnershipInconclusive) {
		t.Fatalf("%s = %v, want inconclusive", path, got)
	}
}

func TestLegacyDamagedRecordsStayInconclusive(t *testing.T) {
	stubBootTime(t, time.Now().Add(72*time.Hour), nil)
	for name, files := range map[string]map[string]string{
		"corrupt descriptor time": {"host.json": `{"version":1,"sessionId":"s","address":"127.0.0.1:1","token":"t","pid":1,"startedAt":"yesterday"}`},
		"corrupt lock":            {"host.lock": "not-a-pid"},
		"empty lock":              {"host.lock": ""},
		"half an identity":        {"host.lock": `{"pid":1,"hostIdentity":{"bootId":"b"}}`},
	} {
		t.Run(name, func(t *testing.T) {
			dataDir := t.TempDir()
			dir, err := hostDir(dataDir, "s")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			for file, content := range files {
				if err := os.WriteFile(dir+string(os.PathSeparator)+file, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := reachesLaunch(t, dataDir, "s"); !errors.Is(err, ErrOwnershipInconclusive) {
				t.Fatalf("ConnectOrStart = %v, want inconclusive", err)
			}
		})
	}
}

func TestLegacySilentListenerStaysInconclusive(t *testing.T) {
	stubBootTime(t, time.Now().Add(72*time.Hour), nil)
	address, _ := silentHandshakePeer(t)
	dataDir := t.TempDir()
	writeLegacyRecords(t, dataDir, legacyDescriptor("silent", address, os.Getpid(), time.Now()), time.Now())
	if err := reachesLaunch(t, dataDir, "silent"); !errors.Is(err, ErrOwnershipInconclusive) {
		t.Fatalf("ConnectOrStart = %v, want inconclusive", err)
	}
}

// host.json supplies the address, so anything but 127.0.0.1 is never contacted,
// and proves nothing about the host.
func TestLegacyUnexpectedAddressIsNeverDialed(t *testing.T) {
	stubBootTime(t, time.Now().Add(72*time.Hour), nil)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var dialed atomic.Bool
	accepted := make(chan struct{})
	go func() {
		defer close(accepted)
		conn, err := listener.Accept()
		if err == nil {
			dialed.Store(true)
			_ = conn.Close()
		}
	}()
	_, port, _ := net.SplitHostPort(listener.Addr().String())

	for _, address := range []string{
		"localhost:" + port, "0.0.0.0:" + port, "[::ffff:127.0.0.1]:" + port,
		"192.0.2.1:9", "[::1]:9", "example.invalid:80", "127.0.0.1:0", "",
	} {
		t.Run(address, func(t *testing.T) {
			dataDir := t.TempDir()
			d := legacyDescriptor("elsewhere", address, os.Getpid(), time.Now())
			if address == "" {
				if !recordedHostMayBeAlive(context.Background(), d) {
					t.Fatal("empty address proved the host gone")
				}
				return
			}
			writeLegacyRecords(t, dataDir, d, time.Now())
			if err := reachesLaunch(t, dataDir, d.SessionID); !errors.Is(err, ErrOwnershipInconclusive) {
				t.Fatalf("ConnectOrStart = %v, want inconclusive", err)
			}
			if err := Shutdown(context.Background(), dataDir, d.SessionID); !errors.Is(err, ErrOwnershipInconclusive) {
				t.Fatalf("Shutdown = %v, want inconclusive", err)
			}
		})
	}
	_ = listener.Close()
	<-accepted
	if dialed.Load() {
		t.Fatal("an unexpected address was dialed")
	}
}

// A clock that jumped by more than the margin makes a running host's record
// look like a prior boot's. It must still be adopted, never duplicated.
func TestLegacyRunningHostSurvivesClockJump(t *testing.T) {
	dataDir := t.TempDir()
	cfg := Config{
		SessionID: "running-legacy", DataDir: dataDir, Workdir: t.TempDir(),
		Env:  append(os.Environ(), "AO_CHAT_HOST_PROVIDER_HELPER=1"),
		Argv: []string{os.Args[0], "-test.run=TestProviderHelper"},
	}
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), cfg) }()
	d := awaitDescriptor(t, dataDir, cfg.SessionID)
	d.HostIdentity = legacyDescriptor("", "", 0, time.Time{}).HostIdentity
	writeLegacyRecords(t, dataDir, d, d.StartedAt)
	stubBootTime(t, time.Now().Add(72*time.Hour), nil)

	cfg.Prepare = func(context.Context) (PreparedProvider, error) {
		t.Error("prepared a second provider beside a running host")
		return PreparedProvider{}, errPrepared
	}
	transport, err := ConnectOrStart(context.Background(), cfg)
	if err != nil || !transport.Reconnected {
		t.Fatalf("ConnectOrStart = %+v, %v; want reattachment", transport, err)
	}
	_ = transport.Stdin.Close()
	if err := Shutdown(context.Background(), dataDir, cfg.SessionID); err != nil {
		t.Fatalf("Shutdown = %v", err)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("running host was not shut down")
	}
}

// Two launchers judging the same stale lock must not both end up owning it: the
// slower one may not remove the lock the faster one has just created.
func TestConcurrentStaleLockReclaimAdmitsOneOwner(t *testing.T) {
	dataDir := t.TempDir()
	old := time.Now().Add(-30 * 24 * time.Hour)
	writeLegacyLock(t, dataDir, "race", os.Getpid(), old)

	type result struct {
		release func()
		err     error
	}
	rival := make(chan result, 1)
	var calls atomic.Int32
	stubBootTime(t, time.Time{}, nil)
	readBootTime = func() (time.Time, error) {
		if calls.Add(1) == 1 {
			// Pause the first launcher between judging the lock and removing it.
			go func() {
				release, err := acquireHostLock(dataDir, "race")
				rival <- result{release, err}
			}()
			select {
			case got := <-rival:
				rival <- got
			case <-time.After(300 * time.Millisecond):
			}
		}
		return time.Now(), nil
	}

	release, err := acquireHostLock(dataDir, "race")
	other := <-rival
	owners := 0
	for _, got := range []result{{release, err}, other} {
		if got.err == nil {
			owners++
			defer got.release()
		} else if !errors.Is(got.err, ErrHostExists) {
			t.Errorf("losing launcher error = %v, want ErrHostExists", got.err)
		}
	}
	if owners != 1 {
		t.Fatalf("%d launchers own the lock, want 1", owners)
	}
}

// The full recovery: the stale descriptor, whose launch fingerprint no longer
// matches, stays on disk until the spawned replacement overwrites it.
func TestConnectOrStartReplacesPriorBootLegacyHost(t *testing.T) {
	dataDir := t.TempDir()
	pid := unrelatedProcess(t)
	old := time.Now().Add(-30 * 24 * time.Hour)
	stale := legacyDescriptor("replaced", closedAddress(t), pid, old)
	stale.Protocol = ProtocolACP
	writeLegacyRecords(t, dataDir, stale, old)
	stubBootTime(t, time.Now().Add(-time.Hour), nil)

	cfg := Config{
		SessionID: "replaced", DataDir: dataDir, Workdir: t.TempDir(),
		Protocol: ProtocolACP, OwnershipFingerprint: "current",
		Env:  append(os.Environ(), "AO_CHAT_HOST_PROVIDER_HELPER=1", "AO_CHAT_HOST_ACP_HELPER=1"),
		Argv: []string{os.Args[0], "-test.run=TestProviderHelper"},
	}
	transport, err := ConnectOrStart(context.Background(), cfg)
	if err != nil {
		t.Fatalf("ConnectOrStart = %v", err)
	}
	t.Cleanup(func() {
		_ = transport.Stdin.Close()
		if err := Shutdown(context.Background(), dataDir, cfg.SessionID); err != nil {
			t.Errorf("Shutdown = %v", err)
		}
	})
	if transport.Reconnected {
		t.Fatal("replacement reported as a reconnect")
	}
	d := awaitDescriptor(t, dataDir, cfg.SessionID)
	if d.Token == stale.Token || d.HostIdentity.Empty() {
		t.Fatalf("descriptor was not replaced: pid=%d", d.PID)
	}
	if !processalive.Alive(pid) {
		t.Fatal("the unrelated process holding the old pid was signalled")
	}
}

func TestBootTimePrecedesThisProcess(t *testing.T) {
	boot, err := readBootTime()
	if err != nil {
		t.Skipf("boot time unavailable: %v", err)
	}
	if boot.Unix() <= 0 || boot.After(time.Now()) {
		t.Fatalf("boot time = %v", boot)
	}
}
