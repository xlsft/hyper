package storage

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestMissingStorageAndBadRoots(t *testing.T) {
	if _, err := (Local{Root: "."}).Images(); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	l := Local{Root: t.TempDir()}
	if _, _, err := l.Create(t.Context(), "test", "base", 2, nil); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if err := l.Remove("test"); err != nil {
		t.Fatal(err)
	}
	invalid := fixture(t)
	invalid.Root = filepath.Join(invalid.Root, "images", "base.qcow2")
	if _, err := invalid.Images(); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatal(err)
	}

	l = fixture(t)
	if _, _, err := l.Create(t.Context(), "test", "missing", 2, nil); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	write(t, filepath.Join(l.Root, "images", "bad.qcow2"), make([]byte, 104))
	if _, _, err := l.Create(t.Context(), "test", "bad", 2, nil); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	write(t, filepath.Join(l.Root, "instances"), nil)
	if _, _, err := l.Create(t.Context(), "test", "base", 2, nil); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatal(err)
	}
	l = fixture(t)
	if err := os.Symlink(t.TempDir(), filepath.Join(l.Root, "instances")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := l.Create(t.Context(), "test", "base", 2, nil); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
}

func TestImageInventoryReportsIOErrors(t *testing.T) {
	for _, fault := range []string{"directory", "metadata", "open"} {
		t.Run(fault, func(t *testing.T) {
			l := fixture(t)
			ops := l.fs()
			switch fault {
			case "directory":
				ops.ReadDir = func(string) ([]fs.DirEntry, error) { return nil, syscall.EIO }
			case "metadata":
				ops.Lstat = func(path string) (fs.FileInfo, error) {
					if filepath.Base(path) == "base.qcow2" {
						return nil, syscall.EIO
					}
					return os.Lstat(path)
				}
			case "open":
				ops.Open = func(string) (*os.File, error) { return nil, syscall.EIO }
			}
			l.files = &ops
			if _, err := l.Images(); !errors.Is(err, syscall.EIO) {
				t.Fatal(err)
			}
		})
	}
}

func TestCreateRollback(t *testing.T) {
	fakeTools(t)
	for _, fault := range []string{"probe", "stage", "metadata", "cleanup", "private", "marker", "access", "cancel", "collision", "publish"} {
		t.Run(fault, func(t *testing.T) {
			l := fixture(t)
			ops := l.fs()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			want := error(syscall.ENOSPC)
			switch fault {
			case "probe":
				ops.Lstat = func(path string) (fs.FileInfo, error) {
					if filepath.Base(path) == "demo" {
						return nil, syscall.ENOSPC
					}
					return os.Lstat(path)
				}
			case "stage":
				ops.MkdirTemp = func(string, string) (string, error) { return "", syscall.ENOSPC }
			case "metadata", "marker":
				ops.WriteFile = func(path string, data []byte, mode fs.FileMode) error {
					if (filepath.Base(path) == marker) == (fault == "marker") {
						return syscall.ENOSPC
					}
					return os.WriteFile(path, data, mode)
				}
			case "cleanup":
				want = fs.ErrPermission
				ops.Remove = func(string) error { return fs.ErrPermission }
			case "private", "access", "cancel":
				want = fs.ErrPermission
				if fault == "cancel" {
					want = context.Canceled
				}
				ops.Chmod = func(path string, mode fs.FileMode) error {
					if fault == "cancel" && mode == 0711 {
						cancel()
					}
					if (fault == "private" && mode == 0600) || (fault == "access" && mode == 0711) {
						return fs.ErrPermission
					}
					return os.Chmod(path, mode)
				}
			case "collision":
				want = ErrConflict
				ops.Rename = func(old, new string) error {
					if err := os.Mkdir(new, 0700); err != nil {
						return err
					}
					write(t, filepath.Join(new, "winner"), nil)
					return os.Rename(old, new)
				}
			case "publish":
				ops.Rename = func(string, string) error { return syscall.ENOSPC }
			}
			l.files = &ops
			disk, seed, err := l.Create(ctx, "demo", "base", 2, []byte("private data"))
			if !errors.Is(err, want) || disk != "" || seed != "" {
				t.Fatalf("published %q %q, err %v, want %v", disk, seed, err, want)
			}
			dir := filepath.Join(l.Root, "instances")
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			if fault == "collision" {
				if _, err := os.Stat(filepath.Join(dir, "demo", "winner")); err != nil {
					t.Fatal(err)
				}
				if len(entries) != 1 {
					t.Fatalf("leaked volume %v", entries)
				}
			} else if len(entries) != 0 {
				t.Fatalf("leaked volume %v", entries)
			}
		})
	}
}

func TestRemoveRejectsUnverifiedVolumes(t *testing.T) {
	l := fixture(t)
	dir := filepath.Join(l.Root, "instances", "demo")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, marker), []byte("peer"))
	if err := l.Remove("demo"); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, marker), []byte("demo"))
	if err := os.Symlink("elsewhere", filepath.Join(dir, diskName)); err != nil {
		t.Fatal(err)
	}
	if err := l.Remove("demo"); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
}

func TestRemoveIOFailureCanRetry(t *testing.T) {
	fakeTools(t)
	for _, fault := range []string{"probe", "directory", "disk"} {
		t.Run(fault, func(t *testing.T) {
			l := fixture(t)
			disk, _, err := l.Create(t.Context(), "demo", "base", 2, nil)
			if err != nil {
				t.Fatal(err)
			}
			ops := l.fs()
			switch fault {
			case "probe":
				ops.Lstat = func(path string) (fs.FileInfo, error) {
					if filepath.Base(path) == "demo" {
						return nil, syscall.EIO
					}
					return os.Lstat(path)
				}
			case "directory":
				ops.ReadDir = func(string) ([]fs.DirEntry, error) { return nil, syscall.EIO }
			case "disk":
				ops.Remove = func(path string) error {
					if path == disk {
						return syscall.EIO
					}
					return os.Remove(path)
				}
			}
			l.files = &ops
			if err := l.Remove("demo"); !errors.Is(err, syscall.EIO) {
				t.Fatal(err)
			}
			if _, err := os.Stat(disk); err != nil {
				t.Fatal(err)
			}
			l.files = nil
			if err := l.Remove("demo"); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(disk); !errors.Is(err, fs.ErrNotExist) {
				t.Fatal(err)
			}
		})
	}
}
