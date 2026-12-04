package storage

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/rahoney/heliopause/internal/core/domain"
	"github.com/rahoney/heliopause/internal/core/ports"
)

func retainCleanupFixture(t *testing.T, ctx context.Context, store *Local, operation domain.OperationID, payload string) resourceRecord {
	t.Helper()
	run, _ := domain.NewRunID()
	ctx = ports.WithStorageOperation(ctx, operation)
	if err := store.intake.Mkdir(run.String(), 0700); err != nil {
		t.Fatal(err)
	}
	request := ports.StorageRequest{Operation: operation, Run: run, Kind: "intake", Temporary: run.String(), Target: run.String(), Bytes: uint64(len(payload)), Files: 1}
	lease, err := store.Reserve(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store.path, "intake", run.String(), "payload"), []byte(payload), 0600); err != nil {
		t.Fatal(err)
	}
	if err := lease.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.NoteInspection(ctx, run, true); err != nil {
		t.Fatal(err)
	}
	return store.entries[resourceKey("intake", run.String())]
}

type mutateAfterDeleting struct {
	context.Context
	mu                    sync.Mutex
	journal, run, payload string
	mtime                 time.Time
	changed               bool
}

func (c *mutateAfterDeleting) Err() error {
	if err := c.Context.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.changed {
		return nil
	}
	journal, err := os.ReadFile(c.journal)
	if err != nil {
		return err
	}
	for _, line := range bytes.Split(journal, []byte("\n")) {
		if !bytes.Contains(line, []byte(`"action":"deleting"`)) || !bytes.Contains(line, []byte(c.run)) {
			continue
		}
		if err := os.WriteFile(c.payload, []byte("changed"), 0600); err != nil {
			return err
		}
		if err := os.Chtimes(c.payload, c.mtime, c.mtime); err != nil {
			return err
		}
		c.changed = true
		break
	}
	return nil
}

func TestConcurrentCleanupRetainsChangedIntake(t *testing.T) {
	path := storageTestRoot(t)
	store, err := openTestStorage(t.Context(), path, storageFixturePolicy(t, 4))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	operation, _ := domain.NewOperationID()
	normal := retainCleanupFixture(t, t.Context(), store, operation, "normal")
	changed := retainCleanupFixture(t, t.Context(), store, operation, "initial")
	member := filepath.Join(path, "intake", changed.Target, "payload")
	info, err := os.Stat(member)
	if err != nil {
		t.Fatal(err)
	}
	ctx := &mutateAfterDeleting{Context: t.Context(), journal: filepath.Join(path, ".storage", "resources.jsonl"), run: changed.Run, payload: member, mtime: info.ModTime()}
	if err := store.Finish(ctx, true); err == nil || !ctx.changed {
		t.Fatal("post-transition content change was not rejected", err)
	}
	if _, err := os.Stat(filepath.Join(path, "intake", normal.Target)); !os.IsNotExist(err) {
		t.Fatal("independent intact resource was not reclaimed", err)
	}
	if body, err := os.ReadFile(member); err != nil || string(body) != "changed" {
		t.Fatal("changed member was deleted", err)
	}
	if entry := store.entries[resourceKey("intake", changed.Run)]; entry.Phase != "DELETING" || store.charged != changed.LogicalBytes {
		t.Fatalf("changed resource lost accounting: phase %q, charged %d", entry.Phase, store.charged)
	}
}

func TestConcurrentDeletingIntakesRemainAccountedOnRestart(t *testing.T) {
	const childRoot = "HELOX_TEST_INTERRUPTED_INTAKE_ROOT"
	const ready = "both-intake-deletions-synced"
	policy := storageFixturePolicy(t, 4)
	if path := os.Getenv(childRoot); path != "" {
		ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
		defer cancel()
		store, err := openTestStorage(ctx, path, policy)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		operation, _ := domain.NewOperationID()
		records := []resourceRecord{
			retainCleanupFixture(t, ctx, store, operation, "first input"),
			retainCleanupFixture(t, ctx, store, operation, "second input"),
		}
		err = store.withLock(ctx, func() error {
			var mu sync.Mutex
			transitions := make(chan error, len(records))
			for _, record := range records {
				go func() {
					err := store.removeSealedIntake(ctx, record, func(event journalEvent) error {
						if event.Action != "deleting" {
							return errors.New("unexpected event before interruption")
						}
						mu.Lock()
						err := store.append(event)
						mu.Unlock()
						if err != nil {
							return err
						}
						transitions <- nil
						// Pause each worker after its durable intent and before any unlink.
						<-ctx.Done()
						return ctx.Err()
					})
					if err != nil {
						transitions <- err
					}
				}()
			}
			for range records {
				if err := <-transitions; err != nil {
					return err
				}
			}
			fmt.Println(ready)
			<-ctx.Done()
			return ctx.Err()
		})
		t.Fatal("subprocess was not interrupted", err)
	}

	path := storageTestRoot(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestConcurrentDeletingIntakesRemainAccountedOnRestart$")
	cmd.Env = append(os.Environ(), childRoot+"="+path)
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	scanner := bufio.NewScanner(output)
	var transcript []string
	for scanner.Scan() && scanner.Text() != ready {
		transcript = append(transcript, scanner.Text())
	}
	if scanner.Text() != ready {
		t.Fatal("did not reach both durable deletion intents", transcript, scanner.Err(), cmd.Wait())
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err, cmd.Wait())
	}
	var exitErr *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exitErr) || exitErr.ExitCode() != -1 {
		t.Fatal("expected the child process to be killed", err)
	}

	store, err := openTestStorage(t.Context(), path, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	want := []string{"first input", "second input"}
	var values []string
	var charged uint64
	for _, record := range store.entries {
		if record.Kind != "intake" || record.Phase != "DELETING" {
			t.Fatalf("unexpected replayed resource: kind %q, phase %q", record.Kind, record.Phase)
		}
		charged += record.LogicalBytes
		body, err := os.ReadFile(filepath.Join(path, "intake", record.Target, "payload"))
		if err != nil {
			t.Fatal(err)
		}
		values = append(values, string(body))
	}
	slices.Sort(values)
	if !slices.Equal(values, want) || charged != uint64(len(want[0])+len(want[1])) || store.charged != charged {
		t.Fatalf("replay lost state or content: %v, charged %d", values, store.charged)
	}
	if err := store.Finish(t.Context(), true); err != nil || len(store.owned) != 0 || len(store.entries) != 2 || store.charged != charged {
		t.Fatal("restart granted deletion authority or released accounting", err)
	}
}
