package vm

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/geanbleu/firego"
)

// Snapshot holds the host paths of a saved VM snapshot.
type Snapshot struct {
	// MemPath is the host path to the guest memory file.
	MemPath string
	// StatePath is the host path to the MicroVM state file.
	StatePath string
	// CreatedAt is when the snapshot was taken.
	CreatedAt time.Time
}

// Snapshot pauses the VM, writes a full snapshot to dir/<id>.{mem,state}, and
// resumes it. If the VM is already paused it stays paused after the call.
// The snapshot directory is created if it does not exist.
func (m *Manager) Snapshot(ctx context.Context, id, dir string) (*Snapshot, error) {
	m.mu.Lock()
	v, ok := m.vms[id]
	m.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("VM %s not found", id)
	}
	return v.createSnapshot(ctx, dir)
}

// Restore spawns a new Firecracker process and loads it from snap instead of
// performing a full boot sequence. cfg must provide at minimum an ID; all
// other fields follow the same defaults as [Manager.Start].
//
// On success the restored VM is running and tracked by the Manager.
func (m *Manager) Restore(ctx context.Context, cfg Config, snap *Snapshot) (*VM, error) {
	if cfg.ID == "" {
		return nil, fmt.Errorf("VM ID is required")
	}
	cfg = applyDefaults(cfg)

	if err := os.MkdirAll(filepath.Dir(cfg.SocketPath), 0o700); err != nil {
		return nil, fmt.Errorf("create socket dir: %w", err)
	}
	os.Remove(cfg.SocketPath)

	master, slave, err := openPTY()
	if err != nil {
		return nil, fmt.Errorf("open pty: %w", err)
	}

	cmd := spawnCmd(ctx, cfg)
	cmd.Stdin = slave
	cmd.Stdout = slave

	if err := cmd.Start(); err != nil {
		master.Close()
		slave.Close()
		return nil, fmt.Errorf("spawn firecracker: %w", err)
	}
	slave.Close()

	if err := waitSocket(ctx, cfg.SocketPath); err != nil {
		cmd.Process.Kill()
		cmd.Wait()
		master.Close()
		return nil, fmt.Errorf("socket not ready: %w", err)
	}

	v := newVM(cfg, cmd, master)
	go v.watch()

	err = v.client.LoadSnapshot(ctx, &firego.SnapshotLoadParams{
		SnapshotPath: snap.StatePath,
		MemBackend: &firego.MemoryBackend{
			BackendType: firego.MemoryBackendFile,
			BackendPath: snap.MemPath,
		},
		ResumeVM: firego.Ptr(true),
	})
	if err != nil {
		v.kill()
		return nil, fmt.Errorf("load snapshot: %w", err)
	}

	v.mu.Lock()
	v.state = StateRunning
	v.mu.Unlock()

	m.register(v)
	return v, nil
}

// createSnapshot is the VM-side implementation of Snapshot.
func (v *VM) createSnapshot(ctx context.Context, dir string) (*Snapshot, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create snapshot dir: %w", err)
	}

	snap := &Snapshot{
		MemPath:   filepath.Join(dir, v.cfg.ID+".mem"),
		StatePath: filepath.Join(dir, v.cfg.ID+".state"),
		CreatedAt: time.Now(),
	}

	v.mu.Lock()
	alreadyPaused := v.state == StatePaused
	v.mu.Unlock()

	if !alreadyPaused {
		if err := v.client.PauseVM(ctx); err != nil {
			return nil, fmt.Errorf("pause before snapshot: %w", err)
		}
		v.mu.Lock()
		v.state = StatePaused
		v.mu.Unlock()
	}

	snapErr := v.client.CreateSnapshot(ctx, &firego.SnapshotCreateParams{
		MemFilePath:  snap.MemPath,
		SnapshotPath: snap.StatePath,
	})

	// Always attempt to resume if we triggered the pause, even on snapshot error.
	if !alreadyPaused {
		if resumeErr := v.client.ResumeVM(ctx); resumeErr != nil {
			if snapErr == nil {
				snapErr = fmt.Errorf("resume after snapshot: %w", resumeErr)
			}
		} else {
			v.mu.Lock()
			v.state = StateRunning
			v.mu.Unlock()
		}
	}

	if snapErr != nil {
		return nil, fmt.Errorf("create snapshot: %w", snapErr)
	}

	return snap, nil
}
