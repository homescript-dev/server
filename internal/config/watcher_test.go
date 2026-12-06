package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWatchDetectsChanges(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "devices.yaml")
	sub := filepath.Join(dir, "scenes")
	if err := os.WriteFile(file, []byte("a"), 0644); err != nil {
		t.Fatal(err)
	}

	changes := make(chan struct{}, 10)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		Watch([]string{file, sub}, 20*time.Millisecond, stop, func() { changes <- struct{}{} })
		close(done)
	}()
	defer func() { close(stop); <-done }()

	expect := func(what string) {
		t.Helper()
		select {
		case <-changes:
		case <-time.After(2 * time.Second):
			t.Fatalf("no change detected after %s", what)
		}
	}

	time.Sleep(50 * time.Millisecond)
	if err := os.WriteFile(file, []byte("bb"), 0644); err != nil {
		t.Fatal(err)
	}
	expect("file write")

	if err := os.MkdirAll(sub, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "x.yaml"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	expect("new file in directory")

	select {
	case <-changes:
		t.Fatal("spurious change")
	case <-time.After(150 * time.Millisecond):
	}
}
