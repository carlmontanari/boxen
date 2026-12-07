package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	boxenconstants "github.com/carlmontanari/boxen/constants"
	boxenprofile "github.com/carlmontanari/boxen/profile"
	"go.yaml.in/yaml/v4"
)

func TestPersistentInstanceState(t *testing.T) {
	stateDir := persistentStateTestDir(t)
	overlay := filepath.Join(stateDir, boxenconstants.RunDiskFilename)
	binDir := t.TempDir()
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
	t.Setenv(boxenconstants.EnvClabIntfPrefix, "eth")
	t.Setenv(boxenconstants.EnvClabMgmtIntf, "eth0")
	t.Setenv(boxenconstants.EnvClabMgmtPassthrough, "")
	t.Setenv(boxenconstants.EnvClabMgmtMAC, "")

	// Different container-side MACs are visible on each simulated container creation.
	writeStateTestExecutable(t, binDir, "ip", `#!/bin/sh
case "$5" in
  eth[012]) printf '[{"address":"02:00:00:00:%s:0%s"}]\n' "$TEST_BOOT" "${5#eth}" ;;
  *) exit 1 ;;
esac
`)
	// Stop at QEMU launch: capture the actual arguments and exercise the startup-error cleanup.
	writeStateTestExecutable(t, binDir, qemuBinary, `#!/bin/sh
printf '%s\n' "$@" > qemu.args
echo 'test QEMU launched' >&2
exec sleep 60
`)

	oldHealthPath := healthFilePath
	healthFilePath = "test-health"
	t.Cleanup(func() { healthFilePath = oldHealthPath })

	t.Setenv("TEST_BOOT", "01")
	first, _ := launchPersistentTestVM(t, 1)
	qemuStateTestCommand(t, "qemu-io", "-f", "qcow2", "-c", "write -P 0x5a 0 512", overlay)

	t.Setenv("TEST_BOOT", "02")
	second, args := launchPersistentTestVM(t, 2)
	qemuStateTestCommand(t, "qemu-io", "-f", "qcow2", "-c", "read -P 0x5a 0 512", overlay)
	if first.p.InstanceUUID == "" || second.p.InstanceUUID != first.p.InstanceUUID {
		t.Fatalf("UUID changed from %q to %q", first.p.InstanceUUID, second.p.InstanceUUID)
	}
	for _, want := range []string{
		first.p.InstanceUUID,
		"if=ide,file=" + overlay + ",format=qcow2",
		"e1000,netdev=mgmt,mac=02:00:00:00:01:00",
		"e1000,netdev=p001,bus=pci.1,addr=0x2,mac=02:00:00:00:01:01",
		"e1000,netdev=p002,bus=pci.1,addr=0x3,mac=02:00:00:00:02:02",
	} {
		if !slices.Contains(args, want) {
			t.Fatalf("missing %q in %v", want, args)
		}
	}
	calls := stubNetCommand(t)
	if err := second.wireMgmtTap(t.Context(), "tap0", "eth0"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, (*calls)[6:7], [][]string{
		{"ip", "link", "set", "dev", "eth0", "address", "02:00:00:00:01:00"},
	})

	t.Run("overrides don't replace saved identity", func(t *testing.T) {
		const explicitUUID = "123e4567-e89b-12d3-a456-426614174000"
		const explicitMAC = "02:00:00:00:00:99"
		t.Setenv(boxenconstants.EnvClabUUID, explicitUUID)
		t.Setenv(boxenconstants.EnvClabMgmtMAC, explicitMAC)
		a, args := launchPersistentTestVM(t, 1)
		if args[3] != explicitUUID ||
			!slices.Contains(args, "e1000,netdev=mgmt,mac="+explicitMAC) ||
			a.p.PinnedManagementMAC() != explicitMAC {
			t.Fatalf("explicit identity was ignored: %v", args)
		}
	})

	again, _ := launchPersistentTestVM(t, 2)
	if again.p.InstanceUUID != first.p.InstanceUUID ||
		again.p.PinnedManagementMAC() != first.p.PinnedManagementMAC() ||
		!slices.Equal(again.p.DataNICMACs, second.p.DataNICMACs) {
		t.Fatal("the saved identity changed after overrides")
	}
}

func TestPersistentInstanceRejectsIncompatibleState(t *testing.T) {
	stateDir := persistentStateTestDir(t)
	a := NewAgent(slog.LevelError)
	a.p.VirtualMachine = &boxenprofile.VirtualMachine{}
	lock, err := lockInstanceState(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()

	if err := a.preparePersistentInstance(t.Context(), stateDir); err != nil {
		t.Fatal(err)
	}
	err = NewAgent(slog.LevelError).Run(t.Context(), "", "", "", "")
	if err == nil || !strings.Contains(err.Error(), "already in use") {
		t.Fatalf("expected lock contention, got %v", err)
	}

	t.Setenv(boxenconstants.EnvClabUUID, "123e4567-e89b-12d3-a456-426614174000")
	path := filepath.Join(stateDir, boxenconstants.InstanceUUIDFilename)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := a.preparePersistentInstance(t.Context(), stateDir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expected missing UUID error, got %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing UUID was replaced: %v", err)
	}

	qemuStateTestCommand(t, "qemu-io", "-f", "qcow2", "-c", "write -P 0x10 0 512",
		boxenconstants.DiskFilename)
	if err := a.preparePersistentInstance(t.Context(), stateDir); err == nil ||
		!strings.Contains(err.Error(), "fingerprint mismatch") {
		t.Fatalf("expected backing disk mismatch, got %v", err)
	}
}

func persistentStateTestDir(t *testing.T) string {
	t.Helper()
	for _, binary := range []string{qemuImgBinary, "qemu-io"} {
		if _, err := exec.LookPath(binary); err != nil {
			t.Skipf("%s not available", binary)
		}
	}

	stateDir := t.TempDir()
	t.Setenv(boxenconstants.EnvClabUUID, "")
	t.Setenv(boxenconstants.EnvStateDir, stateDir)
	t.Chdir(t.TempDir())
	qemuStateTestCommand(t, qemuImgBinary, "create", "-q", "-f", "qcow2",
		boxenconstants.DiskFilename, "16M")

	return stateDir
}

func writeStateTestExecutable(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile( //nolint: gosec // executable fixture in a test directory
		filepath.Join(dir, name), []byte(content), 0o700,
	); err != nil {
		t.Fatal(err)
	}
}

func launchPersistentTestVM(t *testing.T, slots int) (agent *Agent, launchArgs []string) {
	t.Helper()
	p := &boxenprofile.Profile{
		Name:      "persistent-test",
		Run:       &boxenprofile.Run{},
		Packaging: &boxenprofile.Packaging{},
		VirtualMachine: &boxenprofile.VirtualMachine{
			NicCount: 3, NicType: "e1000", NicPerBus: 26, Memory: 512, SerialPortCount: 1,
			Configure: fmt.Sprintf(`def configure(vm):
    return {"nicCount": %d, "managementPassthrough": True}`, slots),
		},
	}
	content, err := yaml.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(profileFilename, content, 0o600); err != nil {
		t.Fatal(err)
	}

	a := NewAgent(slog.LevelError)
	if err := a.Run(t.Context(), "", "", "", ""); err == nil ||
		!strings.Contains(err.Error(), "test QEMU launched") {
		t.Fatalf("expected test QEMU startup error, got %v", err)
	}
	args, err := os.ReadFile("qemu.args")
	if err != nil {
		t.Fatal(err)
	}

	return a, strings.Split(strings.TrimSpace(string(args)), "\n")
}

func qemuStateTestCommand(t *testing.T, binary string, args ...string) {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), binary, args...).CombinedOutput() //nolint: gosec
	if err != nil || strings.Contains(string(out), "verification failed") {
		t.Fatalf("%s %v: %v: %s", binary, args, err, out)
	}
}

func TestRunPrepareDisk(t *testing.T) {
	if _, err := exec.LookPath(qemuImgBinary); err != nil {
		t.Skip("qemu-img not available")
	}

	t.Chdir(t.TempDir())

	err := exec.CommandContext( //nolint: gosec // fixed test command
		t.Context(), qemuImgBinary, "create", "-q", "-f", "qcow2",
		boxenconstants.DiskFilename, "16M",
	).Run()
	if err != nil {
		t.Fatal(err)
	}

	a := NewAgent(slog.LevelError)

	if err := a.runPrepareDisk(t.Context()); err != nil {
		t.Fatal(err)
	}

	out, err := exec.CommandContext( //nolint: gosec // fixed test command
		t.Context(), qemuImgBinary, "info", "--output=json", boxenconstants.RunDiskFilename,
	).Output()
	if err != nil {
		t.Fatal(err)
	}

	var info struct {
		BackingFilename string `json:"backing-filename"`
		Format          string `json:"format"`
	}

	if err := json.Unmarshal(out, &info); err != nil {
		t.Fatal(err)
	}

	if info.Format != "qcow2" || info.BackingFilename != boxenconstants.DiskFilename {
		t.Fatalf("unexpected overlay: %s", out)
	}

	// a restarted container reuses its overlay instead of recreating it
	marker := time.Unix(1_000_000, 0)

	if err := os.Chtimes(boxenconstants.RunDiskFilename, marker, marker); err != nil {
		t.Fatal(err)
	}

	if err := a.runPrepareDisk(t.Context()); err != nil {
		t.Fatal(err)
	}

	stat, err := os.Stat(boxenconstants.RunDiskFilename)
	if err != nil {
		t.Fatal(err)
	}

	if !stat.ModTime().Equal(marker) {
		t.Fatal("existing overlay was recreated")
	}
}

func TestRunPrepareDiskFailureLeavesNoOverlay(t *testing.T) {
	if _, err := exec.LookPath(qemuImgBinary); err != nil {
		t.Skip("qemu-img not available")
	}

	t.Chdir(t.TempDir())

	a := NewAgent(slog.LevelError)

	// no packaged disk to back the overlay
	if err := a.runPrepareDisk(t.Context()); err == nil {
		t.Fatal("expected an error without a packaged disk")
	}

	matches, _ := filepath.Glob(boxenconstants.RunDiskFilename + "*")
	if len(matches) != 0 {
		t.Fatalf("failed create left files behind: %v", matches)
	}
}

func TestRunResolveInstanceUUID(t *testing.T) {
	const envUUID = "123E4567-E89B-12D3-A456-426614174000"

	t.Run("environment", func(t *testing.T) {
		t.Chdir(t.TempDir())
		t.Setenv(boxenconstants.EnvClabUUID, envUUID)

		a := NewAgent(slog.LevelError)
		if err := a.runResolveInstanceUUID(); err != nil {
			t.Fatal(err)
		}

		// the uuid is normalized to lower case
		if a.p.InstanceUUID != "123e4567-e89b-12d3-a456-426614174000" {
			t.Fatalf("expected env uuid, got %q", a.p.InstanceUUID)
		}
	})

	t.Run("invalid environment", func(t *testing.T) {
		t.Chdir(t.TempDir())
		t.Setenv(boxenconstants.EnvClabUUID, "not-a-uuid")

		if err := NewAgent(slog.LevelError).runResolveInstanceUUID(); err == nil {
			t.Fatal("expected an invalid uuid error")
		}
	})

	t.Run("generated once and reused", func(t *testing.T) {
		t.Chdir(t.TempDir())
		t.Setenv(boxenconstants.EnvClabUUID, "")

		first := NewAgent(slog.LevelError)
		if err := first.runResolveInstanceUUID(); err != nil {
			t.Fatal(err)
		}

		second := NewAgent(slog.LevelError)
		if err := second.runResolveInstanceUUID(); err != nil {
			t.Fatal(err)
		}

		if first.p.InstanceUUID == "" || first.p.InstanceUUID != second.p.InstanceUUID {
			t.Fatalf(
				"expected a stable uuid, got %q then %q",
				first.p.InstanceUUID,
				second.p.InstanceUUID,
			)
		}
	})

	t.Run("invalid stored uuid is replaced", func(t *testing.T) {
		t.Chdir(t.TempDir())
		t.Setenv(boxenconstants.EnvClabUUID, "")

		if err := os.WriteFile(
			boxenconstants.InstanceUUIDFilename,
			[]byte("junk"),
			0o600,
		); err != nil {
			t.Fatal(err)
		}

		a := NewAgent(slog.LevelError)
		if err := a.runResolveInstanceUUID(); err != nil {
			t.Fatal(err)
		}

		b, _ := os.ReadFile(boxenconstants.InstanceUUIDFilename)
		if strings.TrimSpace(string(b)) != a.p.InstanceUUID {
			t.Fatalf("expected the new uuid to be stored, got %q", b)
		}
	})
}

func TestRunClabNICProvisionDelayTimeout(t *testing.T) {
	t.Setenv(boxenconstants.EnvClabIntfs, "4")
	t.Setenv(boxenconstants.EnvClabIntfPrefix, "boxentestnointf")
	t.Setenv(boxenconstants.EnvIntfWaitTimeout, "50ms")

	start := time.Now()

	if err := NewAgent(slog.LevelError).runClabNICProvisionDelay(t.Context()); err != nil {
		t.Fatal(err)
	}

	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("wait was not bounded by the timeout, took %s", elapsed)
	}
}

func TestIntfWaitTimeout(t *testing.T) {
	t.Setenv(boxenconstants.EnvIntfWaitTimeout, "")

	got, err := intfWaitTimeout()
	if err != nil || got != defaultIntfWaitTimeout {
		t.Fatalf("expected default timeout, got %s, %v", got, err)
	}

	t.Setenv(boxenconstants.EnvIntfWaitTimeout, "30s")

	got, err = intfWaitTimeout()
	if err != nil || got != 30*time.Second {
		t.Fatalf("expected 30s, got %s, %v", got, err)
	}

	t.Setenv(boxenconstants.EnvIntfWaitTimeout, "soon")

	if _, err = intfWaitTimeout(); err == nil {
		t.Fatal("expected an invalid duration error")
	}

	for _, invalid := range []string{"0s", "-30s"} {
		t.Setenv(boxenconstants.EnvIntfWaitTimeout, invalid)

		if _, err = intfWaitTimeout(); err == nil {
			t.Fatalf("expected a nonpositive duration error for %q", invalid)
		}
	}
}

func TestWatchInstanceReportsVMExit(t *testing.T) {
	healthFile := filepath.Join(t.TempDir(), "health")

	orig := healthFilePath
	healthFilePath = healthFile

	t.Cleanup(func() { healthFilePath = orig })

	cmd := exec.CommandContext(t.Context(), "true")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	errs := make(chan error, 1)

	NewAgent(slog.LevelError).watchInstance(t.Context(), cmd.Process, errs)

	select {
	case err := <-errs:
		if err == nil || !strings.Contains(err.Error(), "vm exited") {
			t.Fatalf("expected a vm exited error, got %v", err)
		}
	default:
		t.Fatal("vm exit was not reported")
	}

	b, err := os.ReadFile(healthFile) //nolint: gosec // test temp file
	if err != nil || string(b) != boxenconstants.HealthStatusVMExited {
		t.Fatalf("expected vm exited health, got %q, %v", b, err)
	}
}

func TestWatchInstanceIgnoresShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())

	cmd := exec.CommandContext(ctx, "sleep", "10")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	cancel()

	errs := make(chan error, 1)

	NewAgent(slog.LevelError).watchInstance(ctx, cmd.Process, errs)

	select {
	case err := <-errs:
		t.Fatalf("shutdown should not be reported as a failure, got %v", err)
	default:
	}
}
