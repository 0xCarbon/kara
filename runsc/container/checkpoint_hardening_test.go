// Copyright 2026 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package container

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	specs "github.com/opencontainers/runtime-spec/specs-go"
	"golang.org/x/sys/unix"

	"gvisor.dev/gvisor/pkg/sentry/control/controlapi"
	"gvisor.dev/gvisor/pkg/state/statefile"
	"gvisor.dev/gvisor/pkg/test/testutil"
	"gvisor.dev/gvisor/pkg/urpc"
	"gvisor.dev/gvisor/runsc/boot/sentryapi"
	"gvisor.dev/gvisor/runsc/config"
	"gvisor.dev/gvisor/runsc/sandbox"
)

func countLines(path string) (int, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strings.Count(string(b), "\n"), nil
}

// TestCheckpointRestoreSignalHandlerRead mirrors the user scenario reported
// in gvisor#14139: after checkpoint/restore, a signal is delivered to the
// restored container and its handler performs a read on a file descriptor
// that was opened before the checkpoint.
//
// The original report used busybox 1.38.0, whose `read` builtin spins
// forever inside any trap handler, even on plain Linux without gVisor:
// onsig() sets bb_got_signal, dotrap() clears only pending_sig, and
// shell_builtin_read() then keeps returning EINTR without ever polling,
// which readcmd() retries in a tight userspace loop (busybox regression
// between 1.37.0 and 1.38.0; fix: clear bb_got_signal in dotrap). This test
// therefore uses bash, which handles read-in-trap correctly, and verifies
// the gVisor properties the report is actually about: signal delivery to a
// restored task, the handler's redirections, and the read on the pre-opened
// gofer-backed fd all complete, and the main loop keeps running. (The read
// has data pre-seeded, so this verifies post-restore fd state and delivery,
// not blocking semantics.)
// procDead reports whether the given pid is gone or a zombie.
func procDead(pid int) bool {
	if err := syscall.Kill(pid, 0); err != nil {
		return true
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true
	}
	// The state is the field after the parenthesized comm; find the last ')'.
	if i := bytes.LastIndexByte(data, ')'); i >= 0 && i+2 < len(data) {
		return data[i+2] == 'Z'
	}
	return false
}

// TestCheckpointCleansImageWhenSandboxDies reproduces the failure mode behind
// the checkpoint-image-truncation ticket (wave-04): when the sandbox dies
// before the checkpoint RPC completes (observed in the wild as "urpc method
// ... failed: EOF" from a sandbox that exited mid-save, e.g. after a sentry
// panic), the image directory used to be left with the O_EXCL-created stub
// files. A subsequent restore then consumed a truncated state file and failed
// with "failed to load kernel: header error: EOF" instead of a clear
// missing-image error. The contract now is: a failed checkpoint leaves NO
// image behind. This test kills the sandbox out from under the checkpoint and
// asserts the cleanup; it fails on trees without it.
func TestCheckpointCleansImageWhenSandboxDies(t *testing.T) {
	if !testutil.IsCheckpointSupported() {
		t.Skip("Checkpoint not supported")
	}
	for name, conf := range configs(t, true /* noOverlay */) {
		t.Run(name, func(t *testing.T) {
			dir, err := os.MkdirTemp(testutil.TmpDir(), "checkpoint-dead")
			if err != nil {
				t.Fatalf("os.MkdirTemp failed: %v", err)
			}
			defer os.RemoveAll(dir)

			outputPath := filepath.Join(dir, "output")
			outputFile, err := createWriteableOutputFile(outputPath)
			if err != nil {
				t.Fatalf("error creating output file: %v", err)
			}
			defer outputFile.Close()
			// Keep the image dir separate from the output file's dir so the
			// assertions below only see checkpoint artifacts.
			imageDir := filepath.Join(dir, "image")
			if err := os.MkdirAll(imageDir, 0755); err != nil {
				t.Fatalf("os.MkdirAll failed: %v", err)
			}

			script := fmt.Sprintf("i=0; while true; do echo $i >> %q; sleep 1; i=$((i+1)); done", outputPath)
			spec := testutil.NewSpecWithArgs("bash", "-c", script)
			_, bundleDir, cleanup, err := testutil.SetupContainer(spec, conf)
			if err != nil {
				t.Fatalf("error setting up container: %v", err)
			}
			defer cleanup()

			args := Args{
				ID:        testutil.RandomContainerID(),
				Spec:      spec,
				BundleDir: bundleDir,
			}
			cont, err := New(conf, args)
			if err != nil {
				t.Fatalf("error creating container: %v", err)
			}
			defer cont.Destroy()
			if err := cont.Start(conf); err != nil {
				t.Fatalf("error starting container: %v", err)
			}
			if err := waitForFileNotEmpty(outputFile); err != nil {
				t.Fatalf("Failed to wait for output file: %v", err)
			}

			// Kill the sandbox process the way an unexpected sentry death
			// would: the checkpoint RPC below must fail, and the failure must
			// not leave the image files it created behind.
			sandboxPid := cont.SandboxPid()
			if err := syscall.Kill(sandboxPid, syscall.SIGKILL); err != nil {
				t.Fatalf("syscall.Kill(%d, SIGKILL) failed: %v", sandboxPid, err)
			}
			// Wait for the process to die so the RPC below fails on a closed
			// control socket rather than racing the signal. A killed sentry
			// may linger as a zombie (its parent has not reaped it), which
			// still counts as dead: its descriptors are gone.
			deadline := time.Now().Add(30 * time.Second)
			for {
				if procDead(sandboxPid) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("sandbox process %d did not die after SIGKILL", sandboxPid)
				}
				time.Sleep(10 * time.Millisecond)
			}

			err = cont.Checkpoint(conf, imageDir, sandbox.CheckpointOpts{Compression: statefile.CompressionLevelNone})
			if err == nil {
				t.Fatalf("checkpoint unexpectedly succeeded on a dead sandbox")
			}
			for _, name := range []string{"checkpoint.img", "pages_meta.img", "pages.img"} {
				if _, statErr := os.Stat(filepath.Join(imageDir, name)); !os.IsNotExist(statErr) {
					t.Errorf("image file %q left behind by failed checkpoint (checkpoint error: %v)", name, err)
				}
			}
		})
	}
}

// TestCheckpointRestoreBackToBack is the contract test for the
// checkpoint-image-truncation ticket: checkpoint, delete, restore cycles run
// back-to-back must always yield a restorable image. The historical bug left
// truncated images behind roughly one run in three under load; with the
// failure-cleanup fix a failed checkpoint now removes its image, so a restore
// can never observe a truncated state file.
// TestCheckpointRestorePassFDDonation verifies the restored stdio / pass-FD
// re-donation contract (wave-04): host resources that back guest descriptors
// are keyed at save time by (container name, descriptor number) and are
// re-bound at restore to NEWLY donated host files. Embedder suspend tiers
// depend on this to swap a saved init's stdio for a fresh full-duplex endpoint.
//
// The container's guest fd 3 is a host pipe read-end via Args.PassFiles. The
// container is checkpointed while blocked reading fd 3; the restore donates a
// completely different pipe under the same guest descriptor and container
// name, and the restored task must consume data written to the NEW pipe.
func TestCheckpointRestorePassFDDonation(t *testing.T) {
	if !testutil.IsCheckpointSupported() {
		t.Skip("Checkpoint not supported")
	}
	for name, conf := range configs(t, true /* noOverlay */) {
		t.Run(name, func(t *testing.T) {
			dir, err := os.MkdirTemp(testutil.TmpDir(), "passfd-donate")
			if err != nil {
				t.Fatalf("os.MkdirTemp failed: %v", err)
			}
			defer os.RemoveAll(dir)

			outputPath := filepath.Join(dir, "output")
			outputFile, err := createWriteableOutputFile(outputPath)
			if err != nil {
				t.Fatalf("error creating output file: %v", err)
			}
			defer outputFile.Close()

			// The container name annotation is the re-donation key's name
			// component: both the checkpointed and the restored container must
			// carry the same one.
			const containerName = "w04-passfd-donation"
			spec := testutil.NewSpecWithArgs("bash", "-c", fmt.Sprintf("cat <&3 > %q", outputPath))
			spec.Annotations = map[string]string{
				"io.kubernetes.cri.container-name": containerName,
			}
			_, bundleDir, cleanup, err := testutil.SetupContainer(spec, conf)
			if err != nil {
				t.Fatalf("error setting up container: %v", err)
			}
			defer cleanup()

			// Guest fd 3 reads the FIRST pipe; keep it open and empty so the
			// task blocks in read and survives until the checkpoint.
			pipeARead, pipeAWrite, err := os.Pipe()
			if err != nil {
				t.Fatalf("os.Pipe: %v", err)
			}
			defer pipeAWrite.Close()

			args := Args{
				ID:        testutil.RandomContainerID(),
				Spec:      spec,
				BundleDir: bundleDir,
				PassFiles: map[int]*os.File{3: pipeARead},
			}
			cont, err := New(conf, args)
			if err != nil {
				t.Fatalf("error creating container: %v", err)
			}
			if err := cont.Start(conf); err != nil {
				t.Fatalf("error starting container: %v", err)
			}
			// Give the task time to reach the blocking read on fd 3 before
			// the checkpoint freezes it.
			time.Sleep(2 * time.Second)

			if err := cont.Checkpoint(conf, dir, sandbox.CheckpointOpts{Compression: statefile.CompressionLevelNone}); err != nil {
				t.Fatalf("error checkpointing container: %v", err)
			}
			if err := cont.Destroy(); err != nil {
				t.Fatalf("error destroying container: %v", err)
			}
			// Closing the original pipe's write end must not matter anymore;
			// the restored task must not read from it either way.
			pipeAWrite.Close()

			// Restore under a fresh container ID but the same container-name
			// annotation, donating a DIFFERENT pipe as guest fd 3.
			pipeBRead, pipeBWrite, err := os.Pipe()
			if err != nil {
				t.Fatalf("os.Pipe: %v", err)
			}
			defer pipeBRead.Close()

			args2 := Args{
				ID:        testutil.RandomContainerID(),
				Spec:      spec,
				BundleDir: bundleDir,
				PassFiles: map[int]*os.File{3: pipeBRead},
			}
			cont2, err := New(conf, args2)
			if err != nil {
				t.Fatalf("error creating restored container: %v", err)
			}
			defer cont2.Destroy()
			if err := cont2.Restore(conf, dir, sandbox.DirectIOOff, false /* background */, nil /* networkArgs */); err != nil {
				t.Fatalf("error restoring container: %v", err)
			}

			const donated = "donated-after-restore\n"
			if _, err := pipeBWrite.Write([]byte(donated)); err != nil {
				t.Fatalf("writing to donated pipe: %v", err)
			}
			pipeBWrite.Close()

			if err := waitForFileNotEmpty(outputFile); err != nil {
				t.Fatalf("restored task never wrote output: %v", err)
			}
			got, err := os.ReadFile(outputPath)
			if err != nil {
				t.Fatalf("os.ReadFile: %v", err)
			}
			if string(got) != donated {
				t.Errorf("restored task output = %q, want %q (fd 3 must read the pipe donated at restore)", string(got), donated)
			}
		})
	}
}

func TestCheckpointRestoreBackToBack(t *testing.T) {
	if !testutil.IsCheckpointSupported() {
		t.Skip("Checkpoint not supported")
	}
	for name, conf := range configs(t, true /* noOverlay */) {
		t.Run(name, func(t *testing.T) {
			dir, err := os.MkdirTemp(testutil.TmpDir(), "checkpoint-b2b")
			if err != nil {
				t.Fatalf("os.MkdirTemp failed: %v", err)
			}
			defer os.RemoveAll(dir)

			outputPath := filepath.Join(dir, "output")
			specScript := fmt.Sprintf("i=0; while true; do echo $i >> %q; sleep 1; i=$((i+1)); done", outputPath)
			spec := testutil.NewSpecWithArgs("bash", "-c", specScript)
			_, bundleDir, cleanup, err := testutil.SetupContainer(spec, conf)
			if err != nil {
				t.Fatalf("error setting up container: %v", err)
			}
			defer cleanup()

			const cycles = 3
			var prevDir string
			for cycle := 0; cycle < cycles; cycle++ {
				cycleDir := filepath.Join(dir, fmt.Sprintf("cycle-%d", cycle))
				if err := os.MkdirAll(cycleDir, 0755); err != nil {
					t.Fatalf("os.MkdirAll failed: %v", err)
				}
				if err := os.Remove(outputPath); err != nil && !os.IsNotExist(err) {
					t.Fatalf("cycle %d: error removing output file: %v", cycle, err)
				}
				outputFile, err := createWriteableOutputFile(outputPath)
				if err != nil {
					t.Fatalf("error creating output file: %v", err)
				}

				id := testutil.RandomContainerID()
				args := Args{ID: id, Spec: spec, BundleDir: bundleDir}
				cont, err := New(conf, args)
				if err != nil {
					t.Fatalf("cycle %d: error creating container: %v", cycle, err)
				}
				if cycle == 0 {
					if err := cont.Start(conf); err != nil {
						t.Fatalf("cycle %d: error starting container: %v", cycle, err)
					}
					if err := waitForFileNotEmpty(outputFile); err != nil {
						t.Fatalf("cycle %d: failed to wait for output file: %v", cycle, err)
					}
				} else {
					if err := cont.Restore(conf, prevDir, sandbox.DirectIOOff, false /* background */, nil /* networkArgs */); err != nil {
						t.Fatalf("cycle %d: error restoring container: %v", cycle, err)
					}
					if err := waitForFileNotEmpty(outputFile); err != nil {
						t.Fatalf("cycle %d: failed to wait for restored output file: %v", cycle, err)
					}
				}

				// Back-to-back: checkpoint then immediately delete and let
				// the next cycle restore from the fresh image.
				if err := cont.Checkpoint(conf, cycleDir, sandbox.CheckpointOpts{Compression: statefile.CompressionLevelNone}); err != nil {
					t.Fatalf("cycle %d: error checkpointing container: %v", cycle, err)
				}
				if err := cont.Destroy(); err != nil {
					t.Fatalf("cycle %d: error destroying container: %v", cycle, err)
				}
				outputFile.Close()
				prevDir = cycleDir
			}
		})
	}
}

func TestCheckpointRestoreSignalHandlerRead(t *testing.T) {
	if !testutil.IsCheckpointSupported() {
		t.Skip("Checkpoint not supported")
	}
	for name, conf := range configs(t, true /* noOverlay */) {
		t.Run(name, func(t *testing.T) {
			testCheckpointRestoreSignalHandlerRead(t, conf)
		})
	}
}

func testCheckpointRestoreSignalHandlerRead(t *testing.T, conf *config.Config) {
	dir, err := os.MkdirTemp(testutil.TmpDir(), "checkpoint-signal-test")
	if err != nil {
		t.Fatalf("os.MkdirTemp failed: %v", err)
	}
	defer os.RemoveAll(dir)
	if err := os.Chmod(dir, 0777); err != nil {
		t.Fatalf("error chmoding file: %q, %v", dir, err)
	}

	streamPath := filepath.Join(dir, "stream")
	if err := os.WriteFile(streamPath, []byte("alpha\nbeta\n"), 0666); err != nil {
		t.Fatalf("error creating stream file: %v", err)
	}
	proofFile, err := createWriteableOutputFile(filepath.Join(dir, "proof"))
	if err != nil {
		t.Fatalf("error creating proof file: %v", err)
	}
	defer proofFile.Close()
	trapFile, err := createWriteableOutputFile(filepath.Join(dir, "trap"))
	if err != nil {
		t.Fatalf("error creating trap file: %v", err)
	}
	defer trapFile.Close()
	ticksFile, err := createWriteableOutputFile(filepath.Join(dir, "ticks"))
	if err != nil {
		t.Fatalf("error creating ticks file: %v", err)
	}
	defer ticksFile.Close()

	script := fmt.Sprintf(`
set -eu
exec 3< %q
IFS= read -r first <&3
trap 'echo trap > %q; IFS= read -r second <&3; echo proof:$first:$second > %q' USR1
while :; do echo tick >> %q; sleep 1; done
`, streamPath, trapFile.Name(), proofFile.Name(), ticksFile.Name())
	spec := testutil.NewSpecWithArgs("bash", "-c", script)
	_, bundleDir, cleanup, err := testutil.SetupContainer(spec, conf)
	if err != nil {
		t.Fatalf("error setting up container: %v", err)
	}
	defer cleanup()

	args := Args{
		ID:        testutil.RandomContainerID(),
		Spec:      spec,
		BundleDir: bundleDir,
	}
	cont, err := New(conf, args)
	if err != nil {
		t.Fatalf("error creating container: %v", err)
	}
	defer cont.Destroy()
	if err := cont.Start(conf); err != nil {
		t.Fatalf("error starting container: %v", err)
	}

	// Wait until the application is running.
	if err := waitForFileNotEmpty(ticksFile); err != nil {
		t.Fatalf("failed to wait for ticks file: %v", err)
	}

	// Checkpoint while the loop is running, destroy, and restore under a
	// new ID.
	if err := cont.Checkpoint(conf, dir, sandbox.CheckpointOpts{Compression: statefile.CompressionLevelNone}); err != nil {
		t.Fatalf("error checkpointing container: %v", err)
	}
	cont.Destroy()
	cont = nil
	// Sample the baseline after Destroy: the original container keeps
	// ticking until then, and ticks written after an earlier sample would
	// falsely count as restored-container progress.
	lastTicks, err := countLines(ticksFile.Name())
	if err != nil {
		t.Fatalf("error with ticks file: %v", err)
	}

	cont2 := restoreIntoNewContainer(t, conf, spec, bundleDir, dir)

	// Wait for the restored loop to make progress.
	if err := testutil.Poll(func() error {
		n, err := countLines(ticksFile.Name())
		if err != nil {
			return err
		}
		if n <= lastTicks {
			return fmt.Errorf("restored container has not resumed: ticks=%d, want > %d", n, lastTicks)
		}
		return nil
	}, pollTimeout); err != nil {
		t.Fatalf("restored container did not resume: %v", err)
	}

	// Deliver the signal whose handler performs the read. The handler must
	// complete and the main loop must keep ticking. Distinguish "handler
	// entered but blocked in its read" (trap file non-empty, proof empty)
	// from "signal never delivered" (both empty).
	if err := cont2.SignalContainer(unix.SIGUSR1, false); err != nil {
		t.Fatalf("error sending SIGUSR1: %v", err)
	}
	if err := waitForFileNotEmpty(proofFile); err != nil {
		trapContent, _ := os.ReadFile(trapFile.Name())
		t.Fatalf("signal handler did not complete (read in trap): %v; trap file content (empty = signal never delivered/handler never entered): %q", err, trapContent)
	}
	// Sample a fresh baseline now that the handler has completed: progress
	// accumulated before the signal must not satisfy the post-handler
	// liveness check.
	ticksAfterHandler, err := countLines(ticksFile.Name())
	if err != nil {
		t.Fatalf("error with ticks file: %v", err)
	}
	proof, err := os.ReadFile(proofFile.Name())
	if err != nil {
		t.Fatalf("error reading proof file: %v", err)
	}
	if want := "proof:alpha:beta\n"; string(proof) != want {
		t.Errorf("proof file = %q, want %q", proof, want)
	}
	if err := testutil.Poll(func() error {
		n, err := countLines(ticksFile.Name())
		if err != nil {
			return err
		}
		if n <= ticksAfterHandler+2 {
			return fmt.Errorf("main loop stalled after signal handler: ticks=%d", n)
		}
		return nil
	}, pollTimeout); err != nil {
		t.Errorf("main loop did not continue after signal handler: %v", err)
	}
	cont2.Destroy()
}

// restoreIntoNewContainer restores the checkpoint image in dir into a new
// container with a fresh ID and the original spec, and registers its
// destruction with t. The caller must have destroyed the original container.
func restoreIntoNewContainer(t *testing.T, conf *config.Config, spec *specs.Spec, bundleDir, dir string) *Container {
	t.Helper()
	args := Args{
		ID:        testutil.RandomContainerID(),
		Spec:      spec,
		BundleDir: bundleDir,
	}
	cont, err := New(conf, args)
	if err != nil {
		t.Fatalf("error creating restored container: %v", err)
	}
	t.Cleanup(func() { cont.Destroy() })
	if err := cont.Restore(conf, dir, sandbox.DirectIOOff, false /* background */, nil /* networkArgs */); err != nil {
		t.Fatalf("error restoring container: %v", err)
	}
	return cont
}

// TestCheckpointRestoreLongSleep verifies that a sleep deadline that is
// pending across a checkpoint/restore still fires after the restore, even
// if nothing else in the container requests time in between (a silent
// window). This guards that a pending deadline is not lost across restore.
func TestCheckpointRestoreLongSleep(t *testing.T) {
	if !testutil.IsCheckpointSupported() {
		t.Skip("Checkpoint not supported")
	}
	for name, conf := range configs(t, true /* noOverlay */) {
		t.Run(name, func(t *testing.T) {
			testCheckpointRestoreLongSleep(t, conf)
		})
	}
}

func testCheckpointRestoreLongSleep(t *testing.T, conf *config.Config) {
	dir, err := os.MkdirTemp(testutil.TmpDir(), "checkpoint-longsleep-test")
	if err != nil {
		t.Fatalf("os.MkdirTemp failed: %v", err)
	}
	defer os.RemoveAll(dir)
	if err := os.Chmod(dir, 0777); err != nil {
		t.Fatalf("error chmoding file: %q, %v", dir, err)
	}

	outputFile, err := createWriteableOutputFile(filepath.Join(dir, "output"))
	if err != nil {
		t.Fatalf("error creating output file: %v", err)
	}
	defer outputFile.Close()

	// The sleep deadline must fire long after the restore, while the
	// container is otherwise silent. The start marker is written only after
	// the sleep child exists, so a visible "start" without "done" implies a
	// pending sleep deadline (not a shell that has not reached sleep yet).
	script := fmt.Sprintf("sleep 15 & p=$!; echo start >> %q; wait $p; echo done >> %q", outputFile.Name(), outputFile.Name())
	spec := testutil.NewSpecWithArgs("bash", "-c", script)
	_, bundleDir, cleanup, err := testutil.SetupContainer(spec, conf)
	if err != nil {
		t.Fatalf("error setting up container: %v", err)
	}
	defer cleanup()

	args := Args{
		ID:        testutil.RandomContainerID(),
		Spec:      spec,
		BundleDir: bundleDir,
	}
	cont, err := New(conf, args)
	if err != nil {
		t.Fatalf("error creating container: %v", err)
	}
	defer cont.Destroy()
	if err := cont.Start(conf); err != nil {
		t.Fatalf("error starting container: %v", err)
	}
	if err := waitForFileNotEmpty(outputFile); err != nil {
		t.Fatalf("failed to wait for output file: %v", err)
	}

	// The sleep deadline must still be pending at checkpoint time; a slow
	// runner that lets it expire first would silently turn the test into a
	// no-op, so fail loudly instead.
	if got, err := os.ReadFile(outputFile.Name()); err != nil || strings.Contains(string(got), "done") {
		t.Fatalf("sleep already completed before checkpoint (machine too slow); output=%q err=%v", got, err)
	}
	// Checkpoint while the sleep is pending, then restore.
	if err := cont.Checkpoint(conf, dir, sandbox.CheckpointOpts{Compression: statefile.CompressionLevelNone}); err != nil {
		t.Fatalf("error checkpointing container: %v", err)
	}
	cont.Destroy()
	cont = nil

	cont2 := restoreIntoNewContainer(t, conf, spec, bundleDir, dir)

	// Give the restored container a silent window, then require the sleep
	// deadline to have fired.
	time.Sleep(5 * time.Second)
	if err := testutil.Poll(func() error {
		got, err := os.ReadFile(outputFile.Name())
		if err != nil {
			return err
		}
		if !strings.Contains(string(got), "done") {
			return fmt.Errorf("sleep deadline pending before restore has not fired yet: %q", got)
		}
		return nil
	}, pollTimeout); err != nil {
		t.Errorf("long sleep did not complete after restore: %v", err)
	}
	cont2.Destroy()
}

// TestSignalUserspaceSpinTask verifies that a task that spins in userspace
// without issuing any syscalls is still interruptible: SIGKILL must be
// delivered and the container must stop within a bounded time. This guards
// the platform interrupt paths (e.g. systrap NotifyInterrupt) that runsc
// relies on to preempt syscall-free tasks.
func TestSignalUserspaceSpinTask(t *testing.T) {
	for name, conf := range configs(t, true /* noOverlay */) {
		t.Run(name, func(t *testing.T) {
			// Skip overlay because the test requires writing to host file.
			dir, err := os.MkdirTemp(testutil.TmpDir(), "spin-test")
			if err != nil {
				t.Fatalf("os.MkdirTemp failed: %v", err)
			}
			defer os.RemoveAll(dir)
			if err := os.Chmod(dir, 0777); err != nil {
				t.Fatalf("error chmoding file: %q, %v", dir, err)
			}
			startFile, err := createWriteableOutputFile(filepath.Join(dir, "started"))
			if err != nil {
				t.Fatalf("error creating start file: %v", err)
			}
			defer startFile.Close()

			script := fmt.Sprintf("echo started > %q; while :; do :; done", startFile.Name())
			spec := testutil.NewSpecWithArgs("bash", "-c", script)
			_, bundleDir, cleanup, err := testutil.SetupContainer(spec, conf)
			if err != nil {
				t.Fatalf("error setting up container: %v", err)
			}
			defer cleanup()

			args := Args{
				ID:        testutil.RandomContainerID(),
				Spec:      spec,
				BundleDir: bundleDir,
			}
			cont, err := New(conf, args)
			if err != nil {
				t.Fatalf("error creating container: %v", err)
			}
			defer cont.Destroy()
			if err := cont.Start(conf); err != nil {
				t.Fatalf("error starting container: %v", err)
			}

			// Wait until the task is actually spinning, then kill it. The
			// marker write proves the script reached the loop, but the shell
			// may still be inside the write/close syscalls; dwell briefly so
			// the signal exercises the syscall-free interrupt path. The task
			// must die from SIGKILL (not from a crash), so capture the wait
			// status.
			if err := waitForFileNotEmpty(startFile); err != nil {
				t.Fatalf("failed to wait for spin task to start: %v", err)
			}
			time.Sleep(1 * time.Second)
			if err := cont.SignalContainer(unix.SIGKILL, false); err != nil {
				t.Fatalf("error sending SIGKILL: %v", err)
			}
			type waitResult struct {
				ws  unix.WaitStatus
				err error
			}
			resCh := make(chan waitResult, 1)
			go func() {
				ws, err := cont.Wait()
				resCh <- waitResult{ws, err}
			}()
			select {
			case res := <-resCh:
				if res.err != nil {
					t.Errorf("container.Wait() = %v, want nil", res.err)
				} else if !res.ws.Signaled() || res.ws.Signal() != unix.SIGKILL {
					t.Errorf("container wait status = %v, want killed by SIGKILL", res.ws)
				}
			case <-time.After(pollTimeout):
				cont.Destroy()
				t.Errorf("container with userspace-spinning task did not stop within %v", pollTimeout)
			}
		})
	}
}

// TestStateAfterInitKilled verifies that the container state settles to
// "stopped" on its own after the init process is killed, without anyone
// waiting on or destroying the container, and without anyone reaping the
// sandbox process. A sandbox that exited but was never reaped remains a
// zombie, and signal 0 succeeds on zombies, so liveness checks that rely on
// signal 0 alone report the container as running forever.
func TestStateAfterInitKilled(t *testing.T) {
	// Deliberately do not start testutil.Reaper: the sandbox process must
	// remain an unreaped zombie after it exits, as happens with detached
	// sandboxes whose original parent is gone.
	for name, conf := range configs(t, true /* noOverlay */) {
		for _, restored := range []bool{false, true} {
			sub := "fresh"
			if restored {
				if !testutil.IsCheckpointSupported() {
					continue
				}
				sub = "restored"
			}
			t.Run(name+"-"+sub, func(t *testing.T) {
				testStateAfterInitKilled(t, conf, restored)
			})
		}
	}
}

// waitForProcessExit waits until the process with the given PID has exited
// (i.e. it can no longer be found in /proc, or it is a zombie that has not
// been reaped yet).
func waitForProcessExit(pid int) error {
	return testutil.Poll(func() error {
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			// The process is gone.
			return nil
		}
		// The process state is the field following comm, which is enclosed
		// in parentheses and may itself contain parentheses and spaces.
		if i := strings.LastIndexByte(string(b), ')'); i >= 0 && i+2 < len(b) && b[i+2] != 'Z' {
			return fmt.Errorf("process %d is still running", pid)
		}
		return nil
	}, pollTimeout)
}

func testStateAfterInitKilled(t *testing.T, conf *config.Config, restored bool) {
	spec := testutil.NewSpecWithArgs("sleep", "1000")
	rootDir, bundleDir, cleanup, err := testutil.SetupContainer(spec, conf)
	if err != nil {
		t.Fatalf("error setting up container: %v", err)
	}
	defer cleanup()

	args := Args{
		ID:        testutil.RandomContainerID(),
		Spec:      spec,
		BundleDir: bundleDir,
	}
	cont, err := New(conf, args)
	if err != nil {
		t.Fatalf("error creating container: %v", err)
	}
	origCont := cont
	t.Cleanup(func() { origCont.Destroy() })
	if err := cont.Start(conf); err != nil {
		t.Fatalf("error starting container: %v", err)
	}
	expectedPL := []*controlapi.Process{newProcessBuilder().Cmd("sleep").Process()}
	if err := waitForProcessList(cont, expectedPL); err != nil {
		t.Fatalf("error waiting for container to start: %v", err)
	}

	if restored {
		dir, err := os.MkdirTemp(testutil.TmpDir(), "checkpoint-state-test")
		if err != nil {
			t.Fatalf("os.MkdirTemp failed: %v", err)
		}
		defer os.RemoveAll(dir)
		if err := cont.Checkpoint(conf, dir, sandbox.CheckpointOpts{Compression: statefile.CompressionLevelNone}); err != nil {
			t.Fatalf("error checkpointing container: %v", err)
		}
		cont.Destroy()
		cont = restoreIntoNewContainer(t, conf, spec, bundleDir, dir)
		if err := waitForProcessList(cont, expectedPL); err != nil {
			t.Fatalf("error waiting for restored container to start: %v", err)
		}
	}

	// Kill the init process. The container state must settle to "stopped"
	// without any further runtime call: nobody waits on the container and
	// nobody reaps the sandbox process, so a zombie-blind liveness check
	// would keep the container "running" forever.
	sandboxPid := cont.Sandbox.Getpid()
	if err := cont.SignalContainer(unix.SIGTERM, false); err != nil {
		t.Fatalf("error sending SIGTERM to container: %v", err)
	}
	// Wait for the sandbox process to exit before asserting on the state:
	// while its control server is still up, the sandbox may report the
	// container as stopped on its own; the unreaped zombie sandbox left
	// afterwards is the condition under test.
	if err := waitForProcessExit(sandboxPid); err != nil {
		t.Fatalf("sandbox process %d did not exit: %v", sandboxPid, err)
	}
	cid := cont.ID
	if err := testutil.Poll(func() error {
		c, err := Load(rootDir, FullID{ContainerID: cid}, LoadOpts{})
		if err != nil {
			return err
		}
		if got, want := c.Status, Stopped; got != want {
			return fmt.Errorf("container status = %v, want %v", got, want)
		}
		return nil
	}, pollTimeout); err != nil {
		t.Errorf("container state did not settle after init was killed: %v", err)
	}
}

// TestPortForwardDialProbe exercises the minimum host-to-sandbox dial
// surface used for health probes without exec-in-sandbox (wave-04):
// Container.PortForward donates one file descriptor and the sandbox splices
// it to the (container, port) target. With host networking the target is
// 127.0.0.1:port, so the test itself can be the listener and prove the dial
// carries data in both directions.
func TestPortForwardDialProbe(t *testing.T) {
	for name, conf := range configs(t, true /* noOverlay */) {
		conf.Network = config.NetworkHost
		t.Run(name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("net.Listen: %v", err)
			}
			defer ln.Close()
			port := ln.Addr().(*net.TCPAddr).Port

			spec := testutil.NewSpecWithArgs("sleep", "1000")
			_, bundleDir, cleanup, err := testutil.SetupContainer(spec, conf)
			if err != nil {
				t.Fatalf("error setting up container: %v", err)
			}
			defer cleanup()

			cont, err := New(conf, Args{
				ID:        testutil.RandomContainerID(),
				Spec:      spec,
				BundleDir: bundleDir,
			})
			if err != nil {
				t.Fatalf("error creating container: %v", err)
			}
			defer cont.Destroy()
			if err := cont.Start(conf); err != nil {
				t.Fatalf("error starting container: %v", err)
			}

			// The probe endpoint: one end of a socketpair is donated to the
			// sandbox; the test keeps the other.
			probeClient, probeServer, err := socketpair()
			if err != nil {
				t.Fatalf("socketpair: %v", err)
			}
			defer probeClient.Close()

			done := make(chan error, 1)
			go func() {
				done <- cont.PortForward(&sentryapi.PortForwardOpts{
					Port: uint16(port),
					FilePayload: urpc.FilePayload{
						Files: []*os.File{probeServer},
					},
				})
			}()

			// The dial must reach the listener; data written on the probe end
			// must arrive there, and a reply must come back.
			type result struct {
				conn net.Conn
				err  error
			}
			accepted := make(chan result, 1)
			go func() {
				conn, err := ln.Accept()
				accepted <- result{conn, err}
			}()

			const probeMsg = "probe-dial"
			if _, err := probeClient.Write([]byte(probeMsg)); err != nil {
				t.Fatalf("writing probe message: %v", err)
			}
			var conn net.Conn
			select {
			case r := <-accepted:
				if r.err != nil {
					t.Fatalf("Accept: %v", r.err)
				}
				conn = r.conn
			case <-time.After(pollTimeout):
				t.Fatalf("port-forward dial never reached the listener")
			}
			defer conn.Close()

			buf := make([]byte, len(probeMsg))
			_ = conn.SetReadDeadline(time.Now().Add(pollTimeout))
			if _, err := io.ReadFull(conn, buf); err != nil {
				t.Fatalf("reading probe message at the listener: %v", err)
			}
			if string(buf) != probeMsg {
				t.Errorf("listener got %q, want %q", string(buf), probeMsg)
			}
			const replyMsg = "probe-ack"
			if _, err := conn.Write([]byte(replyMsg)); err != nil {
				t.Fatalf("writing reply: %v", err)
			}
			reply := make([]byte, len(replyMsg))
			_ = probeClient.SetReadDeadline(time.Now().Add(pollTimeout))
			if _, err := io.ReadFull(probeClient, reply); err != nil {
				t.Fatalf("reading reply on the probe end: %v", err)
			}
			if string(reply) != replyMsg {
				t.Errorf("probe got %q, want %q", string(reply), replyMsg)
			}
			// PortForward acknowledges setup; forwarding continues in the
			// sandbox until the connection is closed.
			conn.Close()
			probeClient.Close()
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("PortForward returned error: %v", err)
				}
			case <-time.After(pollTimeout):
				t.Errorf("PortForward did not return after the connection closed")
			}
		})
	}
}

// socketpair returns the two ends of a connected AF_UNIX SOCK_STREAM pair.
func socketpair() (*os.File, *os.File, error) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	a := os.NewFile(uintptr(fds[0]), "probe-a")
	b := os.NewFile(uintptr(fds[1]), "probe-b")
	return a, b, nil
}
