package execjsonctl

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/oyasmi/ai-skills/tools/agentmux/internal/apperr"
)

func TestSaveStateIsPrivateAndLeavesNoTemp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	st := initialState("thread", time.Unix(50, 0).UTC())
	st.TotalTurns = 6
	if err := saveState(path, st); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("state mode = %o, want 0600", info.Mode().Perm())
	}
	loaded, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.ThreadID != "thread" || loaded.TotalTurns != 6 || !loaded.StartedAt.Equal(st.StartedAt) {
		t.Fatalf("round trip = %+v", loaded)
	}
	assertNoStateTemps(t, dir)
}

func TestSaveStateReplacesSymlinkWithoutWritingThroughIt(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(dir, "outside.json")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "state.json")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if err := saveState(link, initialState("thread", time.Unix(10, 0).UTC())); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(outside)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "secret" {
		t.Fatalf("followed the symlink and overwrote %q", body)
	}
	info, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		t.Fatal("state path is still a symlink")
	}
	loaded, err := loadState(link)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.ThreadID != "thread" {
		t.Fatalf("loaded %+v", loaded)
	}
}

func TestSaveStateRefusesADirectoryAndCleansTheTempFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	err := saveState(path, initialState("thread", time.Unix(1, 0).UTC()))
	if err == nil || apperr.Code(err) != "execjson_state_error" {
		t.Fatalf("got %v", err)
	}
	info, statErr := os.Stat(path)
	if statErr != nil || !info.IsDir() {
		t.Fatalf("directory was replaced: %v %+v", statErr, info)
	}
	assertNoStateTemps(t, dir)
}

func TestSaveStateDoesNotCreateAMissingParent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "missing", "state.json")
	err := saveState(path, initialState("thread", time.Unix(1, 0).UTC()))
	if err == nil || apperr.Code(err) != "execjson_state_error" {
		t.Fatalf("got %v", err)
	}
	if _, statErr := os.Stat(filepath.Dir(path)); !os.IsNotExist(statErr) {
		t.Fatalf("parent created: %v", statErr)
	}
}

func TestLoadStateDefaultsVersionAndTurns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte(`{"status":"idle"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Version != 1 {
		t.Fatalf("version = %d", st.Version)
	}
	if st.Turns == nil || len(st.Turns) != 0 {
		t.Fatalf("turns = %#v", st.Turns)
	}
}

func TestWithStateLockedDoesNotInventAMissingState(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested")
	path := filepath.Join(dir, "state.json")
	called := false
	err := withStateLocked(path, func(st *State) error {
		called = true
		st.TotalTurns = 1
		return nil
	})
	if err == nil || apperr.Code(err) != "execjson_state_error" {
		t.Fatalf("got %v", err)
	}
	if called {
		t.Fatal("callback ran without a state file")
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("missing state was created: %v", statErr)
	}
}

func TestWithStateLockedKeepsCorruptState(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	called := false
	err := withStateLocked(path, func(st *State) error {
		called = true
		st.TotalTurns = 5
		return nil
	})
	if err == nil || apperr.Code(err) != "execjson_state_error" {
		t.Fatalf("got %v", err)
	}
	if called {
		t.Fatal("callback ran on corrupt state")
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "{" {
		t.Fatalf("corrupt state was replaced with %q", body)
	}
	assertNoStateTemps(t, dir)
}

func TestWithStateLockedDoesNotPersistAFailedCallback(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	st := initialState("thread", time.Unix(1, 0).UTC())
	st.TotalTurns = 2
	if err := saveState(path, st); err != nil {
		t.Fatal(err)
	}
	err := withStateLocked(path, func(st *State) error {
		st.TotalTurns = 9
		return errors.New("nope")
	})
	if err == nil || err.Error() != "nope" {
		t.Fatalf("got %v", err)
	}
	loaded, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.TotalTurns != 2 {
		t.Fatalf("failed callback persisted TotalTurns=%d", loaded.TotalTurns)
	}
	info, err := os.Stat(path + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("lock mode = %o, want 0600", info.Mode().Perm())
	}
}

func TestWithStateLockedSerializesIncrements(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := saveState(path, initialState("thread", time.Unix(1, 0).UTC())); err != nil {
		t.Fatal(err)
	}
	const n = 32
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- withStateLocked(path, func(st *State) error {
				st.TotalTurns++
				return nil
			})
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	loaded, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.TotalTurns != n {
		t.Fatalf("lost updates: TotalTurns=%d, want %d", loaded.TotalTurns, n)
	}
}

func assertNoStateTemps(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".tmp") {
			t.Fatalf("temp file left behind: %s", entry.Name())
		}
	}
}

func TestStateSaveFailureRollsBackUnderLock(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := saveState(path, initialState("", time.Now())); err != nil {
		t.Fatal(err)
	}
	rollback := false
	err := withStateTransaction(path, func(st *State) error {
		// The callback successfully started an attempt, but the atomic state
		// replacement will fail because its destination is now a directory.
		if err := os.Rename(path, path+".previous"); err != nil {
			return err
		}
		return os.Mkdir(path, 0o700)
	}, func() {
		f, err := os.OpenFile(path+".lock", os.O_RDWR, 0o600)
		if err != nil {
			t.Error(err)
			return
		}
		defer f.Close()
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Errorf("rollback released the transport lock: %v", err)
		}
		rollback = true
	}, func() { t.Error("failed transaction published an attempt") })
	if !rollback || apperr.Code(err) != "execjson_state_error" {
		t.Fatalf("rollback=%v err=%v", rollback, err)
	}
}
